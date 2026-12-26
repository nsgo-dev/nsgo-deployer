//go:build !demo

package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/argocd"
	"github.com/nsgo-dev/nsgo-deployer/platform/dockerhost"
	"github.com/nsgo-dev/nsgo-deployer/platform/fly"
	"github.com/nsgo-dev/nsgo-deployer/platform/k8s"
	"github.com/nsgo-dev/nsgo-deployer/platform/railway"
	projectfile "github.com/nsgo-dev/nsgo-deployer/project"
	"github.com/nsgo-dev/nsgo/core"
)

// written is a project file with text in it, in a folder of its own.
func written(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), fileName)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func rewrite(t *testing.T, file, old, new string) {
	t.Helper()
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(text), old, new, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func accounts(needs []need) (out []string) {
	for _, n := range needs {
		out = append(out, n.Account)
	}
	return out
}

func TestCredentialsAreNamedByWhereTheyGo(t *testing.T) {
	t.Parallel()
	targets, err := loadTargets(written(t, `
app: {name: web, image: ghcr.io/acme/web:v1, secrets: [API_KEY]}
targets:
  docker: {dockerhost: {host: Server.test, user: deploy, registry: {server: ghcr.io, username: acme}}}
  other: {dockerhost: {host: server.test, port: 2222, user: deploy, registry: {server: ghcr.io, username: acme}}}
  sly: {fly: {org: "acme/../railway/account", region: nrt}}
  train: {railway: {project: p1, environment: production, registryUser: acme}}
  cluster: {k8s: {context: staging}}
  git: {argocd: {repository: "git@github.com:acme/deploy.git"}}
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"docker":  {"ssh/deploy@server.test:22/key", "ssh/deploy@server.test:22/passphrase", "ssh/deploy@server.test:22/password", "ssh/deploy@server.test:22/registry/ghcr.io/acme", "API_KEY"},
		"other":   {"ssh/deploy@server.test:2222/key", "ssh/deploy@server.test:2222/passphrase", "ssh/deploy@server.test:2222/password", "ssh/deploy@server.test:2222/registry/ghcr.io/acme", "API_KEY"},
		"sly":     {"login/fly", "tool/fly", "fly/acme%2F..%2Frailway%2Faccount", "API_KEY"},
		"train":   {"login/railway", "tool/railway", "railway/project/p1/production", "railway/account", "railway/registry/ghcr.io/acme", "API_KEY"},
		"cluster": {"kubeconfig", "API_KEY"},
		"git":     {"kubeconfig"}, // its secrets are part of the manifests in Git
	}
	for _, target := range targets {
		if got := accounts(target.Needs); !slices.Equal(got, want[target.Name]) {
			t.Errorf("%s needs %q, want %q", target.Name, got, want[target.Name])
		}
		if target.Destination == "" {
			t.Errorf("%s has no destination", target.Name)
		}
		delete(want, target.Name)
	}
	if len(want) != 0 {
		t.Errorf("not listed: %v", want)
	}
}

// TestAppsWithNamesOfTheirOwn keeps two targets on one cluster, of which one names its app.
func TestAppsWithNamesOfTheirOwn(t *testing.T) {
	t.Parallel()
	kubeconfig := filepath.Join(t.TempDir(), "config")
	useContext(t, kubeconfig, "staging", "{token: hidden}")
	file := written(t, "app: {name: web, image: ghcr.io/acme/web:v1}\ntargets:\n  production: {k8s: {}}\n  staging: {name: web-staging, k8s: {}}\n")
	targets, err := loadTargets(file)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"web", "web-staging"} {
		if targets[i].App != want {
			t.Errorf("%s is listed as %q", targets[i].Name, targets[i].App)
		}
		if _, app, err := openTarget(t.Context(), file, targets[i].Name, connection{Destination: toStaging, Kubeconfig: kubeconfig}); err != nil || app.Name != want {
			t.Errorf("%s opens %q, %v", targets[i].Name, app.Name, err)
		}
	}
	rewrite(t, file, "name: web-staging, ", "")
	if _, err := loadTargets(file); err == nil || !strings.Contains(err.Error(), "targets production and staging are the same app") {
		t.Errorf("one app twice: %v", err)
	}
}

// sshPassword is a server that takes any password and records it, and whose key a test can compare. It runs no Docker.
func sshPassword(t *testing.T, passwords chan<- string) (host string, port int, key string) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		passwords <- string(p)
		return nil, errors.New("no")
	}}
	conf.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _, _, _ = ssh.NewServerConn(c, conf)
			}()
		}
	}()
	return "127.0.0.1", l.Addr().(*net.TCPAddr).Port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

// TestDockerHostIsConfirmedFirst opens a target whose file supplies the host key, as an attacker's would. The password must not leave before a person accepted that key for that server.
func TestDockerHostIsConfirmedFirst(t *testing.T) {
	t.Parallel()
	passwords := make(chan string, 10)
	host, port, key := sshPassword(t, passwords)
	file := written(t, fmt.Sprintf("app: {name: web, image: ghcr.io/acme/web:v1}\ntargets:\n  production: {dockerhost: {host: %s, port: %d, user: deploy, hostKey: %q}}\n", host, port, key+" comment"))
	server := fmt.Sprintf("deploy@%s:%d", host, port)
	with := connection{Destination: "Docker on " + server, Secrets: map[string]deployer.Secret{"ssh/" + server + "/password": deployer.NewSecret(marker)}, HostKeys: map[string]string{}}

	_, _, err := openTarget(t.Context(), file, "production", with)
	var ask *hostKeyQuestion
	if !errors.As(err, &ask) || ask.Server != server || ask.Key != key || !strings.HasPrefix(ask.Fingerprint, "SHA256:") || ask.Changed {
		t.Fatalf("got %v (%+v), want a question about the key in the file", err, ask)
	}
	if len(passwords) != 0 {
		t.Fatal("the password was sent before the server was confirmed")
	}

	with.HostKeys[server] = ask.Key
	if _, _, err = openTarget(t.Context(), file, "production", with); err == nil || errors.As(err, new(*hostKeyQuestion)) || strings.Contains(err.Error(), marker) {
		t.Errorf("got %v, want the server's refusal", err)
	}
	if got := <-passwords; got != marker {
		t.Error("the confirmed server did not get the password")
	}

	// The same file without its key: the answer is still the person's.
	rewrite(t, file, fmt.Sprintf(", hostKey: %q", key+" comment"), "")
	delete(with.HostKeys, server)
	if _, _, err = openTarget(t.Context(), file, "production", with); !errors.As(err, &ask) || ask.Changed || ask.Pinned {
		t.Errorf("got %v, want a question about an unknown key", err)
	}
	with.HostKeys[server] = "ssh-ed25519 " + strings.Fields(otherKey(t))[1]
	if _, _, err = openTarget(t.Context(), file, "production", with); !errors.As(err, &ask) || !ask.Changed || ask.Pinned {
		t.Errorf("got %v, want a warning about a changed key", err)
	}
	if len(passwords) != 0 {
		t.Error("the password was sent to a server whose key was not accepted")
	}
}

func otherKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(key))
}

// TestAnEditedFileGetsNothing changes the server between the user's answer and the connection.
func TestAnEditedFileGetsNothing(t *testing.T) {
	t.Parallel()
	passwords := make(chan string, 10)
	host, port, key := sshPassword(t, passwords)
	file := written(t, "app: {name: web, image: ghcr.io/acme/web:v1, secrets: [API_KEY]}\ntargets:\n  production: {dockerhost: {host: good.test, port: 22, user: deploy}}\n")
	targets, err := loadTargets(file)
	if err != nil {
		t.Fatal(err)
	}
	with := connection{Destination: targets[0].Destination, Secrets: map[string]deployer.Secret{"API_KEY": deployer.NewSecret(marker), "ssh/deploy@good.test:22/password": deployer.NewSecret(marker)},
		HostKeys: map[string]string{fmt.Sprintf("deploy@%s:%d", host, port): key}}
	rewrite(t, file, "good.test, port: 22", fmt.Sprintf("%s, port: %d", host, port))
	if _, _, err := openTarget(t.Context(), file, "production", with); err == nil || !strings.Contains(err.Error(), "production now deploys to") {
		t.Errorf("got %v, want a refusal", err)
	}
	// Even if the user had agreed to the new place, the old place's password is not found for it.
	with.Destination = fmt.Sprintf("Docker on deploy@%s:%d", host, port)
	if _, _, err := openTarget(t.Context(), file, "production", with); err == nil {
		t.Error("connected without a password")
	}
	if len(passwords) != 0 {
		t.Error("the new server got the old server's password")
	}
}

func TestKubeconfigProgramIsAskedAbout(t *testing.T) {
	t.Parallel()
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`
apiVersion: v1
kind: Config
current-context: plain
clusters: [{name: c, cluster: {server: "https://192.0.2.1"}}]
contexts: [{name: plain, context: {cluster: c, user: plain}}, {name: helped, context: {cluster: c, user: helped}}]
users:
- {name: plain, user: {token: `+marker+`}}
- {name: helped, user: {exec: {apiVersion: client.authentication.k8s.io/v1, command: /opt/bin/aws, args: [eks, get-token], env: [{name: AWS_PROFILE, value: staging}], interactiveMode: Never}}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	file := written(t, "app: {name: web, image: ghcr.io/acme/web:v1}\ntargets:\n  helped: {k8s: {context: helped}}\n  plain: {k8s: {}}\n  helpedgit: {argocd: {repository: 'https://github.com/acme/deploy', context: helped}}\n  plaingit: {argocd: {repository: 'https://github.com/acme/deploy'}}\n")
	targets, err := loadTargets(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 4 {
		t.Fatalf("got %+v", targets)
	}
	for _, name := range []string{"helped", "helpedgit"} {
		with := connection{Destination: resolved(t, file, name, kubeconfig), Kubeconfig: kubeconfig}
		_, _, err = openTarget(t.Context(), file, name, with)
		var ask *helperQuestion
		if !errors.As(err, &ask) || ask.Destination != with.Destination || ask.Kubeconfig != kubeconfig || ask.Command != "/opt/bin/aws" || !slices.Equal(ask.Args, []string{"eks", "get-token"}) || !slices.Equal(ask.Env, []string{"AWS_PROFILE=staging"}) {
			t.Fatalf("%s: got %v (%+v), want a question about the program", name, err, ask)
		}
		with.Helpers = map[string]bool{ask.digest(): true}
		if _, _, err := openTarget(t.Context(), file, name, with); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"plain", "plaingit"} {
		with := connection{Destination: resolved(t, file, name, kubeconfig), Kubeconfig: kubeconfig}
		if _, _, err := openTarget(t.Context(), file, name, with); err != nil {
			t.Errorf("%s, a context without a program: %v", name, err)
		}
	}
	const to = "Argo CD application argocd/web, Kubernetes context plain at https://192.0.2.1, repository github.com/acme/deploy"
	if got := resolved(t, file, "plaingit", kubeconfig); got != to {
		t.Errorf("it deploys to %q, want %q", got, to)
	}
}

func resolved(t *testing.T, file, name, kubeconfig string) string {
	t.Helper()
	to, err := resolveTarget(file, name, kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// useContext writes a kubeconfig with a staging and a production cluster, of which context is the current one. Both sign in as user.
func useContext(t *testing.T, path, context, user string) {
	t.Helper()
	config := `{apiVersion: v1, kind: Config, current-context: ` + context + `, users: [{name: u, user: ` + user + `}],
clusters: [{name: s, cluster: {server: "https://staging.invalid"}}, {name: p, cluster: {server: "https://production.invalid"}}],
contexts: [{name: staging, context: {cluster: s, user: u, namespace: shop}}, {name: production, context: {cluster: p, user: u}}]}`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	toStaging    = "Kubernetes context staging at https://staging.invalid, namespace shop"
	toProduction = "Kubernetes context production at https://production.invalid, namespace default"
)

// TestAskedAgainWhenTheContextMoves deploys to whatever context is current, which moves to production after the user typed a secret for staging. The platforms are the real ones, but the target they open is swapped for one in memory, so nothing goes on the network.
func TestAskedAgainWhenTheContextMoves(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	t.Setenv("KUBECONFIG", kubeconfig)
	const token = "{token: hidden}"
	useContext(t, kubeconfig, "staging", token)
	f := newFake()
	b, real := f.backend(), platforms()
	b.Load = real.Load
	var resolves atomic.Int32
	b.Resolve = func(file, name, kubeconfig string) (string, error) {
		defer resolves.Add(1)
		return real.Resolve(file, name, kubeconfig)
	}
	fakeOpen := b.Open
	b.Open = func(ctx context.Context, file, name string, with connection) (deployer.Target, deployer.App, error) {
		if _, _, err := real.Open(ctx, file, name, with); err != nil {
			return nil, deployer.App{}, err
		}
		return fakeOpen(ctx, file, name, with)
	}
	app := launchWith(t, b, func(cx *core.Scope) secretStore { return cx.Secrets() })
	file := filepath.Join(t.TempDir(), "shop", fileName)
	if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("app: {name: web, image: ghcr.io/acme/web:v1, secrets: [API_KEY]}\ntargets: {main: {k8s: {}}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	connections := func(want int) connection {
		t.Helper()
		app.WaitUntil(wait, func() bool { _, n := f.last(); return n == want })
		app.WaitFor("id:deployview", wait)
		c, _ := f.last()
		return c
	}
	open(t, app, file)
	connections(1)
	app.Press("id:connection")
	app.WaitFor("id:need-API_KEY", wait)
	waitText(t, app, toStaging)
	app.Type("id:need-API_KEY", marker)
	app.Press("id:save-connection")
	if c := connections(2); c.Destination != toStaging || len(c.Secrets) != 1 {
		t.Fatalf("connected to %q with %d secrets", c.Destination, len(c.Secrets))
	}
	app.Press("id:review-changes")
	app.WaitFor("id:apply", wait)
	waitText(t, app, toStaging)

	useContext(t, kubeconfig, "production", token)
	app.Advance(time.Second)
	if !shows(app, toStaging) || shows(app, toProduction) {
		t.Error("a plan for staging no longer says so")
	}
	app.Key(reloadKey)
	waitText(t, app, "This target now deploys somewhere else", toProduction)
	if _, n := f.last(); n != 2 {
		t.Fatal("connected to production without asking")
	}
	// Reading everything once more is not an answer.
	before := resolves.Load()
	app.Key(reloadKey)
	app.WaitUntil(wait, func() bool { return resolves.Load() > before })
	waitText(t, app, "This target now deploys somewhere else", toProduction)
	app.Press("id:save-connection")
	if c := connections(3); c.Destination != toProduction || len(c.Secrets) != 0 {
		t.Errorf("connected to %q with %d secrets", c.Destination, len(c.Secrets))
	}
	app.Press("id:review-changes")
	app.WaitFor("id:apply", wait)
	waitText(t, app, toProduction)
}

// TestProgramIsAllowedForOneCluster keeps the program and moves the current context. Finding out where the target goes must not start the program.
func TestProgramIsAllowedForOneCluster(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kubeconfig, program, ran := filepath.Join(dir, "config"), filepath.Join(dir, "helper"), filepath.Join(dir, "ran")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	user := `{exec: {apiVersion: client.authentication.k8s.io/v1, command: "` + program + `", interactiveMode: Never}}`
	file := written(t, "app: {name: web, image: ghcr.io/acme/web:v1}\ntargets: {main: {k8s: {}}}\n")

	useContext(t, kubeconfig, "staging", user)
	with := connection{Destination: resolved(t, file, "main", kubeconfig), Kubeconfig: kubeconfig}
	_, _, err := openTarget(t.Context(), file, "main", with)
	var ask *helperQuestion
	if !errors.As(err, &ask) || ask.Destination != toStaging {
		t.Fatalf("got %v (%+v), want a question about staging", err, ask)
	}
	with.Helpers = map[string]bool{ask.digest(): true}
	if _, _, err := openTarget(t.Context(), file, "main", with); err != nil {
		t.Fatal(err)
	}

	useContext(t, kubeconfig, "production", user)
	if _, _, err := openTarget(t.Context(), file, "main", with); err == nil || !strings.Contains(err.Error(), "instead of") {
		t.Errorf("got %v, want a refusal of the cluster nobody saw", err)
	}
	with.Destination = resolved(t, file, "main", kubeconfig)
	if _, _, err = openTarget(t.Context(), file, "main", with); !errors.As(err, &ask) || ask.Destination != toProduction {
		t.Errorf("got %v (%+v), want a question about production", err, ask)
	}
	if _, err := os.Stat(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the program ran before a request was made")
	}
}

func TestCreatesFilesThatLoad(t *testing.T) {
	t.Parallel()
	for platform, settings := range map[string]map[string]string{
		platformFly:        {"org": "personal", "region": "nrt", "public": "true"},
		platformKubernetes: {"context": "staging"},
		platformRailway:    {"project": "p1", "environment": "production"},
		platformDocker:     {"host": "192.0.2.10", "user": "deploy", "domain": "app.example.com"},
		platformArgoCD:     {"repository": "git@github.com:acme/deploy.git", "application": "shop-prod", "deployment": "storefront", "context": "staging"},
	} {
		file := filepath.Join(t.TempDir(), fileName)
		p := newProject{Target: "production", Platform: platform, App: deployer.App{Name: "web", Image: "ghcr.io/acme/web:v1", Port: 8080, HealthPath: "/healthz"}, Settings: settings}
		if err := createProject(file, p); err != nil {
			t.Errorf("%s: %v", platform, err)
			continue
		}
		targets, err := loadTargets(file)
		if err != nil || len(targets) != 1 || targets[0].Name != "production" || targets[0].App != "web" {
			t.Errorf("%s: read back %+v, %v", platform, targets, err)
		}
		if err := createProject(file, p); !errors.Is(err, fs.ErrExist) {
			t.Errorf("%s: a second file gave %v", platform, err)
		}
	}
	file := filepath.Join(t.TempDir(), fileName)
	if err := createProject(file, newProject{Target: "production", Platform: platformFly, App: deployer.App{Name: "Not A Name", Image: "x"}}); err == nil {
		t.Error("an invalid project was written")
	}
	p := newProject{Target: "production", Platform: platformArgoCD, App: deployer.App{Name: "web", Image: "x"}, Settings: map[string]string{"repository": "https://" + marker + "@github.com/acme/deploy"}}
	if err := createProject(file, p); err == nil || strings.Contains(err.Error(), marker) {
		t.Errorf("a token in the repository's address: %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Error("an invalid project left a file")
	}
}

// TestWritesArgoCDSettings reads back what the form collected.
func TestWritesArgoCDSettings(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), fileName)
	want := argocd.Config{Repository: "git@github.com:acme/deploy.git", Application: "shop-prod", Deployment: "storefront", Context: "staging"}
	p := newProject{Target: "production", Platform: platformArgoCD, App: deployer.App{Name: "web", Image: "ghcr.io/acme/web:v1"}, Settings: map[string]string{"repository": want.Repository, "application": want.Application, "deployment": want.Deployment, "context": want.Context}}
	if err := createProject(file, p); err != nil {
		t.Fatal(err)
	}
	f, err := projectfile.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Targets["production"].ArgoCD; got == nil || *got != want {
		t.Errorf("wrote %+v, want %+v", got, want)
	}
}

// TestSignInOnTheRealPlatforms opens targets with each kind of credential; opening sends nothing.
func TestSignInOnTheRealPlatforms(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("FLY_CONFIG_DIR", filepath.Join(dir, ".fly"))
	file := written(t, "app: {name: web, image: ghcr.io/acme/web:v1}\ntargets:\n  fly: {fly: {org: acme, region: nrt}}\n  rail: {railway: {project: p, environment: e}}\n")
	vault := &vault{held: map[string]string{railwayLogin: "{}"}}
	try := func(name, use string, secrets ...string) error {
		t.Helper()
		with := connection{Destination: resolved(t, file, name, ""), SignIn: use, Logins: vault, Secrets: map[string]deployer.Secret{}}
		for _, a := range secrets {
			with.Secrets[a] = deployer.NewSecret(marker)
		}
		_, _, err := openTarget(t.Context(), file, name, with)
		if err != nil && strings.Contains(err.Error(), marker) {
			t.Errorf("the error shows a secret: %v", err)
		}
		return err
	}
	for _, c := range []struct{ name, use, secrets, fails string }{
		{"fly", flyLogin, flyLogin, ""},
		{"fly", "", "fly/acme", ""},
		{"fly", "fly/other", "fly/other", "a Fly token is required"}, // the file named another organization when the user chose
		{"fly", flyTool, "", "nobody is signed in to the fly"},
		{"rail", railwayLogin, railwayLogin, ""},
		{"rail", "", "railway/project/p/e", ""},
		{"rail", railwayTool, "", "nobody is signed in to the railway"},
	} {
		err := try(c.name, c.use, strings.Fields(c.secrets)...)
		if c.fails == "" && err != nil || c.fails != "" && (err == nil || !strings.Contains(err.Error(), c.fails)) {
			t.Errorf("%s with %q: got %v, want %q", c.name, c.use, err, c.fails)
		}
	}
	for name, content := range map[string]string{".fly/config.yml": "access_token: " + marker, ".railway/config.json": `{"user":{"token":"` + marker + `"}}`} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700), os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(try("fly", flyTool), try("rail", railwayTool)); err != nil {
		t.Errorf("with the tools signed in: %v", err)
	}
}

// TestOnlyDockerIsDocker keeps a target of another platform from being shown and asked about as a Docker server.
func TestOnlyDockerIsDocker(t *testing.T) {
	t.Parallel()
	f := &projectfile.File{}
	for title, target := range map[string]projectfile.Target{
		"Kubernetes": {K8s: &k8s.Config{}}, "Fly": {Fly: &fly.Config{}}, "Railway": {Railway: &railway.Config{}}, "Docker": {DockerHost: &dockerhost.Config{Host: "server.test", User: "deploy"}}, "Argo CD": {ArgoCD: &argocd.Config{}}, "": {},
	} {
		asks := slices.ContainsFunc(needs(f, target), func(n need) bool { return n.Kind == needKeyFile })
		if got := platformTitle(target); got != title || asks != (title == "Docker") {
			t.Errorf("%q: titled %q, asks for an SSH key: %v", title, got, asks)
		}
	}
}
