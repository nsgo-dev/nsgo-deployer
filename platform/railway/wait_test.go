package railway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

// worker is an app without a health check.
func worker() deployer.App {
	return deployer.App{Name: "web", Image: "ghcr.io/acme/web" + digest, Replicas: new(2)}
}

// unhurried returns a target whose second is long enough that a busy machine cannot oversleep the whole time an app is watched. The crash tests need the looks in between.
func unhurried(f *fake) *Target {
	target := f.target()
	target.api.unit = 3 * time.Millisecond
	return target
}

func TestCrashAfterSuccess(t *testing.T) {
	t.Parallel()
	for name, fate := range map[string]func(*fake, *fakeDeployment){
		"the deployment crashes": func(f *fake, d *fakeDeployment) { f.setStatus(d, "CRASHED") },
		"the deployment fails":   func(f *fake, d *fakeDeployment) { f.setStatus(d, "FAILED") },
		"it gives up restarting after a while": func(f *fake, d *fakeDeployment) {
			if time.Since(d.since) > 55*3*time.Millisecond {
				f.setStatus(d, "CRASHED")
			}
		},
		"one replica crashes":      func(_ *fake, d *fakeDeployment) { d.instances[1].status = "CRASHED" },
		"one replica is restarted": func(_ *fake, d *fakeDeployment) { d.instances[1].status = "RESTARTING" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.fate = func(d *fakeDeployment) { fate(f, d) }
			err := plan(t, unhurried(f), worker()).Apply(testContext(t), nil)
			wantError(t, err, deployer.ErrUnhealthy)
			if failed, _ := errors.AsType[*deployer.ApplyError](err); failed == nil || len(failed.Done) != 1 {
				t.Errorf("done: %v", err)
			}
		})
	}
}

// An answer that took long to arrive describes the app as it was when it was asked for, so the travel time does not count as time the app stayed up.
func TestCrashBehindSlowAnswers(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	looks := 0
	f.fate = func(d *fakeDeployment) {
		if looks++; looks > 1 { // the first slow answer still shows it running
			d.instances[1].status = "CRASHED"
		}
	}
	target := unhurried(f)
	f.delay = 2 * steady * target.api.unit
	wantError(t, plan(t, target, worker()).Apply(testContext(t), nil), deployer.ErrUnhealthy, "crashed")
}

func TestStayingUp(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	watched := func(events []deployer.Event) bool {
		return slices.ContainsFunc(events, func(e deployer.Event) bool { return strings.Contains(e.Message, "that it stays up") })
	}
	start := time.Now()
	if !watched(apply(t, plan(t, target, worker()))) || time.Since(start) < steady*time.Millisecond {
		t.Error("an app without a health check was not watched")
	}
	unlock := f.lock()
	f.newest().since = time.Now().Add(-time.Hour)
	unlock()
	if watched(apply(t, wantEmpty(t, target, worker()))) {
		t.Error("an app that has been up for an hour was watched again")
	}
	app := worker()
	app.Replicas = new(3)
	if !watched(apply(t, plan(t, target, app))) {
		t.Error("a new replica was not watched")
	}
	if watched(apply(t, plan(t, newFake(t).target(), webApp()))) {
		t.Error("an app with a health check was watched")
	}
}

func TestMoveWaitsForTheNewRegion(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	deploy(t, f.target(), webApp())
	f.slowReplicas = 4 // until then the old replicas run
	target := f.target(func(c *Config) { c.Region = "europe-west4" })
	deploy(t, target, webApp())
	unlock := f.lock()
	for _, i := range f.newest().instances {
		if i.region != "europe-west4" {
			t.Errorf("Apply returned while a replica ran in %s", i.region)
		}
	}
	unlock()
	if s, err := target.Status(testContext(t), "web"); err != nil || s.Ready != 2 {
		t.Errorf("status is %+v, %v", s, err)
	}

	f = newFake(t)
	f.noRegions = true
	deploy(t, f.target(), webApp()) // nobody asked for a region
	err := plan(t, f.target(func(c *Config) { c.Region = "europe-west4" }), webApp()).Apply(testContext(t), nil)
	wantError(t, err, deployer.ErrUnhealthy, "0 of 2 replicas run in europe-west4", "does not say where")
}

func TestApproval(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.script = []string{"NEEDS_APPROVAL"}
	target := f.target()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wantError(t, plan(t, target, webApp()).Apply(ctx, nil), deployer.ErrUnhealthy, "approve it in the Railway dashboard")
	unlock := f.lock()
	f.setStatus(f.newest(), "SUCCESS")
	unlock()
	apply(t, wantEmpty(t, target, webApp()))
}

func TestStuckDeployment(t *testing.T) {
	t.Parallel()
	for status, seconds := range map[string]int{"QUEUED": 900, "WAITING": 900, "INITIALIZING": 1800} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.script = []string{status}
			target := f.target()
			target.api.unit = 100 * time.Microsecond
			app := webApp()
			if seconds != 900 {
				app.Env["RAILWAY_HEALTHCHECK_TIMEOUT_SEC"] = "1200"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			wantError(t, plan(t, target, app).Apply(ctx, nil), deployer.ErrUnhealthy, "still "+strings.ToLower(status), fmt.Sprintf("after %d seconds", seconds))
		})
	}
}

