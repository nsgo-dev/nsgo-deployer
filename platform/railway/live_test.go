package railway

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

	"github.com/nsgo-dev/nsgo-deployer"
)

// The tests in this file deploy small public images to a real Railway environment, cost a little money, and remove what they made. They run only with NSD_RAILWAY_LIVE=1 and a project token in RAILWAY_TOKEN. Use a project that holds nothing else: they compare the environment before and after.
const (
	liveVar    = "NSD_RAILWAY_LIVE"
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
		t.Skip("set " + liveVar + "=1 and RAILWAY_TOKEN to run against Railway itself")
	}
	cfg := Config{Token: secret(os.Getenv("RAILWAY_TOKEN")), ProjectToken: true}
	var out struct {
		Token struct {
			ProjectID   string `json:"projectId"`
			Environment named  `json:"environment"`
		} `json:"projectToken"`
	}
	if err := newClient(cfg, os.Getenv("RAILWAY_TOKEN")).do(t.Context(), opToken, nil, &out); err != nil {
		t.Fatal(err)
	}
	cfg.Project, cfg.Environment = out.Token.ProjectID, out.Token.Environment.ID
	return cfg
}

// newLive prepares an app of its own for one test. The app is removed at the end, however the test ends, and no output may have held a secret.
func newLive(t *testing.T, edit ...func(*Config)) *liveTest {
	t.Helper()
	x := &liveTest{T: t, name: "nsd-live-" + strings.ToLower(rand.Text()[:8])}
	cfg := liveConfig(t)
	x.Target = x.with(cfg, edit...)
	t.Cleanup(func() {
		x.remove(cfg)
		if strings.Contains(x.out.String(), liveMarker) || strings.Contains(x.out.String(), os.Getenv("RAILWAY_TOKEN")) {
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

func (x *liveTest) remove(cfg Config) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg.Adopt = true
	target := x.with(cfg)
	// This also gives up the name, which deleting the service alone does not.
	for range 12 {
		p, err := target.PlanDestroy(ctx, x.name)
		if err != nil {
			break // it is not ours, or not only ours
		}
		if err = p.Apply(ctx, nil); err == nil {
			return
		}
		if !errors.Is(err, deployer.ErrStale) {
			x.Logf("destroy %s: %v", x.name, err)
			break
		}
		time.Sleep(2 * time.Second)
	}
	l, err := target.read(ctx, x.name)
	if err != nil {
		x.Errorf("could not look for what is left of %s: %v", x.name, err)
		return
	}
	if l.id != "" {
		if err := target.api.do(ctx, opDelete, map[string]any{"environment": l.env, "service": l.id}, new(any)); err != nil {
			x.Errorf("%s is left behind: %v", x.name, err)
		}
	}
}

func (x *liveTest) record(v any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	fmt.Fprintf(&x.out, "%+v\n", v)
}

func (x *liveTest) echo(edit ...func(*deployer.App)) deployer.App {
	return edited(deployer.App{Name: x.name, Image: echoImage, Port: 8080, HealthPath: "/health", Env: map[string]string{"HTTP_PORT": "8080", "ECHO_INCLUDE_ENV_VARS": "1", "NOTE": "first"},
		Secrets: map[string]deployer.Secret{"TOKEN": secret(liveMarker + "-1")}}, edit)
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

func (x *liveTest) plan(app deployer.App) *deployer.Plan {
	x.Helper()
	p, err := x.Plan(x.Context(), app)
	if err != nil {
		x.Fatalf("plan: %v", err)
	}
	return x.seen(p)
}

func (x *liveTest) seen(p *deployer.Plan) *deployer.Plan {
	for _, c := range p.Changes {
		x.record(c)
		x.record(string(c.Native))
	}
	x.record(p.Warnings)
	return p
}

func (x *liveTest) apply(p *deployer.Plan) error {
	err := p.Apply(x.Context(), func(e deployer.Event) { x.record(e) })
	x.record(err)
	return err
}

// try plans and applies. All tests share one environment, and Railway refuses a plan when anything in it has changed, so a stale plan is made again.
func (x *liveTest) try(plan func() (*deployer.Plan, error)) (*deployer.Plan, error) {
	x.Helper()
	for range 12 {
		p, err := plan()
		if err != nil {
			return nil, err
		}
		if err = x.apply(x.seen(p)); !errors.Is(err, deployer.ErrStale) {
			return p, err
		}
		time.Sleep(time.Duration(1+len(x.name)%3) * time.Second)
	}
	return nil, errors.New("every plan was stale")
}

func (x *liveTest) deploy(app deployer.App) *deployer.Plan {
	x.Helper()
	p, err := x.try(func() (*deployer.Plan, error) { return x.Plan(x.Context(), app) })
	if err != nil {
		x.Fatalf("deploy: %v", err)
	}
	x.settled(app)
	return p
}

func (x *liveTest) settled(app deployer.App) {
	x.Helper()
	p := x.plan(app)
	// Of two services created at the same moment Railway keeps the owner of only one, and the next deploy sets it again. Only the tests do that all the time.
	if len(p.Changes) == 1 && len(p.Changes[0].Fields) == 1 && p.Changes[0].Fields[0].Path == "owner" {
		x.Logf("Railway lost the owner of %s", x.name)
		if _, err := x.try(func() (*deployer.Plan, error) { return x.Plan(x.Context(), app) }); err != nil {
			x.Fatalf("claim: %v", err)
		}
		p = x.plan(app)
	}
	if !p.Empty() {
		x.Errorf("the plan is not empty afterwards: %+v", p.Changes)
	}
}

func (x *liveTest) status() deployer.Status {
	x.Helper()
	s, err := x.Status(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	x.record(s)
	return s
}

func (x *liveTest) releases() []deployer.Release {
	x.Helper()
	r, err := x.Releases(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	return r
}

func (x *liveTest) destroy() {
	x.Helper()
	if _, err := x.try(func() (*deployer.Plan, error) { return x.PlanDestroy(x.Context(), x.name) }); err != nil {
		x.Fatalf("destroy: %v", err)
	}
	if s := x.status(); s.State != deployer.Absent {
		x.Errorf("after destroy: %+v", s)
	}
}

// get asks the app for / until want accepts the answer. A new domain takes a while to work everywhere.
func (x *liveTest) get(url string, want func(code int, body string) bool) string {
	x.Helper()
	last := ""
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		ctx, cancel := context.WithTimeout(x.Context(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			last = err.Error()
			cancel()
			continue
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		cancel()
		if want(res.StatusCode, string(body)) {
			return string(body)
		}
		last = fmt.Sprintf("%s: %.200s", res.Status, body)
	}
	x.Fatalf("%s: %s", url, last)
	return ""
}

// env is what the container of an echo app sees.
func (x *liveTest) env(note string) map[string]string {
	x.Helper()
	urls := x.status().URLs
	if len(urls) != 1 {
		x.Fatalf("the app has the addresses %q", urls)
	}
	var out struct {
		Env map[string]string `json:"env"`
	}
	x.get(urls[0], func(code int, body string) bool {
		out.Env = nil
		return code == http.StatusOK && json.Unmarshal([]byte(body), &out) == nil && out.Env["NOTE"] == note
	})
	return out.Env
}

func (x *liveTest) config() map[string]any {
	x.Helper()
	var out struct {
		Environment struct {
			Config struct {
				Services map[string]map[string]any `json:"services"`
			} `json:"config"`
		} `json:"environment"`
	}
	l, err := x.read(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	x.raw(`query Raw($environment: String!) { environment(id: $environment) { config } }`, map[string]any{"environment": l.env}, &out)
	return out.Environment.Config.Services[l.id]
}

func (x *liveTest) raw(query string, vars map[string]any, out any) {
	x.Helper()
	name, _, _ := strings.Cut(strings.Fields(query)[1], "(")
	if err := x.api.do(x.Context(), operation{name: name, query: query, write: true}, vars, out); err != nil {
		x.Fatalf("%s: %v", name, err)
	}
}

func public(c *Config) { c.Public = true }

// awkwardValues are values a shell, a template or a JSON encoder could spoil.
var awkwardValues = map[string]string{
	"V_QUOTES": `it's "quoted" \ back\nslash`, "V_LINES": "one\ntwo\n\nthree", "V_DOLLAR": "$HOME ${HOME} $$ %PATH%", "V_UNICODE": "日本語 – ü 🚀",
	"V_SPACES": "  both ends  ", "V_JSON": `{"a":[1,"b"]}`, "V_URL": "postgres://u:p%40ss@h:5432/db?x=1&y=2#z", "V_LONG": strings.Repeat("0123456789", 1000), "V_EQUALS": "a=b=c", "V_HASH": "# no comment",
}

func TestLiveVariables(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.echo(func(a *deployer.App) { maps.Copy(a.Env, awkwardValues) })
	x.deploy(app)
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
	check("first", awkwardValues)
	check("first", map[string]string{"TOKEN": liveMarker + "-1", "PORT": "8080"})

	// The secret is kept without its value, one variable goes, another becomes a secret.
	for k := range awkwardValues {
		delete(app.Env, k)
	}
	app.Env["NOTE"], app.Env["PLAIN"] = "second", "plain-value"
	app.Secrets = map[string]deployer.Secret{"TOKEN": {}, "V_URL": secret(liveMarker + "-url")}
	x.deploy(app)
	check("second", map[string]string{"TOKEN": liveMarker + "-1", "V_URL": liveMarker + "-url", "PLAIN": "plain-value"}, "V_QUOTES", "V_LONG")

	// A new value, a secret that goes, and a variable that becomes a secret and back.
	app.Env["NOTE"] = "third"
	app.Env["V_URL"] = "not secret any more"
	delete(app.Env, "PLAIN")
	app.Secrets = map[string]deployer.Secret{"TOKEN": secret(liveMarker + "-2"), "PLAIN": secret(liveMarker + "-plain")}
	x.deploy(app)
	check("third", map[string]string{"TOKEN": liveMarker + "-2", "PLAIN": liveMarker + "-plain", "V_URL": "not secret any more"})

	app.Secrets = nil
	app.Env["NOTE"] = "fourth"
	x.deploy(app)
	check("fourth", nil, "TOKEN", "PLAIN")

	// A secret nobody has given a value yet.
	app.Secrets = map[string]deployer.Secret{"NEVER_SET": {}}
	_, err := x.Plan(t.Context(), app)
	wantError(t, err, nil, "NEVER_SET")
	x.destroy()
}

func TestLiveReference(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.echo(func(a *deployer.App) { a.Env["SELF"] = "I am ${{RAILWAY_SERVICE_NAME}}" })
	x.deploy(app)
	if got := x.env("first")["SELF"]; got != "I am "+x.name {
		t.Errorf("the reference became %q", got)
	}
}

func TestLiveReplicasAndRegion(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami(func(a *deployer.App) { a.Replicas = new(2) })
	x.deploy(app)
	ready := func(want int) {
		t.Helper()
		if s := x.status(); s.State != deployer.Running || s.Ready != want || s.Wanted != want {
			t.Errorf("status is %+v, not %d replicas", s, want)
		}
	}
	ready(2)
	for _, n := range []int{3, 1} {
		app.Replicas = new(n)
		x.deploy(app)
		ready(n)
	}
	// Every number is a deployment of its own on Railway, and none of the old ones is something to go back to.
	for _, r := range x.releases()[1:] {
		if r.NoRollback == "" {
			t.Errorf("release %+v", r)
		}
	}
	// Leaving the number out keeps it.
	app.Replicas = nil
	x.settled(app)
	for _, region := range []string{"europe-west4", "us-west2"} {
		moved := x.other(func(c *Config) { c.Region = region })
		moved.deploy(app)
		if got := asJSON(x.config()["deploy"].(map[string]any)["multiRegionConfig"]); !strings.Contains(got, region) || strings.Contains(got, "asia") {
			t.Errorf("after the move to %s the regions are %s", region, got)
		}
		ready(1)
	}
	nowhere := x.other(func(c *Config) { c.Region = "atlantis-1" })
	if _, err := nowhere.try(func() (*deployer.Plan, error) { return nowhere.Plan(t.Context(), app) }); err == nil {
		t.Error("moved to a region that does not exist")
	} else {
		t.Logf("a region that does not exist: %v", err)
	}
}

// TestLiveFirstInRegion checks a first deploy that names both a region and a number.
func TestLiveFirstInRegion(t *testing.T) {
	t.Parallel()
	x := newLive(t, func(c *Config) { c.Region = "us-east4" })
	x.deploy(x.whoami(func(a *deployer.App) { a.Replicas = new(2) }))
	if s := x.status(); s.Ready != 2 || s.Wanted != 2 {
		t.Errorf("status is %+v", s)
	}
	t.Logf("regions: %s", asJSON(x.config()["deploy"].(map[string]any)["multiRegionConfig"]))
}

func TestLiveFailures(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		app  func(*deployer.App)
		want string
	}{
		"crash":       {func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"] = "abc" }, "unknown port"},
		"crash alone": {func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"], a.HealthPath = "abc", "" }, "unknown port"},
		"sick":        {func(a *deployer.App) { a.Env["WHOAMI_PORT_NUMBER"] = "9999" }, "ealthcheck"},
		"no image":    {func(a *deployer.App) { a.Image = "traefik/whoami:never-pushed" }, ""},
		"no registry": {func(a *deployer.App) { a.Image = "registry.invalid/web:1" }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newLive(t)
			good := x.whoami(func(a *deployer.App) { a.Env["RAILWAY_HEALTHCHECK_TIMEOUT_SEC"] = "20" })
			x.deploy(good)
			release := x.status().Release
			bad := x.whoami(func(a *deployer.App) { a.Env["RAILWAY_HEALTHCHECK_TIMEOUT_SEC"] = "20"; a.Env["WHOAMI_NAME"] = "bad" }, test.app)
			_, err := x.try(func() (*deployer.Plan, error) { return x.Plan(t.Context(), bad) })
			t.Logf("error: %v", err)
			if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v", err)
			}
			if name != "crash alone" { // without a health check Railway switches at once
				if s := x.status(); s.State != deployer.Failing || s.Release != release || s.Ready != 1 {
					t.Errorf("status is %+v", s)
				}
			}
			x.deploy(good)
			if s := x.status(); s.State != deployer.Running || len(s.Problems) > 0 {
				t.Errorf("status after the repair is %+v", s)
			}
		})
	}
}

func TestLiveFirstDeployFails(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	_, err := x.try(func() (*deployer.Plan, error) {
		return x.Plan(t.Context(), x.whoami(func(a *deployer.App) {
			a.Env["WHOAMI_PORT_NUMBER"] = "abc"
			a.Env["RAILWAY_HEALTHCHECK_TIMEOUT_SEC"] = "20"
		}))
	})
	wantError(t, err, deployer.ErrUnhealthy)
	if s := x.status(); s.State != deployer.Failing || s.Ready != 0 {
		t.Errorf("status is %+v", s)
	}
	x.deploy(x.whoami())
	x.destroy()
}

func TestLiveWorker(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami(func(a *deployer.App) { a.Port, a.HealthPath = 0, "" })
	x.deploy(app)
	if s := x.status(); s.State != deployer.Running || s.Ready != 1 || len(s.URLs) != 0 {
		t.Errorf("status is %+v", s)
	}
	// A program that ends well.
	app.Image = "hello-world"
	p, err := x.try(func() (*deployer.Plan, error) { return x.Plan(t.Context(), app) })
	t.Logf("a job that ends: %v, %v, status %+v", p != nil, err, x.status())
}

func TestLiveDomain(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	if urls := x.status().URLs; len(urls) != 0 {
		t.Errorf("a private app has the addresses %q", urls)
	}
	open := x.other(public)
	open.deploy(app)
	urls := x.status().URLs
	if len(urls) != 1 {
		t.Fatalf("a public app has the addresses %q", urls)
	}
	ok := func(name string) func(int, string) bool {
		return func(code int, body string) bool { return code == 200 && strings.Contains(body, "Name: "+name) }
	}
	x.get(urls[0], ok("first"))
	// The domain follows the port.
	app.Port, app.Env = 9090, map[string]string{"WHOAMI_PORT_NUMBER": "9090", "WHOAMI_NAME": "moved"}
	open.deploy(app)
	x.get(urls[0], ok("moved"))
	if p := x.plan(app); !p.Empty() || !warned(p, "stays public at") {
		t.Errorf("making it private: %+v, %q", p.Changes, p.Warnings)
	}
}

func TestLiveRollback(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.whoami(func(a *deployer.App) { a.Image = oldWhoami })
	x.deploy(app)
	first := x.status().Release
	app.Image, app.Env["WHOAMI_NAME"] = whoami, "second"
	x.deploy(app)
	releases := x.releases()
	if len(releases) != 2 || !releases[0].Current || !releases[0].Healthy || !releases[1].Healthy || releases[1].ID != first || releases[1].Image != oldWhoami {
		t.Fatalf("releases are %+v", releases)
	}
	if _, err := x.try(func() (*deployer.Plan, error) { return x.PlanRollback(t.Context(), x.name, first) }); err != nil {
		t.Fatal(err)
	}
	s := x.status()
	if s.Image != oldWhoami || s.State != deployer.Running {
		t.Errorf("status is %+v", s)
	}
	x.get(s.URLs[0], func(code int, body string) bool { return code == 200 && strings.Contains(body, "Name: second") }) // variables stay
	for _, id := range []string{"no-such-release", "00000000-0000-0000-0000-000000000000"} {
		_, err := x.PlanRollback(t.Context(), x.name, id)
		wantError(t, err, deployer.ErrNoRelease)
	}
	_, err := x.PlanRollback(t.Context(), x.name+"-x", first)
	wantError(t, err, deployer.ErrNoRelease)
}

// TestLiveReleaseCommand also logs what Railway does not document: which deployments run the pre-deploy command, and how their events and logs show it.
func TestLiveReleaseCommand(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := func(note, script string) deployer.App {
		return x.echo(func(a *deployer.App) { a.Env["NOTE"], a.ReleaseCommand = note, []string{"sh", "-c", script} })
	}
	try := func(app deployer.App, stopAt string) error {
		t.Helper()
		_, err := x.try(func() (*deployer.Plan, error) {
			p, err := x.Plan(t.Context(), app)
			if err != nil {
				return nil, err
			}
			return deployer.NewPlan(p.Changes, p.Warnings, func(ctx context.Context, emit func(deployer.Event)) error {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				start := time.Now()
				return p.Apply(ctx, func(e deployer.Event) {
					emit(e)
					t.Logf("%5.1fs %s", time.Since(start).Seconds(), e.Message)
					if stopAt != "" && strings.Contains(e.Message, stopAt) {
						cancel()
					}
				})
			}), nil
		})
		t.Logf("ended with %v", err)
		return err
	}
	// look logs the events and the output of the newest deployment once it has come to rest.
	look := func(what string) {
		t.Helper()
		var d deployment
		for range 90 {
			l, err := x.load(t.Context(), x.name, 20)
			if err != nil {
				t.Fatal(err)
			}
			if d = l.state.latest(); d.up() || d.ended() {
				break
			}
			time.Sleep(2 * time.Second)
		}
		var out any
		if err := x.api.do(t.Context(), opSteps, map[string]any{"id": d.ID, "limit": 50}, &out); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		x.record(what)
		t.Logf("%s: deployment %s is %s: %s", what, d.ID, d.Status, strings.ReplaceAll(fmt.Sprint(out), liveMarker, "[secret]"))
	}
	const script = "echo migrating with $TOKEN and 'two  spaces'; sleep 5; echo migrated"
	app1 := app("first", script)
	if err := try(app1, ""); err != nil {
		t.Fatal(err)
	}
	x.settled(app1)
	look("the first deploy")
	first := x.status().Release

	var redone struct {
		Deployment named `json:"deploymentRedeploy"`
	}
	x.raw(`mutation Redeploy($id: String!) { deploymentRedeploy(id: $id) { id } }`, map[string]any{"id": first}, &redone)
	look("a redeploy")
	app2 := app("first", script)
	app2.Replicas = new(2)
	if err := try(app2, ""); err != nil {
		t.Error(err)
	}
	look("two replicas")

	wantError(t, try(app("second", "echo migrating with $TOKEN; exit 3"), ""), deployer.ErrReleaseCommand, "[secret]")
	look("a command that fails")
	wantError(t, try(app("second", "echo migrating; sleep 3600"), "release command: migrating"), context.Canceled)
	look("a command that was cancelled")
	x.env("first") // still serves

	third := app("third", script)
	third.Image = "mendhak/http-https-echo:36"
	if err := try(third, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.try(func() (*deployer.Plan, error) { return x.PlanRollback(t.Context(), x.name, first) }); err != nil {
		t.Fatal(err)
	}
	look("a rollback")
	if deploy, _ := x.config()["deploy"].(map[string]any); deploy["preDeployCommand"] != nil {
		t.Errorf("the rollback left the pre-deploy command %v", deploy["preDeployCommand"])
	}
	x.destroy()
}

func TestLiveNotOurs(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	id := x.create()
	app := x.whoami(func(a *deployer.App) { a.Env["WHOAMI_NAME"] = "ours" })
	for name, do := range map[string]func() error{
		"plan":     func() error { _, err := x.Plan(t.Context(), app); return err },
		"destroy":  func() error { _, err := x.PlanDestroy(t.Context(), x.name); return err },
		"releases": func() error { _, err := x.Releases(t.Context(), x.name); return err },
	} {
		if err := do(); !errors.Is(err, deployer.ErrNotOwned) {
			t.Errorf("%s: %v", name, err)
		}
	}
	taker := x.other(func(c *Config) { c.Adopt = true })
	taker.deploy(app)
	x.settled(app)
	if vars := x.config()["variables"].(map[string]any); vars["THEIRS"] == nil {
		t.Errorf("adopting removed a variable of theirs: %v", slices.Collect(maps.Keys(vars)))
	}
	l, err := x.read(t.Context(), x.name)
	if err != nil || l.id != id {
		t.Errorf("the service is %s, not %s, %v", l.id, id, err)
	}
	x.destroy()
}

// create makes a service the way the dashboard does.
func (x *liveTest) create() string {
	x.Helper()
	env, err := x.environment(x.Context())
	if err != nil {
		x.Fatal(err)
	}
	var out struct {
		Service named `json:"serviceCreate"`
	}
	x.raw(`mutation Create($input: ServiceCreateInput!) { serviceCreate(input: $input) { id name } }`, map[string]any{"input": map[string]any{
		"projectId": x.cfg.Project, "environmentId": env, "name": x.name, "source": map[string]any{"image": oldWhoami}, "variables": map[string]any{"THEIRS": "theirs", "WHOAMI_PORT_NUMBER": "8080"},
	}}, &out)
	return out.Service.ID
}

func TestLiveVolume(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	l, err := x.read(t.Context(), x.name)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Volume named `json:"volumeCreate"`
	}
	x.raw(`mutation Volume($input: VolumeCreateInput!) { volumeCreate(input: $input) { id name } }`, map[string]any{"input": map[string]any{"projectId": x.cfg.Project, "environmentId": l.env, "serviceId": l.id, "mountPath": "/data"}}, &out)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// A project token may not call volumeDelete.
		drop := `mutation DropVolume($environment: String!, $patch: EnvironmentConfig!) { environmentPatchCommit(environmentId: $environment, patch: $patch, commitMessage: "remove a test volume") }`
		patch := map[string]any{"volumes": map[string]any{out.Volume.ID: map[string]any{"isDeleted": true}}}
		if err := x.api.do(ctx, operation{name: "DropVolume", write: true, query: drop}, map[string]any{"environment": l.env, "patch": patch}, new(any)); err != nil {
			t.Errorf("volume %s is left behind: %v", out.Volume.ID, err)
		}
	})
	time.Sleep(5 * time.Second)
	_, err = x.PlanDestroy(t.Context(), x.name)
	wantError(t, err, nil, "has a volume")
	// It does not get in the way of a deploy.
	app.Env["WHOAMI_NAME"] = "with a volume"
	x.deploy(app)
}

func TestLiveRegistryLogin(t *testing.T) {
	t.Parallel()
	x := newLive(t, func(c *Config) {
		c.RegistryUser, c.RegistryServer, c.RegistryPass = "nsd-nobody", "docker.io", secret(liveMarker+"-registry")
	})
	app := x.whoami()
	login := func() string { return asJSON(x.config()["deploy"].(map[string]any)["registryCredentials"]) }
	// Railway may or may not pull a public image with a login that is wrong. What counts here is where the login goes.
	_, err := x.try(func() (*deployer.Plan, error) { return x.Plan(t.Context(), app) })
	t.Logf("a public image with a wrong login: %v", err)
	if l := login(); l == "null" {
		t.Error("no login is stored")
	} else if strings.Contains(l, liveMarker) {
		t.Error("Railway gives the password back")
	}
	// The same again without the password: it stays, and there is nothing to do for it.
	keeps := x.other(func(c *Config) { c.RegistryPass, c.RegistryServer = deployer.Secret{}, "" })
	for _, c := range keeps.plan(app).Changes {
		for _, f := range c.Fields {
			if strings.Contains(f.Path, "registryCredentials") {
				t.Errorf("planned %+v", f)
			}
		}
	}
	app.Image = "mirror.gcr.io/" + whoami
	_, err = keeps.Plan(t.Context(), app)
	wantError(t, err, nil, "needs a password")
	// To another registry without a login: the old one must not go along.
	x.other(func(c *Config) { c.RegistryUser, c.RegistryServer, c.RegistryPass = "", "", deployer.Secret{} }).deploy(app)
	if l := login(); l != "null" {
		t.Errorf("the login for Docker Hub is still stored for mirror.gcr.io: %s", l)
	}
	// And to a third one with a new login.
	app.Image = "public.ecr.aws/nginx/nginx:stable-alpine"
	app.Port, app.HealthPath = 80, "/"
	_, err = x.other(func(c *Config) { c.RegistryServer = "public.ecr.aws" }).try(func() (*deployer.Plan, error) {
		return x.other(func(c *Config) { c.RegistryServer = "public.ecr.aws" }).Plan(t.Context(), app)
	})
	t.Logf("another registry with a login: %v", err)
	if l := login(); l == "null" {
		t.Error("the new login is not stored")
	}
}

func TestLiveLogs(t *testing.T) {
	t.Parallel()
	x := newLive(t, public)
	app := x.echo()
	x.deploy(app)
	ctx, stop := context.WithTimeout(t.Context(), 4*time.Minute)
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
		for {
			select {
			case line, open := <-lines:
				if !open {
					t.Fatalf("the log ended before %q", part)
				}
				if strings.Contains(line.Text, part) {
					return
				}
			case <-time.After(90 * time.Second):
				t.Fatalf("no line with %q", part)
			}
		}
	}
	x.env("first") // the app logs its whole answer, secret included
	seen("NOTE")
	// Following goes on with the next release.
	app.Env["NOTE"], app.Secrets["TOKEN"] = "second", secret(liveMarker+"-2")
	x.deploy(app)
	x.env("second")
	seen("second")
	stop()
	// The past only, and only the last moments of it.
	count := func(since time.Time) (n int) {
		t.Helper()
		for line, err := range x.Logs(t.Context(), x.name, deployer.LogOptions{Since: since}) {
			if err != nil {
				t.Fatal(err)
			}
			if !since.IsZero() && line.Time.Before(since.Add(-time.Second)) {
				t.Errorf("a line from %s, before %s", line.Time, since)
			}
			x.record(line)
			n++
		}
		return n
	}
	if all, none := count(time.Time{}), count(time.Now().Add(time.Hour)); all == 0 || none != 0 {
		t.Errorf("%d lines in all, %d from the future", all, none)
	}
}

func TestLiveCompetition(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	// Two people make the first deploy at once: one service, and nobody sees both succeed on the same plan.
	app := x.whoami()
	one, two := x.plan(app), x.other().plan(app)
	errs := make(chan error, 2)
	for _, p := range []*deployer.Plan{one, two} {
		go func() { errs <- p.Apply(t.Context(), nil) }()
	}
	a, b := <-errs, <-errs
	t.Logf("at once: %v; %v", a, b)
	if a == nil && b == nil {
		t.Error("both applied")
	}
	for _, err := range []error{a, b} {
		if err != nil && !errors.Is(err, deployer.ErrStale) {
			t.Errorf("got %v", err)
		}
	}
	x.deploy(app)
	// A plan from before somebody else's deploy.
	old := x.plan(x.whoami(func(a *deployer.App) { a.Env["WHOAMI_NAME"] = "mine" }))
	app.Env["WHOAMI_NAME"] = "theirs"
	x.other().deploy(app)
	wantError(t, x.apply(old), deployer.ErrStale)
	x.settled(app)
	if err := old.Apply(t.Context(), nil); !errors.Is(err, deployer.ErrPlanUsed) {
		t.Errorf("the second use of a plan: %v", err)
	}
}

func TestLiveCancel(t *testing.T) {
	t.Parallel()
	x := newLive(t)
	app := x.whoami()
	_, err := x.try(func() (*deployer.Plan, error) {
		p, err := x.Plan(t.Context(), app)
		if err != nil {
			return nil, err
		}
		return deployer.NewPlan(p.Changes, p.Warnings, func(_ context.Context, emit func(deployer.Event)) error {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			return p.Apply(ctx, func(e deployer.Event) {
				emit(e)
				if e.Done {
					cancel()
				}
			})
		}), nil
	})
	wantError(t, err, context.Canceled)
	// The next deploy finishes what is left.
	x.deploy(app)
	if s := x.status(); s.State != deployer.Running || s.Ready != 1 {
		t.Errorf("status is %+v", s)
	}
}

func TestLiveAccess(t *testing.T) {
	t.Parallel()
	cfg := liveConfig(t)
	for name, test := range map[string]struct {
		edit func(*Config)
		want string
	}{
		"token":       {func(c *Config) { c.Token = secret("rlwy_proj_" + liveMarker) }, ""},
		"kind":        {func(c *Config) { c.ProjectToken = false }, ""},
		"environment": {func(c *Config) { c.Environment = "staging" }, `not "staging"`},
		"project":     {func(c *Config) { c.Project = "00000000-0000-0000-0000-000000000000" }, "another project"},
	} {
		t.Run(name, func(t *testing.T) {
			c := cfg
			test.edit(&c)
			target, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			_, err = target.Status(t.Context(), "nsd-live-none")
			t.Logf("%s: %v", name, err)
			wantError(t, err, nil, test.want)
			if strings.Contains(err.Error(), liveMarker) {
				t.Error("the token is in the error")
			}
		})
	}
}

// TestLiveStaged runs alone, because what waits in the dashboard stops every deploy to the environment.
func TestLiveStaged(t *testing.T) {
	x := newLive(t)
	app := x.whoami()
	x.deploy(app)
	l, err := x.read(t.Context(), x.name)
	if err != nil {
		t.Fatal(err)
	}
	fresh := x.plan(x.whoami(func(a *deployer.App) { a.Env["WHOAMI_NAME"] = "late" }))
	stage := `mutation Stage($environment: String!, $input: EnvironmentConfig!) { environmentStageChanges(environmentId: $environment, input: $input, merge: false) { id } }`
	x.raw(stage, map[string]any{"environment": l.env, "input": map[string]any{"services": map[string]any{l.id: map[string]any{"variables": map[string]any{"STAGED": map[string]any{"value": "by hand"}}}}}}, new(any))
	t.Cleanup(func() {
		if err := x.api.do(context.WithoutCancel(t.Context()), operation{name: "Stage", write: true, query: stage}, map[string]any{"environment": l.env, "input": map[string]any{}}, new(any)); err != nil {
			t.Errorf("the staged change is left behind: %v", err)
		}
	})
	wantError(t, x.apply(fresh), deployer.ErrStale)
	_, err = x.Plan(t.Context(), x.whoami(func(a *deployer.App) { a.Env["WHOAMI_NAME"] = "later" }))
	t.Logf("with changes waiting: %v", err)
	wantError(t, err, nil, "dashboard")
	if p := x.plan(app); !p.Empty() || !warned(p, "waiting to be deployed") {
		t.Errorf("an unchanged app: %+v, %q", p.Changes, p.Warnings)
	}
	if vars := x.config()["variables"].(map[string]any); vars["STAGED"] != nil {
		t.Error("the staged change was deployed")
	}
}
