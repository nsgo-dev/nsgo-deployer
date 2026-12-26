package railway

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

const digest = "@sha256:0123456789012345678901234567890123456789012345678901234567890123"

func secret(v string) deployer.Secret { return deployer.NewSecret(v) }

// webApp is an app that uses everything.
func webApp() deployer.App {
	return deployer.App{
		Name: "web", Image: "ghcr.io/acme/web" + digest, Port: 8080, HealthPath: "/healthz", Replicas: new(2),
		Env:     map[string]string{"MODE": "live"},
		Secrets: map[string]deployer.Secret{"API_KEY": secret("key-1-MARKER")},
	}
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// single is webApp with one replica. The first deploy with more makes two deployments.
func single() deployer.App {
	app := webApp()
	app.Replicas = new(1)
	return app
}

func plan(t *testing.T, target *Target, app deployer.App) *deployer.Plan {
	t.Helper()
	p, err := target.Plan(testContext(t), app)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func apply(t *testing.T, p *deployer.Plan) []deployer.Event {
	t.Helper()
	var events []deployer.Event
	if err := p.Apply(testContext(t), func(e deployer.Event) { events = append(events, e) }); err != nil {
		t.Fatal(err)
	}
	for i := range p.Changes {
		if !slices.ContainsFunc(events, func(e deployer.Event) bool { return e.Done && e.Change == i }) {
			t.Errorf("no event says that %s is done", p.Changes[i].Resource)
		}
	}
	return events
}

func deploy(t *testing.T, target *Target, app deployer.App) {
	t.Helper()
	apply(t, plan(t, target, app))
}

// wantFields compares a plan's fields, written as "resource path: old -> new".
func wantFields(t *testing.T, p *deployer.Plan, want ...string) {
	t.Helper()
	got := []string{}
	for _, c := range p.Changes {
		for _, f := range c.Fields {
			got = append(got, string(c.Action)+" "+c.Resource+" "+f.Path+": "+f.Old+" -> "+f.New)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("planned\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func wantEmpty(t *testing.T, target *Target, app deployer.App) *deployer.Plan {
	t.Helper()
	p := plan(t, target, app)
	wantFields(t, p)
	if !p.Empty() {
		t.Errorf("the plan has changes: %v", p.Changes)
	}
	return p
}

func warned(p *deployer.Plan, part string) bool {
	return slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, part) })
}

func wantError(t *testing.T, err, is error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	if is != nil && !errors.Is(err, is) {
		t.Errorf("%v\nis not %v", err, is)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%v\ndoes not contain %q", err, part)
		}
	}
}

func TestFirstDeploy(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target(func(c *Config) {
		c.Public, c.Region, c.RegistryServer, c.RegistryUser, c.RegistryPass = true, "us-east4", "ghcr.io", "acme", secret("pass-MARKER")
	})
	p := plan(t, target, webApp())
	wantFields(t, p,
		"create Service/web source.image:  -> "+webApp().Image,
		"create Service/web deploy.healthcheckPath:  -> /healthz",
		"create Service/web deploy.region:  -> us-east4",
		"create Service/web deploy.replicas:  -> 2",
		"create Service/web deploy.registryCredentials:  -> [secret]",
		"create Service/web variables.MODE:  -> live",
		"create Service/web variables.PORT:  -> 8080",
		"create Service/web variables.API_KEY:  -> [secret]",
		"create Service/web owner:  -> nsgo-deployer.web",
		"create Domain/web targetPort:  -> 8080",
	)
	if !warned(p, "refuses a railway.ts") {
		t.Errorf("no warning about whole-project management in %q", p.Warnings)
	}
	if w := f.writes(); w != nil {
		t.Fatalf("Plan sent %v", w)
	}
	events := apply(t, p)
	if !slices.ContainsFunc(events, func(e deployer.Event) bool {
		return strings.Contains(e.Message, "https://web-production.up.railway.app")
	}) {
		t.Errorf("no event has the address: %v", events)
	}
	if w := f.writes(); !slices.Equal(w, []string{"ApplyChangeSet", "CreateDomain"}) {
		t.Errorf("Apply sent %v", w)
	}
	sent := f.applied()
	if sent["etag"] != "etag-1" {
		t.Errorf("applied against %v", sent["etag"])
	}
	if m := sent["message"]; m != "Deploy web: "+webApp().Image+" (nsgo-deployer/1 app=web created env=MODE,PORT secrets=API_KEY ports=8080 previous=)" {
		t.Errorf("message is %q", m)
	}
	if got := f.variable("web", "API_KEY"); got != "key-1-MARKER" {
		t.Errorf("API_KEY is %v", got)
	}
	unlock := f.lock()
	if got := f.envs[prod].partials["service.web"]; got != "nsgo-deployer.web" {
		t.Errorf("the owner is %q", got)
	}
	unlock()

	again := wantEmpty(t, target, webApp())
	if warned(again, "railway.ts") {
		t.Error("the ownership warning is repeated")
	}
	apply(t, again)
	if n := len(f.writes()); n != 2 {
		t.Errorf("an empty plan wrote something: %v", f.writes())
	}
}

func TestTagWarning(t *testing.T) {
	t.Parallel()
	target := newFake(t).target()
	if p := plan(t, target, deployer.App{Name: "web", Image: "nginx:1"}); !warned(p, "is a tag") {
		t.Errorf("no warning in %q", p.Warnings)
	}
	if p := plan(t, target, deployer.App{Name: "web", Image: "nginx" + digest}); warned(p, "is a tag") {
		t.Errorf("a digest is warned about in %q", p.Warnings)
	}
}

func TestOneVariableWithoutHoldingSecrets(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())

	app := webApp()
	app.Secrets["API_KEY"] = deployer.Secret{}
	wantEmpty(t, target, app)
	app.Env["MODE"] = "test"
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web variables.MODE: live -> test")
	apply(t, p)
	changes := f.applied()["input"].(map[string]any)["changes"].([]any)
	if len(changes) != 1 || changes[0].(map[string]any)["variable"] != "MODE" {
		t.Errorf("sent %v", changes)
	}
	if got := f.variable("web", "API_KEY"); got != "key-1-MARKER" {
		t.Errorf("API_KEY became %v", got)
	}
	wantEmpty(t, target, app)
}

func TestSecrets(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	app := webApp()
	app.Secrets["DB"], app.Secrets["CACHE"] = deployer.Secret{}, deployer.Secret{}
	_, err := target.Plan(testContext(t), app)
	wantError(t, err, nil, "CACHE, DB")

	app = webApp()
	deploy(t, target, app)
	app.Secrets["API_KEY"] = secret("key-2-MARKER")
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web variables.API_KEY: [secret] -> [secret]")
	apply(t, p)
	if got := f.variable("web", "API_KEY"); got != "key-2-MARKER" {
		t.Errorf("API_KEY is %v", got)
	}

	app.Secrets["REF"] = secret("${{db.URL}}")
	if p := plan(t, target, app); !warned(p, "REF contains ${{") {
		t.Errorf("no warning about a reference in %q", p.Warnings)
	}
}

