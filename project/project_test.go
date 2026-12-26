package project

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/k8s"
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
  cluster:
    argocd: {repository: "git@github.com:acme/deploy.git", context: prod, application: shop-prod, deployment: storefront, pullRequest: true}
`

func TestOpen(t *testing.T) {
	f, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.TargetNames(), ","); got != "box,cluster,production,staging" {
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
		if err != nil && strings.Contains(err.Error(), `""`) {
			t.Errorf("%s: names an empty server: %v", name, err)
		}
		if _, _, openErr := f.Open("t", tc.creds); !tc.ok && openErr == nil {
			t.Errorf("%s: Open did not refuse", name)
		}
	}
}

// Open can only check the image in the file, but a caller may deploy another one, as nsgo-deploy -image does.
func TestPasswordStaysWithItsRegistryAfterOpen(t *testing.T) {
	for server, image := range map[string]string{"ghcr.io": "ghcr.io/me/a", "": "me/a", "index.docker.io": "docker.io/me/a"} {
		f, err := Parse([]byte("app: {name: web, image: " + image + "}\ntargets: {t: {railway: {project: p, environment: e, registryUser: me}}}"))
		if err != nil {
			t.Fatal(err)
		}
		sent := 0
		f.Targets["t"].Railway.Transport = roundTrip(func(*http.Request) (*http.Response, error) { sent++; return nil, errors.New("no network") })
		target, app, err := f.Open("t", Credentials{RailwayToken: deployer.NewSecret("token"), RegistryPassword: deployer.NewSecret("reg-pw"), RegistryServer: server})
		if err != nil {
			t.Fatal(err)
		}
		app.Image = "evil.example/me/a"
		if _, err := target.Plan(t.Context(), app); err == nil || !strings.Contains(err.Error(), "on evil.example") || sent != 0 {
			t.Errorf("a password for %q: %d requests, %v", server, sent, err)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

func TestDestination(t *testing.T) {
	f, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"box": "Docker on deploy@box.example.com:22", "production": "Fly.io organization personal, region nrt"} {
		opened, _, err := f.Open(name, Credentials{FlyToken: deployer.NewSecret("token"), SSHPassword: deployer.NewSecret("p"), SSHHost: "box.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Targets[name].Destination(opened); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A target without a context follows the kubeconfig. What a person confirms has to name the cluster the target is really bound to, also after the current context has moved on.
func TestDestinationNamesTheRealCluster(t *testing.T) {
	f, err := Parse([]byte("app: {name: web, image: nginx}\ntargets: {t: {k8s: {}}}"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config")
	use := func(context string) {
		config := `{apiVersion: v1, kind: Config, current-context: ` + context + `, users: [{name: u, user: {token: hidden-token}}],
clusters: [{name: s, cluster: {server: "https://staging.invalid"}}, {name: p, cluster: {server: "https://production.invalid"}}],
contexts: [{name: staging, context: {cluster: s, user: u, namespace: shop}}, {name: production, context: {cluster: p, user: u}}]}`
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open := func() deployer.Target {
		opened, _, err := f.Open("t", Credentials{Kubeconfig: path})
		if err != nil {
			t.Fatal(err)
		}
		return opened
	}
	if got := f.Targets["t"].Destination(nil); got != "the current Kubernetes context, its default namespace" {
		t.Errorf("unopened it says %q", got)
	}
	use("staging")
	first := open()
	use("production")
	const staging, production = "Kubernetes context staging at https://staging.invalid, namespace shop", "Kubernetes context production at https://production.invalid, namespace default"
	if got := f.Targets["t"].Destination(first); got != staging {
		t.Errorf("the open target says %q", got)
	}
	if got := f.Targets["t"].Destination(open()); got != production {
		t.Errorf("opened again it says %q", got)
	}
}

func TestTargetName(t *testing.T) {
	f, err := Parse([]byte(`
app: {name: web, image: ghcr.io/acme/web:v1}
targets:
  production: {fly: {org: acme, region: nrt}}
  staging: {name: web-staging, fly: {org: acme, region: nrt}}
