package fly

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

// The tests in this file deploy small public images to Fly itself, cost a little money, and remove what they made. They run only with NSD_FLY_LIVE=1 and a token in FLY_API_TOKEN; FLY_ORG names the organization, "personal" by default. Every test makes apps of its own and touches no other.
const (
	liveVar    = "NSD_FLY_LIVE"
	liveMarker = "nsd-live-secret"
	echoImage  = "mendhak/http-https-echo:37" // answers with its environment, and logs every answer
	whoami     = "traefik/whoami:v1.11.0"     // fails to start if its port is not a number
	oldWhoami  = "traefik/whoami:v1.10.4"
)

type liveTest struct {
	*testing.T
	*Target
	name string

	mu  sync.Mutex
	out strings.Builder
}

func liveConfig(t *testing.T) Config {
	t.Helper()
	if os.Getenv(liveVar) == "" {
		t.Skip("set " + liveVar + "=1 and FLY_API_TOKEN to run against Fly itself")
	}
	cfg := Config{Token: deployer.NewSecret(os.Getenv("FLY_API_TOKEN")), Org: os.Getenv("FLY_ORG"), Region: "nrt"}
	if cfg.Org == "" {
		cfg.Org = "personal"
	}
	return cfg
}

// newLive prepares an app of its own for one test. The app is removed at the end, however the test ends, and no output may have held a secret.
func newLive(t *testing.T, edit ...func(*Config)) *liveTest {
	t.Helper()
	cfg := liveConfig(t)
	x := &liveTest{T: t, name: "nsd-live-" + strings.ToLower(rand.Text()[:10])}
	x.Target = x.with(cfg, edit...)
	t.Cleanup(func() {
		x.remove()
		if strings.Contains(x.out.String(), liveMarker) || strings.Contains(x.out.String(), os.Getenv("FLY_API_TOKEN")) {
			t.Errorf("a secret leaked:\n%s", x.out.String())
		}
	})
	return x
}

func (x *liveTest) with(cfg Config, edit ...func(*Config)) *Target {
	x.Helper()
	for _, e := range edit {
		e(&cfg)
	}
	target, err := New(cfg)
	if err != nil {
		x.Fatal(err)
	}
	return target
}

// other is a second person's view of the same app.
func (x *liveTest) other(edit ...func(*Config)) *liveTest {
	return &liveTest{T: x.T, name: x.name, Target: x.with(x.cfg, edit...)}
}

func (x *liveTest) remove() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for range 3 {
		err := x.c.call(ctx, http.MethodDelete, appPath(x.name)+"?force=true", nil, nil, "")
		if err == nil || status(err) == http.StatusNotFound {
			return
		}
		x.Logf("remove %s: %v", x.name, err)
		time.Sleep(3 * time.Second)
	}
	x.Errorf("%s is left behind", x.name)
}

func (x *liveTest) record(v any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	fmt.Fprintf(&x.out, "%+v\n", v)
}

func (x *liveTest) echo(edit ...func(*deployer.App)) deployer.App {
	return edited(deployer.App{Name: x.name, Image: echoImage, Port: 8080, HealthPath: "/health", Env: map[string]string{"HTTP_PORT": "8080", "ECHO_INCLUDE_ENV_VARS": "1", "NOTE": "first"},
		Secrets: map[string]deployer.Secret{"TOKEN": deployer.NewSecret(liveMarker + "-1")}}, edit)
}

func (x *liveTest) whoami(edit ...func(*deployer.App)) deployer.App {
	return edited(deployer.App{Name: x.name, Image: whoami, Port: 8080, HealthPath: "/health", Env: map[string]string{"WHOAMI_PORT_NUMBER": "8080", "WHOAMI_NAME": "first"}}, edit)
}

func edited(app deployer.App, edit []func(*deployer.App)) deployer.App {
	for _, e := range edit {
		e(&app)
	}
	return app
}

func (x *liveTest) seen(p *deployer.Plan) *deployer.Plan {
	for _, c := range p.Changes {
		x.record(c)
		x.record(string(c.Native))
	}
	x.record(p.Warnings)
	return p
}

func (x *liveTest) plan(app deployer.App) *deployer.Plan {
	x.Helper()
	p, err := x.Plan(x.Context(), app)
	if err != nil {
		x.Fatalf("plan: %v", err)
	}
	return x.seen(p)
}

func (x *liveTest) refuses(app deployer.App, want error, parts ...string) {
	x.Helper()
	_, err := x.Plan(x.Context(), app)
	x.record(err)
	x.Logf("refused: %v", err)
	if want == nil { // no error of ours
		want = err
	}
	if err == nil {
		x.Fatal("planned")
	}
	wantError(x.T, err, want, parts...)
}

func (x *liveTest) apply(p *deployer.Plan) error {
	err := p.Apply(x.Context(), func(e deployer.Event) { x.record(e) })
	x.record(err)
	return err
}

// deploy applies app and checks that nothing is left to do. Fly never reveals a secret's value, so a plan that gives one again is never empty; the check leaves the values out.
func (x *liveTest) deploy(app deployer.App) *deployer.Plan {
	x.Helper()
	p := x.plan(app)
	if err := x.apply(p); err != nil {
		x.Fatalf("deploy: %v", err)
	}
	x.settled(app)
	return p
}

func (x *liveTest) settled(app deployer.App) {
	x.Helper()
	app.Secrets = keep(sortedKeys(app.Secrets)...)
	if p := x.plan(app); !p.Empty() {
		x.Errorf("the plan is not empty afterwards: %+v", p.Changes)
	}
}