func TestSealedVariable(t *testing.T) {
	t.Parallel()
	for _, keeps := range []bool{false, true} {
		f := newFake(t)
		f.previewKeeps = keeps
		target := f.target()
		deploy(t, target, webApp())
		unlock := f.lock()
		_, svc := f.find("web")
		svc["variables"].(map[string]any)["API_KEY"].(map[string]any)["isSealed"] = true
		unlock()

		app := webApp()
		app.Secrets["API_KEY"] = deployer.Secret{}
		wantEmpty(t, target, app)

		// The same value, which only Railway can compare.
		if p := plan(t, target, webApp()); p.Empty() == keeps || warned(p, "does not show the value of API_KEY") != keeps {
			t.Errorf("with a preview that keeps the change (%t): %v %q", keeps, p.Changes, p.Warnings)
		}
		app.Secrets["API_KEY"] = secret("key-2-MARKER")
		p := plan(t, target, app)
		wantFields(t, p, "update Service/web variables.API_KEY: [secret] -> [secret]")
		apply(t, p)
		if got := f.variable("web", "API_KEY"); got != "key-2-MARKER" {
			t.Errorf("API_KEY is %v", got)
		}
	}
}

func TestRegistryPassword(t *testing.T) {
	t.Parallel()
	for _, keeps := range []bool{false, true} {
		f := newFake(t)
		f.previewKeeps = keeps
		with := func(user, pass string) *Target {
			return f.target(func(c *Config) {
				if c.RegistryUser = user; pass != "" {
					c.RegistryServer, c.RegistryPass = "ghcr.io", secret(pass)
				}
			})
		}
		_, err := with("acme", "").Plan(testContext(t), webApp())
		wantError(t, err, nil, "registry user acme needs its password")
		deploy(t, with("acme", "pass-1-MARKER"), webApp())
		wantEmpty(t, with("acme", ""), webApp())
		if p := plan(t, with("acme", "pass-1-MARKER"), webApp()); p.Empty() == keeps {
			t.Errorf("with a preview that keeps the change (%t): %v", keeps, p.Changes)
		}
		p := plan(t, with("acme", "pass-2-MARKER"), webApp())
		wantFields(t, p, "update Service/web deploy.registryCredentials: [secret] -> [secret]")
		apply(t, p)
		_, err = with("someone", "").Plan(testContext(t), webApp())
		wantError(t, err, nil, "registry user someone needs its password")
	}
}

func TestVariablesOfOthers(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	app := webApp()
	app.Secrets["OLD"] = secret("old-MARKER")
	deploy(t, target, app)
	unlock := f.lock()
	_, svc := f.find("web")
	vars := svc["variables"].(map[string]any)
	vars["THEIRS"] = map[string]any{"value": "theirs-MARKER"}
	unlock()

	// A name leaves the app: only what we set is deleted.
	delete(app.Secrets, "OLD")
	delete(app.Env, "MODE")
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web variables.MODE: [secret] -> ", "update Service/web variables.OLD: [secret] -> ")
	if !warned(p, "no record of this library setting them: THEIRS") {
		t.Errorf("no warning in %q", p.Warnings)
	}
	apply(t, p)
	if f.variable("web", "THEIRS") != "theirs-MARKER" || f.variable("web", "OLD") != nil {
		t.Error("the wrong variable was deleted")
	}

	// A name moves from secret to plain: the old value is still a secret.
	app.Env["THEIRS"], app.Env["API_KEY"] = "mine", "plain"
	delete(app.Secrets, "API_KEY")
	wantFields(t, plan(t, target, app),
		"update Service/web variables.API_KEY: [secret] -> plain",
		"update Service/web variables.THEIRS: [secret] -> mine")
}

// TestEmptyVariable sets variables to nothing, which is not the same as deleting them.
func TestEmptyVariable(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	app := webApp()
	app.Env = map[string]string{"MODE": "", "NEW": ""}
	wantFields(t, plan(t, target, app), `update Service/web variables.MODE: live -> ""`, `update Service/web variables.NEW:  -> ""`)
}

// TestVariableSetAgainByOthers has someone set a variable that we set once, after we deleted it or in place of our value. From then on it is theirs.
func TestVariableSetAgainByOthers(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	set := func(name string) {
		defer f.lock()()
		env := f.envs[prod]
		id, svc := f.find("web")
		theirs := map[string]any{name: map[string]any{"value": "theirs-MARKER"}}
		merge(svc["variables"].(map[string]any), theirs)
		env.etag++
		env.patches = append(env.patches, map[string]any{"id": f.next("patch"), "status": "COMMITTED", "message": "", "createdAt": f.tick(), "appliedAt": f.tick(), "patch": map[string]any{"services": map[string]any{id: map[string]any{"variables": theirs}}}})
	}
	app := single()
	app.Secrets["DEBUG_KEY"], app.Secrets["REPLACED"] = secret("debug-MARKER"), secret("replaced-MARKER")
	deploy(t, target, app)
	first := f.newest().id
	delete(app.Secrets, "DEBUG_KEY")
	app.Image = "ghcr.io/acme/web:v2"
	deploy(t, target, app)
	if f.variable("web", "DEBUG_KEY") != nil {
		t.Fatal("DEBUG_KEY was not deleted")
	}

	set("DEBUG_KEY")
	set("REPLACED")
	delete(app.Secrets, "REPLACED")
	left := func() {
		t.Helper()
		if p := wantEmpty(t, target, app); !warned(p, "no record of this library setting them: DEBUG_KEY, REPLACED") {
			t.Errorf("no warning in %q", p.Warnings)
		}
	}
	left()

	// The records of a rollback and of the next deploy do not claim them either.
	p, err := target.PlanRollback(testContext(t), "web", first)
	if err != nil {
		t.Fatal(err)
	}
	apply(t, p)
	app.Image = webApp().Image
	left()
	app.Env["MODE"] = "test"
	deploy(t, target, app)
	left()
	if f.variable("web", "DEBUG_KEY") != "theirs-MARKER" || f.variable("web", "REPLACED") != "theirs-MARKER" {
		t.Error("someone else's variable was deleted")
	}
}

func TestUnreadableHistoryDeletesNothing(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	f.refuse["Patches"] = "Not Authorized"
	app := webApp()
	delete(app.Env, "MODE")
	if p := wantEmpty(t, target, app); !warned(p, "history could not be read back") {
		t.Errorf("no warning in %q", p.Warnings)
	}
	app.Env = map[string]string{"MODE": "test"}
	wantFields(t, plan(t, target, app), "update Service/web variables.MODE: [secret] -> test")
}

func TestPartlyApplied(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	app := webApp()
	app.Env = map[string]string{"A": "1", "B": "2"} // MODE goes
	p := plan(t, target, app)
	f.applyLimit = 1
	err := p.Apply(testContext(t), nil)
	wantError(t, err, nil, "partially_applied", "volume quota reached", "variables.B failed")
	if failed, _ := errors.AsType[*deployer.ApplyError](err); len(failed.Done) != 0 {
		t.Errorf("a partly applied change set counts as done: %v", failed.Done)
	}
	rest := plan(t, target, app)
	wantFields(t, rest, "update Service/web variables.B:  -> 2", "update Service/web variables.MODE: [secret] -> ")
	apply(t, rest)
	wantEmpty(t, target, app)
}

func TestLostAnswer(t *testing.T) {
	t.Parallel()
	for _, claimed := range []bool{true, false} {
		f := newFake(t)
		f.noClaim = !claimed
		target := f.target()
		f.lose["ApplyChangeSet"] = 1
		err := plan(t, target, webApp()).Apply(testContext(t), nil)
		wantError(t, err, nil, "a new plan shows whether it did")
		if n := f.count("ApplyChangeSet"); n != 1 {
			t.Errorf("the change set was sent %d times", n)
		}
		f.noClaim = false
		p := plan(t, target, webApp())
		scale := "update Service/web deploy.replicas: 1 -> 2" // what a first deploy does second
		if claimed {
			wantFields(t, p, scale)
		} else {
			// Railway created the service and stopped before it recorded the owner. The history shows that it was us.
			wantFields(t, p, scale, "update Service/web owner:  -> nsgo-deployer.web")
		}
		apply(t, p)
		wantEmpty(t, target, webApp())
	}
}

