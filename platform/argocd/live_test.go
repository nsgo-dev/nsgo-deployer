package argocd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	k3sName  = "nsd-argocd"
	k3sImage = "rancher/k3s:v1.37.4-k3s1"
	// The cluster takes about 3 GB with its images, and 4 GB must stay free.
	needFreeKB = 8 << 20

	coreInstall    = "https://raw.githubusercontent.com/argoproj/argo-cd/v3.4.4/manifests/core-install.yaml"
	coreInstallSum = "6202af3b05f3ec595bae2c2ea9b0a7cef5032d1f9c3a32b22454cf7608ba0b73"
	updaterCRD     = "https://raw.githubusercontent.com/argoproj-labs/argocd-image-updater/v1.2.1/config/crd/bases/argocd-image-updater.argoproj.io_imageupdaters.yaml"
	updaterCRDSum  = "e1f7ce951402b47e94465e115f363711a975f9aa845053fb16cb55acb3887a05"

	whoami = "docker.io/traefik/whoami"
	oldTag = "v1.10.4"
	newTag = "v1.11.0"
	badTag = "v1.7.1" // it does not know the flag --verbose, so it says that and exits
)

// live is a throwaway cluster with a real Argo CD, and a Git server that both the cluster and the target reach at one https address.
type live struct {
	*host
	address string
	target  *Target
	start   time.Time
	closed  bool // a sync window is closed

	mu   sync.Mutex
	seen []version
}

// version is one state of an Application, as the watch gave it. The watch leaves none out.
type version struct {
	application
	at time.Time
}

func docker(t *testing.T, in string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func eventually(t *testing.T, limit time.Duration, what string, check func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}
	t.Fatalf("waiting for %s: %v", what, err)
}

func (l *live) kubectl(in string, args ...string) string {
	l.t.Helper()
	return docker(l.t, in, append([]string{"exec", "-i", k3sName, "kubectl"}, args...)...)
}

func newLive(t *testing.T) *live {
	t.Helper()
	df, err := exec.Command("df", "-Pk", "/").Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(df)), "\n")
	if free, err := strconv.Atoi(strings.Fields(lines[len(lines)-1])[3]); err != nil || free < needFreeKB {
		t.Fatalf("only %d KB free on /, need %d (%v)", free, needFreeKB, err)
	}
	if exec.Command("docker", "container", "inspect", k3sName).Run() == nil {
		t.Fatalf("a container named %s exists already", k3sName)
	}
	l := &live{host: newHost(t, true), start: time.Now()}
	// The address of the Docker bridge is the one that containers and this computer share.
	l.serve(docker(t, "", "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}"))
	if exec.Command("docker", "image", "inspect", k3sImage).Run() != nil {
		t.Cleanup(func() { docker(t, "", "image", "rm", k3sImage) })
	}
	t.Cleanup(func() { docker(t, "", "rm", "-f", "-v", k3sName) })
	docker(t, "", "run", "-d", "--name", k3sName, "--privileged", "--tmpfs", "/run", "-p", "127.0.0.1::6443", k3sImage,
		"server", "--disable=traefik,servicelb,metrics-server,local-storage")
	t.Cleanup(l.explain)
	port := docker(t, "", "port", k3sName, "6443/tcp")

	path := filepath.Join(t.TempDir(), "kubeconfig")
	eventually(t, time.Minute, "a kubeconfig", func() error {
		out, err := exec.Command("docker", "exec", k3sName, "cat", "/etc/rancher/k3s/k3s.yaml").Output()
		if err != nil {
			return err
		}
		return os.WriteFile(path, []byte(strings.ReplaceAll(string(out), "127.0.0.1:6443", port)), 0o600)
	})
	if l.target, err = New(Config{Repository: l.address, Kubeconfig: path}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 2*time.Minute, "the API server", func() error {
		return exec.Command("docker", "exec", k3sName, "kubectl", "get", "serviceaccount", "default").Run()
	})

	l.kubectl("", "create", "namespace", "argocd")
	l.kubectl("", "create", "namespace", "shop")
	l.kubectl(download(t, coreInstall, coreInstallSum)+"\n---\n"+download(t, updaterCRD, updaterCRDSum), "apply", "--server-side", "-n", "argocd", "-f", "-")
	l.kubectl("", "wait", "--for=condition=Established", "crd", "--all")
	// argocd-server makes the default project, and the core installation is without it.
	l.kubectl(fmt.Sprintf(`
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata: {name: default}
spec:
  sourceRepos: ["*"]
  destinations: [{namespace: "*", server: "*"}]
  clusterResourceWhitelist: [{group: "*", kind: "*"}]
---
apiVersion: v1
kind: Secret
metadata: {name: deploy, labels: {argocd.argoproj.io/secret-type: repository}}
stringData: {type: git, url: %q, insecure: "true"}
`, l.address), "apply", "-n", "argocd", "-f", "-")
	for _, w := range []string{"deployment/argocd-redis", "deployment/argocd-repo-server", "statefulset/argocd-application-controller"} {
		l.kubectl("", "rollout", "status", "-n", "argocd", "--timeout=5m", w)
	}
	l.watch(t.Context())
	t.Logf("Argo CD runs after %v", time.Since(l.start).Round(time.Second))
	return l
}