func (x *liveTest) state() deployer.Status {
	x.Helper()
	s, err := x.Status(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	x.record(s)
	return s
}

func (x *liveTest) runs(replicas int) deployer.Status {
	x.Helper()
	s := x.state()
	if s.State != deployer.Running || s.Ready != replicas || s.Wanted != replicas || len(s.Problems) > 0 {
		x.Errorf("status is %+v, not %d running", s, replicas)
	}
	return s
}

func (x *liveTest) history() []deployer.Release {
	x.Helper()
	r, err := x.Releases(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	return r
}

func (x *liveTest) machines() []*machine {
	x.Helper()
	all, err := x.c.machines(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	return all
}

func (x *liveTest) destroy() {
	x.Helper()
	p, err := x.PlanDestroy(x.Context(), x.name)
	if err != nil {
		x.Fatalf("plan destroy: %v", err)
	}
	if err := x.apply(x.seen(p)); err != nil {
		x.Fatalf("destroy: %v", err)
	}
	if s := x.state(); s.State != deployer.Absent {
		x.Errorf("after destroy: %+v", s)
	}
}

// get asks the app for / until want accepts the answer. A new name takes a while to work everywhere.
func (x *liveTest) get(want func(code int, body string) bool) {
	x.Helper()
	last := ""
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		ctx, cancel := context.WithTimeout(x.Context(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+x.name+".fly.dev/", nil)
		res, err := fresh.Do(req)
		if err != nil {
			last = err.Error()
			cancel()
			continue
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		cancel()
		if want(res.StatusCode, string(body)) {
			return
		}
		last = fmt.Sprintf("%s: %.200s", res.Status, body)
	}
	x.Fatalf("no good answer: %s", last)
}

// env is what the container of an echo app sees.
func (x *liveTest) env(note string) map[string]string {
	x.Helper()
	var out struct {
		Env map[string]string `json:"env"`
	}
	x.get(func(code int, body string) bool {
		out.Env = nil
		return code == http.StatusOK && json.Unmarshal([]byte(body), &out) == nil && out.Env["NOTE"] == note
	})
	return out.Env
}

func (x *liveTest) raw(method string, in, out any, path ...string) {
	x.Helper()
	if err := x.c.call(x.Context(), method, appPath(x.name, path...), in, out, ""); err != nil {
		x.Fatalf("%s %v: %v", method, path, err)
	}
}

// eventually waits for something Fly does on its own time.
func (x *liveTest) eventually(what string, ok func() bool) {
	x.Helper()
	for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(2 * time.Second) {
		if time.Now().After(deadline) {
			x.Fatalf("still waiting: %s; status %+v", what, x.state())
		}
	}
}

func public(c *Config) { c.Public = true }

// fresh makes a new connection for every request. Fly keeps answering on one that was made while the app was public.
var fresh = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

func patch(p string) func(*Config) {
	return func(c *Config) { c.MachinePatch = json.RawMessage(p) }
}

// awkwardValues are values a shell, a template or a JSON encoder could spoil.
var awkwardValues = map[string]string{
	"V_QUOTES": `it's "quoted" \ back\nslash`, "V_LINES": "one\ntwo\n\nthree", "V_DOLLAR": "$HOME ${HOME} $$ %PATH% ${{X}}", "V_UNICODE": "日本語 – ü 🚀",
	"V_SPACES": "  both ends  ", "V_JSON": `{"a":[1,"b"]}`, "V_URL": "postgres://u:p%40ss@h:5432/db?x=1&y=2#z", "V_LONG": strings.Repeat("0123456789", 1000), "V_EQUALS": "a=b=c", "V_HASH": "# no comment",
}

func TestLiveVariables(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.echo(func(a *deployer.App) {
		maps.Copy(a.Env, awkwardValues)
		for k, v := range awkwardValues {
			a.Secrets["S"+k] = deployer.NewSecret(v + liveMarker)
		}
	})
	check := func(note string, want map[string]string, gone ...string) {
		t.Helper()
		env := x.env(note)
		for k, v := range want {
			if env[k] != v {
				t.Errorf("%s is %.80q, not %.80q", k, env[k], v)
			}
		}
		for _, k := range gone {
			if v, there := env[k]; there {
				t.Errorf("%s is still there: %q", k, v)
			}
		}
	}
	x.deploy(app)
	check("first", awkwardValues)
	secrets := map[string]string{"TOKEN": liveMarker + "-1", "PORT": "8080"}
	for k, v := range awkwardValues {
		secrets["S"+k] = v + liveMarker
	}
	check("first", secrets)

	// The secret is kept without its value, variables and secrets go, one variable becomes a secret.
	for k := range awkwardValues {
		delete(app.Env, k)
	}
	app.Env["NOTE"], app.Env["PLAIN"] = "second", "plain-value"
	app.Secrets = map[string]deployer.Secret{"TOKEN": {}, "V_URL": deployer.NewSecret(liveMarker + "-url")}
	x.deploy(app)
	check("second", map[string]string{"TOKEN": liveMarker + "-1", "V_URL": liveMarker + "-url", "PLAIN": "plain-value"}, "V_QUOTES", "V_LONG")
	left, err := x.c.secrets(t.Context(), x.name, 0)
	if err != nil || !slices.Equal(sortedKeys(left), []string{"TOKEN", "V_URL"}) {
		t.Errorf("the secrets on Fly are %v, %v", sortedKeys(left), err)
	}

	// A new value, a secret that becomes a variable, and a variable that becomes a secret.
	app.Env["NOTE"], app.Env["V_URL"] = "third", "not secret any more"
	delete(app.Env, "PLAIN")
	app.Secrets = map[string]deployer.Secret{"TOKEN": deployer.NewSecret(liveMarker + "-2"), "PLAIN": deployer.NewSecret(liveMarker + "-plain")}
	x.deploy(app)
	check("third", map[string]string{"TOKEN": liveMarker + "-2", "PLAIN": liveMarker + "-plain", "V_URL": "not secret any more"})

	// The same value again restarts nothing.
	before := x.machines()[0].version()
	if err := x.apply(x.plan(app)); err != nil {
		t.Fatal(err)
	}
	if after := x.machines()[0].version(); after != before {
		t.Errorf("a secret with the value it had made version %s of %s", after, before)
	}
	// Only a secret changes.
	app.Secrets["TOKEN"] = deployer.NewSecret(liveMarker + "-3")
	x.deploy(app)
	if got := x.env("third")["TOKEN"]; got != liveMarker+"-3" {
		t.Errorf("TOKEN is %q", got)
	}

	app.Secrets = nil
	app.Env["NOTE"] = "fourth"
	x.deploy(app)
	x.env("fourth")
	x.refuses(edited(app, []func(*deployer.App){func(a *deployer.App) { a.Secrets = keep("NEVER_SET") }}), nil, "NEVER_SET")
	x.destroy()
}

func TestLiveReplicas(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.whoami()
	x.deploy(app)
	x.runs(1)
	for _, n := range []int{3, 2} {
		app.Replicas = new(n)
		x.deploy(app)
		x.runs(n)
	}
	app.Replicas = nil // leaving the number out keeps it
	x.settled(app)

	app.Replicas = new(0)
	x.deploy(app)
	if s := x.state(); s.State != deployer.Idle || s.Wanted != 0 {
		t.Errorf("status at zero is %+v", s)
	}
	app.Replicas = nil
	x.settled(app)
	if n := len(x.history()); n != 1 {
		t.Errorf("scaling made %d releases", n)
	}
	// A new version while nothing runs, which shows once it is started.
	app.Env["WHOAMI_NAME"] = "second"
	x.deploy(app)
	if s := x.state(); s.State != deployer.Idle {
		t.Errorf("a deploy started the app: %+v", s)
	}
	app.Replicas = new(2)
	x.deploy(app)
	x.runs(2)
	x.get(func(code int, body string) bool { return code == 200 && strings.Contains(body, "Name: second") })
	if r := x.history(); len(r) != 2 || !r[0].Current || !r[0].Healthy || !r[1].Healthy {
		t.Errorf("the releases are %+v", r)
	}
	x.destroy()
}

func TestLiveSize(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	size := func() string { return fmt.Sprint(object(x.machines()[0].Config["guest"])) }
	if got := size(); got != "map[cpu_kind:shared cpus:1 memory_mb:256]" {
		t.Errorf("the first size is %s", got)
	}
	bigger := x.other(func(c *Config) { c.CPUs, c.MemoryMB = 2, 1024 })
	bigger.deploy(app)
	if got := size(); got != "map[cpu_kind:shared cpus:2 memory_mb:1024]" {
		t.Errorf("the bigger size is %s", got)
	}
	x.settled(app) // no size given keeps it
	// Fly wants 256 MB for each CPU, and has no Machine with 3.
	for _, edit := range []func(*Config){func(c *Config) { c.CPUs, c.MemoryMB = 4, 256 }, func(c *Config) { c.CPUs = 3 }} {
		bad := x.other(edit)
		err := bad.apply(bad.plan(app))
		t.Logf("a size Fly does not have: %v", err)
		if err == nil || errors.Is(err, deployer.ErrUnhealthy) || errors.Is(err, deployer.ErrStale) {
			t.Errorf("got %v", err)
		}
	}
	x.settled(app)
	x.runs(1)
	x.other(func(c *Config) { c.CPUs, c.MemoryMB = 1, 256 }).deploy(app)
	x.runs(1)
}

func TestLiveRegion(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami(func(a *deployer.App) { a.Replicas = new(2) })
	x.deploy(app)
	app.Replicas = nil
	moved := x.other(func(c *Config) { c.Region = "sin" })
	moved.deploy(app)
	x.runs(2)
	for _, m := range x.machines() {
		if m.Region != "sin" {
			t.Errorf("%s is in %s", m.Name, m.Region)
		}
	}
	nowhere := x.other(func(c *Config) { c.Region = "zzz" })
	err := nowhere.apply(nowhere.plan(app))
	t.Logf("a region that does not exist: %v", err)
	if err == nil {
		t.Error("moved to a region that does not exist")
	}
	moved.settled(app)
	x.runs(2)
}

func TestLiveFailures(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		app   func(*deployer.App)
		patch string
		want  string
	}{
		"crash":       {func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"] = "abc" }, "", "unknown port"},
		"crash alone": {func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"], a.HealthPath = "abc", "" }, "", "unknown port"},
		"sick":        {func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"] = "9999" }, "", "not healthy after"},
		"no image":    {func(a *deployer.App) { a.Image = "traefik/whoami:never-pushed" }, "", ""},
		"no registry": {func(a *deployer.App) { a.Image = "registry.invalid/web:1" }, "", ""},
		"memory":      {func(a *deployer.App) { a.Image, a.HealthPath = "busybox:1.37", "" }, `{"init":{"cmd":["tail","/dev/zero"]}}`, "out of memory"},
		"command":     {func(a *deployer.App) { a.HealthPath = "" }, `{"init":{"exec":["/no/such/program"]}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newLive(t)
			good := x.whoami(func(a *deployer.App) { a.Replicas = new(2) })
			x.deploy(good)
			release := x.state().Release
			bad := x.other(patch(test.patch))
			start := time.Now()
			err := bad.apply(bad.plan(x.whoami(func(a *deployer.App) { a.Replicas = new(2); a.Env["WHOAMI_NAME"] = "bad" }, test.app)))
			t.Logf("after %s: %v", time.Since(start).Round(time.Second), err)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v", err)
			}
			refused := strings.HasPrefix(name, "no ")
			if !refused && !errors.Is(err, deployer.ErrUnhealthy) {
				t.Errorf("not ErrUnhealthy: %v", err)
			}
			// One Machine at most is on the bad release, and the other serves.
			s, old, up := x.state(), 0, 0
			for _, m := range x.machines() {
				if m.meta(metaRelease) == release {
					old++
					if ready(m) || justMarked(m) {
						up++
					}
				}
			}
			t.Logf("status: %+v", s)
			if refused {
				if old != 2 || s.Release != release {
					t.Errorf("%d Machines are on the old release, status %+v", old, s)
				}
			} else if old != 1 || up != 1 || s.State == deployer.Running {
				t.Errorf("%d Machines are on the old release, %d of them up, status %+v", old, up, s)
			}
			if !refused {
				p, err := x.PlanRollback(t.Context(), x.name, release)
				if err != nil {
					t.Fatal(err)
				}
				if err := x.apply(x.seen(p)); err != nil {
					t.Fatalf("roll back: %v", err)
				}
			}
			if name != "memory" { // a rollback to another image names it by digest
				x.settled(good)
			}
			x.runs(2)
		})
	}
}

func TestLiveFirstDeployFails(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	err := x.apply(x.plan(x.whoami(func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"] = "abc"; a.Replicas = new(3) })))
	t.Logf("error: %v", err)
	wantError(t, err, deployer.ErrUnhealthy, "unknown port")
	if n := len(x.machines()); n != 1 {
		t.Errorf("%d Machines were made of a release that does not work", n)
	}
	if s := x.state(); s.State != deployer.Failing || s.Ready != 0 {
		t.Errorf("status is %+v", s)
	}
	x.deploy(x.whoami())
	x.runs(1)
	x.destroy()

	// An image that is not there: the app exists by then, and the next deploy uses it.
	y := newLive(t)
	err = y.apply(y.plan(y.whoami(func(a *deployer.App) { a.Image = "traefik/whoami:never-pushed" })))
	t.Logf("error: %v", err)
	if err == nil {
		t.Error("an image that does not exist was deployed")
	}
	y.deploy(y.whoami())
	y.runs(1)
}

func TestLiveWorkerAndJob(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	x.deploy(x.whoami(func(a *deployer.App) { a.Port, a.HealthPath = 0, "" }))
	if s := x.runs(1); len(s.URLs) != 0 {
		t.Errorf("a worker has the addresses %q", s.URLs)
	}
	// A program that ends well, and is not started again.
	once := newLive(t, patch(`{"restart":{"policy":"no"}}`))
	job := deployer.App{Name: once.name, Image: "hello-world:latest"}
	if err := once.apply(once.plan(job)); err != nil {
		t.Errorf("a job that ends: %v", err)
	}
	once.eventually("the job to be over", func() bool { return once.machines()[0].State == "stopped" })
	t.Logf("status of the job: %+v", once.state())
	if s := once.state(); s.State == deployer.Failing || s.State == deployer.Updating {
		t.Errorf("status is %+v", s)
	}
	once.settled(job)
	// One that ends well and is always started again never becomes healthy.
	again := newLive(t)
	err := again.apply(again.plan(deployer.App{Name: again.name, Image: "hello-world:latest"}))
	t.Logf("a program that ends and is restarted: %v", err)
	wantError(t, err, deployer.ErrUnhealthy)
}

func TestLivePublic(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	if s := x.runs(1); len(s.URLs) != 0 {
		t.Errorf("a private app has the addresses %q", s.URLs)
	}
	open := x.other(public)
	open.deploy(app)
	if s := x.runs(1); !slices.Equal(s.URLs, []string{"https://" + x.name + ".fly.dev"}) {
		t.Errorf("status is %+v", s)
	}
	x.get(func(code int, body string) bool { return code == 200 && strings.Contains(body, "Name: first") })
	// Private again: the addresses stay, and nothing answers.
	p := x.deploy(app)
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "public addresses") }) {
		t.Errorf("no word about the addresses: %q", p.Warnings)
	}
	if s := x.runs(1); len(s.URLs) != 0 {
		t.Errorf("a private app has the addresses %q", s.URLs)
	}
	x.eventually("the address to go quiet", func() bool {
		res, err := fresh.Get("https://" + x.name + ".fly.dev/")
		if err != nil {
			return true
		}
		res.Body.Close()
		return res.StatusCode != http.StatusOK
	})
	open.deploy(app)
	x.get(func(code int, body string) bool { return code == 200 })
}

func TestLiveRollback(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.echo(func(a *deployer.App) { a.Secrets["GONE"] = deployer.NewSecret(liveMarker + "-gone") })
	x.deploy(app)
	first := x.state().Release
	app.Env["NOTE"], app.Env["ADDED"] = "second", "yes"
	app.Secrets = map[string]deployer.Secret{"TOKEN": deployer.NewSecret(liveMarker + "-2")}
	x.deploy(app)
	second := x.state().Release
	back := func(id string) *deployer.Plan {
		t.Helper()
		p, err := x.PlanRollback(t.Context(), x.name, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := x.apply(x.seen(p)); err != nil {
			t.Fatalf("roll back to %s: %v", id, err)
		}
		return p
	}
	p := back(first)
	t.Logf("warnings: %q", p.Warnings)
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "GONE") }) {
		t.Errorf("no word about the secret that is gone: %q", p.Warnings)
	}
	env := x.env("first")
	if _, there := env["ADDED"]; there || env["TOKEN"] != liveMarker+"-2" { // today's secrets
		t.Errorf("after the rollback ADDED is %q and TOKEN is %q", env["ADDED"], env["TOKEN"])
	}
	x.runs(1)
	back(second)
	if x.env("second")["ADDED"] != "yes" {
		t.Error("the second release is not back")
	}
	r := x.history()
	t.Logf("releases: %+v", r)
	if len(r) != 4 || !r[0].Current {
		t.Errorf("the releases are %+v", r)
	}
	for _, one := range r {
		if !one.Healthy || one.NoRollback != "" || time.Since(one.Time) > time.Hour {
			t.Errorf("release %+v", one)
		}
	}
	x.settled(app)
	for _, id := range []string{"", "no-such-release", "00000000-0000-0000-0000-000000000000"} {
		_, err := x.PlanRollback(t.Context(), x.name, id)
		wantError(t, err, deployer.ErrNoRelease)
	}
	_, err := x.PlanRollback(t.Context(), x.name+"-x", first)
	wantError(t, err, deployer.ErrNoRelease)
}

func TestLiveNotOurs(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	if _, err := x.c.flaps.CreateApp(t.Context(), flaps.CreateAppRequest{Name: x.name, Org: x.cfg.Org}); err != nil {
		t.Fatal(err)
	}
	if p := x.plan(app); !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "exists and is empty") }) {
		t.Errorf("no word about the empty app: %q", p.Warnings)
	}
	if _, err := x.PlanDestroy(t.Context(), x.name); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("destroy of an empty app: %v", err)
	}
	theirs := new(machine)
	x.raw(http.MethodPost, map[string]any{"name": "by-hand", "region": "nrt", "config": map[string]any{
		"image": oldWhoami, "env": map[string]any{"THEIRS": "theirs", "WHOAMI_PORT_NUMBER": "8080"}, "guest": map[string]any{"cpu_kind": "shared", "cpus": 1, "memory_mb": 512},
	}}, theirs, "machines")
	for name, do := range map[string]func() error{
		"plan":     func() error { _, err := x.Plan(t.Context(), app); return err },
		"destroy":  func() error { _, err := x.PlanDestroy(t.Context(), x.name); return err },
		"releases": func() error { _, err := x.Releases(t.Context(), x.name); return err },
		"status":   func() error { _, err := x.Status(t.Context(), x.name); return err },
	} {
		if err := do(); !errors.Is(err, deployer.ErrNotOwned) {
			t.Errorf("%s: %v", name, err)
		}
	}
	taker := x.other(func(c *Config) { c.Adopt = true })
	taker.deploy(app)
	x.settled(app)
	x.runs(1)
	all := x.machines()
	if len(all) != 1 || all[0].ID != theirs.ID {
		t.Fatalf("the Machines are %s", names(all))
	}
	if env := object(all[0].Config["env"]); env["THEIRS"] != "theirs" || number(object(all[0].Config["guest"])["memory_mb"]) != 512 {
		t.Errorf("adopting lost a setting: %+v", all[0].Config)
	}
	// Someone else's Machine next to ours is left alone, and stops a destroy.
	x.raw(http.MethodPost, map[string]any{"name": "neighbour", "region": "nrt", "config": map[string]any{"image": oldWhoami}}, new(any), "machines")
	app.Env["WHOAMI_NAME"] = "second"
	x.deploy(app)
	if n := len(x.machines()); n != 2 {
		t.Errorf("%d Machines are left", n)
	}
	_, err := x.PlanDestroy(t.Context(), x.name)
	wantError(t, err, deployer.ErrNotOwned, "neighbour")
	x.Target = taker.Target
	x.destroy()
}

func TestLiveAccess(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	// Names belong to all of Fly.
	taken := deployer.App{Name: "hello", Image: whoami, Port: 8080}
	x.refuses(taken, deployer.ErrNotOwned)
	_, err := x.PlanDestroy(t.Context(), "hello")
	wantError(t, err, deployer.ErrNotOwned)
	for name, edit := range map[string]func(*Config){
		"garbage": func(c *Config) { c.Token = deployer.NewSecret(liveMarker) },
		"macaroon": func(c *Config) {
			c.Token = deployer.NewSecret("FlyV1 fm2_lJPE" + liveMarker)
		},
		"cut off": func(c *Config) {
			token := os.Getenv("FLY_API_TOKEN")
			c.Token = deployer.NewSecret(token[:len(token)/3])
		},
	} {
		y := x.other(edit)
		for _, app := range []string{x.name, "hello"} {
			_, err := y.Status(t.Context(), app)
			t.Logf("%s token, %s: %v", name, app, err)
			if err == nil {
				t.Errorf("%s token: no error", name)
			} else if strings.Contains(err.Error(), liveMarker) {
				t.Errorf("%s token: it is in the error", name)
			}
		}
	}
	lost := x.other(func(c *Config) { c.Org = "nsd-no-such-org" })
	err = lost.apply(lost.plan(x.whoami()))
	t.Logf("an organization that does not exist: %v", err)
	if err == nil || errors.Is(err, deployer.ErrStale) {
		t.Errorf("got %v", err)
	}
	x.deploy(x.whoami())
	_, err = lost.Plan(t.Context(), x.whoami())
	t.Logf("the app is in another organization: %v", err)
	wantError(t, err, deployer.ErrNotOwned)
}

func TestLiveVolume(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	v, err := x.c.flaps.CreateVolume(t.Context(), x.name, fly.CreateVolumeRequest{Name: "data", Region: "nrt", SizeGb: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = x.PlanDestroy(t.Context(), x.name)
	t.Logf("destroy: %v", err)
	wantError(t, err, deployer.ErrNotOwned, v.ID)
	_, err = x.other(func(c *Config) { c.Adopt = true }).PlanDestroy(t.Context(), x.name)
	wantError(t, err, deployer.ErrNotOwned, v.ID)
	// It is of no concern to a deploy. A Machine that uses one cannot be copied or moved.
	app.Env["WHOAMI_NAME"] = "second"
	x.deploy(app)
	// A volume is on one host, so the Machine that uses it has to be made with it.
	clear := func() {
		t.Helper()
		for _, m := range x.machines() {
			if err := x.c.flaps.Destroy(t.Context(), x.name, fly.RemoveMachineInput{ID: m.ID, Kill: true}, ""); err != nil {
				t.Fatal(err)
			}
		}
		x.eventually("the Machines to go", func() bool { return len(x.machines()) == 0 })
	}
	clear()
	mounted := x.other(patch(`{"mounts":[{"volume":"`+v.ID+`","path":"/data"}]}`), func(c *Config) { c.Adopt = true })
	mounted.deploy(app)
	mounted.runs(1)
	app.Replicas = new(2)
	mounted.refuses(app, nil, "volume")
	app.Replicas = nil
	mounted.other(func(c *Config) { c.Region = "sin" }).refuses(app, nil, "cannot move")
	app.Env["WHOAMI_NAME"] = "third"
	mounted.deploy(app)
	p := mounted.plan(edited(app, []func(*deployer.App){func(a *deployer.App) { a.Replicas = new(0) }}))
	t.Logf("to zero with a volume: %+v, warnings %q", p.Changes, p.Warnings)
	_, err = x.PlanDestroy(t.Context(), x.name)
	wantError(t, err, deployer.ErrNotOwned, v.ID)
	clear()
	time.Sleep(5 * time.Second)
	if _, err := x.c.flaps.DeleteVolume(t.Context(), x.name, v.ID); err != nil {
		t.Fatal(err)
	}
	app.Replicas = nil
	x.eventually("a deploy without the volume", func() bool {
		p, err := x.Plan(t.Context(), app)
		return err == nil && x.apply(p) == nil
	})
	x.destroy()
}

// TestLivePrivateImage uses the app's own repository at registry.fly.io, which nobody else can read, and moves a tag there.
func TestLivePrivateImage(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	image := "registry.fly.io/" + x.name + ":latest"
	push := func(from string) string {
		t.Helper()
		opts := []remote.Option{remote.WithContext(t.Context()), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"})}
		img, err := remote.Image(must(name.ParseReference(from)), opts...)
		if err != nil {
			t.Fatal(err)
		}
		login := remote.WithAuth(&authn.Basic{Username: "x", Password: x.c.tokens.Docker()})
		for try := 0; ; try++ { // the repository appears some time after the app
			if err = remote.Write(must(name.ParseReference(image)), img, remote.WithContext(t.Context()), login); err == nil {
				break
			}
			if try == 10 {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
		}
		digest, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}
		return digest.String()
	}
	runs := func(digest string) {
		t.Helper()
		x.runs(1)
		if got := x.machines()[0].ImageRef.Digest; got != digest {
			t.Errorf("the Machine runs %s, not %s", got, digest)
		}
	}
	one := push(oldWhoami)
	app.Image = image
	x.deploy(app)
	runs(one)
	first := x.state().Release
	// The tag moves. That is no change by itself, as the plan warns, but the digest is.
	two := push(whoami)
	x.settled(app)
	app.Image = strings.TrimSuffix(image, ":latest") + "@" + two
	x.deploy(app)
	runs(two)
	// The first release comes back with what it ran, not with what the tag says now.
	p, err := x.PlanRollback(t.Context(), x.name, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.apply(x.seen(p)); err != nil {
		t.Fatal(err)
	}
	runs(one)
	for _, r := range x.history() {
		if r.NoRollback != "" {
			t.Errorf("release %+v", r)
		}
	}
	// An image of someone else's repository.
	app.Image = "registry.fly.io/hello:latest"
	err = x.apply(x.plan(app))
	t.Logf("someone else's image: %v", err)
	if err == nil {
		t.Error("someone else's image was deployed")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestLiveLogs(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.echo()
	x.deploy(app)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Minute)
	defer stop()
	lines := make(chan deployer.LogLine, 10000)
	go func() {
		defer close(lines)
		for line, err := range x.Logs(ctx, x.name, deployer.LogOptions{Follow: true}) {
			if err != nil {
				x.record(err)
				return
			}
			x.record(line)
			lines <- line
		}
	}()
	seen := func(part string) {
		t.Helper()
		for late := time.After(2 * time.Minute); ; {
			select {
			case line, open := <-lines:
				if !open {
					t.Fatalf("the log ended before %q", part)
				}
				if strings.Contains(line.Text, part) {
					return
				}
			case <-late:
				t.Fatalf("no line with %q", part)
			}
		}
	}
	x.env("first") // the app logs its whole answer, secret included
	seen("NOTE")
	app.Env["NOTE"], app.Secrets["TOKEN"] = "second", deployer.NewSecret(liveMarker+"-2")
	x.deploy(app)
	x.env("second")
	seen(`"NOTE": "second"`)
	stop()
	count := func(since time.Time) (n int) {
		t.Helper()
		for line, err := range x.Logs(t.Context(), x.name, deployer.LogOptions{Since: since}) {
			if err != nil {
				t.Fatal(err)
			}
			if !since.IsZero() && line.Time.Before(since.Add(-time.Second)) {
				t.Errorf("a line from %s, before %s", line.Time, since)
			}
			if line.Time.IsZero() || line.Instance == "" {
				t.Errorf("a line without time or Machine: %+v", line)
			}
			x.record(line)
			n++
		}
		return n
	}
	if all, none := count(time.Time{}), count(time.Now().Add(time.Hour)); all < 100 || none != 0 {
		t.Errorf("%d lines in all, %d from the future", all, none)
	}
	for line, err := range x.Logs(t.Context(), x.name+"-x", deployer.LogOptions{}) {
		t.Errorf("the log of an app that does not exist: %+v, %v", line, err)
	}
}

func TestLiveCompetition(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	both := func(one, two *deployer.Plan) {
		t.Helper()
		errs := make(chan error, 2)
		for _, p := range []*deployer.Plan{one, two} {
			go func() { errs <- p.Apply(t.Context(), nil) }()
		}
		a, b := <-errs, <-errs
		t.Logf("at once: %v; %v", a, b)
		if a == nil && b == nil {
			t.Error("both applied")
		}
		if a != nil && b != nil {
			t.Error("none applied")
		}
		for _, err := range []error{a, b} {
			if err != nil && !errors.Is(err, deployer.ErrStale) {
				t.Errorf("got %v", err)
			}
		}
	}
	both(x.plan(app), x.other().plan(app))
	x.deploy(app)
	if n := len(x.machines()); n != 1 {
		t.Errorf("%d Machines came out of it", n)
	}
	named := func(s string) deployer.App {
		return x.whoami(func(a *deployer.App) { a.Env["WHOAMI_NAME"] = s })
	}
	both(x.plan(named("one")), x.other().plan(named("two")))
	x.runs(1)

	old := x.plan(named("mine"))
	x.other().deploy(named("theirs"))
	wantError(t, x.apply(old), deployer.ErrStale)
	x.settled(named("theirs"))
	wantError(t, old.Apply(t.Context(), nil), deployer.ErrPlanUsed)

	// A plan from before the app was destroyed.
	old = x.plan(named("late"))
	x.destroy()
	err := x.apply(old)
	t.Logf("a plan for an app that is gone: %v", err)
	wantError(t, err, deployer.ErrStale)
}

func TestLiveCancel(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	// cut stops the apply as soon as a change of the given kind is done.
	cut := func(app deployer.App, action deployer.Action, resource string) {
		t.Helper()
		p := x.plan(app)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := p.Apply(ctx, func(e deployer.Event) {
			x.record(e)
			if e.Done && p.Changes[e.Change].Action == action && strings.HasPrefix(p.Changes[e.Change].Resource, resource) {
				cancel()
			}
		})
		t.Logf("cut after %s %s: %v", action, resource, err)
		wantError(t, err, context.Canceled)
	}
	app := x.whoami(func(a *deployer.App) { a.Replicas = new(2) })
	cut(app, deployer.Create, "App/")
	cut(app, deployer.Create, "Machine/")
	start := time.Now()
	x.deploy(app) // the lease was given back, so nobody waits for it
	if d := time.Since(start); d > time.Minute {
		t.Errorf("the next deploy took %s", d)
	}
	x.runs(2)
	app.Env["WHOAMI_NAME"] = "second"
	cut(app, deployer.Update, "Machine/")
	t.Logf("status in between: %+v", x.state())
	// The update that was cut off gives the Machine a new version when it is over.
	x.eventually("a plan that is not stale", func() bool {
		err := x.apply(x.plan(app))
		if err != nil && !errors.Is(err, deployer.ErrStale) {
			t.Fatal(err)
		}
		return err == nil
	})
	x.settled(app)
	x.runs(2)
	r := x.history()
	if len(r) != 2 {
		t.Errorf("the releases are %+v", r)
	}
	// Without anyone to give the lease back, a crash keeps others out only for a while.
	p, err := lease(t.Context(), x.c, x.name, x.machines()[0].ID, "")
	if err != nil || p.Data == nil {
		t.Fatalf("lease: %v", err)
	}
	app.Env["WHOAMI_NAME"] = "third"
	x.deploy(app)
	x.runs(2)
}

// TestLiveByHand changes the app behind the library's back.
func TestLiveReleaseCommand(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := func(note, script string) deployer.App {
		return x.echo(func(a *deployer.App) { a.Env["NOTE"], a.ReleaseCommand = note, []string{"sh", "-c", script} })
	}
	commands := func() (n int) {
		for _, m := range x.machines() {
			if m.meta(metaOneOff) != "" {
				n++
			}
		}
		return n
	}
	try := func(app deployer.App, stopAt string) (string, error) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var said strings.Builder
		start := time.Now()
		err := x.plan(app).Apply(ctx, func(e deployer.Event) {
			x.record(e)
			t.Logf("%5.1fs %s", time.Since(start).Seconds(), e.Message)
			fmt.Fprintln(&said, e.Message)
			if stopAt != "" && strings.Contains(e.Message, stopAt) {
				cancel()
			}
		})
		x.record(err)
		t.Logf("%5.1fs ended with %v", time.Since(start).Seconds(), err)
		x.eventually("the Machine of the release command to be gone", func() bool { return commands() == 0 })
		return said.String(), err
	}
	good := app("first", "echo migrating with $TOKEN; sleep 5; echo migrated")
	if said, err := try(good, ""); err != nil || !strings.Contains(said, "migrating with [secret]") || !strings.Contains(said, "migrated") {
		t.Fatalf("got %v and\n%s", err, said)
	}
	x.settled(good)
	release := x.runs(1).Release

	_, err := try(app("second", "echo migrating with $TOKEN; exit 3"), "")
	wantError(t, err, deployer.ErrReleaseCommand, "exit code 3", "migrating with [secret]")
	_, err = try(app("second", "exec tail /dev/zero"), "")
	wantError(t, err, deployer.ErrReleaseCommand, "memory")
	_, err = try(app("second", "echo migrating; sleep 3600"), "release command: migrating")
	wantError(t, err, context.Canceled)
	if s := x.runs(1); s.Release != release {
		t.Errorf("the release is %s and was %s", s.Release, release)
	}
	x.destroy()
}

func TestLiveByHand(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami(func(a *deployer.App) {
		a.Replicas = new(2)
		a.Secrets = map[string]deployer.Secret{"TOKEN": deployer.NewSecret(liveMarker + "-1")}
	})
	x.deploy(app)
	app.Secrets = keep("TOKEN")

	// Stopped.
	m := x.machines()[0]
	if err := x.c.flaps.Stop(t.Context(), x.name, fly.StopMachineInput{ID: m.ID}, ""); err != nil {
		t.Fatal(err)
	}
	x.eventually("the Machine to stop", func() bool {
		now, err := x.c.machine(t.Context(), x.name, m.ID)
		return err == nil && now.State == "stopped"
	})
	t.Logf("one is stopped: %+v", x.state())
	if s := x.state(); s.Ready != 1 || len(s.Problems) == 0 {
		t.Errorf("status is %+v", s)
	}
	p := x.plan(app)
	if len(p.Changes) != 1 || fieldsOf(p.Changes[0])["state"].New != "started" {
		t.Errorf("the plan is %+v", p.Changes)
	}
	x.deploy(app)
	x.runs(2)

	// Destroyed.
	if err := x.c.flaps.Destroy(t.Context(), x.name, fly.RemoveMachineInput{ID: m.ID, Kill: true}, ""); err != nil {
		t.Fatal(err)
	}
	x.eventually("the Machine to go", func() bool { return len(x.machines()) == 1 })
	x.deploy(app)
	x.runs(2)

	// Edited: one value of ours is changed, one is added.
	m = x.machines()[0]
	cfg, err := clone(m.Config)
	if err != nil {
		t.Fatal(err)
	}
	object(cfg["env"])["WHOAMI_NAME"], object(cfg["env"])["EXTRA"] = liveMarker+"-by-hand", "extra"
	x.raw(http.MethodPost, map[string]any{"config": cfg, "current_version": m.version()}, new(any), "machines", m.ID)
	x.eventually("the edit to be up", func() bool { now, err := x.c.machine(t.Context(), x.name, m.ID); return err == nil && ready(now) })
	p = x.plan(app)
	if len(p.Changes) != 1 || !fieldsOf(p.Changes[0])["env.WHOAMI_NAME"].Drift {
		t.Errorf("the plan is %+v", p.Changes)
	}
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "EXTRA") }) {
		t.Errorf("no word about EXTRA: %q", p.Warnings)
	}
	x.deploy(app)
	x.runs(2)

	// A secret changed, then deleted.
	if _, err := x.c.setSecrets(t.Context(), x.name, map[string]*string{"TOKEN": new(liveMarker + "-by-hand"), "OTHER": new(liveMarker + "-other")}); err != nil {
		t.Fatal(err)
	}
	p = x.plan(app)
	if len(p.Changes) != 2 || !fieldsOf(p.Changes[0])["secrets.TOKEN"].Drift {
		t.Errorf("the plan is %+v", p.Changes)
	}
	x.deploy(app)
	x.runs(2)
	if _, err := x.c.setSecrets(t.Context(), x.name, map[string]*string{"TOKEN": nil}); err != nil {
		t.Fatal(err)
	}
	x.refuses(app, nil, "TOKEN")
	app.Secrets = map[string]deployer.Secret{"TOKEN": deployer.NewSecret(liveMarker + "-3")}
	x.deploy(app)
	x.runs(2)
	// The secret that is not ours stays.
	app.Secrets = nil
	x.deploy(app)
	left, err := x.c.secrets(t.Context(), x.name, 0)
	if err != nil || !slices.Equal(sortedKeys(left), []string{"OTHER"}) {
		t.Errorf("the secrets are %v, %v", sortedKeys(left), err)
	}

	// The whole app.
	x.raw(http.MethodDelete, nil, nil)
	x.eventually("the app to go", func() bool { s, err := x.Status(t.Context(), x.name); return err == nil && s.State == deployer.Absent })
	app.Replicas = nil
	x.deploy(app)
	x.runs(1)
}

func TestLiveMachinePatch(t *testing.T) {
	t.Parallel()
	x := newLive(t, patch(`{"env":{"FROM_PATCH":"`+liveMarker+`-patch"},"stop_config":{"timeout":"3s","signal":"SIGTERM"},"metadata":{"team":"web"}}`))
	app := x.whoami()
	x.deploy(app)
	cfg := x.machines()[0].Config
	if object(cfg["env"])["FROM_PATCH"] != liveMarker+"-patch" || cfg["stop_config"] == nil || object(cfg["metadata"])["team"] != "web" {
		t.Errorf("the patch is not in %v", sortedKeys(cfg))
	}
	// Without the patch its settings go again.
	x.other(patch("")).deploy(app)
	cfg = x.machines()[0].Config
	if object(cfg["env"])["FROM_PATCH"] != nil || len(object(cfg["stop_config"])) > 0 || object(cfg["metadata"])["team"] != nil {
		t.Errorf("the patch left something: env %v, metadata %v, stop_config %v", sortedKeys(object(cfg["env"])), sortedKeys(object(cfg["metadata"])), cfg["stop_config"])
	}
	wrong := x.other(patch(`{"restart":{"policy":"sometimes"}}`))
	err := wrong.apply(wrong.plan(app))
	t.Logf("a setting Fly does not know: %v", err)
	if err == nil || errors.Is(err, deployer.ErrStale) || errors.Is(err, deployer.ErrUnhealthy) {
		t.Errorf("got %v", err)
	}
	x.runs(1)
}