// TestLostOwner checks an app whose owner Railway forgot because somebody deployed something else at the same moment, seen in December 2026. It stays ours, but a new service of the same name is not.
func TestLostOwner(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	app := webApp()
	deploy(t, target, app)
	app.Env["MODE"] = "new"
	deploy(t, target, app)
	forget := func() { defer f.lock()(); delete(f.envs[prod].partials, "service.web"); f.envs[prod].etag++ }
	for range 2 { // the second time the newest change set is the one that only claimed the app again
		forget()
		if s, err := target.Status(testContext(t), "web"); err != nil || s.State != deployer.Running {
			t.Errorf("status is %+v, %v", s, err)
		}
		p := plan(t, target, app)
		wantFields(t, p, "update Service/web owner:  -> nsgo-deployer.web")
		apply(t, p)
		wantEmpty(t, target, app)
	}
	forget()
	unlock := f.lock()
	services := f.envs[prod].config["services"].(map[string]any)
	id, svc := f.find("web")
	delete(services, id)
	delete(f.services, id)
	services["svc-new"], f.services["svc-new"] = svc, "web"
	unlock()
	_, err := target.Plan(testContext(t), app)
	wantError(t, err, deployer.ErrNotOwned)
}

func TestTokenThatMayNotReadPatches(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.refuse["Patch"], f.refuse["Patches"] = "Not Authorized", "Not Authorized"
	events := apply(t, plan(t, f.target(), webApp()))
	if !slices.ContainsFunc(events, func(e deployer.Event) bool { return strings.Contains(e.Message, "could not check") }) {
		t.Errorf("nothing says that a check is missing: %v", events)
	}
}

func TestRequestThatNeverArrived(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	p := plan(t, target, webApp())
	f.srv.CloseClientConnections()
	f.refuse["ApplyChangeSet"] = "Problem processing request"
	wantError(t, p.Apply(testContext(t), nil), nil, "Problem processing request", "trace trace-1")
	f.refuse = map[string]string{}
	deploy(t, target, webApp())
	wantEmpty(t, target, webApp())
}

// TestOvertaken is what one of two deploys sees that Railway got at the same moment: an answer that says nothing, and the other one's change only when it is done.
func TestOvertaken(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	p := plan(t, target, webApp())
	unlock := f.lock()
	f.refuse["ApplyChangeSet"] = "Problem processing request"
	f.before["Guard"] = func(*fakeEnv) { // before the change set
		f.before["Guard"] = func(*fakeEnv) { // after it
			f.before["Guard"] = func(env *fakeEnv) { env.etag++ }
		}
	}
	unlock()
	wantError(t, p.Apply(testContext(t), nil), deployer.ErrStale)
}

func TestStale(t *testing.T) {
	t.Parallel()
	change := func(env *fakeEnv) { env.etag++ }
	for name, breakIt := range map[string]func(*fake){
		"between plan and apply": func(f *fake) { defer f.lock()(); change(f.envs[prod]) },
		"at the last moment":     func(f *fake) { defer f.lock()(); f.before["ApplyChangeSet"] = change },
	} {
		f := newFake(t)
		target := f.target()
		p := plan(t, target, webApp())
		breakIt(f)
		wantError(t, p.Apply(testContext(t), nil), deployer.ErrStale)
		if _, svc := f.find("web"); svc != nil {
			t.Errorf("%s: the service was created", name)
		}
		deploy(t, target, webApp())
	}
}

func TestTwoDeploysAtOnce(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	one, two := plan(t, f.target(), webApp()), plan(t, f.target(), webApp())
	apply(t, one)
	wantError(t, two.Apply(testContext(t), nil), deployer.ErrStale)
	if n := f.count("ApplyChangeSet"); n != 2 { // to create the service and to scale it
		t.Errorf("%d change sets were sent", n)
	}
}

func TestServiceOfSomeoneElse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		owner string
		adopt bool
		ok    bool
	}{{"", false, false}, {"", true, true}, {"*", false, false}, {"*", true, false}, {"team-a", true, false}} {
		f := newFake(t)
		unlock := f.lock()
		f.services["svc-web"] = "web"
		f.envs[prod].config["services"].(map[string]any)["svc-web"] = map[string]any{
			"source":    map[string]any{"image": "theirs:1"},
			"deploy":    map[string]any{"multiRegionConfig": map[string]any{"us-west2": map[string]any{"numReplicas": 1}}},
			"variables": map[string]any{"MODE": map[string]any{"value": "their-MARKER"}},
		}
		if test.owner != "" {
			f.envs[prod].partials["service.web"] = test.owner
		}
		unlock()
		target := f.target(func(c *Config) { c.Adopt = test.adopt })
		p, err := target.Plan(testContext(t), webApp())
		if !test.ok {
			wantError(t, err, deployer.ErrNotOwned, "web")
			_, err = target.PlanDestroy(testContext(t), "web")
			wantError(t, err, deployer.ErrNotOwned)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		// Adopting is not a way to destroy what was never ours.
		_, err = target.PlanDestroy(testContext(t), "web")
		wantError(t, err, deployer.ErrNotOwned)
		if fields := asJSON(p.Changes); strings.Contains(fields, "MARKER") || !strings.Contains(fields, "nsgo-deployer.web") {
			t.Errorf("planned %s", fields)
		}
		apply(t, p)
		wantEmpty(t, f.target(), webApp())
	}
}

// TestAdoptARepository takes over a service that is built from source and has domains.
func TestAdoptARepository(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	unlock := f.lock()
	f.services["svc-web"] = "web"
	f.envs[prod].config["services"].(map[string]any)["svc-web"] = map[string]any{
		"source":    map[string]any{"repo": "acme/web"},
		"deploy":    map[string]any{"healthcheckPath": "/up", "multiRegionConfig": map[string]any{"us-west2": map[string]any{"numReplicas": 2}}},
		"variables": map[string]any{},
	}
	f.envs[prod].domains["svc-web"] = []map[string]any{{"id": "dom-1", "domain": "web.up.railway.app", "targetPort": 3000}, {"id": "dom-2", "domain": "admin.up.railway.app", "targetPort": 9000}}
	f.envs[prod].domains["custom"] = []map[string]any{{"domain": "www.example.com"}}
	unlock()
	_, err := f.target().Plan(testContext(t), webApp())
	wantError(t, err, deployer.ErrAdoptable)

	target := f.target(func(c *Config) { c.Adopt, c.Public = true, true })
	p := plan(t, target, webApp())
	fields := asJSON(p.Changes)
	for _, want := range []string{"repository acme/web", `"/up"`} {
		if !strings.Contains(fields, want) {
			t.Errorf("the changes do not name %s: %s", want, fields)
		}
	}
	for _, want := range []string{"will be taken over", "a push to the repository no longer deploys it", "keep the port they point to: admin.up.railway.app (9000), www.example.com"} {
		if !warned(p, want) {
			t.Errorf("no warning has %q: %q", want, p.Warnings)
		}
	}
	apply(t, p)
	if p := wantEmpty(t, f.target(func(c *Config) { c.Public = true }), webApp()); warned(p, "taken over") {
		t.Errorf("the service is ours now, but the plan warns %q", p.Warnings)
	}
}