// serve makes the repositories reachable by https at an address of this computer.
func (l *live) serve(ip string) {
	l.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		l.t.Fatal(err)
	}
	made := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: l.start.Add(-time.Hour), NotAfter: l.start.Add(24 * time.Hour), IPAddresses: []net.IP{net.ParseIP(ip)}, IsCA: true, BasicConstraintsValid: true}
	cert, err := x509.CreateCertificate(rand.Reader, made, made, key.Public(), key)
	if err != nil {
		l.t.Fatal(err)
	}
	file := filepath.Join(l.root, "cert.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0o600); err != nil {
		l.t.Fatal(err)
	}
	l.settings("[http]\n\tsslCAInfo = " + file + "\n")
	at, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		l.t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(l.overHTTP())
	_ = s.Listener.Close()
	s.Listener = at
	s.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert}, PrivateKey: key}}}
	s.StartTLS()
	l.t.Cleanup(s.Close)
	l.address = s.URL + "/acme/deploy.git"
}

func download(t *testing.T, url, sum string) (text string) {
	t.Helper()
	eventually(t, time.Minute, url, func() error {
		r, err := http.Get(url)
		if err != nil {
			return err
		}
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(b)); r.StatusCode != http.StatusOK || got != sum {
			return fmt.Errorf("%s, with the sum %s", r.Status, got)
		}
		text = string(b)
		return nil
	})
	return text
}

func (l *live) watch(ctx context.Context) {
	l.t.Helper()
	w, err := l.target.client.Resource(applications).Namespace("argocd").Watch(ctx, metav1.ListOptions{})
	if err != nil {
		l.t.Fatal(err)
	}
	go func() {
		for e := range w.ResultChan() {
			v := version{at: time.Now()}
			if u, ok := e.Object.(*unstructured.Unstructured); ok && decode(u, &v.application) == nil {
				l.mu.Lock()
				l.seen = append(l.seen, v)
				l.mu.Unlock()
			}
		}
	}()
	l.t.Cleanup(w.Stop)
}

