package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	k3sName  = "nsd-k3s"
	k3sImage = "rancher/k3s:v1.37.4-k3s1"
	// The cluster takes about 1.5 GB with its images, and 4 GB must stay free.
	needFreeKB = 6 << 20
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

// startK3s runs a throwaway cluster and returns the path of a kubeconfig for it.
func startK3s(t *testing.T) string {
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
	if exec.Command("docker", "image", "inspect", k3sImage).Run() != nil {
		t.Cleanup(func() { docker(t, "image", "rm", k3sImage) })
	}
	t.Cleanup(func() { docker(t, "rm", "-f", "-v", k3sName) })
	docker(t, "run", "-d", "--name", k3sName, "--privileged", "--tmpfs", "/run", "-p", "127.0.0.1::6443", k3sImage,
		"server", "--disable=traefik,servicelb,metrics-server,local-storage")
	address := docker(t, "port", k3sName, "6443/tcp")

	path := filepath.Join(t.TempDir(), "kubeconfig")
	eventually(t, time.Minute, "a kubeconfig", func() error {
		out, err := exec.Command("docker", "exec", k3sName, "cat", "/etc/rancher/k3s/k3s.yaml").Output()
		if err != nil {
			return err
		}
		return os.WriteFile(path, []byte(strings.ReplaceAll(string(out), "127.0.0.1:6443", address)), 0o600)
	})
	return path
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

func TestEndToEnd(t *testing.T) {
	if os.Getenv("NSD_K3S") == "" {
		t.Skip("set NSD_K3S=1 to run against a throwaway k3s cluster in the local Docker")
	}
	path := startK3s(t)
	conn, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	kube := kubernetes.NewForConfigOrDie(conn)
	ctx := t.Context()
	eventually(t, 2*time.Minute, "a ready node", func() error {
		if _, err := kube.CoreV1().ServiceAccounts("default").Get(ctx, "default", metav1.GetOptions{}); err != nil {
			return err
		}
		l, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for _, n := range l.Items {
			for _, c := range n.Status.Conditions {
				if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
					return nil
				}
			}
		}
		return errors.New("none is ready")
	})

	target := func(patch string) *Target {
		t.Helper()
		x, err := New(Config{Kubeconfig: path, CPU: "10m", Memory: "32Mi", DeploymentPatch: json.RawMessage(patch)})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	args := func(flag string) string {
		return fmt.Sprintf(`{"spec":{"template":{"spec":{"terminationGracePeriodSeconds":2,"containers":[{"name":"web","args":[%q]}]}}}}`, flag)
	}
	good := target(args("--verbose"))
	// whoami answers with its name, which it takes from a variable, and logs each request.
	app := func(tag, name string) deployer.App {
		s := deployer.Secret{}
		if name != "" {
			s = deployer.NewSecret(name)
		}
		return deployer.App{Name: "web", Image: "docker.io/traefik/whoami:" + tag, Port: 80, HealthPath: "/health", Secrets: map[string]deployer.Secret{"WHOAMI_NAME": s}}
	}
	apply := func(p *deployer.Plan, err error) error {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		limit, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		err = p.Apply(limit, func(e deployer.Event) { t.Logf("%5.1fs %s", time.Since(start).Seconds(), e.Message) })
		return err
	}
	ok := func(p *deployer.Plan, err error) {
		t.Helper()
		if err := apply(p, err); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) string {
		t.Helper()
		var answer []byte
		// The Service learns about new pods a moment after the rollout is complete.
		eventually(t, 10*time.Second, "an answer through the API server's proxy", func() (err error) {
			answer, err = kube.CoreV1().Services("default").ProxyGet("http", "web", "http", "/"+path, nil).DoRaw(ctx)
			return err
		})
		return string(answer)
	}
	status := func(x *Target, want deployer.State, image string) deployer.Status {
		t.Helper()
		s, err := x.Status(ctx, "web")
		if err != nil || s.State != want || !strings.HasSuffix(s.Image, image) {
			t.Errorf("status %+v %v, want %s of %s", s, err, want, image)
		}
		return s
	}

	ok(good.Plan(ctx, app("v1.10.4", "first-"+marker)))
	if got := get("x"); !strings.Contains(got, "Name: first-"+marker) {
		t.Errorf("the first release answers %q", got)
	}
	first := status(good, deployer.Running, "v1.10.4").Release
	if p, err := good.Plan(ctx, app("v1.10.4", "first-"+marker)); err != nil || !p.Empty() {
		t.Errorf("an unchanged app plans %+v %v", p, err)
	}

	ok(good.Plan(ctx, app("v1.11.0", "second-"+marker)))
	if got := get("x"); !strings.Contains(got, "Name: second-"+marker) {
		t.Errorf("the second release answers %q", got)
	}
	status(good, deployer.Running, "v1.11.0")

	_, err = kube.AppsV1().Deployments("default").UpdateScale(ctx, "web", &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}, Spec: autoscalingv1.ScaleSpec{Replicas: 2}}, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ok(good.PlanRollback(ctx, "web", first))
	if s := status(good, deployer.Running, "v1.10.4"); s.Wanted != 2 || s.Ready != 2 || s.Release == first {
		t.Errorf("after the rollback: %+v", s)
	}
	if got := get("x"); !strings.Contains(got, "Name: second-"+marker) {
		t.Errorf("the rollback should use today's secret, but it answers %q", got)
	}

	start := time.Now()
	err = apply(good.Plan(ctx, app("nsd-no-such-tag", "")))
	if took := time.Since(start); !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "ErrImagePull") && !strings.Contains(err.Error(), "ImagePullBackOff") || took > time.Minute {
		t.Errorf("a bad image fails after %s with %v", took, err)
	}
	t.Logf("bad image: %v", err)
	if s := status(good, deployer.Failing, "nsd-no-such-tag"); len(s.Problems) == 0 {
		t.Error("no problems are reported")
	}
	if got := get("x"); !strings.Contains(got, "second-") {
		t.Errorf("the healthy release stopped answering: %q", got)
	}

	crashing := target(args("--no-such-flag"))
	err = apply(crashing.Plan(ctx, app("v1.11.0", "")))
	if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "CrashLoopBackOff") || !strings.Contains(err.Error(), "no-such-flag") {
		t.Errorf("a crashing app fails with %v", err)
	}
	t.Logf("crash loop: %v", err)

	// A worker has no health check, so its pod is ready at once and then exits.
	worker := deployer.App{Name: "worker", Image: "docker.io/library/busybox:1.37", Env: map[string]string{"A": "wrong", "DOLLARS": "$$ $(A)"}}
	// It also prints a value from a Secret that is not ours.
	theirs := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "theirs"}, StringData: map[string]string{"TOKEN": "theirs-" + marker}}
	if _, err := kube.CoreV1().Secrets("default").Create(ctx, theirs, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	exits := target(`{"spec":{"template":{"spec":{"containers":[{"name":"worker","envFrom":[{"secretRef":{"name":"theirs"}}],"command":["sh","-c","sleep 4; echo out of work with $TOKEN and $DOLLARS; exit 3"]}]}}}}`)
	err = apply(exits.Plan(ctx, worker))
	if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "code 3") || !strings.Contains(err.Error(), "out of work with [secret] and $$ $(A)") {
		t.Errorf("a worker that exits after 4 seconds: %v", err)
	}
	huge := target(`{"spec":{"progressDeadlineSeconds":12,"template":{"spec":{"containers":[{"name":"worker","resources":{"requests":{"cpu":"500"}}}]}}}}`)
	err = apply(huge.Plan(ctx, worker))
	if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "ProgressDeadlineExceeded") || !strings.Contains(err.Error(), "Insufficient cpu") {
		t.Errorf("a pod that fits on no node: %v", err)
	}
	t.Logf("unschedulable: %v", err)
	ok(good.PlanDestroy(ctx, "worker"))
	if err := kube.CoreV1().Secrets("default").Delete(ctx, "theirs", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	// The second container never ends, so the Job of the release command never completes by itself.
	beside := target(`{"spec":{"template":{"spec":{"terminationGracePeriodSeconds":2,"containers":[{"name":"beside","image":"docker.io/library/busybox:1.37","args":["sleep","3600"]}]}}}}`)
	migrates := func(version, image, script string) deployer.App {
		return deployer.App{Name: "migrates", Image: image, Command: []string{"sleep", "3600"}, Env: map[string]string{"VERSION": version}, ReleaseCommand: []string{"sh", "-c", script}, Secrets: map[string]deployer.Secret{"TOKEN": deployer.NewSecret("migrates-" + marker)}}
	}
	const busybox = "docker.io/library/busybox:1.37"
	noJob := func() {
		t.Helper()
		eventually(t, 30*time.Second, "the Job to be gone", func() error {
			l, err := kube.BatchV1().Jobs("default").List(ctx, metav1.ListOptions{})
			if err == nil && len(l.Items) > 0 {
				err = fmt.Errorf("%s is left", l.Items[0].Name)
			}
			return err
		})
	}
	ok(beside.Plan(ctx, migrates("1", busybox, "echo migrating with $TOKEN; sleep 2")))
	noJob()
	for script, want := range map[string]string{"echo migrating with $TOKEN; exit 3": "exit code 3", "exec tail /dev/zero": "OOMKilled"} {
		err = apply(beside.Plan(ctx, migrates("2", busybox, script)))
		if !errors.Is(err, deployer.ErrReleaseCommand) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), marker) {
			t.Errorf("the release command %q: %v", script, err)
		}
		noJob()
	}
	if err = apply(beside.Plan(ctx, migrates("2", busybox+"-nsd-no-such-tag", "true"))); !errors.Is(err, deployer.ErrReleaseCommand) || !strings.Contains(err.Error(), "ErrImagePull") && !strings.Contains(err.Error(), "ImagePullBackOff") {
		t.Errorf("a release command without an image: %v", err)
	}
	noJob()
	p, err := beside.Plan(ctx, migrates("2", busybox, "echo migrating; sleep 3600"))
	if err != nil {
		t.Fatal(err)
	}
	stopping, stopIt := context.WithCancel(ctx)
	defer stopIt()
	err = p.Apply(stopping, func(e deployer.Event) {
		if strings.HasSuffix(e.Message, "migrating") {
			stopIt()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a release command that is stopped: %v", err)
	}
	noJob()
	if s, err := beside.Status(ctx, "migrates"); err != nil || s.State != deployer.Running || s.Ready != 1 {
		t.Errorf("after release commands that failed: %+v %v", s, err)
	}
	ok(beside.PlanDestroy(ctx, "migrates"))

	releases, err := good.Releases(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	var healthy []bool
	for _, r := range releases {
		healthy = append(healthy, r.Healthy)
	}
	if !slices.Equal(healthy, []bool{false, false, true, true, true}) || !releases[0].Current || releases[4].ID != first {
		t.Errorf("releases %+v", releases)
	}

	ok(good.Plan(ctx, app("v1.11.0", "")))
	status(good, deployer.Running, "v1.11.0")
	for range 4 { // two replicas; the proxy picks one at random
		get("second-" + marker)
	}
	var log strings.Builder
	eventually(t, 10*time.Second, "the requests in the log", func() error {
		log.Reset()
		last := time.Time{}
		for l, err := range good.Logs(ctx, "web", deployer.LogOptions{}) {
			if err != nil {
				return err
			}
			if l.Time.Before(last) || l.Instance == "" {
				t.Errorf("line out of order or without a pod: %+v", l)
			}
			last = l.Time
			log.WriteString(l.Text + "\n")
		}
		if strings.Count(log.String(), "GET /[secret]") < 4 {
			return fmt.Errorf("got %q", log.String())
		}
		return nil
	})
	if strings.Contains(log.String(), marker) {
		t.Error("the log shows a secret")
	}
	following, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	since, seen := time.Now(), false
	go func() {
		for following.Err() == nil { // until the line below is seen
			_, _ = kube.CoreV1().Services("default").ProxyGet("http", "web", "http", "/followed", nil).DoRaw(following)
			time.Sleep(300 * time.Millisecond)
		}
	}()
	for l, err := range good.Logs(following, "web", deployer.LogOptions{Follow: true, Since: since}) {
		if err != nil {
			t.Fatalf("following: %v", err)
		}
		if seen = strings.Contains(l.Text, "GET /followed"); seen {
			break
		}
	}
	stop()
	if !seen {
		t.Error("the followed log never showed the request")
	}

	ok(good.PlanDestroy(ctx, "web"))
	status(good, deployer.Absent, "")
	eventually(t, 30*time.Second, "the cluster to be empty", func() error {
		var left []string
		for _, k := range []kind{deployments, services, secrets, replicaSets, pods} {
			l, err := good.of(k).List(ctx, metav1.ListOptions{})
			if err != nil {
				return err
			}
			for _, u := range l.Items {
				if k != services || u.GetName() != "kubernetes" {
					left = append(left, k.name+"/"+u.GetName())
				}
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("left: %v", left)
		}
		return nil
	})
}