func TestRenamedService(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	unlock := f.lock()
	id, _ := f.find("web")
	f.services[id] = "site"
	f.envs[prod].partials = map[string]string{"service.site": "nsgo-deployer.web"}
	unlock()
	_, err := target.Plan(testContext(t), webApp())
	wantError(t, err, nil, "service.web was renamed to service.site")
}

func stage(env *fakeEnv) {
	env.staged = map[string]any{"services": map[string]any{"svc-other": map[string]any{"variables": map[string]any{"OTHER": map[string]any{"value": "half-done"}}}}}
}

func TestStagedChanges(t *testing.T) {
	t.Parallel()
	other := func(f *fake) any {
		defer f.lock()()
		return f.envs[prod].service("svc-other")["variables"].(map[string]any)["OTHER"].(map[string]any)["value"]
	}
	t.Run("when planning", func(t *testing.T) {
		t.Parallel()
		f := newFake(t)
		target := f.target()
		stage(f.envs[prod])
		_, err := target.Plan(testContext(t), webApp())
		wantError(t, err, nil, "waiting to be deployed in environment production")
	})
	t.Run("after planning", func(t *testing.T) {
		t.Parallel()
		// Undecided: whether staging moves the etag. Here it does not, so only looking at the staged changes finds them.
		f := newFake(t)
		target := f.target()
		p := plan(t, target, webApp())
		stage(f.envs[prod])
		wantError(t, p.Apply(testContext(t), nil), deployer.ErrStale, "waiting to be deployed")
		if w := f.writes(); w != nil {
			t.Errorf("sent %v", w)
		}
		if got := other(f); got != "other" {
			t.Errorf("someone's staged change was deployed: %v", got)
		}
	})
	t.Run("nothing to do", func(t *testing.T) {
		t.Parallel()
		f := newFake(t)
		target := f.target()
		deploy(t, target, webApp())
		unlock := f.lock()
		stage(f.envs[prod])
		unlock()
		p := wantEmpty(t, target, webApp())
		if !warned(p, "waiting to be deployed") {
			t.Errorf("no warning in %q", p.Warnings)
		}
		apply(t, p)
		_, err := target.PlanDestroy(testContext(t), "web")
		wantError(t, err, nil, "waiting to be deployed")
		if got := other(f); got != "other" {
			t.Errorf("someone's staged change was deployed: %v", got)
		}
	})
	t.Run("at the last moment", func(t *testing.T) {
		t.Parallel()
		// The one gap Railway leaves: this cannot be prevented, so it must be reported.
		f := newFake(t)
		target := f.target()
		p := plan(t, target, webApp())
		f.before["ApplyChangeSet"] = stage
		wantError(t, p.Apply(testContext(t), nil), nil, "deployed together with web", "service svc-other")
	})
	t.Run("ours", func(t *testing.T) {
		t.Parallel()
		f := newFake(t)
		f.applyStatus = "staged"
		wantError(t, plan(t, f.target(), webApp()).Apply(testContext(t), nil), nil, "staged the change set instead of deploying it")
		if w := f.writes(); !slices.Equal(w, []string{"ApplyChangeSet"}) {
			t.Errorf("sent %v", w)
		}
	})
}

// TestEveryWriteNamesOneEnvironment reads the requests themselves, so a new one cannot slip past the fake.
func TestEveryWriteNamesOneEnvironment(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("api.go")
	if err != nil {
		t.Fatal(err)
	}
	var fields []string
	for _, m := range regexp.MustCompile("(?s)operation\\{name: \"\\w+\",( write: true,)? query: `mutation \\w+\\(([^)]*)\\) \\{\\s+(\\w+)\\(([^)]*)").FindAllStringSubmatch(string(source), -1) {
		write, params, field, args := m[1] != "", m[2], m[3], m[4]
		fields = append(fields, field)
		// A deployment belongs to one environment, and its ID is all that this one takes.
		if field != "deploymentCancel" && (!strings.Contains(params, "$environment: String!") || !strings.Contains(args, "environmentId: $environment")) {
			t.Errorf("%s does not have to name an environment", field)
		}
		if write == (field == "environmentPreviewChangeSet") {
			t.Errorf("%s: write is %t", field, write)
		}
	}
	slices.Sort(fields)
	want := []string{"deploymentCancel", "environmentApplyChangeSet", "environmentIacPartialRelease", "environmentPreviewChangeSet", "serviceDelete", "serviceDomainCreate", "serviceDomainUpdate", "serviceInstanceDeployV2"}
	if !slices.Equal(fields, want) || strings.Count(string(source), "`mutation ") != len(want) {
		t.Errorf("the mutations are %v", fields)
	}
}

func TestServiceInAnotherEnvironment(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	unlock := f.lock()
	f.services["svc-web"] = "web"
	f.envs[staging].config["services"].(map[string]any)["svc-web"] = map[string]any{"source": map[string]any{"image": "web:staging"}}
	before := f.envs[staging].dump()
	unlock()
	f.allowStaging = true // set up above; compared here instead

	p := plan(t, target, webApp())
	if !warned(p, "in another environment") {
		t.Errorf("no warning in %q", p.Warnings)
	}
	apply(t, p)
	destroy, err := target.PlanDestroy(testContext(t), "web")
	if err != nil {
		t.Fatal(err)
	}
	apply(t, destroy)
	defer f.lock()()
	if after := f.envs[staging].dump(); after != before {
		t.Errorf("staging changed\n from %s\n to   %s", before, after)
	}
}

func TestNewServiceEverywhereIsReported(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.leaky, f.allowStaging = true, true
	wantError(t, plan(t, f.target(), webApp()).Apply(testContext(t), nil), nil, "also created service web in environment env-staging")
}

func TestReplicas(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	target.api.unit = 10 * time.Millisecond // a busy machine takes longer for the requests than the usual unit leaves for them
	app := webApp()
	app.Replicas = new(0)
	_, err := target.Plan(testContext(t), app)
	wantError(t, err, errors.ErrUnsupported, "at least one replica")
	if len(f.requests) != 0 {
		t.Error("asked Railway about something it cannot do")
	}
	app.Replicas = nil
	deploy(t, target, app)

	app.Replicas = new(3)
	f.slowReplicas = 4
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web deploy.replicas: 1 -> 3")
	apply(t, p)
	s, err := target.Status(testContext(t), "web")
	if err != nil || s.Ready != 3 || s.Wanted != 3 {
		t.Errorf("Apply returned at %+v, %v", s, err)
	}
	if n := len(f.envs[prod].deployments); n != 1 {
		t.Errorf("scaling made %d deployments", n)
	}
	app.Replicas = nil
	wantEmpty(t, target, app)
}