func TestScalingAfterACrash(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	deploy(t, target, webApp())
	unlock := f.lock()
	f.setStatus(f.newest(), "CRASHED")
	unlock()
	app := webApp()
	app.Replicas = new(3)
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web deploy.replicas: 2 -> 3", "create Deployment/web status: CRASHED -> SUCCESS")
	apply(t, p)
	wantEmpty(t, target, app)
	if s, err := target.Status(testContext(t), "web"); err != nil || s.State != deployer.Running || s.Ready != 3 {
		t.Errorf("status is %+v, %v", s, err)
	}
}

// TestScalingBeforeTheDeployment scales while the deployment of the change set before is still on its way.
func TestScalingBeforeTheDeployment(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.noDeployment = true
	target := f.target()
	wantError(t, plan(t, target, webApp()).Apply(testContext(t), nil), deployer.ErrUnhealthy, "started no deployment")
	app := webApp()
	app.Replicas = new(3)
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web deploy.replicas: 2 -> 3")
	wantError(t, p.Apply(testContext(t), nil), deployer.ErrUnhealthy, "started no deployment")

	p = wantEmpty(t, target, app) // still waiting, not starting a second one
	unlock := f.lock()
	id, _ := f.find("web")
	f.deploy(f.envs[prod], id)
	unlock()
	apply(t, p)
}

// others adds n changes by other people to the environment's history.
func (f *fake) others(n int) {
	defer f.lock()()
	env := f.envs[prod]
	for range n {
		env.patches = append(env.patches, map[string]any{"id": f.next("patch"), "status": "COMMITTED", "message": "", "createdAt": f.tick(), "appliedAt": f.tick(), "patch": map[string]any{"services": map[string]any{"svc-other": map[string]any{}}}})
	}
}

func TestLongHistory(t *testing.T) {
	t.Parallel()
	for _, up := range []bool{false, true} {
		t.Run(fmt.Sprintf("oldest first is %t", up), func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			f.patchesUp = up
			target := f.target()
			deploy(t, target, webApp()) // an older record, which must not be taken for the last one
			f.others(150)
			app := webApp()
			app.Secrets["OLD"] = secret("old-MARKER")
			deploy(t, target, app)
			f.others(150)
			before := f.count("Patches")
			p := plan(t, target, webApp())
			wantFields(t, p, "update Service/web variables.OLD: [secret] -> ")
			if warned(p, "OLD") {
				t.Errorf("warnings are %q", p.Warnings)
			}
			if n, want := f.count("Patches")-before, map[bool]int{false: 2, true: 4}[up]; n != want {
				t.Errorf("read %d pages, want %d", n, want)
			}
		})
	}
}

func TestLostHistory(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*fake){
		"too long ago": func(f *fake) { f.others(maxPatchPages * patchPage) },
		"not kept":     func(f *fake) { f.envs[prod].patches = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			target := f.target()
			app := webApp()
			app.Secrets["OLD"] = secret("old-MARKER")
			deploy(t, target, app)
			lose(f)
			p := wantEmpty(t, target, webApp())
			if !warned(p, "history could not be read back") || !warned(p, "no record of this library setting them: OLD") {
				t.Errorf("warnings are %q", p.Warnings)
			}
		})
	}
}

func TestDomainOfSomeoneElse(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	deploy(t, f.target(), webApp())
	unlock := f.lock()
	id, _ := f.find("web")
	f.envs[prod].domains[id] = []map[string]any{{"id": "dom-theirs", "domain": "admin.up.railway.app", "targetPort": 3000}}
	unlock()
	public := func(c *Config) { c.Public = true }
	_, err := f.target(public).Plan(testContext(t), webApp())
	wantError(t, err, deployer.ErrAdoptable, "admin.up.railway.app", "port 3000")
	target := f.target(public, func(c *Config) { c.Adopt = true })
	p := plan(t, target, webApp())
	wantFields(t, p, "update Domain/admin.up.railway.app targetPort: 3000 -> 8080")
	apply(t, p)
	wantEmpty(t, f.target(public), webApp())
}

// TestDomainLeftBehind changes the port and stops before the domain followed. It is still ours.
func TestDomainLeftBehind(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target(func(c *Config) { c.Public = true })
	deploy(t, target, webApp())
	app := webApp()
	app.Port = 9090
	f.refuse["UpdateDomain"] = "Problem processing request"
	wantError(t, plan(t, target, app).Apply(testContext(t), nil), nil, "Problem processing request")
	delete(f.refuse, "UpdateDomain")
	p := plan(t, target, app)
	wantFields(t, p, "update Domain/web-production.up.railway.app targetPort: 8080 -> 9090")
	apply(t, p)
	wantEmpty(t, target, app)
}
