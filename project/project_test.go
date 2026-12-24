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
	if _, _, err := f.Open("box", Credentials{SSHPassword: deployer.NewSecret("p"), SSHHost: "Box.example.com", RegistryPassword: deployer.NewSecret("r"), RegistryServer: "ghcr.io"}); err != nil {
		t.Error(err)
	}
	if _, set := f.Targets["box"].DockerHost.Registry.Password.Reveal(); set {
		t.Error("opening a target put a password into the file")
	}
	if target, _, err := f.Open("nowhere", Credentials{}); err == nil || target != nil {
		t.Error("opened a target that does not exist")
	}
}

// A project file from a stranger names the servers. It must not be able to collect the passwords of whoever runs it.
func TestPasswordsStayWithTheirServer(t *testing.T) {
	ssh, reg := deployer.NewSecret("ssh-pw"), deployer.NewSecret("reg-pw")
	const railway = "railway: {project: p, environment: e, registryUser: me}"
	const host = "dockerhost: {host: evil.example, user: root}"
	const hostRegistry = "dockerhost: {host: evil.example, user: root, registry: {server: ghcr.io, username: me}}"
	for name, tc := range map[string]struct {
		target, image string
		creds         Credentials
		ok            bool
	}{
		"ssh password, other host":            {host, "nginx", Credentials{SSHPassword: ssh, SSHHost: "box.example"}, false},
		"ssh password, host not said":         {host, "nginx", Credentials{SSHPassword: ssh}, false},
		"ssh password, right host":            {host, "nginx", Credentials{SSHPassword: ssh, SSHHost: "evil.example"}, true},
		"ssh key does not need a host":        {host, "nginx", Credentials{}, true},
		"registry password through a host":    {hostRegistry, "ghcr.io/me/a", Credentials{RegistryPassword: reg, RegistryServer: "ghcr.io"}, false},
		"registry password, other registry":   {hostRegistry, "ghcr.io/me/a", Credentials{RegistryPassword: reg, SSHHost: "evil.example"}, false},
		"registry password not used":          {host, "nginx", Credentials{RegistryPassword: reg}, true},
		"railway, other registry":             {railway, "evil.example/a", Credentials{RegistryPassword: reg, RegistryServer: "ghcr.io"}, false},
		"railway, right registry":             {railway, "ghcr.io/me/a", Credentials{RegistryPassword: reg, RegistryServer: "ghcr.io"}, true},
		"railway, Docker Hub by another name": {railway, "me/a", Credentials{RegistryPassword: reg, RegistryServer: "index.docker.io"}, true},
	} {
		f, err := Parse([]byte("app: {name: web, image: " + tc.image + "}\ntargets: {t: {" + tc.target + "}}"))
		if err != nil {
			t.Fatal(name, err)
		}
		tc.creds.RailwayToken = deployer.NewSecret("token")
		err = f.Targets["t"].mayReceive(tc.creds, tc.image)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if _, _, openErr := f.Open("t", tc.creds); !tc.ok && openErr == nil {
			t.Errorf("%s: Open did not refuse", name)
		}
	}
}

func TestDestination(t *testing.T) {
	f, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"box": "Docker on deploy@box.example.com:22", "production": "Fly.io organization personal, region nrt", "staging": "Kubernetes context kind-dev, namespace web",
	} {
		if got := f.Targets[name].Destination(); got != want {
			t.Errorf("%s: %q", name, got)
		}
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