func TestRegions(t *testing.T) {
	t.Parallel()
	regions := func(f *fake) string {
		defer f.lock()()
		_, svc := f.find("web")
		return asJSON(svc["deploy"].(map[string]any)["multiRegionConfig"])
	}
	in := func(f *fake, region string) *Target { return f.target(func(c *Config) { c.Region = region }) }
	f := newFake(t)
	app := webApp()
	deploy(t, f.target(), app)
	p := plan(t, in(f, "europe-west4"), app)
	wantFields(t, p, "update Service/web deploy.region: us-west2 -> europe-west4")
	apply(t, p)
	if got := regions(f); got != `{"europe-west4":{"numReplicas":2}}` {
		t.Errorf("runs in %s", got)
	}
	setRegions := func(m map[string]any) {
		defer f.lock()()
		_, svc := f.find("web")
		svc["deploy"].(map[string]any)["multiRegionConfig"] = m
	}
	setRegions(map[string]any{"europe-west4-drams3a": map[string]any{"numReplicas": 2}})
	wantEmpty(t, in(f, "europe-west4"), app)
	wantEmpty(t, f.target(), app)

	setRegions(map[string]any{"europe-west4-drams3a": map[string]any{"numReplicas": 1}, "us-west2": map[string]any{"numReplicas": 1}})
	wantEmpty(t, f.target(), app) // two in total, as asked
	app.Replicas = new(3)
	_, err := f.target().Plan(testContext(t), app)
	wantError(t, err, errors.ErrUnsupported, "runs in 2 regions")
	deploy(t, in(f, "europe-west4"), app)
	if got := regions(f); got != `{"europe-west4-drams3a":{"numReplicas":3}}` {
		t.Errorf("runs in %s", got)
	}
}

func TestHealthPath(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	app := webApp()
	app.HealthPath = ""
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web deploy.healthcheckPath: /healthz -> ")
	apply(t, p)
	wantEmpty(t, target, app)
	unlock := f.lock()
	_, svc := f.find("web")
	svc["deploy"].(map[string]any)["healthcheckType"] = "TCP"
	unlock()
	p = plan(t, target, webApp())
	wantFields(t, p, "update Service/web deploy.healthcheckPath:  -> /healthz", "update Service/web deploy.healthcheckType: TCP -> HTTP")
}

func TestFailingDeployment(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	first := f.newest().id

	f.script = []string{"INITIALIZING", "DEPLOYING", "FAILED"}
	app := webApp()
	app.Env["MODE"] = "broken"
	err := plan(t, target, app).Apply(testContext(t), nil)
	wantError(t, err, deployer.ErrUnhealthy, "failed", "never answered", "healthcheck: Healthcheck failed after 5 attempts", "panic: no database")
	if failed, _ := errors.AsType[*deployer.ApplyError](err); len(failed.Done) != 1 {
		t.Errorf("done: %v", failed.Done)
	}
	s, err := target.Status(testContext(t), "web")
	if err != nil || s.State != deployer.Failing || !s.NewerFailed || s.Release != first || s.Ready != 2 || !strings.Contains(strings.Join(s.Problems, "\n"), "never answered") {
		t.Errorf("status is %+v, %v", s, err)
	}

	// The configuration is what was asked for, so all that is left is to try again.
	f.script = []string{"DEPLOYING", "SUCCESS"}
	p := plan(t, target, app)
	wantFields(t, p, "create Deployment/web status: FAILED -> SUCCESS")
	apply(t, p)
	wantEmpty(t, target, app)
	if s, err := target.Status(testContext(t), "web"); err != nil || s.State != deployer.Running || s.NewerFailed || s.Release == first {
		t.Errorf("status is %+v, %v", s, err)
	}
}

func TestNoDeploymentStarts(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.noDeployment = true
	target := f.target()
	wantError(t, plan(t, target, webApp()).Apply(testContext(t), nil), deployer.ErrUnhealthy, "started no deployment")
	// It may still come, so the next plan waits for it instead of starting a second one.
	p := wantEmpty(t, target, webApp())
	wantError(t, p.Apply(testContext(t), nil), deployer.ErrUnhealthy, "started no deployment")
	unlock := f.lock()
	long := time.Now().Add(-time.Hour)
	for _, p := range f.envs[prod].patches {
		p["appliedAt"] = long
	}
	unlock()
	p = plan(t, target, webApp())
	wantFields(t, p, "create Deployment/web status: none -> SUCCESS")
	apply(t, p)
}

func TestReplacedWhileWaiting(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{true, false} {
		f := newFake(t)
		f.script = []string{"DEPLOYING"}
		target := f.target()
		p := plan(t, target, single())
		result := make(chan error, 1)
		go func() { result <- p.Apply(testContext(t), nil) }()
		eventually(t, "Apply waits", func() bool { return f.count("WatchDeployment") > 0 })
		unlock := f.lock()
		env := f.envs[prod]
		if changed {
			env.etag++
		}
		f.script = []string{"SUCCESS"}
		f.deploy(env, env.deployments[0].service)
		f.setStatus(env.deployments[0], "REMOVED")
		unlock()
		if err := <-result; changed {
			wantError(t, err, deployer.ErrStale, "was replaced by")
		} else if err != nil {
			t.Error(err)
		}
	}
}

