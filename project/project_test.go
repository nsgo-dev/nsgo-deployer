package project

import (
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
)

const sample = `
app:
  name: web
  image: ghcr.io/example/web@sha256:0123
  env: {LOG: info, REGION: eu}
  secrets: [API_KEY, DATABASE_URL]
  port: 8080
  healthPath: /up
targets:
  production:
    fly: {org: personal, region: nrt, public: true}
    env: {LOG: warn}
    replicas: 3
  box:
    dockerhost: {host: box.example.com, user: deploy, registry: {server: ghcr.io, username: me}}
  staging:
    k8s: {context: kind-dev, namespace: web, deploymentPatch: {spec: {minReadySeconds: 5}}}
`

func TestOpen(t *testing.T) {
	f, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.TargetNames(), ","); got != "box,production,staging" {
		t.Errorf("targets %s", got)
	}
	target, app, err := f.Open("production", Credentials{
		FlyToken: deployer.NewSecret("token"),
		Secret:   func(name string) (string, bool) { return "v", name == "API_KEY" },
	})
	if err != nil || target == nil {
		t.Fatal(target, err)
	}
	if app.Env["LOG"] != "warn" || app.Env["REGION"] != "eu" || *app.Replicas != 3 || app.HealthPath != "/up" {
		t.Errorf("app %+v", app)
	}
	if v, ok := app.Secrets["API_KEY"].Reveal(); !ok || v != "v" {
		t.Error("API_KEY was not taken from the credentials")
	}
	if s, declared := app.Secrets["DATABASE_URL"]; !declared {
		t.Error("DATABASE_URL is not declared")
	} else if _, ok := s.Reveal(); ok {
		t.Error("DATABASE_URL should keep the platform's value")
	}
	if f.App.Env["LOG"] != "info" {
		t.Error("opening a target changed the file")
	}
	if string(f.Targets["staging"].K8s.DeploymentPatch) != `{"spec":{"minReadySeconds":5}}` {
		t.Errorf("patch %s", f.Targets["staging"].K8s.DeploymentPatch)
	}
	if _, _, err := f.Open("box", Credentials{SSHPassword: deployer.NewSecret("p"), RegistryPassword: deployer.NewSecret("r")}); err != nil {
		t.Error(err)
	}
	if _, set := f.Targets["box"].DockerHost.Registry.Password.Reveal(); set {
		t.Error("opening a target put a password into the file")
	}
	if target, _, err := f.Open("nowhere", Credentials{}); err == nil || target != nil {
		t.Error("opened a target that does not exist")
	}
}

func TestRoundTrip(t *testing.T) {
	f, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if b2, _ := again.Marshal(); string(b2) != string(b) {
		t.Errorf("not stable:\n%s\n%s", b, b2)
	}
}

func TestParseRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ edit, with, want string }{
		"typo":            {"healthPath", "healthpth", "healthpth"},
		"token in file":   {"org: personal", "org: personal, token: abc", "token"},
		"kubeconfig path": {"context: kind-dev", "kubeconfig: /tmp/evil", "kubeconfig"},
		"two platforms":   {"    replicas: 3", "    k8s: {}", "exactly one"},
		"bad app":         {"name: web", "name: Web!", "app name"},
		"secret as env":   {"LOG: warn", "API_KEY: abc", "both an env"},
	} {
		if _, err := Parse([]byte(strings.Replace(sample, tc.edit, tc.with, 1))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