// explain shows what Argo CD did, and why if the test has failed.
func (l *live) explain() {
	l.mu.Lock()
	var b strings.Builder
	last := map[string]string{}
	for _, v := range l.seen {
		text := v.text()
		if text != last[v.Metadata.Name] {
			fmt.Fprintf(&b, "%6.1fs %s\n", v.at.Sub(l.start).Seconds(), text)
		}
		last[v.Metadata.Name] = text
	}
	l.mu.Unlock()
	l.t.Logf("what the Applications went through:\n%s", b.String())
	if !l.t.Failed() {
		return
	}
	l.t.Logf("commits:\n%s", l.server("log", "--format=%h %cI %an %s", "main", "--", "apps"))
	for _, args := range [][]string{
		{"get", "pods", "-A", "-o", "wide"},
		{"get", "all,configmaps", "-n", "shop"},
		{"get", "events", "-A", "--sort-by=.lastTimestamp"},
		{"get", "applications,appprojects", "-n", "argocd", "-o", "yaml"},
		{"describe", "pods", "-n", "argocd"},
		{"logs", "-n", "argocd", "deployment/argocd-repo-server", "--tail=100"},
		{"logs", "-n", "argocd", "statefulset/argocd-application-controller", "--tail=1500"},
	} {
		out, err := exec.Command("docker", append([]string{"exec", k3sName, "kubectl"}, args...)...).CombinedOutput()
		l.t.Logf("kubectl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func (v *version) text() string {
	s := &v.Status
	text := fmt.Sprintf("%s %s@%s %s", v.Metadata.Name, s.Sync.Status, short(s.Sync.Revision), s.Health.Status)
	if v.asked() {
		text += " REFRESH"
	}
	if v.Operation != nil {
		text += " OPERATION " + short(v.Operation.Sync.Revision)
	}
	if o := s.OperationState; o.Phase != "" {
		text += fmt.Sprintf(" [%s %s since %s, retry %d: %.200s]", o.Phase, short(v.syncing()), o.StartedAt, o.RetryCount, o.Message)
	}
	for _, r := range s.Resources {
		text += fmt.Sprintf(" %s=%s", r, r.Status)
	}
	for _, c := range s.Conditions {
		text += fmt.Sprintf(" {%s: %.200s}", c.Type, c.Message)
	}
	return text + " reconciled " + s.ReconciledAt
}

func (v *version) asked() bool {
	_, ok := v.Metadata.Annotations[refreshAnnotation]
	return ok
}

// now is the newest state of an Application.
func (l *live) now(app string) *version {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.seen) - 1; i >= 0; i-- {
		if l.seen[i].Metadata.Name == app {
			return &l.seen[i]
		}
	}
	return &version{}
}

// settle waits until Argo CD has nothing left to do for the newest commit.
func (l *live) settle(app string) {
	l.t.Helper()
	tip := l.tip("main")
	if err := l.target.ask(l.t.Context(), app); err != nil {
		l.t.Fatal(err)
	}
	eventually(l.t, 4*time.Minute, app+" to be healthy at "+short(tip), func() error {
		if v := l.now(app); v.asked() || v.Operation != nil || v.Status.Sync.Revision != tip || v.Status.Sync.Status != "Synced" || v.Status.Health.Status != "Healthy" {
			return errors.New(v.text())
		}
		return nil
	})
}

// run applies a plan. On the way it checks what the wait takes from the source of Argo CD. With stop, it is cancelled as soon as the commit is pushed.
func (l *live) run(app string, stop bool, p *deployer.Plan, err error) error {
	l.t.Helper()
	if err != nil {
		return err
	}
	for _, c := range p.Changes {
		l.t.Logf("%s %s %v", c.Action, c.Resource, c.Fields)
	}
	for _, w := range p.Warnings {
		l.t.Log("warning: ", w)
	}
	eventually(l.t, time.Minute, "an earlier question to be answered", func() error {
		if v := l.now(app); v.asked() {
			return errors.New(v.text())
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(l.t.Context(), 8*time.Minute)
	defer cancel()
	start, since, commit := time.Now(), time.Now(), l.tip("main")
	err = p.Apply(ctx, func(e deployer.Event) {
		l.t.Logf("%6.1fs %5.1fs %s", time.Since(l.start).Seconds(), time.Since(start).Seconds(), e.Message)
		if e.Done && strings.HasPrefix(p.Changes[e.Change].Resource, "Commit/") {
			since, commit = time.Now(), l.server("log", "-1", "--author=ann@example.com", "--format=%H", "main")
			if stop {
				cancel()
			}
		}
	})
	l.t.Logf("ends after %.1fs: %v", time.Since(start).Seconds(), err)
	if !stop {
		l.answered(app, since, commit)
	}
	return err
}

// answered checks the first answer to a refresh that was asked for after a commit. The write that takes the annotation away has to bring the result of a comparison that began after it, with a commit that is no older. If that finds a difference and automated sync is on, the sync has to be there already.
func (l *live) answered(app string, since time.Time, commit string) {
	l.t.Helper()
	var v *version
	eventually(l.t, 10*time.Second, "an answer to the refresh", func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		asked := false
		for i := range l.seen {
			one := &l.seen[i]
			if one.Metadata.Name != app || one.at.Before(since) {
				continue
			}
			if one.asked() {
				asked = true
			} else if asked {
				v = one
				return nil
			}
		}
		return fmt.Errorf("asked: %v", asked)
	})
	began := since.Truncate(time.Second)
	if at, err := time.Parse(time.RFC3339, v.Status.ReconciledAt); err != nil || at.Before(began) {
		l.t.Errorf("the refresh was asked for after %v and answered by an older comparison: %s", began.UTC(), v.text())
	}
	if err := exec.Command(os.Getenv(realGit), "--git-dir="+l.bare, "merge-base", "--is-ancestor", commit, v.Status.Sync.Revision).Run(); err != nil {
		l.t.Errorf("the refresh after commit %s was answered with an older one: %s", short(commit), v.text())
	}
	if started, err := time.Parse(time.RFC3339, v.Status.OperationState.StartedAt); v.Status.Sync.Status == "OutOfSync" && v.automated() && !l.closed && v.Operation == nil && (err != nil || started.Before(began)) {
		l.t.Errorf("Argo CD sees a difference and the sync is not there yet: %s", v.text())
	}
	l.t.Logf("the refresh was answered with: %s", v.text())
}

func (l *live) plan(app, tag string) (*deployer.Plan, error) {
	return l.target.Plan(l.t.Context(), deployer.App{Name: app, Image: whoami + ":" + tag})
}

// works deploys a version and checks that it runs. A failure does not end the test, because each run is expensive and what follows tells more.
func (l *live) works(app, tag string, p *deployer.Plan, err error) {
	l.t.Helper()
	if err := l.run(app, false, p, err); err != nil {
		l.t.Errorf("deploying %s: %v", tag, err)
	}
	l.runs(app, tag)
}

func (l *live) runs(app, tag string) deployer.Status {
	l.t.Helper()
	s, err := l.target.Status(l.t.Context(), app)
	if err != nil || s.State != deployer.Running || s.Image != whoami+":"+tag || s.Ready != 1 || len(s.Problems) > 0 {
		l.t.Errorf("status %+v %v, want %s running", s, err, tag)
	}
	return s
}

func (l *live) fails(app string, p *deployer.Plan, err error, target error, says ...string) {
	l.t.Helper()
	if err = l.run(app, false, p, err); err == nil {
		l.t.Errorf("no error, want %v", target)
		return
	}
	if !errors.Is(err, target) {
		l.t.Errorf("got %v, want %v", err, target)
	}
	has(l.t, err.Error(), says...)
}

// release finds the release with this version.
func (l *live) release(app, tag string) string {
	l.t.Helper()
	all, err := l.target.Releases(l.t.Context(), app)
	if err != nil {
		l.t.Fatal(err)
	}
	for _, r := range all {
		if r.Image == whoami+":"+tag {
			return r.ID
		}
	}
	l.t.Errorf("no release has %s: %+v", tag, all)
	return ""
}

func (l *live) patch(what, patch string) {
	l.t.Helper()
	l.kubectl("", "patch", "-n", "argocd", what, "--type=merge", "-p", patch)
}

// bot commits every few seconds until stop is called, as in a repository that many apps share.
func (l *live) bot() (stop func()) {
	ctx, cancel := context.WithCancel(l.t.Context())
	n, ended := 0, make(chan struct{})
	go func() {
		defer close(ended)
		for ; ctx.Err() == nil; time.Sleep(2 * time.Second) {
			text := strconv.Itoa(n)
			cmd := exec.Command(os.Getenv(realGit), "--git-dir="+l.bare, "fast-import", "--quiet", "--date-format=now")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("commit refs/heads/main\ncommitter Bot <bot@example.com> now\ndata 4\nbot\n\nfrom refs/heads/main^0\nM 100644 inline README.md\ndata %d\n%s\n", len(text), text))
			if cmd.Run() == nil { // else somebody was faster
				n++
			}
		}
	}()
	return func() {
		cancel()
		<-ended
		l.t.Logf("the bot made %d commits", n)
		if n < 3 {
			l.t.Error("too few to prove anything")
		}
	}
}

var liveFiles = map[string]string{
	"apps/web/kustomization.yaml": "resources: [web.yaml, after.yaml]\nimages:\n  - name: " + whoami + "\n    newTag: " + oldTag + "\n",
	"apps/web/web.yaml":           liveDeployment("web"),
	// Applied only when the Deployment is healthy, so a sync of a version that crashes does not end.
	"apps/web/after.yaml":   "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: after\n  annotations: {argocd.argoproj.io/sync-wave: \"1\"}\n",
	"apps/plain/plain.yaml": liveDeployment("plain"),
}

func liveDeployment(name string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
spec:
  selector:
    matchLabels: {app: %[1]s}
  template:
    metadata:
      labels: {app: %[1]s}
    spec:
      terminationGracePeriodSeconds: 2
      containers:
        - name: %[1]s
          image: %[2]s:%[3]s
          args: ["--verbose"]
          readinessProbe:
            httpGet: {path: /health, port: 80}
`, name, whoami, oldTag)
}

func liveApplication(name, address string) string {
	return fmt.Sprintf(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: %[1]s}
spec:
  project: default
  source: {repoURL: %[2]q, path: apps/%[1]s, targetRevision: main}
  destination: {server: https://kubernetes.default.svc, namespace: shop}
  syncPolicy: %[3]s
`, name, address, automatic)
}

const automatic = `{"automated": {"prune": true, "selfHeal": true}}`

func TestRealArgoCD(t *testing.T) {
	if os.Getenv("NSD_ARGOCD") == "" {
		t.Skip("set NSD_ARGOCD=1 to run against a real Argo CD in a throwaway k3s cluster in the local Docker")
	}
	l := newLive(t)
	ctx := t.Context()
	l.push("main", liveFiles)
	for _, app := range []string{"web", "plain"} {
		l.kubectl(liveApplication(app, l.address), "apply", "-n", "argocd", "-f", "-")
	}
	l.settle("web")
	l.settle("plain")

	t.Run("deploy while a bot commits", func(t *testing.T) {
		l.in(t)
		stop := l.bot()
		defer stop()
		p, err := l.plan("web", newTag)
		l.works("web", newTag, p, err)
		if p, err := l.plan("web", newTag); err != nil || !p.Empty() {
			t.Errorf("an unchanged app plans %+v %v", p, err)
		}
	})
	t.Run("releases and logs", func(t *testing.T) {
		l.in(t)
		now := l.runs("web", newTag)
		all, err := l.target.Releases(ctx, "web")
		if err != nil || len(all) != 2 || !all[0].Current || all[0].ID != now.Release || !strings.HasSuffix(all[1].Image, oldTag) || all[1].NoRollback != "" {
			t.Errorf("releases %+v %v", all, err)
		}
		var log strings.Builder
		for line, err := range l.target.Logs(ctx, "web", deployer.LogOptions{}) {
			if err != nil {
				t.Fatal(err)
			}
			log.WriteString(line.Text + "\n")
		}
		has(t, log.String(), "Starting up on port 80", "GET /health")
	})
	t.Run("rollback", func(t *testing.T) {
		l.in(t)
		p, err := l.target.PlanRollback(ctx, "web", l.release("web", oldTag))
		l.works("web", oldTag, p, err)
	})
	t.Run("crash, and a rollback while that sync waits", func(t *testing.T) {
		l.in(t)
		p, err := l.plan("web", badTag)
		l.fails("web", p, err, deployer.ErrUnhealthy, "the container exited with code 2", "flag provided but not defined: -verbose", "terminate that one in Argo CD")
		bad := short(l.server("log", "-1", "--author=ann@example.com", "--format=%H", "main"))
		s, err := l.target.Status(ctx, "web")
		if err != nil || s.State != deployer.Failing || !strings.HasSuffix(s.Image, badTag) || len(s.Problems) == 0 {
			t.Errorf("status %+v %v", s, err)
		}
		t.Logf("status %+v", s)
		// Asked again, it must not take the unhealthy app for one that was so before.
		p, err = l.plan("web", badTag)
		if err != nil || !p.Empty() {
			t.Errorf("planning again gives %+v %v", p, err)
		}
		l.fails("web", p, err, deployer.ErrUnhealthy, "the container exited with code 2")

		back := l.release("web", oldTag)
		p, err = l.target.PlanRollback(ctx, "web", back)
		if err == nil {
			has(t, strings.Join(p.Warnings, "\n"), "Argo CD is syncing commit "+bad, "terminate that sync in Argo CD")
		}
		l.fails("web", p, err, deployer.ErrPending, "Argo CD is syncing commit "+bad, "waiting for healthy state of apps/Deployment/web", "terminate that sync in Argo CD to go on now")

		// What argocd app terminate-op does.
		l.patch("application/web", `{"status": {"operationState": {"phase": "Terminating"}}}`)
		p, err = l.target.PlanRollback(ctx, "web", back)
		if err != nil || !p.Empty() {
			t.Errorf("the same rollback plans %+v %v", p, err)
		}
		l.works("web", oldTag, p, err)
	})
	t.Run("cancel after the push", func(t *testing.T) {
		l.in(t)
		p, err := l.plan("web", newTag)
		if err := l.run("web", true, p, err); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "Commit/main") {
			t.Errorf("got %v", err)
		}
		p, err = l.plan("web", newTag)
		if err != nil || !p.Empty() {
			t.Errorf("planning again gives %+v %v", p, err)
		}
		l.works("web", newTag, p, err)
	})
	t.Run("automated sync is off", func(t *testing.T) {
		l.in(t)
		l.patch("application/web", `{"spec": {"syncPolicy": {"automated": null}}}`)
		p, err := l.plan("web", oldTag)
		l.fails("web", p, err, deployer.ErrPending, "automated sync is off for Application argocd/web")
		l.patch("application/web", `{"spec": {"syncPolicy": `+automatic+`}}`)
		p, err = l.plan("web", oldTag)
		l.works("web", oldTag, p, err)
	})
	t.Run("a sync window is closed", func(t *testing.T) {
		l.in(t)
		l.patch("appproject/default", `{"spec": {"syncWindows": [{"kind": "deny", "schedule": "* * * * *", "duration": "1h", "applications": ["*"]}]}}`)
		l.closed = true
		p, err := l.plan("web", newTag)
		l.fails("web", p, err, deployer.ErrPending, "project default has sync windows")
		l.patch("appproject/default", `{"spec": {"syncWindows": null}}`)
		l.closed = false
		p, err = l.plan("web", newTag)
		l.works("web", newTag, p, err)
	})
	t.Run("an image updater", func(t *testing.T) {
		l.in(t)
		l.kubectl(`
apiVersion: argocd-image-updater.argoproj.io/v1alpha1
kind: ImageUpdater
metadata: {name: updates}
spec:
  applicationRefs:
    - namePattern: we*
      images: [{alias: web, imageName: "`+whoami+`:1.x"}]
`, "apply", "-n", "argocd", "-f", "-")
		if _, err := l.plan("web", oldTag); err == nil || !strings.Contains(err.Error(), "ImageUpdater argocd/updates chooses the version of "+whoami) {
			t.Errorf("got %v", err)
		}
		if p, err := l.plan("plain", newTag); err != nil || p.Empty() {
			t.Errorf("an app without the image updater: %+v %v", p, err)
		}
	})

	t.Run("plain manifests", func(t *testing.T) {
		l.in(t)
		p, err := l.plan("plain", newTag)
		l.works("plain", newTag, p, err)
		p, err = l.target.PlanRollback(ctx, "plain", l.release("plain", oldTag))
		l.works("plain", oldTag, p, err)
	})
	t.Run("a manifest that cannot be applied", func(t *testing.T) {
		l.in(t)
		// Argo CD tries five times by default, which takes five minutes.
		l.patch("application/plain", `{"spec": {"syncPolicy": {"retry": {"limit": 2, "backoff": {"duration": "2s"}}}}}`)
		// Kubernetes does not let anybody change the image of a Job.
		l.push("main", map[string]string{"apps/plain/job.yaml": "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: migrate\nspec:\n  template:\n    spec:\n      restartPolicy: Never\n      containers:\n        - name: migrate\n          image: " + whoami + ":" + oldTag + "\n          args: [\"--help\"]\n"})
		l.settle("plain")
		p, err := l.plan("plain", newTag)
		if err == nil {
			has(t, strings.Join(p.Warnings, "\n"), "Job/migrate")
		}
		l.fails("plain", p, err, deployer.ErrUnhealthy, whoami+":"+newTag+" runs in Deployment/plain, but the sync of commit", "failed", "Job/migrate", "immutable")
		s, err := l.target.Status(ctx, "plain")
		t.Logf("status %+v %v", s, err)
		p, err = l.target.PlanRollback(ctx, "plain", l.release("plain", oldTag))
		l.works("plain", oldTag, p, err)
	})
}

// in makes the failures belong to a part of the test.
func (l *live) in(t *testing.T) {
	old := l.t
	l.t = t
	t.Cleanup(func() { l.t = old })
}