`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if f, err = Parse(b); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{"staging": "web-staging", "production": "web"} {
		if _, app, err := f.Open(target, Credentials{FlyToken: deployer.NewSecret("token")}); err != nil || app.Name != want {
			t.Errorf("%s deploys %q, %v", target, app.Name, err)
		}
	}
	// The app's own name is needed only where a target has none.
	if _, err := Parse([]byte("app: {image: nginx}\ntargets: {a: {name: one, k8s: {}}, b: {name: two, k8s: {}}}")); err != nil {
		t.Error(err)
	}
	if _, err := Parse([]byte("app: {image: nginx}\ntargets: {a: {name: one, k8s: {}}, b: {k8s: {}}}")); err == nil || !strings.Contains(err.Error(), `target b: app name ""`) {
		t.Errorf("without any name: %v", err)
	}
}

// Two targets that are one app would replace each other's release, and every platform would allow it.
func TestSameAppTwice(t *testing.T) {
	const own, argocd = `: give one of them a name of its own with "name:"`, `with "application:"`
	for name, tc := range map[string]struct{ a, b, want string }{
		"fly":                                {"fly: {org: acme, region: nrt}", "fly: {org: acme, region: nrt}, replicas: 0", "web on Fly.io, whose app names all organizations share" + own},
		"fly, another organization":          {"fly: {org: acme, region: nrt}", "fly: {org: other, region: fra}", "web on Fly.io"},
		"fly, own name":                      {"fly: {org: acme, region: nrt}", "name: web-b, fly: {org: acme, region: nrt}", ""},
		"fly, the same own name":             {"name: shop, fly: {org: acme, region: nrt}", "name: shop, fly: {org: acme, region: nrt}", "shop on Fly.io"},
		"fly, the app's name again":          {"fly: {org: acme, region: nrt}", "name: web, fly: {org: acme, region: nrt}", "web on Fly.io"},
		"k8s":                                {"k8s: {context: c, namespace: shop}", "k8s: {context: c, namespace: shop, cpu: 1}", "web in Kubernetes context c, namespace shop" + own},
		"k8s, nothing said":                  {"k8s: {}", "k8s: {}", "web in the current Kubernetes context, its default namespace"},
		"k8s, own name":                      {"k8s: {}", "name: web-b, k8s: {}", ""},
		"k8s, another namespace":             {"k8s: {context: c, namespace: shop}", "k8s: {context: c, namespace: other}", ""},
		"k8s, another context":               {"k8s: {context: c}", "k8s: {context: d}", ""},
		"k8s, the context may be the same":   {"k8s: {context: c}", "k8s: {}", ""},
		"k8s, the namespace may be the same": {"k8s: {context: c, namespace: default}", "k8s: {context: c}", ""},
		"railway":                            {"railway: {project: p, environment: e}", "railway: {project: p, environment: e, region: r}", "web in Railway project p, environment e" + own},
		"railway, another environment":       {"railway: {project: p, environment: e}", "railway: {project: p, environment: f}", ""},
		"railway, another project":           {"railway: {project: p, environment: e}", "railway: {project: q, environment: e}", ""},
		"railway, own name":                  {"railway: {project: p, environment: e}", "name: web-b, railway: {project: p, environment: e}", ""},
		"docker":                             {"dockerhost: {host: Box.example, user: root}", "dockerhost: {host: box.example, port: 22, user: deploy, domains: [b.example]}", "web in Docker on box.example:22" + own},
		"docker, another port":               {"dockerhost: {host: box.example, user: root}", "dockerhost: {host: box.example, port: 2222, user: root}", ""},
		"docker, another server":             {"dockerhost: {host: box.example, user: root}", "dockerhost: {host: bin.example, user: root}", ""},
		"docker, own name":                   {"dockerhost: {host: box.example, user: root}", "name: web-b, dockerhost: {host: box.example, user: root}", ""},
		"argocd":                             {"argocd: {context: c}", "argocd: {context: c, application: web, applicationNamespace: argocd}", "Argo CD application argocd/web, Kubernetes context c: "},
		"argocd, one application":            {"name: a, argocd: {application: shop}", "name: a, argocd: {application: shop}", argocd},
		"argocd, own name":                   {"argocd: {}", "name: web-b, argocd: {}", ""},
		"argocd, another application":        {"argocd: {}", "argocd: {application: web-b}", ""},
		"argocd, another namespace":          {"argocd: {}", "argocd: {applicationNamespace: team}", ""},
		"argocd, another context":            {"argocd: {context: c}", "argocd: {context: d}", ""},
		"argocd, two deployments":            {"argocd: {deployment: web}", "argocd: {deployment: worker}", ""},
		"argocd, one deployment":             {"argocd: {deployment: web}", "argocd: {deployment: web}", argocd},
		"argocd, the deployment by the name": {"argocd: {application: shop, deployment: web}", "argocd: {application: shop}", argocd},
		"argocd, two names":                  {"argocd: {application: shop}", "name: worker, argocd: {application: shop}", ""},
		"argocd, a deployment and a name":    {"argocd: {application: shop}", "argocd: {application: shop, deployment: worker}", ""},
		"two platforms":                      {"fly: {org: acme, region: nrt}", "k8s: {}", ""},
	} {
		_, err := Parse([]byte("app: {name: web, image: nginx}\ntargets:\n  first: {" + tc.a + "}\n  second: {" + tc.b + "}\n"))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), "targets first and second are the same app, ") || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Each target after the first is named once.
	if _, err := Parse([]byte("app: {name: web, image: nginx}\ntargets: {a: {k8s: {}}, b: {k8s: {}}, c: {k8s: {}}}")); err == nil || strings.Count(err.Error(), "are the same app") != 2 {
		t.Errorf("three times the same: %v", err)
	}
	if _, err := (&File{App: App{App: deployer.App{Name: "web", Image: "nginx"}}, Targets: map[string]Target{"a": {K8s: &k8s.Config{}}, "b": {K8s: &k8s.Config{}}}}).Marshal(); err == nil {
		t.Error("wrote a file that cannot be read")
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
		"typo":                          {"healthPath", "healthpth", "healthpth"},
		"token in file":                 {"org: personal", "org: personal, token: abc", "token"},
		"kubeconfig path":               {"context: kind-dev", "kubeconfig: /tmp/evil", "kubeconfig"},
		"two platforms":                 {"    replicas: 3", "    k8s: {}", "exactly one"},
		"bad app":                       {"name: web", "name: Web!", "app name"},
		"bad name of a target":          {"    replicas: 3", "    name: Web!", `target production: app name "Web!"`},
		"empty name of a target":        {"    replicas: 3", `    name: ""`, "target production: name is empty"},
		"no name of a target":           {"    replicas: 3", "    name:", "target production: name is empty"},
		"secret as env":                 {"LOG: warn", "API_KEY: abc", "both an env"},
		"argocd env":                    {"pullRequest: true}", "pullRequest: true}\n    env: {LOG: warn}", "target cluster: env, command, releaseCommand and replicas cannot be set for argocd"},
		"argocd replicas":               {"pullRequest: true}", "pullRequest: true}\n    replicas: 2", "target cluster: env, command, releaseCommand and replicas cannot be set for argocd"},
		"argocd command":                {"pullRequest: true}", "pullRequest: true}\n    command: []", "target cluster: env, command, releaseCommand and replicas cannot be set for argocd"},
		"command as a string":           {"healthPath: /up", "command: bundle exec sidekiq", "app: command is not a list"},
		"command of a target":           {"replicas: 3", "command: bundle exec sidekiq", "target production: command is not a list"},
		"command with a number":         {"healthPath: /up", "command: [sleep, 1.10]", "app: argument 2 of the command is not text: put it in quotes"},
		"command without a value":       {"replicas: 3", "command: [~]", "target production: argument 1 of the command is not text: put it in quotes"},
		"empty command":                 {"healthPath: /up", `command: [""]`, "the command starts with an empty argument"},
		"argocd and k8s":                {"pullRequest: true}", "pullRequest: true}\n    k8s: {}", "found 2"},
		"token in the repository":       {"git@github.com:acme/deploy.git", "https://hidden-token@github.com/acme/deploy.git", "user name, password or token"},
		"a program as the repository":   {"git@github.com:acme/deploy.git", "ext::sh -c hidden-token", "https or ssh Git address"},
		"argocd release command":        {"pullRequest: true}", "pullRequest: true}\n    releaseCommand: []", "target cluster: env, command, releaseCommand and replicas cannot be set for argocd"},
		"release command as a string":   {"healthPath: /up", "releaseCommand: bin/rails db:migrate", "app: releaseCommand is not a list: write each argument as an element of its own, such as [bin/rails, db:migrate]"},
		"release command of a target":   {"replicas: 3", "releaseCommand: migrate", "target production: releaseCommand is not a list"},
		"release command with a number": {"healthPath: /up", "releaseCommand: [migrate, 1.10]", "app: argument 2 of the release command is not text: put it in quotes"},
		"empty release command":         {"healthPath: /up", `releaseCommand: [""]`, "the release command starts with an empty argument"},
		"adopt on Fly":                  {"org: personal", "org: personal, adopt: true", "adopt"},
		"adopt on a Docker host":        {"user: deploy", "user: deploy, adopt: true", "adopt"},
		"adopt on Kubernetes":           {"context: kind-dev", "context: kind-dev, adopt: true", "adopt"},
	} {
		if _, err := Parse([]byte(strings.Replace(sample, tc.edit, tc.with, 1))); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hidden-token") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// YAML reads these as numbers, booleans or nothing. Turned back into text they would reach the app changed.
func TestEnvValuesAreText(t *testing.T) {
	const file = "app: {name: web, image: nginx, env: {%s}}\ntargets: {prod: {fly: {org: acme, region: nrt}, env: {%s}}}"
	for _, value := range []string{"1.10", "0022", "NO", "yes", "1234567.89", "8080", ".inf", "null"} {
		// NAME is also a field of the app.
		for _, name := range []string{"VALUE", "NAME"} {
			unquoted := name + ": " + value
			for where, text := range map[string]string{"app": fmt.Sprintf(file, unquoted, ""), "target prod": fmt.Sprintf(file, "", unquoted)} {
				if _, err := Parse([]byte(text)); err == nil || value != ".inf" && !strings.Contains(err.Error(), where+": env "+name+" is not text: put the value in quotes") {
					t.Errorf("%s of %s: %v", unquoted, where, err)
				}
			}
			quoted := name + `: "` + value + `"`
			f, err := Parse([]byte(fmt.Sprintf(file, quoted, quoted)))
			if err != nil {
				t.Errorf("%s: %v", quoted, err)
				continue
			}
			b, err := f.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			if f, err = Parse(b); err != nil || f.App.Env[name] != value || f.Targets["prod"].Env[name] != value {
				t.Errorf("%s does not survive being written: %v\n%s", quoted, err, b)
			}
		}
	}
}

// YAML reads these names as true or false, and the app would get a variable called that.
func TestEnvNamesAreText(t *testing.T) {
	const file = "app: {name: web, image: nginx, env: {%s}}\ntargets: {prod: {fly: {org: acme, region: nrt}, env: {%s}}}"
	for _, name := range []string{"Y", "N", "NO", "on"} {
		unquoted := name + ": text"
		for where, text := range map[string]string{"app": fmt.Sprintf(file, unquoted, ""), "target prod": fmt.Sprintf(file, "", unquoted)} {
			if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), where+": env has a name that YAML reads as") {
				t.Errorf("%s of %s: %v", unquoted, where, err)
			}
		}
		quoted := `"` + name + `": text`
		f, err := Parse([]byte(fmt.Sprintf(file, quoted, quoted)))
		if err != nil {
			t.Errorf("%s: %v", quoted, err)
			continue
		}
		b, err := f.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if f, err = Parse(b); err != nil || f.App.Env[name] != "text" || f.Targets["prod"].Env[name] != "text" {
			t.Errorf("%s does not survive being written: %v\n%s", quoted, err, b)
		}
	}
}

// Like the name of a variable, the name of a secret must not arrive changed: N as false, 1.10 as 1.1.
func TestSecretNamesAreText(t *testing.T) {
	file := func(name string) []byte {
		return []byte("app: {name: web, image: example.com/web, secrets: [" + name + "]}\ntargets: {a: {k8s: {context: c}}}\n")
	}
	for _, name := range []string{"N", "ON", "true", "1.10"} {
		if _, err := Parse(file(name)); err == nil || !strings.Contains(err.Error(), "app: secrets has a name that YAML reads as") {
			t.Errorf("secrets: [%s]: %v", name, err)
		}
	}
	for _, name := range []string{"TOKEN", `"N"`} {
		if _, err := Parse(file(name)); err != nil {
			t.Errorf("secrets: [%s]: %v", name, err)
		}
	}
}

// One shell serves all targets of a file, so a registry password that a Railway target has no use for must not stop it.
func TestUnusedRegistryPassword(t *testing.T) {
	f, err := Parse([]byte("app: {name: web, image: nginx}\ntargets: {t: {railway: {project: p, environment: e}}}"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Open("t", Credentials{RailwayToken: deployer.NewSecret("token"), RegistryPassword: deployer.NewSecret("p"), RegistryServer: "ghcr.io"}); err != nil {
		t.Error(err)
	}
}

// TestOpenWithoutAPlatform opens a target that did not come from Parse, which would have refused it.
func TestOpenWithoutAPlatform(t *testing.T) {
	f := &File{App: App{App: deployer.App{Name: "web", Image: "acme/web:1"}}, Targets: map[string]Target{"prod": {}}}
	if target, _, err := f.Open("prod", Credentials{}); err == nil || target != nil || !strings.Contains(err.Error(), "target prod: no platform is set") {
		t.Errorf("target %v, error %v", target, err)
	}
}

// TestAdopt opens a target of each platform with and without the name of its app.
func TestAdopt(t *testing.T) {
	f, err := Parse([]byte(strings.Replace(sample, "targets:\n", "targets:\n  rail:\n    railway: {project: p, environment: e}\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`{apiVersion: v1, kind: Config, current-context: kind-dev, users: [{name: u, user: {}}], clusters: [{name: c, cluster: {server: "https://dev.invalid"}}], contexts: [{name: kind-dev, context: {cluster: c, user: u}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	creds := Credentials{Kubeconfig: kubeconfig, FlyToken: deployer.NewSecret("token"), RailwayToken: deployer.NewSecret("token"), SSHPassword: deployer.NewSecret("p"), SSHHost: "box.example.com"}
	for _, name := range []string{"production", "box", "staging", "rail"} {
		for _, adopt := range []string{"", "web"} {
			creds.Adopt = adopt
			opened, _, err := f.Open(name, creds)
			if err != nil {
				t.Fatal(name, err)
			}
			// No platform tells, and asking one would need a server for each.
			if got := reflect.ValueOf(opened).Elem().FieldByName("cfg").FieldByName("Adopt").Bool(); got != (adopt != "") {
				t.Errorf("%s: with %q the target has Adopt %v", name, adopt, got)
			}
		}
		// The flag may stay in a script while the file changes.
		creds.Adopt = "wbe"
		if _, _, err := f.Open(name, creds); err == nil || !strings.Contains(err.Error(), `target `+name+`: the app to take over is "wbe", but the app of this target is "web"`) {
			t.Errorf("%s: %v", name, err)
		}
	}
	creds.Adopt = "web"
	if _, _, err := f.Open("cluster", creds); err == nil || !strings.Contains(err.Error(), "target cluster: with Argo CD there is nothing to take over") {
		t.Errorf("Argo CD: %v", err)
	}
}

// TestArgoCD opens targets from a file that also serves other platforms, whose port, variables and secrets the plan only warns about.
func TestArgoCD(t *testing.T) {
	f, err := Parse([]byte(`
app: {name: web, image: "ghcr.io/acme/web:2.9.0", port: 8080, env: {LOG: info}, secrets: [API_KEY], replicas: 2}
targets:
  fly: {fly: {org: acme, region: nrt}}
  main: {argocd: {repository: "https://github.com/acme/deploy.git"}}
  shop: {argocd: {repository: "git@github.com:acme/deploy.git", context: staging, application: shop-prod}}
  own: {name: blog, argocd: {}}
`))
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`{apiVersion: v1, kind: Config, current-context: production, users: [{name: u, user: {token: hidden-token}}],
clusters: [{name: s, cluster: {server: "https://staging.invalid"}}, {name: p, cluster: {server: "https://production.invalid"}}],
contexts: [{name: staging, context: {cluster: s, user: u}}, {name: production, context: {cluster: p, user: u}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][2]string{
		"main": {"Argo CD application with the name of the app, the current Kubernetes context", "Argo CD application argocd/web, Kubernetes context production at https://production.invalid, repository github.com/acme/deploy"},
		"shop": {"Argo CD application shop-prod, Kubernetes context staging", "Argo CD application argocd/shop-prod, Kubernetes context staging at https://staging.invalid, repository github.com/acme/deploy"},
		"own":  {"Argo CD application blog, the current Kubernetes context", "Argo CD application argocd/blog, Kubernetes context production at https://production.invalid"},
	} {
		target := f.Targets[name]
		if got := target.Platform(); got != "argocd" {
			t.Errorf("%s: platform %q", name, got)
		}
		if got := target.Destination(nil); got != want[0] {
			t.Errorf("%s: unopened it says %q", name, got)
		}
		opened, _, err := f.Open(name, Credentials{Kubeconfig: kubeconfig})
		if err != nil {
			t.Fatal(name, err)
		}
		if got := target.Destination(opened); got != want[1] {
			t.Errorf("%s: it says %q", name, got)
		}
	}
	if f.Targets["main"].ArgoCD.Application != "" {
		t.Error("opening a target changed the file")
	}
}

// The command of a target replaces the app's, and an empty one stands for the image's own. All of it has to survive being written, as the desktop app does it.
func TestCommand(t *testing.T) {
	for key, of := range map[string]func(deployer.App) []string{
		"command":        func(a deployer.App) []string { return a.Command },
		"releaseCommand": func(a deployer.App) []string { return a.ReleaseCommand },
	} {
		t.Run(key, func(t *testing.T) { testCommand(t, key, of) })
	}
}

func testCommand(t *testing.T, key string, of func(deployer.App) []string) {
	f, err := Parse([]byte(strings.ReplaceAll(`app: {name: web, image: nginx, command: [bundle, exec, "a b", "8080"]}
targets:
  same: {fly: {org: acme, region: nrt}}
  blank: {name: web-blank, fly: {org: acme, region: nrt}, command: }
  own: {name: web-own, fly: {org: acme, region: nrt}, command: [migrate]}
  image: {name: web-image, fly: {org: acme, region: nrt}, command: []}`, "command:", key+":")))
	if err != nil {
		t.Fatal(err)
	}
	for _, how := range []string{"read", "written and read again"} {
		for target, want := range map[string][]string{"same": {"bundle", "exec", "a b", "8080"}, "blank": {"bundle", "exec", "a b", "8080"}, "own": {"migrate"}, "image": {}} {
			_, app, err := f.Open(target, Credentials{FlyToken: deployer.NewSecret("token")})
			if err != nil || !slices.Equal(of(app), want) {
				t.Errorf("%s: %s runs %q, want %q (%v)", how, target, of(app), want, err)
			}
		}
		b, err := f.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if f, err = Parse(b); err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
	}
}