// TestCancelledRequest hides a value that is also in the address of the API, such as the name of Railway's default database. The error that names the address is still a cancelled call.
func TestCancelledRequest(t *testing.T) {
	t.Parallel()
	c := newFake(t).target().api.withSecrets([]string{"railway"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := c.do(ctx, opEnvironments, map[string]any{"project": projectID}, nil)
	wantError(t, err, context.Canceled, "[secret]")
	if strings.Contains(chain(err), "backboard.railway.com") {
		t.Errorf("the value is still in %q", chain(err))
	}
}

func TestCancelWhileWaiting(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.script = []string{"DEPLOYING"}
	target := f.target()
	p := plan(t, target, webApp())
	ctx, cancel := context.WithCancel(testContext(t))
	result := make(chan error, 1)
	go func() { result <- p.Apply(ctx, nil) }()
	eventually(t, "Apply waits", func() bool { return f.count("WatchDeployment") > 0 })
	cancel()
	wantError(t, <-result, context.Canceled)
	eventually(t, "the stream closes", func() bool { return f.streams() == 0 })

	// Attach again.
	unlock := f.lock()
	f.setStatus(f.newest(), "SUCCESS")
	unlock()
	apply(t, wantEmpty(t, target, webApp()))
}

// TestWaitWithoutHelp covers what is undecided about subscriptions, and a network that blocks them.
func TestWaitWithoutHelp(t *testing.T) {
	t.Parallel()
	for _, set := range []func(*fake){func(f *fake) { f.pushNothing = true }, func(f *fake) { f.noStreams = true }, func(f *fake) { f.refuse["WatchDeployment"] = "Internal error" }} {
		f := newFake(t)
		set(f)
		deploy(t, f.target(), webApp())
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target(func(c *Config) { c.Public = true })
	if s, err := target.Status(testContext(t), "web"); err != nil || s.State != deployer.Absent {
		t.Fatalf("status is %+v, %v", s, err)
	}
	deploy(t, target, webApp())
	d := f.newest()
	want := deployer.Status{State: deployer.Running, Release: d.id, Image: webApp().Image, Ready: 2, Wanted: 2, URLs: []string{"https://web-production.up.railway.app"}}
	if s, err := target.Status(testContext(t), "web"); err != nil || asJSON(s) != asJSON(want) {
		t.Errorf("status is %+v, %v", s, err)
	}
	for _, test := range []struct {
		status    string
		instances []fakeInstance
		want      deployer.State
	}{
		{"SLEEPING", nil, deployer.Idle},
		{"REMOVED", nil, deployer.Idle},
		{"BUILDING", nil, deployer.Updating},
		{"INITIALIZING", nil, deployer.Updating},
		{"DEPLOYING", nil, deployer.Updating},
		{"NEEDS_APPROVAL", nil, deployer.Updating},
		{"SUCCESS", []fakeInstance{{"RUNNING", "us-west2"}, {"INITIALIZING", "us-west2"}}, deployer.Updating},
		{"SUCCESS", []fakeInstance{{"RUNNING", "us-west2"}, {"RUNNING", "us-east4"}}, deployer.Updating},
		{"SUCCESS", []fakeInstance{{"RUNNING", "us-west2"}, {"CRASHED", "us-west2"}}, deployer.Failing},
		{"SUCCESS", []fakeInstance{{"CRASHED", "us-west2"}, {"CRASHED", "us-west2"}}, deployer.Failing}, // Railway says this for a moment before it says CRASHED
		{"SUCCESS", []fakeInstance{{"EXITED", "us-west2"}, {"EXITED", "us-west2"}}, deployer.Idle},
		{"CRASHED", nil, deployer.Failing},
	} {
		unlock := f.lock()
		d.status, d.instances = test.status, test.instances
		unlock()
		if s, err := target.Status(testContext(t), "web"); err != nil || s.State != test.want || s.NewerFailed {
			t.Errorf("%s is %+v, %v", test.status, s, err)
		}
	}
}

func TestReleasesAndRollback(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	old := single()
	deploy(t, target, old)
	app := single()
	app.Image = "ghcr.io/acme/web:2"
	app.Env["MODE"] = "new"
	app.Secrets["API_KEY"] = secret("key-2-MARKER")
	deploy(t, target, app)

	releases, err := target.Releases(testContext(t), "web")
	if err != nil || len(releases) != 2 {
		t.Fatalf("releases are %v, %v", releases, err)
	}
	if r := releases[0]; !r.Current || !r.Healthy || r.Image != app.Image || r.NoRollback != "" {
		t.Errorf("the newest is %+v", r)
	}
	// Railway only says that the older one was removed. That it worked is in our own note.
	if r := releases[1]; r.Current || !r.Healthy || r.Image != old.Image {
		t.Errorf("the older is %+v", r)
	}

	p, err := target.PlanRollback(testContext(t), "web", releases[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	wantFields(t, p, "update Service/web source.image: "+app.Image+" -> "+old.Image)
	if !warned(p, "stay as they are today") {
		t.Errorf("no warning in %q", p.Warnings)
	}
	apply(t, p)
	if f.variable("web", "MODE") != "new" || f.variable("web", "API_KEY") != "key-2-MARKER" {
		t.Error("a rollback changed variables")
	}
	// The record of what we set survives the rollback.
	app.Image = old.Image
	delete(app.Env, "MODE")
	wantFields(t, plan(t, target, app), "update Service/web variables.MODE: [secret] -> ")

	for _, id := range []string{"dep-unknown", f.foreignDeployment(prod, "svc-other"), f.foreignDeployment(staging, "svc-other")} {
		_, err := target.PlanRollback(testContext(t), "web", id)
		wantError(t, err, deployer.ErrNoRelease)
	}
	_, err = target.PlanRollback(testContext(t), "api", releases[0].ID)
	wantError(t, err, deployer.ErrNoRelease, "api is not deployed")

	f.noImage = true
	releases, err = target.Releases(testContext(t), "web")
	if err != nil || releases[0].NoRollback == "" {
		t.Errorf("releases are %v, %v", releases, err)
	}
	_, err = target.PlanRollback(testContext(t), "web", releases[1].ID)
	wantError(t, err, deployer.ErrNoRelease, "does not say which image")
	f.noImage = false
	// Scaling starts a new deployment of the same image, and there is no way back from that by changing the image.
	app.Replicas = new(3)
	deploy(t, target, app)
	releases, err = target.Releases(testContext(t), "web")
	if err != nil || !releases[0].Current || releases[0].NoRollback != "" || !strings.Contains(releases[1].NoRollback, "only the image goes back") {
		t.Errorf("releases are %+v, %v", releases, err)
	}
	if s, err := target.Status(testContext(t), "web"); err != nil || s.Image != old.Image {
		t.Errorf("status is %+v, %v", s, err)
	}
}

func (f *fake) foreignDeployment(env, service string) string {
	defer f.lock()()
	f.allowStaging = true
	d := &fakeDeployment{id: f.next("dep"), env: env, service: service, image: "other:1", status: "SUCCESS", created: f.tick()}
	f.envs[env].deployments = append(f.envs[env].deployments, d)
	return d.id
}

func TestDestroy(t *testing.T) {
	t.Parallel()
	for _, keepClaim := range []bool{false, true} {
		f := newFake(t)
		f.keepClaim = keepClaim
		target := f.target()
		if p, err := target.PlanDestroy(testContext(t), "web"); err != nil || !p.Empty() {
			t.Fatalf("planned %v, %v", p, err)
		} else {
			apply(t, p)
		}
		deploy(t, target, webApp())
		unlock := f.lock()
		_, svc := f.find("web")
		svc["variables"].(map[string]any)["THEIRS"] = map[string]any{"value": "x"}
		f.envs[prod].domains["custom"] = []map[string]any{{"domain": "www.example.com"}}
		unlock()
		p, err := target.PlanDestroy(testContext(t), "web")
		if err != nil {
			t.Fatal(err)
		}
		wantFields(t, p, "delete Service/web source.image: "+webApp().Image+" -> ")
		if !warned(p, "www.example.com") || !warned(p, "THEIRS") {
			t.Errorf("warnings are %q", p.Warnings)
		}
		apply(t, p)
		if s, err := target.Status(testContext(t), "web"); err != nil || s.State != deployer.Absent {
			t.Errorf("status is %+v, %v", s, err)
		}
		if n := len(f.envs[prod].partials); n != 0 {
			t.Errorf("still claimed: %v", f.envs[prod].partials)
		}
		if p, err := target.PlanDestroy(testContext(t), "web"); err != nil || !p.Empty() {
			t.Errorf("planned %v, %v", p, err)
		}
	}
}

func TestDestroyInterrupted(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.keepClaim = true
	target := f.target()
	deploy(t, target, webApp())
	destroy := func() *deployer.Plan {
		t.Helper()
		p, err := target.PlanDestroy(testContext(t), "web")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := destroy()
	unlock := f.lock()
	f.envs[prod].etag++
	unlock()
	wantError(t, stale.Apply(testContext(t), nil), deployer.ErrStale)

	f.refuse["ReleaseOwnership"] = "Not Authorized"
	err := destroy().Apply(testContext(t), nil)
	wantError(t, err, nil, "the service is gone", "project admin")
	if failed, _ := errors.AsType[*deployer.ApplyError](err); len(failed.Done) != 1 {
		t.Errorf("done: %v", failed.Done)
	}
	delete(f.refuse, "ReleaseOwnership")
	p := destroy()
	wantFields(t, p, "delete Ownership/web owner: nsgo-deployer.web -> ")
	apply(t, p)

	deploy(t, target, webApp())
	f.lose["DeleteService"] = 1
	wantError(t, destroy().Apply(testContext(t), nil), nil, "a new plan shows whether it did")
	apply(t, destroy())
	if p := destroy(); !p.Empty() {
		t.Errorf("left over: %v", p.Changes)
	}
}

func TestDestroyKeepsVolumes(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	unlock := f.lock()
	_, svc := f.find("web")
	svc["volumeMounts"] = map[string]any{"vol-1": map[string]any{"mountPath": "/data"}}
	unlock()
	_, err := target.PlanDestroy(testContext(t), "web")
	wantError(t, err, nil, "has a volume")
}

func TestConfigFile(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	unlock := f.lock()
	_, svc := f.find("web")
	svc["configFile"] = "railway.toml"
	unlock()
	_, err := target.Plan(testContext(t), webApp())
	wantError(t, err, nil, "railway.toml")
}

func TestDomain(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	public := f.target(func(c *Config) { c.Public = true })
	worker := deployer.App{Name: "web", Image: "nginx" + digest}
	_, err := public.Plan(testContext(t), worker)
	wantError(t, err, nil, "needs a port")
	app := webApp()
	deploy(t, public, app)
	app.Port = 9090
	p := plan(t, public, app)
	wantFields(t, p, "update Service/web variables.PORT: 8080 -> 9090", "update Domain/web-production.up.railway.app targetPort: 8080 -> 9090")
	apply(t, p)
	wantEmpty(t, public, app)
	if p := wantEmpty(t, f.target(), app); !warned(p, "stays public at web-production.up.railway.app") {
		t.Errorf("no warning in %q", p.Warnings)
	}
	if w := f.writes(); !slices.Equal(w, []string{"ApplyChangeSet", "ApplyChangeSet", "CreateDomain", "ApplyChangeSet", "UpdateDomain"}) {
		t.Errorf("sent %v", w)
	}
}

func TestProjectToken(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	with := func(edit func(*Config)) *Target {
		return f.target(func(c *Config) { c.Token, c.ProjectToken = secret(projectTokenVal), true }, edit)
	}
	f.script = []string{"BUILDING"}
	target := with(func(*Config) {})
	p := plan(t, target, webApp())
	result := make(chan error, 1)
	go func() { result <- p.Apply(testContext(t), nil) }()
	// The fake refuses requests and streams without the right header.
	eventually(t, "Apply opens a stream", func() bool { return f.count("WatchDeployment") > 0 })
	unlock := f.lock()
	f.setStatus(f.newest(), "SUCCESS")
	unlock()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	wantEmpty(t, with(func(c *Config) { c.Environment = prod }), webApp())
	if f.count("Environments") != 0 {
		t.Error("the token was not used as a project token")
	}
	_, err := with(func(c *Config) { c.Environment = "staging" }).Plan(testContext(t), webApp())
	wantError(t, err, nil, `is for environment "production", not "staging"`)
	_, err = with(func(c *Config) { c.Project = "proj-2" }).Plan(testContext(t), webApp())
	wantError(t, err, nil, "belongs to another project")
	_, err = f.target(func(c *Config) { c.ProjectToken = true }).Plan(testContext(t), webApp())
	wantError(t, err, nil, "Not Authorized")
}

func TestConfig(t *testing.T) {
	t.Parallel()
	_, err := New(Config{RegistryPass: secret("pass-MARKER")})
	wantError(t, err, nil, "a token", "a project ID", "an environment", "a registry user", "the registry it is for")
	f := newFake(t)
	_, err = f.target(func(c *Config) { c.Environment = "qa" }).Status(testContext(t), "web")
	wantError(t, err, nil, `no environment "qa"`)
	_, err = f.target().Status(testContext(t), "Not a name")
	wantError(t, err, nil, "app name")
}

func TestRateLimit(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	f.throttle["Snapshot"] = []string{"20", "1"}
	f.throttle["ApplyChangeSet"] = []string{"2"}
	start := time.Now()
	deploy(t, target, webApp())
	if took := time.Since(start); took < 23*time.Millisecond {
		t.Errorf("did not wait as long as told: %s", took)
	}
	unlock := f.lock()
	if n := len(f.envs[prod].patches); n != 2 { // to create the service and to scale it
		t.Errorf("%d change sets were applied", n)
	}
	unlock()

	before := f.count("Snapshot")
	f.throttle["Snapshot"] = []string{"3000"}
	_, err := target.Plan(testContext(t), webApp())
	wantError(t, err, nil, "request limit is used up; try again in")
	if n := f.count("Snapshot") - before; n != 1 {
		t.Errorf("asked %d times", n)
	}
}

func TestReadsAreRetried(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.lose["Snapshot"], f.lose["PreviewChangeSet"] = 2, 1
	deploy(t, f.target(), webApp())
	f.lose["Snapshot"] = 100
	_, err := f.target().Plan(testContext(t), webApp())
	wantError(t, err, nil, "no answer from Railway")
}

func TestNoKubernetes(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for dep := range strings.FieldsSeq(string(out)) {
		if strings.HasPrefix(dep, "k8s.io/") || strings.HasPrefix(dep, "sigs.k8s.io/") {
			t.Errorf("imports %s", dep)
		}
	}
}

// TestOwnerShowsLate checks that a deploy does not report a missing owner when Railway only takes a moment to show it.
func TestOwnerShowsLate(t *testing.T) {
	t.Parallel()
	for lag, missing := range map[int]bool{3: false, 1000: true} {
		f := newFake(t)
		f.claimLag = lag
		said := false
		if err := plan(t, f.target(), webApp()).Apply(testContext(t), func(e deployer.Event) { said = said || strings.Contains(e.Message, "did not record who owns") }); err != nil || said != missing {
			t.Errorf("lag %d: reported %t, %v", lag, said, err)
		}
	}
}

// TestFailedIsNotRemembered checks that only a deployment that ran counts as one that worked, and that the note of it lasts.
func TestFailedIsNotRemembered(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, single())
	bad := single()
	bad.Image = "ghcr.io/acme/web:bad"
	script := f.script
	f.script = []string{"DEPLOYING", "FAILED"}
	wantError(t, plan(t, target, bad).Apply(testContext(t), nil), deployer.ErrUnhealthy)
	f.script = script
	for _, tag := range []string{"3", "4"} {
		next := single()
		next.Image = "ghcr.io/acme/web:" + tag
		deploy(t, target, next)
	}
	releases, err := target.Releases(testContext(t), "web")
	if err != nil || len(releases) != 4 {
		t.Fatalf("releases are %v, %v", releases, err)
	}
	for _, r := range releases {
		if r.Healthy != (r.Image != bad.Image) {
			t.Errorf("%s: healthy is %t", r.Image, r.Healthy)
		}
	}
}

func TestRecord(t *testing.T) {
	t.Parallel()
	r := record{created: true, env: []string{"A", "B"}, secrets: []string{"C"}, command: true, release: true, ran: true, before: "dep-9", ports: []int{80, 81}, deploys: true, previous: "dep-1", worked: []string{"dep-0", "dep-1"}}
	message := r.message("web", "Deploy web: nginx:1")
	got, ok := parseRecord(message, "web")
	if !ok || asJSON([]any{got.created, got.env, got.secrets, got.command, got.release, got.ran, got.before, got.ports, got.deploys, got.previous, got.worked}) != asJSON([]any{true, r.env, r.secrets, true, true, true, "dep-9", r.ports, true, "dep-1", r.worked}) {
		t.Errorf("%q became %+v, %t", message, got, ok)
	}
	for _, m := range []string{message[:len(message)-1], message + "x", "", "Deploy web"} {
		if _, ok := parseRecord(m, "web"); ok {
			t.Errorf("%q counts as a record", m)
		}
	}
	if _, ok := parseRecord(message, "api"); ok {
		t.Error("the record of another app counts as ours")
	}
}

func TestDeploys(t *testing.T) {
	t.Parallel()
	for want, sets := range map[bool][][]change{
		false: {nil, {updateField("web", "deploy", nil, map[string]any{"numReplicas": 2})}},
		true:  {{updateField("web", "deploy", nil, map[string]any{"healthcheckPath": nil})}, {setVariable("web", "A", "1")}, {updateField("web", "source", nil, imageSource{})}},
	} {
		for _, set := range sets {
			if got := deploys(set); got != want {
				t.Errorf("deploys(%v) is %t", set, got)
			}
		}
	}
}

// command is the start command of the service.
func (f *fake) command(app string) any {
	defer f.lock()()
	_, svc := f.find(app)
	return object(svc["deploy"])["startCommand"]
}

func TestCommand(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	const entrypoint = "replaces the image's ENTRYPOINT too"
	with := func(command ...string) deployer.App {
		app := single()
		app.Command = command
		return app
	}
	p := plan(t, target, with("/bin/sh", "-c", "exec work --port $PORT"))
	if !warned(p, entrypoint) || !strings.Contains(string(p.Changes[0].Native), `"startCommand":"/bin/sh -c \"exec work --port $PORT\""`) {
		t.Errorf("warnings %q, sends %s", p.Warnings, p.Changes[0].Native)
	}
	apply(t, p)
	first := f.newest().id
	if got := f.command("web"); got != `/bin/sh -c "exec work --port $PORT"` {
		t.Errorf("it runs %v", got)
	}
	if p := wantEmpty(t, target, with("/bin/sh", "-c", "exec work --port $PORT")); !warned(p, entrypoint) {
		t.Errorf("no warning in %q", p.Warnings)
	}
	app := with("serve")
	app.Image = "ghcr.io/acme/web:v2"
	p = plan(t, target, app)
	wantFields(t, p, "update Service/web source.image: "+single().Image+" -> "+app.Image, `update Service/web deploy.startCommand: /bin/sh -c "exec work --port $PORT" -> serve`)
	apply(t, p)

	// A rollback changes the image only, and remembers whose command it is.
	p, err := target.PlanRollback(testContext(t), "web", first)
	if err != nil {
		t.Fatal(err)
	}
	apply(t, p)
	if got := f.command("web"); got != "serve" {
		t.Errorf("after the rollback it runs %v", got)
	}
	p = plan(t, target, with())
	wantFields(t, p, "update Service/web deploy.startCommand: serve -> ")
	if warned(p, entrypoint) {
		t.Errorf("warnings are %q", p.Warnings)
	}
	apply(t, p)
	if got := f.command("web"); got != nil {
		t.Errorf("without a command it runs %v", got)
	}
	wantEmpty(t, target, with())

	// A command may repeat the value of a secret, whether it is given or kept.
	for _, key := range []deployer.Secret{secret("key-1-MARKER"), {}} {
		app := with("serve", "--key=key-1-MARKER")
		app.Secrets["API_KEY"] = key
		p = plan(t, target, app)
		wantFields(t, p, "update Service/web deploy.startCommand:  -> serve --key=[secret]")
		if native := string(p.Changes[0].Native); strings.Contains(native, "MARKER") {
			t.Errorf("sends %s", native)
		}
	}
	apply(t, p)
	if got := f.command("web"); got != "serve --key=key-1-MARKER" {
		t.Errorf("it runs %v", got)
	}

	// The command that goes may repeat a value that goes with it: that of a secret with a new value, or of one that leaves the app.
	rotated := with("serve", "--key=key-2-MARKER")
	rotated.Secrets["API_KEY"] = secret("key-2-MARKER")
	wantFields(t, plan(t, target, rotated), "update Service/web deploy.startCommand: serve --key=[secret] -> serve --key=[secret]", "update Service/web variables.API_KEY: [secret] -> [secret]")
	gone := with("serve")
	delete(gone.Secrets, "API_KEY")
	wantFields(t, plan(t, target, gone), "update Service/web deploy.startCommand: serve --key=[secret] -> serve", "update Service/web variables.API_KEY: [secret] -> ")
}

// TestCommandOfOthers has somebody set the start command in the dashboard: before the app had one, after we took ours away, and in place of ours. It stays until the app has one, and is never shown.
func TestCommandOfOthers(t *testing.T) {
	t.Parallel()
	const left = "the start command set on Railway is left alone"
	for name, before := range map[string][][]string{"never ours": {nil}, "after ours went": {{"serve"}, nil}, "in place of ours": {{"serve"}}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			target := f.target()
			app := single()
			for _, app.Command = range before {
				deploy(t, target, app)
			}
			first := f.newest().id
			func() {
				defer f.lock()()
				env := f.envs[prod]
				id, svc := f.find("web")
				theirs := map[string]any{"startCommand": "work --password=theirs-MARKER"}
				merge(svc, map[string]any{"deploy": theirs})
				env.etag++
				env.patches = append(env.patches, map[string]any{"id": f.next("patch"), "status": "COMMITTED", "message": "", "createdAt": f.tick(), "appliedAt": f.tick(), "patch": map[string]any{"services": map[string]any{id: map[string]any{"deploy": theirs}}}})
			}()
			app.Command = nil
			stays := func() {
				t.Helper()
				if p := wantEmpty(t, target, app); !warned(p, left) || warned(p, "MARKER") {
					t.Errorf("warnings are %q", p.Warnings)
				}
				if got := f.command("web"); got != "work --password=theirs-MARKER" {
					t.Errorf("it runs %v", got)
				}
			}
			stays()
			// Neither the next deploy nor a rollback claims it.
			app.Image = "ghcr.io/acme/web:v2"
			deploy(t, target, app)
			stays()
			p, err := target.PlanRollback(testContext(t), "web", first)
			if err != nil {
				t.Fatal(err)
			}
			apply(t, p)
			app.Image = single().Image
			stays()

			app.Command = []string{"serve"}
			p = plan(t, target, app)
			wantFields(t, p, "update Service/web deploy.startCommand: [secret] -> serve")
			apply(t, p)
			app.Command = nil
			wantFields(t, plan(t, target, app), "update Service/web deploy.startCommand: serve -> ")
		})
	}
}

// Without a readable history nobody can say whose the start command is.
func TestCommandWithUnreadableHistory(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	app := single()
	app.Command = []string{"serve"}
	deploy(t, target, app)
	f.refuse["Patches"] = "Not Authorized"
	app.Command = nil
	if p := wantEmpty(t, target, app); !warned(p, "is left alone") {
		t.Errorf("warnings are %q", p.Warnings)
	}
}

func TestStartCommand(t *testing.T) {
	t.Parallel()
	for want, args := range map[string][]string{
		"":                                    nil,
		"bundle exec sidekiq -c 5":            {"bundle", "exec", "sidekiq", "-c", "5"},
		"./run --at=10:30 user@host a,b+c%d_": {"./run", "--at=10:30", "user@host", "a,b+c%d_"},
		`/bin/sh -c "exec python main.py --port $PORT"`:   {"/bin/sh", "-c", "exec python main.py --port $PORT"}, // the example in Railway's documentation
		`echo "it's" "a & b" "*" "#1" "~" "$PORT"`:        {"echo", "it's", "a & b", "*", "#1", "~", "$PORT"},
		`sh -c 'run --url "$URL"' 'C:\dir' '` + "`date`'": {"sh", "-c", `run --url "$URL"`, `C:\dir`, "`date`"},
		`echo "你好"`: {"echo", "你好"},
	} {
		if got, err := startCommand("command", args); err != nil || got != want {
			t.Errorf("%q becomes %s, want %s (%v)", args, got, want, err)
		}
	}
	for why, arg := range map[string]string{"is empty": "", "has a line break": "a\nb", "has ${{": "${{X.Y}}", "has a single quote together": `it's "it"`} {
		_, err := startCommand("command", []string{"echo", arg})
		wantError(t, err, errors.ErrUnsupported, "argument 2 of the command "+why)
	}
}
