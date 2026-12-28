package fly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// web is the app most tests deploy, with changes on top.
func web(change func(*deployer.App)) deployer.App {
	app := deployer.App{Name: "web", Image: "example/web:v1", Env: map[string]string{"GREETING": "hello"}, Port: 8080, HealthPath: "/healthz"}
	if change != nil {
		change(&app)
	}
	return app
}

func keep(names ...string) map[string]deployer.Secret {
	out := map[string]deployer.Secret{}
	for _, k := range names {
		out[k] = deployer.Secret{}
	}
	return out
}

func mustPlan(t *testing.T, target *Target, app deployer.App) *deployer.Plan {
	t.Helper()
	p, err := target.Plan(t.Context(), app)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return p
}

func mustApply(t *testing.T, p *deployer.Plan) {
	t.Helper()
	done := map[int]bool{}
	if err := p.Apply(t.Context(), func(e deployer.Event) { done[e.Change] = done[e.Change] || e.Done }); err != nil {
		t.Fatalf("apply: %v", err)
	}
	for i, c := range p.Changes {
		if !done[i] {
			t.Errorf("no event said that %s %s was done", c.Action, c.Resource)
		}
	}
}

func deploy(t *testing.T, target *Target, app deployer.App) *deployer.Plan {
	t.Helper()
	p := mustPlan(t, target, app)
	mustApply(t, p)
	return p
}

// summary lists the changes as "create Machine/web-1".
func summary(p *deployer.Plan) (out []string) {
	for _, c := range p.Changes {
		out = append(out, string(c.Action)+" "+c.Resource)
	}
	return out
}

func wantChanges(t *testing.T, p *deployer.Plan, want ...string) {
	t.Helper()
	if got := summary(p); !slices.Equal(got, want) {
		t.Fatalf("changes are\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func fieldsOf(c deployer.Change) map[string]deployer.FieldChange {
	out := map[string]deployer.FieldChange{}
	for _, f := range c.Fields {
		out[f.Path] = f
	}
	return out
}

func wantError(t *testing.T, err, want error, parts ...string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got error %v, want %v", err, want)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not mention %q", err, part)
		}
	}
}

// machines returns the live Machines of an app by name.
func (f *fake) machines(app string) []*fakeMachine {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.app(app)
	if a == nil {
		return nil
	}
	out := a.live()
	slices.SortFunc(out, func(a, b *fakeMachine) int { return strings.Compare(a.name+a.id, b.name+b.id) })
	return out
}

func (f *fake) names(app string) (out []string) {
	for _, m := range f.machines(app) {
		out = append(out, m.name+" "+m.state)
	}
	return out
}

func (f *fake) wantMachines(app string, want ...string) {
	f.t.Helper()
	if got := f.names(app); !slices.Equal(got, want) {
		f.t.Fatalf("Machines are %q, want %q", got, want)
	}
}

// request changes something on the fake the way another tool would, without leases or versions.
func (f *fake) request(method, path string, in any) map[string]any {
	f.t.Helper()
	target, _ := f.target(nil)
	out := map[string]any{}
	if err := target.c.call(f.t.Context(), method, path, in, &out, ""); err != nil {
		f.t.Fatalf("%s %s: %v", method, path, err)
	}
	return out
}

// edit changes the config of a Machine behind the library's back.
func (f *fake) edit(m *fakeMachine, change func(cfg map[string]any)) {
	f.t.Helper()
	f.mu.Lock()
	cfg, _ := clone(m.config)
	f.mu.Unlock()
	change(cfg)
	f.request(http.MethodPost, "/apps/web/machines/"+m.id, map[string]any{"config": cfg})
	time.Sleep(10 * time.Second)
}

func (f *fake) status(target *Target) deployer.Status {
	f.t.Helper()
	st, err := target.Status(f.t.Context(), "web")
	if err != nil {
		f.t.Fatalf("status: %v", err)
	}
	return st
}

func TestFirstDeploy(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, w := f.target(func(c *Config) { c.Public = true })
		if st := f.status(target); st.State != deployer.Absent {
			t.Errorf("state before the first deploy is %s", st.State)
		}
		app := web(func(a *deployer.App) {
			a.Replicas = new(2)
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("s3cret-value")}
		})
		p := mustPlan(t, target, app)
		wantChanges(t, p, "create App/web", "create IPAddress/shared_v4", "create IPAddress/v6", "create Secrets/web", "create Machine/web-1", "create Machine/web-2")
		if len(w.writes) != 0 {
			t.Fatalf("planning wrote: %q", w.writes)
		}
		if !json.Valid(p.Changes[4].Native) || !strings.Contains(string(p.Changes[4].Native), `"path":"/healthz"`) {
			t.Errorf("native object is %s", p.Changes[4].Native)
		}
		mustApply(t, p)
		if n := w.sent("POST /v1/apps/web/machines/"); n < 2 {
			t.Errorf("the leases of a rollout were not released or refreshed: %q", w.writes)
		}

		f.wantMachines("web", "web-1 started", "web-2 started")
		for _, m := range f.machines("web") {
			if m.sees["GREETING"] != "hello" || m.sees["API_KEY"] != "s3cret-value" || m.sees["PORT"] != "8080" || m.region != "nrt" || m.boots != 1 {
				t.Errorf("%s in %s was started %d times with %v", m.name, m.region, m.boots, m.sees)
			}
			if m.lease != nil {
				t.Errorf("%s is still leased", m.name)
			}
		}
		if n := len(f.apps["web"].ips); n != 2 {
			t.Errorf("the app has %d addresses", n)
		}
		st := f.status(target)
		if st.State != deployer.Running || st.Ready != 2 || st.Wanted != 2 || st.Image != app.Image || !slices.Equal(st.URLs, []string{"https://web.fly.dev"}) || len(st.Problems) > 0 {
			t.Errorf("status is %+v", st)
		}
		releases, err := target.Releases(t.Context(), "web")
		if err != nil || len(releases) != 1 || !releases[0].Current || !releases[0].Healthy || releases[0].ID != st.Release || releases[0].Time.IsZero() {
			t.Errorf("releases are %+v, %v", releases, err)
		}

		// A second target knows nothing of the first one's memory, and the secret value is not given again.
		again, w := f.target(func(c *Config) { c.Public = true })
		app.Secrets = keep("API_KEY")
		app.Replicas = nil
		p = deploy(t, again, app)
		wantChanges(t, p)
		if len(w.writes) != 0 {
			t.Errorf("an empty plan wrote: %q", w.writes)
		}
	})
}

func TestChangedEnv(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(func(c *Config) { c.Public = true })
		app := web(func(a *deployer.App) {
			a.Replicas = new(2)
			a.Env["OLD"] = "gone soon"
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("s3cret-value")}
		})
		deploy(t, target, app)

		app.Env = map[string]string{"GREETING": "hi"}
		app.Secrets = keep("API_KEY")
		target, w := f.target(func(c *Config) { c.Public = true })
		p := mustPlan(t, target, app)
		wantChanges(t, p, "update Machine/web-1", "update Machine/web-2")
		for _, c := range p.Changes {
			want := map[string]deployer.FieldChange{"env.GREETING": {Path: "env.GREETING", Old: "hello", New: "hi"}, "env.OLD": {Path: "env.OLD", Old: "[secret]"}}
			if got := fieldsOf(c); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("fields of %s are %+v", c.Resource, c.Fields)
			}
		}
		mustApply(t, p)
		if n := w.sent("/secrets"); n != 0 {
			t.Errorf("secrets were written %d times", n)
		}
		for _, m := range f.machines("web") {
			if _, old := m.sees["OLD"]; old || m.sees["GREETING"] != "hi" || m.sees["API_KEY"] != "s3cret-value" {
				t.Errorf("%s runs with %v", m.name, m.sees)
			}
		}
		releases, err := target.Releases(t.Context(), "web")
		if err != nil || len(releases) != 2 || !releases[0].Current || releases[1].Current || !releases[1].Healthy {
			t.Errorf("releases are %+v, %v", releases, err)
		}
		wantChanges(t, mustPlan(t, target, app))
	})
}

func TestSuppliedSecrets(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		app := web(func(a *deployer.App) {
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("first-value"), "DB": deployer.NewSecret("db-value")}
		})
		deploy(t, target, app)
		time.Sleep(lag)

		// The same values again: written, and a restart only if Fly calls them new.
		p := deploy(t, target, app)
		wantChanges(t, p, "update Secrets/web", "update Machine/web-1")
		if m := f.machines("web")[0]; (m.boots == 1) == f.saltedDigests {
			t.Errorf("the Machine was started %d times", m.boots)
		}

		// One new value; the other is kept without knowing it.
		app.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("second-value"), "DB": {}}
		p = deploy(t, target, app)
		if got := p.Changes[0].Fields; len(got) != 1 || got[0].Path != "API_KEY" || got[0].Old != "[secret]" || got[0].New != "[secret]" {
			t.Errorf("secret fields are %+v", got)
		}
		if m := f.machines("web")[0]; m.sees["API_KEY"] != "second-value" || m.sees["DB"] != "db-value" {
			t.Errorf("the container sees %v", m.sees)
		}
		time.Sleep(lag)

		// Someone else changes one. That is drift, and a plan that keeps the value restarts the Machine with it.
		f.request(http.MethodPost, "/apps/web/secrets", map[string]any{"values": map[string]any{"DB": "theirs", "THEIRS": "x"}})
		time.Sleep(lag)
		app.Secrets = keep("API_KEY", "DB")
		p = mustPlan(t, target, app)
		wantChanges(t, p, "update Machine/web-1")
		if got := fieldsOf(p.Changes[0])["secrets.DB"]; !got.Drift || len(p.Changes[0].Fields) != 1 {
			t.Errorf("fields are %+v", p.Changes[0].Fields)
		}
		mustApply(t, p)
		if m := f.machines("web")[0]; m.sees["DB"] != "theirs" {
			t.Errorf("the container sees %v", m.sees)
		}

		// Undeclared secrets: ours is deleted, those with somebody else's value stay.
		app.Secrets = nil
		p = deploy(t, target, app)
		wantChanges(t, p, "delete Secrets/web")
		if got := sortedKeys(f.apps["web"].secrets); !slices.Equal(got, []string{"DB", "THEIRS"}) {
			t.Errorf("secrets left are %q", got)
		}

		app.Secrets = keep("NEVER_SET")
		if _, err := target.Plan(t.Context(), app); err == nil || !strings.Contains(err.Error(), "NEVER_SET") {
			t.Errorf("a secret without a value anywhere: %v", err)
		}
	})
}

// TestReplacedSecretIsKept checks that a secret we wrote is not deleted if someone has given it another value since.
func TestReplacedSecretIsKept(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) {
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("first-value")}
		}))
		f.request(http.MethodPost, "/apps/web/secrets", map[string]any{"values": map[string]any{"API_KEY": "theirs"}})
		time.Sleep(lag)
		p := deploy(t, target, web(nil))
		wantChanges(t, p)
		if !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "API_KEY is on Fly but not declared") }) {
			t.Errorf("warnings are %q", p.Warnings)
		}
		if f.apps["web"].secrets["API_KEY"].value != "theirs" {
			t.Error("somebody else's secret was deleted")
		}
	})
}

func TestSecretBecomesEnv(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		app := web(func(a *deployer.App) {
			a.Secrets = map[string]deployer.Secret{"MODE": deployer.NewSecret("fast-secret")}
		})
		deploy(t, target, app)
		time.Sleep(lag)
		app.Secrets, app.Env["MODE"] = nil, "slow"
		deploy(t, target, app) // the fake fails the test if a container starts with both
		if m := f.machines("web")[0]; m.sees["MODE"] != "slow" {
			t.Errorf("the container sees %v", m.sees)
		}
		time.Sleep(lag)
		wantChanges(t, mustPlan(t, target, app))
	})
}

func TestLostAnswerToCreate(t *testing.T) {
	create := func(line string) bool { return line == "POST /v1/apps/web/machines" }
	inBoth(t, func(t *testing.T, f *fake) {
		target, w := f.target(nil)
		w.matches, w.once = create, true
		app := web(func(a *deployer.App) { a.Replicas = new(2) })
		deploy(t, target, app)
		if w.hit == "" || w.sent("/web/machines") == 0 {
			t.Fatal("no create was cut")
		}
		f.wantMachines("web", "web-1 started", "web-2 started")
		wantChanges(t, mustPlan(t, target, app))
	})
	t.Run("never arrived", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target, w := f.target(nil)
			w.matches, w.once, w.before = create, true, true
			app := web(nil)
			err := mustPlan(t, target, app).Apply(t.Context(), nil)
			if err == nil || !strings.Contains(err.Error(), "connection reset") {
				t.Fatalf("got %v", err)
			}
			f.wantMachines("web")
			deploy(t, target, app)
			f.wantMachines("web", "web-1 started")
		})
	})
}

// TestCutAfterEachWrite breaks the connection for good at each write in turn, as a crash or a lost network does, and then deploys again from another process.
func TestCutAfterEachWrite(t *testing.T) {
	secret := func(v string) map[string]deployer.Secret {
		return map[string]deployer.Secret{"API_KEY": deployer.NewSecret(v)}
	}
	first := web(func(a *deployer.App) { a.Replicas, a.Secrets = new(2), secret("first-value") })
	public := func(c *Config) { c.Public = true }
	scenarios := map[string]struct {
		before []deployer.App // deployed without trouble first
		app    deployer.App
		region string
		want   []string
	}{
		"first deploy": {nil, first, "nrt", []string{"web-1 started", "web-2 started"}},
		"update": {[]deployer.App{first}, web(func(a *deployer.App) {
			a.Image, a.Replicas, a.Env["GREETING"], a.Secrets = "example/web:v2", new(2), "hi", secret("second-value")
		}), "nrt", []string{"web-1 started", "web-2 started"}},
		"release command": {[]deployer.App{first}, web(func(a *deployer.App) {
			a.Image, a.Replicas, a.Secrets, a.ReleaseCommand = "example/web:v2", new(2), secret("second-value"), []string{"migrate"}
		}), "nrt", []string{"web-1 started", "web-2 started"}},
		"drop a secret and scale up": {[]deployer.App{first}, web(func(a *deployer.App) { a.Replicas = new(3) }), "nrt", []string{"web-1 started", "web-2 started", "web-3 started"}},
		"scale down":                 {[]deployer.App{first}, web(func(a *deployer.App) { a.Replicas, a.Secrets = new(1), keep("API_KEY") }), "nrt", []string{"web-1 started"}},
		"stop":                       {[]deployer.App{first}, web(func(a *deployer.App) { a.Replicas, a.Secrets = new(0), keep("API_KEY") }), "nrt", []string{"web-1 stopped", "web-2 stopped"}},
		"resume": {[]deployer.App{first, web(func(a *deployer.App) { a.Replicas, a.Secrets = new(0), keep("API_KEY") })},
			web(func(a *deployer.App) { a.Replicas, a.Secrets = new(2), keep("API_KEY") }), "nrt", []string{"web-1 started", "web-2 started"}},
		"move": {[]deployer.App{first}, web(func(a *deployer.App) { a.Secrets = keep("API_KEY") }), "fra", []string{"web-3 started", "web-4 started"}},
	}
	for name, s := range scenarios {
		for _, before := range []bool{false, true} {
			for world, q := range map[string]quirks{"plain": {}, "awkward": awkward} {
				t.Run(fmt.Sprintf("%s/before=%t/%s", name, before, world), func(t *testing.T) {
					t.Parallel()
					hits := 0
					for at := 1; ; at++ {
						hit := ""
						inFake(t, q, func(t *testing.T, f *fake) {
							setup, _ := f.target(public)
							for _, app := range s.before {
								deploy(t, setup, app)
								time.Sleep(lag)
							}
							here := func(c *Config) { public(c); c.Region = s.region }
							target, w := f.target(here)
							p := mustPlan(t, target, s.app)
							w.at, w.before = at, before
							err := p.Apply(t.Context(), nil)
							hit = w.hit
							if hit == "" && err != nil {
								t.Fatalf("without a cut: %v", err)
							}
							time.Sleep(lag)

							// A new process. It may meet the leases the dead one left behind.
							target, _ = f.target(here)
							p = mustPlan(t, target, s.app)
							if err := p.Apply(t.Context(), nil); err != nil {
								t.Fatalf("cut at write %d (%s), then planned %q: %v", at, hit, summary(p), err)
							}
							time.Sleep(lag)
							f.wantMachines("web", s.want...)
							for _, m := range f.machines("web") {
								want := map[string]string{"GREETING": s.app.Env["GREETING"], "PORT": "8080"}
								if len(s.app.Secrets) > 0 {
									want["API_KEY"] = f.apps["web"].secrets["API_KEY"].value
								}
								if m.state == "started" && fmt.Sprint(m.sees) != fmt.Sprint(want) && !(len(s.app.Secrets) == 0 && m.sees["API_KEY"] == "first-value") {
									t.Errorf("cut at write %d (%s): %s runs with %v, want %v", at, hit, m.name, m.sees, want)
								}
								if m.region != s.region {
									t.Errorf("%s is in %s", m.name, m.region)
								}
							}
							if n := len(f.apps["web"].ips); n != 2 {
								t.Errorf("cut at write %d (%s): %d addresses", at, hit, n)
							}
							app := s.app
							if len(app.Secrets) > 0 {
								app.Secrets = keep("API_KEY")
							}
							wantChanges(t, mustPlan(t, target, app))
							if got := len(f.apps["web"].secrets); got != len(app.Secrets) {
								t.Errorf("cut at write %d (%s): %d secrets left", at, hit, got)
							}
						})
						if hit == "" || t.Failed() {
							break
						}
						hits++
					}
					if hits < 3 {
						t.Errorf("only %d writes were cut", hits)
					}
				})
			}
		}
	}
}

func TestStaleVersion(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, w := f.target(nil)
		app := web(func(a *deployer.App) { a.Replicas = new(2) })
		deploy(t, target, app)
		time.Sleep(lag)
		app.Env["GREETING"] = "hi"

		// Changed between plan and apply.
		p := mustPlan(t, target, app)
		f.edit(f.machines("web")[1], func(cfg map[string]any) { object(cfg["env"])["THEIRS"] = "yes" })
		before := w.sent("POST")
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale)
		if w.sent("POST") != before {
			t.Error("a stale plan wrote something")
		}

		// Changed during the rollout, by a tool that ignores the lease because it got its write in just before. current_version is what stops ours.
		p = mustPlan(t, target, app)
		m := f.machines("web")[1]
		err := p.Apply(t.Context(), func(e deployer.Event) {
			if e.Done {
				f.mu.Lock()
				defer f.mu.Unlock()
				cfg, _ := clone(m.config)
				object(cfg["env"])["THEIRS"] = "during"
				f.setConfig(m, cfg, nil)
			}
		})
		wantError(t, err, deployer.ErrStale)
		var failed *deployer.ApplyError
		if !errors.As(err, &failed) || len(failed.Done) != 1 || failed.Done[0].Resource != "Machine/web-1" {
			t.Errorf("done before the failure: %+v", failed)
		}
		if got := str(object(m.config["env"])["THEIRS"]); got != "during" {
			t.Errorf("somebody else's change was overwritten: %q", got)
		}

		// Planning again completes it, keeps what the others added and says so.
		time.Sleep(lag)
		p = deploy(t, target, app)
		wantChanges(t, p, "update Machine/web-2")
		if !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "THEIRS") }) {
			t.Errorf("warnings are %q", p.Warnings)
		}
		if env := object(f.machines("web")[1].config["env"]); env["THEIRS"] != "during" || env["GREETING"] != "hi" {
			t.Errorf("env is %v", env)
		}
	})
}

func TestStaleSecret(t *testing.T) {
	t.Parallel()
	inFake(t, quirks{}, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		app := web(func(a *deployer.App) {
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("first-value")}
		})
		deploy(t, target, app)
		time.Sleep(lag)
		app.Secrets["API_KEY"] = deployer.NewSecret("second-value")
		p := mustPlan(t, target, app)
		f.request(http.MethodPost, "/apps/web/secrets", map[string]any{"values": map[string]any{"API_KEY": "theirs"}})
		time.Sleep(lag)
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale, "API_KEY")
		if got := f.apps["web"].secrets["API_KEY"].value; got != "theirs" {
			t.Errorf("the secret was overwritten with %q", got)
		}
	})
}

func TestHeldLease(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		app := web(nil)
		deploy(t, target, app)
		id := f.machines("web")[0].id
		take := func(ttl int) {
			f.request(http.MethodPost, "/apps/web/machines/"+id+"/lease", map[string]any{"ttl": ttl})
		}

		// Left behind by a crashed deploy: it is waited out.
		app.Env["GREETING"] = "hi"
		p := mustPlan(t, target, app)
		take(30)
		start, waited := time.Now(), false
		if err := p.Apply(t.Context(), func(e deployer.Event) { waited = waited || strings.Contains(e.Message, "leased") }); err != nil {
			t.Fatal(err)
		}
		if !waited || time.Since(start) < 30*time.Second {
			t.Errorf("did not wait for the lease: %t, %s", waited, time.Since(start))
		}

		// Held for longer: someone is at work.
		app.Env["GREETING"] = "hey"
		p = mustPlan(t, target, app)
		take(600)
		start = time.Now()
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale, "lease")
		if time.Since(start) > 30*time.Second {
			t.Errorf("waited %s for a lease that would not run out", time.Since(start))
		}

		// Refreshed while we wait.
		time.Sleep(600 * time.Second)
		p = mustPlan(t, target, app)
		m := f.machines("web")[0]
		take(30)
		time.AfterFunc(20*time.Second, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			m.lease.expires = m.lease.expires.Add(30 * time.Second)
		})
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale, "lease")
		if m.sees["GREETING"] != "hi" {
			t.Errorf("the Machine was updated under somebody's lease: %v", m.sees)
		}
	})
}

// TestChangedBehindALease checks that a Machine somebody updated while we waited for their lease is not deleted. A delete cannot name a version, so the lease has to tell.
func TestChangedBehindALease(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) { a.Replicas = new(2) }))
		time.Sleep(lag)
		p := mustPlan(t, target, web(func(a *deployer.App) { a.Replicas = new(1) }))
		m := f.machines("web")[1]
		f.request(http.MethodPost, "/apps/web/machines/"+m.id+"/lease", map[string]any{"ttl": 30})
		time.AfterFunc(10*time.Second, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.setConfig(m, m.config, nil)
		})
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale)
		if len(f.machines("web")) != 2 {
			t.Error("the Machine was deleted")
		}
	})
}

// TestTwinMachines checks that a plan cleans up what two crashed first deploys leave behind.
func TestTwinMachines(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		first := f.machines("web")[0]
		cfg, _ := clone(first.config)
		f.duplicateNames = true
		f.request(http.MethodPost, "/apps/web/machines", map[string]any{"name": first.name, "region": "nrt", "config": cfg})
		time.Sleep(lag)
		wantChanges(t, deploy(t, target, web(nil)), "delete Machine/web-1")
		if left := f.machines("web"); len(left) != 1 || left[0] != first {
			t.Errorf("Machines left are %q", f.names("web"))
		}
	})
}

// TestLeaseIsKept checks that a rollout longer than one lease keeps other tools out until it ends.
func TestLeaseIsKept(t *testing.T) {
	t.Parallel()
	inFake(t, quirks{}, func(t *testing.T, f *fake) {
		f.push("example/web:slow", "mute")
		target, _ := f.target(nil)
		app := web(nil)
		deploy(t, target, app)
		app.Image = "example/web:slow"
		p := mustPlan(t, target, app)
		m := f.machines("web")[0]
		done := make(chan error)
		go func() { done <- p.Apply(t.Context(), nil) }()
		for range 9 {
			time.Sleep(30 * time.Second)
			f.mu.Lock()
			if m.lease == nil || !time.Now().Before(m.lease.expires) {
				t.Error("the lease ran out during the rollout")
			}
			f.mu.Unlock()
		}
		wantError(t, <-done, deployer.ErrUnhealthy)
		if m.lease != nil {
			t.Error("the lease was not given back")
		}
	})
}

func TestTwoFirstDeploys(t *testing.T) {
	const (
		noApp  = "no app"
		empty  = "empty app"
		dead   = "empty app, both creating at once"
		behind = "empty app, one creates while the other waits for health"
	)
	for _, start := range []string{noApp, empty, dead, behind} {
		t.Run(start, func(t *testing.T) {
			inBoth(t, func(t *testing.T, f *fake) {
				if start != noApp {
					f.request(http.MethodPost, "/apps", map[string]any{"name": "web", "org_slug": "acme"})
					time.Sleep(lag)
				}
				var plans [2]*deployer.Plan
				var app [2]deployer.App
				var together sync.WaitGroup
				together.Add(len(plans))
				for i := range plans {
					target, w := f.target(nil)
					w.meet = sync.OnceFunc(func() {
						if start == dead || start == behind {
							together.Done()
							together.Wait()
						}
						if start == behind && i == 1 {
							time.Sleep(3 * time.Second)
						}
					})
					app[i] = web(func(a *deployer.App) { a.Replicas, a.Env["GREETING"] = new(2), fmt.Sprintf("from %d", i) })
					plans[i] = mustPlan(t, target, app[i])
				}
				var errs [2]error
				var wg sync.WaitGroup
				for i, p := range plans {
					wg.Go(func() { errs[i] = p.Apply(t.Context(), nil) })
				}
				wg.Wait()
				winner := slices.Index(errs[:], nil)
				if winner < 0 {
					t.Fatalf("nobody won: %v", errs)
				}
				wantError(t, errs[1-winner], deployer.ErrStale)
				// The loser may have made a Machine, but not one that is still there.
				if failed, ok := errors.AsType[*deployer.ApplyError](errs[1-winner]); !ok || slices.ContainsFunc(failed.Done, func(c deployer.Change) bool { return strings.HasPrefix(c.Resource, "Machine/") }) {
					t.Errorf("the loser still lists a Machine: %v", errs[1-winner])
				}
				f.wantMachines("web", "web-1 started", "web-2 started")
				for _, m := range f.machines("web") {
					if m.sees["GREETING"] != app[winner].Env["GREETING"] {
						t.Errorf("%s belongs to the loser", m.name)
					}
				}
				target, _ := f.target(nil)
				wantChanges(t, mustPlan(t, target, app[winner]))
			})
		})
	}
}

// foreign puts an app on the fake that another tool made.
func (f *fake) foreign(org string, metadata map[string]any) *fakeMachine {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.push2("example/other:v1")
	f.apps["web"] = &fakeApp{name: "web", org: org, created: time.Now().Add(-time.Hour), secrets: map[string]fakeSecret{}}
	cfg := map[string]any{
		"image": "example/other:v1", "env": map[string]any{"THEIRS": "yes"}, "metadata": metadata,
		"guest":  map[string]any{"cpu_kind": "shared", "cpus": 2., "memory_mb": 1024.},
		"mounts": []any{map[string]any{"volume": "vol_1", "path": "/data"}},
	}
	m := &fakeMachine{id: "theirs1", name: "small-sun-1", region: "nrt", created: time.Now().Add(-time.Hour), state: "started"}
	f.setConfig(m, cfg, nil)
	m.updated = m.created
	f.boot(f.apps["web"], m)
	f.apps["web"].machines = []*fakeMachine{m}
	f.apps["web"].volumes = []map[string]any{{"id": "vol_1", "name": "data"}}
	return m
}

func (f *fake) push2(ref string) {
	f.registry[ref] = "sha256:" + strings.Repeat("ab", 32)
	f.behaviour[f.registry[ref]] = "ok"
}

func TestNotOurs(t *testing.T) {
	refused := func(t *testing.T, target *Target) {
		t.Helper()
		_, plan := target.Plan(t.Context(), web(nil))
		_, rollback := target.PlanRollback(t.Context(), "web", "x")
		_, destroy := target.PlanDestroy(t.Context(), "web")
		_, status := target.Status(t.Context(), "web")
		_, releases := target.Releases(t.Context(), "web")
		for name, err := range map[string]error{"Plan": plan, "PlanRollback": rollback, "PlanDestroy": destroy, "Status": status, "Releases": releases} {
			if !errors.Is(err, deployer.ErrNotOwned) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	inBoth(t, func(t *testing.T, f *fake) {
		f.foreign("acme", map[string]any{"fly_process_group": "app"})
		target, w := f.target(nil)
		refused(t, target)
		if _, err := target.Plan(t.Context(), web(nil)); !errors.Is(err, deployer.ErrAdoptable) {
			t.Errorf("got %v, want ErrAdoptable", err)
		}
		if len(w.writes) > 0 {
			t.Errorf("refusing wrote %q", w.writes)
		}
	})
	t.Run("name of a stranger", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.foreign("other-org", nil)
			target, _ := f.target(nil)
			refused(t, target)
		})
	})
	t.Run("empty app in another of our organizations", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.apps["web"] = &fakeApp{name: "web", org: "acme-staging"}
			target, _ := f.target(func(c *Config) { c.Adopt = true })
			refused(t, target)
			if _, err := target.Plan(t.Context(), web(nil)); errors.Is(err, deployer.ErrAdoptable) {
				t.Errorf("Adopt does not help here, but the error says it does: %v", err)
			}
		})
	})
	t.Run("only a secret in it", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.apps["web"] = &fakeApp{name: "web", org: "acme", secrets: map[string]fakeSecret{}}
			f.request(http.MethodPost, "/apps/web/secrets", map[string]any{"values": map[string]any{"THEIRS": "x"}})
			time.Sleep(lag)
			target, _ := f.target(nil)
			_, err := target.Plan(t.Context(), web(nil))
			wantError(t, err, deployer.ErrAdoptable, "THEIRS")
		})
	})
}

func TestPersonalOrg(t *testing.T) {
	t.Parallel()
	inFake(t, quirks{}, func(t *testing.T, f *fake) {
		f.apps["web"] = &fakeApp{name: "web", org: "evan-123", secrets: map[string]fakeSecret{}}
		target, _ := f.target(func(c *Config) { c.Org = "personal" })
		p := mustPlan(t, target, web(nil))
		wantChanges(t, p, "create Machine/web-1")
		if !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "already exists and is empty") }) {
			t.Errorf("warnings are %q", p.Warnings)
		}
	})
}

func TestAdopt(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		m := f.foreign("acme", map[string]any{"fly_process_group": "app"})
		time.Sleep(lag)
		target, _ := f.target(func(c *Config) { c.Adopt = true })
		p := mustPlan(t, target, web(nil))
		wantChanges(t, p, "update Machine/small-sun-1")
		fields := fieldsOf(p.Changes[0])
		if fields["env.GREETING"].New != "hello" || fields["image"].Old != "example/other:v1" {
			t.Errorf("fields are %+v", p.Changes[0].Fields)
		}
		if _, touched := fields["guest.cpus"]; touched {
			t.Error("adopting changes the size nobody asked to change")
		}
		mustApply(t, p)
		if m.sees["THEIRS"] != "yes" || m.sees["GREETING"] != "hello" || m.config["mounts"] == nil || num(object(m.config["guest"])["memory_mb"]) != 1024 {
			t.Errorf("config is %v", m.config)
		}
		// From here on it is ours, also without Adopt.
		target, _ = f.target(nil)
		wantChanges(t, mustPlan(t, target, web(nil)))
		if _, err := target.Plan(t.Context(), web(func(a *deployer.App) { a.Replicas = new(2) })); err == nil || !strings.Contains(err.Error(), "volume") {
			t.Errorf("a second replica of a Machine with a volume: %v", err)
		}
		_, err := target.PlanDestroy(t.Context(), "web")
		wantError(t, err, deployer.ErrNotOwned, "volume vol_1")
	})
}

// TestAdoptNamesWhatGoes checks that the plan of an adoption lists what a foreign Machine loses, also when the Machine itself is replaced.
func TestAdoptNamesWhatGoes(t *testing.T) {
	t.Parallel()
	add := func(f *fake, name, region string, more map[string]any) {
		cfg := map[string]any{
			"image": "example/other:v1", "env": map[string]any{"THEIRS": "their-value", "GREETING": "their-greeting"}, "metadata": map[string]any{"fly_process_group": "app"},
			"guest":    map[string]any{"cpu_kind": "shared", "cpus": 2, "memory_mb": 1024},
			"services": []any{map[string]any{"protocol": "tcp", "internal_port": 9090, "ports": []any{map[string]any{"port": 9090}}}},
		}
		maps.Copy(cfg, more)
		f.request(http.MethodPost, "/apps/web/machines", map[string]any{"name": name, "region": region, "config": cfg})
		time.Sleep(lag)
	}
	start := func(t *testing.T, f *fake) *Target {
		f.push2("example/other:v1")
		f.apps["web"] = &fakeApp{name: "web", org: "acme", secrets: map[string]fakeSecret{}}
		target, _ := f.target(func(c *Config) { c.Adopt = true })
		return target
	}
	wantGone := func(t *testing.T, c deployer.Change, want map[string]string) {
		t.Helper()
		fields := fieldsOf(c)
		for path, old := range want {
			if f, ok := fields[path]; !ok || f.Old != old || f.New != "" {
				t.Errorf("%s: field %s is %+v, want it to lose %q", c.Resource, path, f, old)
			}
		}
		for _, f := range c.Fields {
			if strings.Contains(f.Old, "their-") {
				t.Errorf("%s shows a value of someone else: %+v", c.Resource, f)
			}
		}
	}
	t.Run("the service", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target := start(t, f)
			add(f, "sun", "nrt", nil)
			p := mustPlan(t, target, web(nil))
			wantChanges(t, p, "update Machine/sun")
			wantGone(t, p.Changes[0], map[string]string{"services[0].internal_port": "9090", "services[0].protocol": "tcp", "services[0].ports[0].port": "9090"})
			if g := fieldsOf(p.Changes[0])["env.GREETING"]; g.Old != redact.Mask || g.New != "hello" {
				t.Errorf("GREETING is %+v", g)
			}
		})
	})
	t.Run("a Machine too many", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target := start(t, f)
			add(f, "sun-1", "nrt", nil)
			add(f, "sun-2", "nrt", map[string]any{"schedule": "daily"})
			p := mustPlan(t, target, web(func(a *deployer.App) { a.Replicas = new(1) }))
			wantChanges(t, p, "update Machine/sun-1", "delete Machine/sun-2")
			wantGone(t, p.Changes[1], map[string]string{"region": "nrt", "image": "example/other:v1", "schedule": redact.Mask, "services[0].internal_port": "9090"})
			// Theirs is kept by the Machine that stays, so nothing is lost with this one.
			if f, listed := fieldsOf(p.Changes[1])["env.THEIRS"]; listed {
				t.Errorf("THEIRS is listed as lost: %+v", f)
			}
			mustApply(t, p)
			f.wantMachines("web", "sun-1 started")
		})
	})
	t.Run("a Machine in another region", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target := start(t, f)
			add(f, "sun", "fra", nil)
			p := mustPlan(t, target, web(nil))
			wantChanges(t, p, "create Machine/web-1", "delete Machine/sun")
			wantGone(t, p.Changes[1], map[string]string{"region": "fra", "image": "example/other:v1", "services[0].internal_port": "9090"})
		})
	})
	t.Run("containers", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target := start(t, f)
			add(f, "sun", "nrt", map[string]any{"containers": []any{map[string]any{"name": "app", "image": "example/other:v1"}}})
			without, _ := f.target(nil)
			for _, target := range []*Target{without, target} {
				_, err := target.Plan(t.Context(), web(nil))
				if wantError(t, err, deployer.ErrNotOwned, "Machine/sun runs several containers"); errors.Is(err, deployer.ErrAdoptable) {
					t.Errorf("Adopt does not help here, but the error says it does: %v", err)
				}
			}
		})
	})
}

func TestDestroy(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, w := f.target(func(c *Config) { c.Public = true })
		deploy(t, target, web(func(a *deployer.App) {
			a.Replicas = new(2)
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("s3cret-value")}
		}))
		time.Sleep(lag)
		p, err := target.PlanDestroy(t.Context(), "web")
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, p, "delete Machine/web-1", "delete Machine/web-2", "delete IPAddress/66.241.125.1", "delete IPAddress/2a09:8280:1::2", "delete Secrets/web", "delete App/web")
		mustApply(t, p)
		if slices.ContainsFunc(w.writes, func(s string) bool {
			return strings.HasPrefix(s, "DELETE /v1/apps/web/machines/") && !strings.HasSuffix(s, "/lease")
		}) {
			t.Error("Machines were deleted one by one, which could leave an app nobody can recognize as ours")
		}
		if f.app("web") != nil {
			t.Error("the app is still there")
		}
		if st := f.status(target); st.State != deployer.Absent {
			t.Errorf("status is %+v", st)
		}
		p, err = target.PlanDestroy(t.Context(), "web")
		if err != nil || !p.Empty() || p.Apply(t.Context(), nil) != nil {
			t.Errorf("destroying nothing: %v", err)
		}
		deploy(t, target, web(nil))
	})
}

func TestDestroyRefused(t *testing.T) {
	t.Parallel()
	add := map[string]func(a *fakeApp){
		"volume vol_9":            func(a *fakeApp) { a.volumes = []map[string]any{{"id": "vol_9", "name": "data"}} },
		"certificate example.com": func(a *fakeApp) { a.certs = []string{"example.com"} },
	}
	for what, add := range add {
		for _, late := range []bool{false, true} { // whether it appears only after the plan
			t.Run(fmt.Sprintf("%s/late=%t", what, late), func(t *testing.T) {
				t.Parallel()
				inFake(t, quirks{}, func(t *testing.T, f *fake) {
					target, w := f.target(func(c *Config) { c.Adopt = true })
					deploy(t, target, web(nil))
					time.Sleep(lag)
					if !late {
						add(f.apps["web"])
					}
					p, err := target.PlanDestroy(t.Context(), "web")
					if late {
						if err != nil {
							t.Fatal(err)
						}
						add(f.apps["web"])
						err = p.Apply(t.Context(), nil)
					}
					wantError(t, err, deployer.ErrNotOwned, what)
					if slices.Contains(w.writes, "DELETE /v1/apps/web") {
						t.Error("the app was deleted")
					}
					f.wantMachines("web", "web-1 started")
				})
			})
		}
	}
	t.Run("another Machine since the plan", func(t *testing.T) {
		t.Parallel()
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target, _ := f.target(nil)
			deploy(t, target, web(nil))
			time.Sleep(lag)
			p, err := target.PlanDestroy(t.Context(), "web")
			if err != nil {
				t.Fatal(err)
			}
			f.request(http.MethodPost, "/apps/web/machines", map[string]any{"name": "theirs", "region": "nrt", "config": map[string]any{"image": "example/web:v1", "guest": map[string]any{"cpu_kind": "shared", "cpus": 1, "memory_mb": 256}}})
			wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale)
			_, err = target.PlanDestroy(t.Context(), "web")
			wantError(t, err, deployer.ErrNotOwned, "theirs")
		})
	})
}

func TestReplicas(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, w := f.target(func(c *Config) { c.Public = true })
		scale := func(n *int, changes []string, machines ...string) *deployer.Plan {
			t.Helper()
			p := deploy(t, target, web(func(a *deployer.App) { a.Replicas = n }))
			wantChanges(t, p, changes...)
			f.wantMachines("web", machines...)
			wantChanges(t, mustPlan(t, target, web(func(a *deployer.App) { a.Replicas = n })))
			wantChanges(t, mustPlan(t, target, web(nil)))
			return p
		}
		scale(nil, []string{"create App/web", "create IPAddress/shared_v4", "create IPAddress/v6", "create Machine/web-1"}, "web-1 started")
		first := f.status(target).Release
		scale(new(3), []string{"create Machine/web-2", "create Machine/web-3"}, "web-1 started", "web-2 started", "web-3 started")
		scale(new(2), []string{"delete Machine/web-3"}, "web-1 started", "web-2 started")

		scale(new(0), []string{"update Machine/web-1", "update Machine/web-2"}, "web-1 stopped", "web-2 stopped")
		if st := f.status(target); st.State != deployer.Idle || st.Wanted != 0 || st.Ready != 0 {
			t.Errorf("status when stopped is %+v", st)
		}
		for _, m := range f.machines("web") {
			// Fly Proxy would start them again at the next visitor otherwise.
			if objects(m.config["services"])[0]["autostart"] != false {
				t.Errorf("%s still starts by itself", m.name)
			}
		}
		// An update of a stopped app keeps it stopped.
		p := deploy(t, target, web(func(a *deployer.App) { a.Env["GREETING"] = "hi" }))
		wantChanges(t, p, "update Machine/web-1", "update Machine/web-2")
		f.wantMachines("web", "web-1 stopped", "web-2 stopped")
		deploy(t, target, web(nil))

		scale(new(1), []string{"update Machine/web-1", "delete Machine/web-2"}, "web-1 started")
		if m := f.machines("web")[0]; objects(m.config["services"])[0]["autostart"] != true || m.sees["GREETING"] != "hello" {
			t.Errorf("config after resuming is %v", m.config)
		}
		if first == "" || w.sent("/web/machines") == 0 {
			t.Error("nothing was deployed")
		}
	})
}

// TestScalingIsNoRelease checks that only a new configuration makes a new release.
func TestScalingIsNoRelease(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		first := f.status(target).Release
		for _, n := range []int{2, 0, 2, 1} {
			deploy(t, target, web(func(a *deployer.App) { a.Replicas = new(n) }))
			if got := f.status(target).Release; got != first {
				t.Errorf("%d replicas made release %s", n, got)
			}
		}
		releases, err := target.Releases(t.Context(), "web")
		if err != nil || len(releases) != 1 {
			t.Errorf("releases are %+v, %v", releases, err)
		}
	})
}

func TestDrift(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		m := f.machines("web")[0]
		f.edit(m, func(cfg map[string]any) {
			object(cfg["env"])["GREETING"] = "their token"
			object(cfg["guest"])["memory_mb"] = 512
			cfg["init"] = map[string]any{"swap_size_mb": 512, "tty": true}
		})
		p := mustPlan(t, target, web(func(a *deployer.App) { a.Image = "example/web:v2" }))
		wantChanges(t, p, "update Machine/web-1")
		fields := fieldsOf(p.Changes[0])
		if g := fields["env.GREETING"]; !g.Drift || g.New != "hello" {
			t.Errorf("GREETING is %+v", g)
		}
		if g := fields["image"]; g.Drift || g.New != "example/web:v2" {
			t.Errorf("image is %+v", g)
		}
		if len(fields) != 2 {
			t.Errorf("fields are %+v", p.Changes[0].Fields)
		}
		mustApply(t, p)
		// What the plan did not mention is still there: the size, because Config left it open, and a field fly-go may not know.
		if num(object(m.config["guest"])["memory_mb"]) != 512 || object(m.config["init"])["swap_size_mb"] == nil {
			t.Errorf("config is %v", m.config)
		}
	})
}

// TestPatchedVolume mounts a volume. Fly adds what it knows about the volume to the config, and that is no difference.
func TestPatchedVolume(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(func(c *Config) {
			c.MachinePatch = json.RawMessage(`{"mounts": [{"volume": "vol_1", "path": "/data"}]}`)
		})
		deploy(t, target, web(nil))
		wantChanges(t, mustPlan(t, target, web(nil)))
		other, _ := f.target(func(c *Config) {
			c.MachinePatch = json.RawMessage(`{"mounts": [{"volume": "vol_1", "path": "/files"}]}`)
		})
		wantChanges(t, mustPlan(t, other, web(nil)), "update Machine/web-1")
	})
}

func TestMachinePatch(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		patch := func(s string) func(*Config) { return func(c *Config) { c.MachinePatch = json.RawMessage(s) } }
		target, _ := f.target(patch(`{"init": {"cmd": ["serve", "--password=hunter2"]}, "env": {"PATCHED": "patched-value"}, "guest": {"memory_mb": 512}, "metadata": {"team": "core"}}`))
		p := mustPlan(t, target, web(nil))
		out, _ := json.Marshal(p.Changes)
		if strings.Contains(string(out), "hunter2") || strings.Contains(string(out), "patched-value") {
			t.Errorf("the diff shows a patch value: %s", out)
		}
		if _, listed := fieldsOf(p.Changes[1])["env.PATCHED"]; !listed {
			t.Errorf("the diff does not name what the patch sets: %+v", p.Changes[1].Fields)
		}
		mustApply(t, p)
		m := f.machines("web")[0]
		if m.sees["PATCHED"] != "patched-value" || num(object(m.config["guest"])["memory_mb"]) != 512 || object(m.config["init"])["cmd"] == nil {
			t.Errorf("config is %v", m.config)
		}
		wantChanges(t, mustPlan(t, target, web(nil)))

		// Taking the patch away takes away what it set.
		target, _ = f.target(nil)
		deploy(t, target, web(nil))
		if env := object(m.config["env"]); env["PATCHED"] != nil || object(m.config["init"])["cmd"] != nil || object(m.config["metadata"])["team"] != nil || num(object(m.config["guest"])["memory_mb"]) != 256 {
			t.Errorf("config is %v", m.config)
		}

		for patched, want := range map[string]string{
			`{"image": "evil"}`:                         "image",
			`{"image": null}`:                           "image",
			`{"metadata": null}`:                        "metadata",
			`{"metadata": {"nsgo_deployer": "other"}}`:  "metadata.nsgo_deployer",
			`{"metadata": {"nsgo_secrets_set": "{}"}}`:  "metadata.nsgo_secrets_set",
			`{"containers": [{"name": "x"}]}`:           "containers",
			`{"image": "evil", "init": {"tty": false}}`: "image",
		} {
			target, _ := f.target(patch(patched))
			if _, err := target.Plan(t.Context(), web(nil)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("patch %s: %v", patched, err)
			}
		}
		target, _ = f.target(patch(`{"checks": null}`))
		if p := mustPlan(t, target, web(nil)); !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "health check") }) {
			t.Errorf("no warning about the lost health check: %q", p.Warnings)
		}
	})
}

func TestUnhealthy(t *testing.T) {
	want := map[string][]string{
		"sick":  {"critical", "connection refused"},
		"crash": {"exited with code 1", "panic: no config"},
		"mute":  {"not healthy after 5m0s"},
	}
	for behaviour, words := range want {
		for _, public := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/public=%t", behaviour, public), func(t *testing.T) {
				inBoth(t, func(t *testing.T, f *fake) {
					f.push("example/web:bad", behaviour)
					target, _ := f.target(func(c *Config) { c.Public = public })
					app := web(func(a *deployer.App) { a.Replicas = new(2) })
					deploy(t, target, app)
					good := f.status(target).Release

					app.Image = "example/web:bad"
					err := mustPlan(t, target, app).Apply(t.Context(), nil)
					wantError(t, err, deployer.ErrUnhealthy, words...)
					// The other Machine still serves the old release.
					if m := f.machines("web")[1]; m.boots != 1 || m.state != "started" {
						t.Errorf("web-2 was started %d times and is %s", m.boots, m.state)
					}
					if st := f.status(target); st.State == deployer.Running || len(st.Problems) == 0 || st.Ready != 1 {
						t.Errorf("status is %+v", st)
					}
					// Planning the same again does not touch the good Machine either.
					wantError(t, mustPlan(t, target, app).Apply(t.Context(), nil), deployer.ErrUnhealthy)
					if m := f.machines("web")[1]; m.boots != 1 {
						t.Errorf("web-2 was started %d times", m.boots)
					}

					p, err := target.PlanRollback(t.Context(), "web", good)
					if err != nil {
						t.Fatal(err)
					}
					mustApply(t, p)
					if st := f.status(target); st.State != deployer.Running || st.Ready != 2 {
						t.Errorf("status after the rollback is %+v", st)
					}
					releases, err := target.Releases(t.Context(), "web")
					if err != nil {
						t.Fatal(err)
					}
					for _, r := range releases {
						if r.Healthy != (r.Image != app.Image) {
							t.Errorf("release of %s: healthy is %t", r.Image, r.Healthy)
						}
					}
				})
			})
		}
	}
}

// TestStatusOfACrashLoop looks at every moment between two crashes, when the Machine is starting, or started and not yet over.
func TestStatusOfACrashLoop(t *testing.T) {
	for _, path := range []string{"/healthz", ""} {
		t.Run("path "+path, func(t *testing.T) {
			inBoth(t, func(t *testing.T, f *fake) {
				f.push("example/web:bad", "crash")
				target, _ := f.target(nil)
				app := web(func(a *deployer.App) { a.Image, a.HealthPath = "example/web:bad", path })
				wantError(t, mustPlan(t, target, app).Apply(t.Context(), nil), deployer.ErrUnhealthy)
				for range 60 {
					if st := f.status(target); st.State != deployer.Failing || st.Ready != 0 || !strings.Contains(strings.Join(st.Problems, " "), "exited with code 1") {
						t.Fatalf("Machine is %s, status %+v", f.machines("web")[0].state, st)
					}
					time.Sleep(700 * time.Millisecond)
				}
				deploy(t, target, web(func(a *deployer.App) { a.HealthPath = path }))
				time.Sleep(time.Minute)
				if st := f.status(target); st.State != deployer.Running || len(st.Problems) > 0 {
					t.Errorf("after the repair the status is %+v", st)
				}
			})
		})
	}
}

// TestLastLinesAreOfThisDeploy fails twice in a row for different reasons. Fly keeps the lines of both, and sends the oldest first.
func TestLastLinesAreOfThisDeploy(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:bad", "crash")
		target, _ := f.target(nil)
		for _, greeting := range []string{"one", "two"} {
			app := web(func(a *deployer.App) { a.Image, a.Env["GREETING"] = "example/web:bad", greeting })
			err := mustPlan(t, target, app).Apply(t.Context(), nil)
			wantError(t, err, deployer.ErrUnhealthy, "started "+greeting)
			if n := strings.Count(err.Error(), "panic: no config"); n < 2 {
				t.Errorf("the lines have %d of the crashes: %v", n, err)
			}
			if greeting == "two" && strings.Contains(err.Error(), "started one") {
				t.Errorf("the lines are of the deploy before: %v", err)
			}
		}
	})
}

// TestFirstMachineFails checks that a broken first deploy stops after one Machine.
func TestFirstMachineFails(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:bad", "crash")
		target, _ := f.target(nil)
		app := web(func(a *deployer.App) { a.Image, a.HealthPath, a.Replicas = "example/web:bad", "", new(3) })
		wantError(t, mustPlan(t, target, app).Apply(t.Context(), nil), deployer.ErrUnhealthy)
		if got := f.machines("web"); len(got) != 1 {
			t.Errorf("%d Machines were made of a broken release", len(got))
		}
	})
}

func TestRollback(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(func(c *Config) { c.Public = true })
		app := web(func(a *deployer.App) {
			a.Replicas, a.Env["ONLY_V1"] = new(2), "yes"
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("old-value")}
		})
		deploy(t, target, app)
		time.Sleep(lag)
		first := f.status(target).Release
		oldDigest := f.registry["example/web:v1"]

		app = web(func(a *deployer.App) {
			a.Image, a.Replicas = "example/web:v2", new(3)
			a.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("new-value")}
		})
		deploy(t, target, app)
		time.Sleep(lag)
		second := f.status(target).Release
		f.push("example/web:v1", "crash") // the tag moves to something broken

		p, err := target.PlanRollback(t.Context(), "web", first)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, p, "update Machine/web-1", "update Machine/web-2", "update Machine/web-3")
		moved := slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "digest") })
		if moved != f.noOldDigest {
			t.Errorf("warnings are %q", p.Warnings)
		}
		if f.noOldDigest {
			return // the plan had to say it might bring back something else, and here it would
		}
		mustApply(t, p)
		for _, m := range f.machines("web") {
			// The old image and env, but today's secret and replicas.
			if m.config["image"] != "example/web@"+oldDigest || m.sees["ONLY_V1"] != "yes" || m.sees["API_KEY"] != "new-value" {
				t.Errorf("%s runs %v with %v", m.name, m.config["image"], m.sees)
			}
		}
		releases, err := target.Releases(t.Context(), "web")
		if err != nil || len(releases) != 3 || !releases[0].Current || releases[1].ID != second || releases[2].ID != first || releases[2].NoRollback != "" {
			t.Errorf("releases are %+v, %v", releases, err)
		}

		// Forward again.
		p, err = target.PlanRollback(t.Context(), "web", second)
		if err != nil {
			t.Fatal(err)
		}
		mustApply(t, p)
		if m := f.machines("web")[2]; m.sees["ONLY_V1"] != "" || !strings.HasPrefix(str(m.config["image"]), "example/web@") {
			t.Errorf("%s runs %v with %v", m.name, m.config["image"], m.sees)
		}

		_, err = target.PlanRollback(t.Context(), "web", "no-such-release")
		wantError(t, err, deployer.ErrNoRelease)
	})
}

func TestRollbackImageGone(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		// An image in Fly's own registry, which needs the token and is where images disappear.
		f.push("registry.fly.io/web:v1", "ok")
		target, w := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) { a.Image = "registry.fly.io/web:v1" }))
		first := f.status(target).Release
		deploy(t, target, web(func(a *deployer.App) { a.Image = "example/web:v2" }))

		// It goes between plan and apply.
		p, err := target.PlanRollback(t.Context(), "web", first)
		if err != nil {
			t.Fatal(err)
		}
		f.purge("registry.fly.io/web:v1")
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrNoRelease, "manifest unknown")

		// It is gone before the plan.
		sent := len(w.writes)
		_, err = target.PlanRollback(t.Context(), "web", first)
		wantError(t, err, deployer.ErrNoRelease, "registry.fly.io/web")
		releases, err := target.Releases(t.Context(), "web")
		if err != nil || len(releases) != 2 || releases[0].NoRollback != "" || !strings.Contains(releases[1].NoRollback, "no longer exists") {
			t.Errorf("releases are %+v, %v", releases, err)
		}
		if len(w.writes) != sent {
			t.Error("looking wrote something")
		}
		if st := f.status(target); st.State != deployer.Running || st.Image != "example/web:v2" {
			t.Errorf("status is %+v", st)
		}
	})
}

// TestRefusedImage checks that Fly's own words about an image it cannot pull reach the user.
func TestRefusedImage(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		err := mustPlan(t, target, web(func(a *deployer.App) { a.Image = "example/private:v1" })).Apply(t.Context(), nil)
		if err == nil || !strings.Contains(err.Error(), "failed to get manifest example/private:v1: manifest unknown") {
			t.Fatalf("got %v", err)
		}
		// The empty app that is left does not stand in the way.
		time.Sleep(lag)
		deploy(t, target, web(nil))
	})
}

func TestCancel(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		ctx, cancel := context.WithCancel(t.Context())
		err := mustPlan(t, target, web(nil)).Apply(ctx, func(e deployer.Event) {
			if e.Done && strings.Contains(e.Message, "created Machine") {
				cancel()
			}
		})
		wantError(t, err, context.Canceled)
		if m := f.machines("web"); len(m) != 1 || m[0].lease != nil {
			t.Fatalf("Machines after cancelling: %q", f.names("web"))
		}
		time.Sleep(lag)
		// The Machine went on by itself, and an empty plan waits for it.
		p := deploy(t, target, web(nil))
		wantChanges(t, p)
	})
}

func TestRegionMove(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) { a.Replicas = new(2) }))
		moved, _ := f.target(func(c *Config) { c.Region = "fra" })
		p := deploy(t, moved, web(nil))
		wantChanges(t, p, "create Machine/web-3", "create Machine/web-4", "delete Machine/web-1", "delete Machine/web-2")
		for _, m := range f.machines("web") {
			if m.region != "fra" {
				t.Errorf("%s is in %s", m.name, m.region)
			}
		}
	})
}

func TestUnreachableHost(t *testing.T) {
	t.Parallel()
	inFake(t, quirks{}, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) { a.Replicas = new(2) }))
		f.machines("web")[0].host = "unreachable"
		if st := f.status(target); st.State != deployer.Failing || len(st.Problems) != 1 || st.Ready != 1 || st.Image == "" {
			t.Errorf("status is %+v", st)
		}
		if _, err := target.Plan(t.Context(), web(nil)); err == nil || !strings.Contains(err.Error(), "cannot reach the host of Machine/web-1") {
			t.Errorf("got %v", err)
		}
	})
}

func TestLogs(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		start := time.Now()
		for i := range 120 {
			f.entries = append(f.entries, logEntry{"web", "m1", fmt.Sprintf("line %d\n", i), start.Add(time.Duration(i) * time.Second)})
		}
		f.apps["web"] = &fakeApp{name: "web", org: "acme"}
		time.Sleep(2 * time.Minute)
		read := func(ctx context.Context, opts deployer.LogOptions, limit int) (lines []deployer.LogLine, err error) {
			for line, e := range target.Logs(ctx, "web", opts) {
				if e != nil {
					return lines, e
				}
				if lines = append(lines, line); len(lines) == limit {
					break
				}
			}
			return lines, nil
		}
		all, err := read(t.Context(), deployer.LogOptions{}, 0)
		if err != nil || len(all) != 120 || all[119].Text != "line 119" || all[7].Instance != "m1" || !all[7].Time.Equal(start.Add(7*time.Second)) {
			t.Errorf("got %d lines, %v", len(all), err)
		}
		some, err := read(t.Context(), deployer.LogOptions{Since: start.Add(99500 * time.Millisecond)}, 0)
		if err != nil || len(some) != 20 || some[0].Text != "line 100" {
			t.Errorf("got %d lines, %v", len(some), err)
		}
		time.AfterFunc(time.Minute, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.entries = append(f.entries, logEntry{"web", "m1", "late", time.Now()})
		})
		followed, err := read(t.Context(), deployer.LogOptions{Follow: true}, 121)
		if err != nil || followed[120].Text != "late" {
			t.Errorf("got %d lines, %v", len(followed), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if _, err := read(ctx, deployer.LogOptions{Follow: true}, 0); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("cancelled follow ended with %v", err)
		}

		// Without an app there are no lines, and that is no error, also when it goes away while someone reads.
		time.AfterFunc(time.Minute, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.apps, "web")
		})
		if _, err := read(t.Context(), deployer.LogOptions{Follow: true}, 0); err != nil {
			t.Errorf("following an app that is destroyed ended with %v", err)
		}
		if lines, err := read(t.Context(), deployer.LogOptions{}, 0); len(lines) != 0 || err != nil {
			t.Errorf("an app that does not exist has %d lines, %v", len(lines), err)
		}
	})
}

// chain returns the text of err and of every error that unwrapping leads to, which is what an error reporter sends.
func chain(err error) string {
	if err == nil {
		return ""
	}
	text := fmt.Sprintf("%v\n%+v\n", err, err)
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		text += chain(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, next := range e.Unwrap() {
			text += chain(next)
		}
	}
	return text
}

// TestPrintingATarget logs a target the ways a program may do it. The target knows credentials.
func TestPrintingATarget(t *testing.T) {
	t.Parallel()
	target, err := New(Config{Token: deployer.NewSecret("FlyV1 fm2_MARKER"), Org: "acme", Region: "nrt", MachinePatch: json.RawMessage(`{"env": {"KEY": "MARKER"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	target.hide("app-secret-MARKER")
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Info("deploying", "target", target)
	fmt.Fprintf(&out, "%v|%+v|%#v|%s|%x", target, target, target, target, target)
	if got, want := out.String(), "Fly.io organization acme, region nrt"; strings.Contains(got, "MARKER") || strings.Count(got, want) != 6 {
		t.Errorf("got  %s\nwant %s 6 times and nothing else", got, want)
	}
}

// TestNoLeaks puts a marker into everything that may be secret and searches all output for it.
func TestNoLeaks(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		const marker = "MARKER"
		var out []string
		see := func(v any, err error) {
			b, _ := json.Marshal(v)
			out = append(out, string(b), fmt.Sprintf("%+v", v), chain(err))
		}
		f.push("example/web:bad", "crash")
		f.push("example/web:sick", "sick")
		patch := `{"env": {"PATCHED": "patch-` + marker + `"}, "init": {"cmd": ["run", "--key=cmd-` + marker + `"]}, "files": [{"guest_path": "/x", "raw_value": "file-` + marker + `"}]}`
		target, _ := f.target(func(c *Config) { c.Public, c.MachinePatch = true, json.RawMessage(patch) })
		secrets := func(n int) map[string]deployer.Secret {
			return map[string]deployer.Secret{"API_KEY": deployer.NewSecret(fmt.Sprintf("key %d/%s", n, marker)), "PEM": deployer.NewSecret(fmt.Sprintf("-----BEGIN-----\n%s-line-%d\n-----END-----", marker, n))}
		}
		run := func(p *deployer.Plan, err error) {
			see(p, err)
			if err == nil {
				err := p.Apply(t.Context(), func(e deployer.Event) { see(e, nil) })
				see(nil, err)
				if failed, ok := errors.AsType[*deployer.ApplyError](err); ok {
					see(failed.Done, nil)
				}
			}
			time.Sleep(lag)
			see(target.Status(t.Context(), "web"))
			see(target.Releases(t.Context(), "web"))
			for line, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
				see(line, err)
			}
		}
		for i, image := range []string{"v1", "v2", "bad", "sick", "missing"} {
			run(target.Plan(t.Context(), web(func(a *deployer.App) { a.Image, a.Secrets = "example/web:"+image, secrets(i) })))
		}
		if m := f.machines("web"); len(m) != 1 || !strings.Contains(fmt.Sprint(m[0].sees, m[0].config), marker) {
			t.Fatal("the markers never reached the container, so this test proves nothing")
		}
		// Somebody else's additions are unknown, so their values count as secret too.
		f.edit(f.machines("web")[0], func(cfg map[string]any) {
			object(cfg["env"])["THEIRS"] = "their-" + marker
			object(cfg["env"])["PATCHED"] = "changed-" + marker
		})
		run(target.Plan(t.Context(), web(func(a *deployer.App) { a.Secrets = keep("API_KEY", "PEM") })))
		if releases, err := target.Releases(t.Context(), "web"); err == nil {
			run(target.PlanRollback(t.Context(), "web", releases[len(releases)-1].ID))
		}
		run(target.PlanDestroy(t.Context(), "web"))

		all := strings.Join(out, "\n")
		for _, hidden := range []string{marker, "TOKENTOKEN"} {
			if i := strings.Index(all, hidden); i >= 0 {
				t.Errorf("%s leaked: ...%s...", hidden, all[max(0, i-300):min(len(all), i+60)])
			}
		}
		if !strings.Contains(all, "keeps crashing") || !strings.Contains(all, "panic: no config, token is [secret]") {
			t.Error("the failing release was not reported")
		}
	})
}

func TestConfig(t *testing.T) {
	t.Parallel()
	good := Config{Token: deployer.NewSecret(testToken), Org: "acme", Region: "nrt"}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	for want, change := range map[string]func(*Config){
		"token":        func(c *Config) { c.Token = deployer.Secret{} },
		"org":          func(c *Config) { c.Org = "" },
		"region":       func(c *Config) { c.Region = "any" },
		"cpus":         func(c *Config) { c.CPUs = -1 },
		"memoryMB":     func(c *Config) { c.MemoryMB = 300 },
		"machinePatch": func(c *Config) { c.MachinePatch = json.RawMessage(`["hunter2"]`) },
	} {
		cfg := good
		change(&cfg)
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// TestNoKubernetes keeps the promise that using one platform does not link another one's client.
func TestNoKubernetes(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for pkg := range strings.Lines(string(out)) {
		if strings.HasPrefix(pkg, "k8s.io") || strings.HasPrefix(pkg, "sigs.k8s.io") {
			t.Errorf("fly imports %s", strings.TrimSpace(pkg))
		}
	}
}

// TestTwoUpdates checks that two people updating at once do not mix their releases.
func TestTwoUpdates(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) { a.Replicas = new(2) }))
		time.Sleep(lag)
		var plans [2]*deployer.Plan
		for i := range plans {
			target, _ := f.target(nil)
			plans[i] = mustPlan(t, target, web(func(a *deployer.App) { a.Env["GREETING"] = fmt.Sprintf("from %d", i) }))
		}
		var errs [2]error
		var wg sync.WaitGroup
		for i, p := range plans {
			wg.Go(func() { errs[i] = p.Apply(t.Context(), nil) })
		}
		wg.Wait()
		winner := slices.Index(errs[:], nil)
		if winner < 0 {
			t.Fatalf("nobody won: %v", errs)
		}
		wantError(t, errs[1-winner], deployer.ErrStale)
		for _, m := range f.machines("web") {
			if m.sees["GREETING"] != fmt.Sprintf("from %d", winner) {
				t.Errorf("%s runs the loser's release", m.name)
			}
		}
	})
}

func TestStoppedByHand(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		worker := func(n *int) deployer.App {
			return web(func(a *deployer.App) { a.Port, a.HealthPath, a.Replicas = 0, "", n })
		}
		deploy(t, target, worker(nil))
		m := f.machines("web")[0]
		stop := func() {
			f.request(http.MethodPost, "/apps/web/machines/"+m.id+"/stop", nil)
			time.Sleep(lag)
		}
		stop()
		if st := f.status(target); st.State != deployer.Idle || len(st.Problems) != 1 {
			t.Errorf("status is %+v", st)
		}
		p := deploy(t, target, worker(nil))
		wantChanges(t, p, "update Machine/web-1")
		if got := fmt.Sprint(p.Changes[0].Fields); got != "[{state stopped started false}]" || len(m.versions) != 1 && !f.metaVersions {
			t.Errorf("fields are %s and there are %d versions", got, len(m.versions))
		}
		f.wantMachines("web", "web-1 started")

		// Asking for 0 of an app that happens to be stopped still has to be recorded, or the next plan would start it.
		stop()
		wantChanges(t, deploy(t, target, worker(new(0))), "update Machine/web-1")
		wantChanges(t, mustPlan(t, target, worker(nil)))
		f.request(http.MethodPost, "/apps/web/machines/"+m.id+"/start", nil)
		time.Sleep(lag)
		wantChanges(t, deploy(t, target, worker(nil)), "update Machine/web-1")
		f.wantMachines("web", "web-1 stopped")
	})
}

// TestSize checks that the size follows Config, and stays as it is where Config says nothing.
func TestSize(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		steps := []struct {
			cpus, mem         int
			patch             string
			wantCPUs, wantMem int
		}{{2, 0, "", 2, 512}, {0, 1024, "", 2, 1024}, {0, 0, "", 2, 1024}, {1, 0, `{"guest": {"cpu_kind": "performance", "memory_mb": 2048}}`, 1, 2048}, {4, 0, "", 4, 1024}}
		for _, s := range steps {
			target, _ := f.target(func(c *Config) { c.CPUs, c.MemoryMB, c.MachinePatch = s.cpus, s.mem, json.RawMessage(s.patch) })
			deploy(t, target, web(nil))
			g := object(f.machines("web")[0].config["guest"])
			if num(g["cpus"]) != s.wantCPUs || num(g["memory_mb"]) != s.wantMem {
				t.Errorf("%+v made %v", s, g)
			}
		}
	})
}

func TestJobThatEnds(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:once", "once")
		app := web(func(a *deployer.App) { a.Image, a.Port, a.HealthPath = "example/web:once", 0, "" })
		target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(`{"restart": {"policy": "no"}}`) })
		deploy(t, target, app)
		f.wantMachines("web", "web-1 stopped")
		if st := f.status(target); st.State != deployer.Idle || len(st.Problems) > 0 {
			t.Errorf("status is %+v", st)
		}
		if releases, err := target.Releases(t.Context(), "web"); err != nil || len(releases) != 1 || !releases[0].Healthy {
			t.Errorf("releases are %+v, %v", releases, err)
		}
		wantChanges(t, mustPlan(t, target, app))
		time.Sleep(lag)
		// Without the patch the same container is one that does not stay up.
		target, _ = f.target(nil)
		wantError(t, mustPlan(t, target, app).Apply(t.Context(), nil), deployer.ErrUnhealthy)
	})
}

// TestIdleMachineProvesNothing updates Machines that Fly stops while nobody uses them. Fly leaves a stopped one stopped, and then nothing is known about the release.
func TestIdleMachineProvesNothing(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:broken", "crash")
		target, _ := f.target(func(c *Config) {
			c.MachinePatch = json.RawMessage(`{"services": [{"protocol": "tcp", "internal_port": 8080, "autostart": true, "autostop": "stop", "ports": [{"port": 443, "handlers": ["tls", "http"]}]}]}`)
		})
		healthy := func(want ...bool) {
			t.Helper()
			releases, err := target.Releases(t.Context(), "web")
			var got []bool
			for _, r := range releases {
				got = append(got, r.Healthy)
			}
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("releases are healthy: %v, want %v, %v", got, want, err)
			}
		}
		deploy(t, target, web(nil))
		healthy(true)
		f.request(http.MethodPost, "/apps/web/machines/"+f.machines("web")[0].id+"/stop", nil)
		time.Sleep(lag)
		var said []string
		p := mustPlan(t, target, web(func(a *deployer.App) { a.Image = "example/web:broken" }))
		if err := p.Apply(t.Context(), func(e deployer.Event) { said = append(said, e.Message) }); err != nil {
			t.Fatal(err)
		}
		f.wantMachines("web", "web-1 stopped")
		healthy(false, true)
		if !slices.ContainsFunc(said, func(s string) bool { return strings.Contains(s, "whether it works is not known yet") }) {
			t.Errorf("no word about it in %q", said)
		}

		// It is known as soon as the Machine runs.
		deploy(t, target, web(func(a *deployer.App) { a.Image = "example/web:v2" }))
		healthy(false, false, true)
		f.request(http.MethodPost, "/apps/web/machines/"+f.machines("web")[0].id+"/start", nil)
		time.Sleep(maxStart)
		healthy(true, false, true)
	})
}

// slowUpdate holds back the answer to an update until Fly shows the Machine stopped in the middle of it.
type slowUpdate struct {
	http.RoundTripper
	armed *atomic.Bool
}

func (s slowUpdate) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.RoundTripper.RoundTrip(r)
	if path := strings.Split(r.URL.Path, "/"); r.Method == http.MethodPost && len(path) == 6 && path[4] == "machines" && s.armed.Swap(false) {
		time.Sleep(1500 * time.Millisecond)
	}
	return resp, err
}

// TestStoppedDuringTheUpdate has a running Machine that may stop by itself. Being stopped for a moment while it is updated does not mean that the new release may rest.
func TestStoppedDuringTheUpdate(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:broken", "crash")
		slow := slowUpdate{armed: &atomic.Bool{}}
		target, _ := f.target(func(c *Config) {
			c.MachinePatch = json.RawMessage(`{"restart": {"policy": "on-failure"}}`)
			slow.RoundTripper = c.Transport
			c.Transport = slow
		})
		deploy(t, target, web(nil))
		p := mustPlan(t, target, web(func(a *deployer.App) { a.Image = "example/web:broken" }))
		slow.armed.Store(true)
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrUnhealthy, "exited with code 1")
		if slow.armed.Load() {
			t.Error("the Machine was never updated")
		}
	})
}

// TestStoppedSinceThePlan has a job that runs while the plan is made and ends before it is applied. The deploy must not run it again.
func TestStoppedSinceThePlan(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(`{"restart": {"policy": "no"}}`) })
		deploy(t, target, web(nil))
		p := mustPlan(t, target, web(func(a *deployer.App) { a.Image = "example/web:v2" }))
		f.request(http.MethodPost, "/apps/web/machines/"+f.machines("web")[0].id+"/stop", nil)
		time.Sleep(lag)
		mustApply(t, p)
		f.wantMachines("web", "web-1 stopped")
		if n := f.machines("web")[0].boots; n != 1 {
			t.Errorf("the job ran %d times, want once", n)
		}
	})
}

// TestServerErrors checks what happens when Fly answers with an error although it did the work, or because it could not.
func TestServerErrors(t *testing.T) {
	const create = "POST /apps/{app}/machines"
	inBoth(t, func(t *testing.T, f *fake) {
		creates := 0
		f.answer = func(pattern string, r *http.Request) (*apiError, bool) {
			if pattern == create {
				if creates++; creates == 1 {
					return fail(http.StatusServiceUnavailable, "upstream went away"), true
				}
			}
			return nil, false
		}
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		if creates != 1 {
			t.Errorf("the create was sent %d times", creates)
		}
		f.wantMachines("web", "web-1 started")

		// A slow host answers 408 to reads now and then.
		reads := 0
		f.answer = func(pattern string, r *http.Request) (*apiError, bool) {
			if pattern == "GET /apps/{app}/machines/{id}" {
				if reads++; reads%2 == 1 {
					return fail(http.StatusRequestTimeout, "deadline exceeded"), false
				}
			}
			return nil, false
		}
		deploy(t, target, web(func(a *deployer.App) { a.Env["GREETING"] = "hi" }))

		// No room in the region is a 409 like a stale version, but planning again would not help. [spec] status insufficient_capacity
		for _, app := range []deployer.App{web(func(a *deployer.App) { a.Replicas = new(2) }), web(nil)} {
			f.answer = func(pattern string, r *http.Request) (*apiError, bool) {
				if pattern == create || pattern == create+"/{id}" {
					return &apiError{http.StatusConflict, map[string]any{"error": "aborted: insufficient CPUs available to fulfill request", "status": "insufficient_capacity"}}, false
				}
				return nil, false
			}
			err := mustPlan(t, target, app).Apply(t.Context(), nil)
			if err == nil || errors.Is(err, deployer.ErrStale) || !strings.Contains(err.Error(), "insufficient CPUs") {
				t.Errorf("got %v", err)
			}
		}
	})
}

func TestRollbackAcrossChanges(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) {
			a.Env["MODE"] = "was-plain"
			a.Secrets = map[string]deployer.Secret{"DROPPED": deployer.NewSecret("dropped-value")}
		}))
		time.Sleep(lag)
		first := f.status(target).Release
		pinned := "example/web@" + f.registry["example/web:v2"]
		deploy(t, target, web(func(a *deployer.App) {
			a.Image, a.Secrets = pinned, map[string]deployer.Secret{"MODE": deployer.NewSecret("now-secret")}
		}))
		time.Sleep(lag)
		second := f.status(target).Release

		p, err := target.PlanRollback(t.Context(), "web", first)
		if err != nil {
			t.Fatal(err)
		}
		all := strings.Join(p.Warnings, "\n")
		if !strings.Contains(all, "MODE was a plain env variable") || !strings.Contains(all, "DROPPED, which is no longer on Fly") {
			t.Errorf("warnings are %s", all)
		}
		mustApply(t, p) // the fake fails the test if a container gets MODE twice
		if m := f.machines("web")[0]; m.sees["MODE"] != "now-secret" || m.sees["GREETING"] != "hello" {
			t.Errorf("the container sees %v", m.sees)
		}

		// The registry does not answer: that is no reason to refuse, but the plan says so.
		target, _ = f.target(func(c *Config) { c.Transport = noRegistry{f.transport} })
		p, err = target.PlanRollback(t.Context(), "web", second)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "could not check that the image") }) {
			t.Errorf("warnings are %q", p.Warnings)
		}
		mustApply(t, p)
		if m := f.machines("web")[0]; m.config["image"] != pinned {
			t.Errorf("the image is %v", m.config["image"])
		}
		wantChanges(t, mustPlan(t, target, web(func(a *deployer.App) { a.Image, a.Secrets = pinned, keep("MODE") })))
	})
}

type noRegistry struct{ base http.RoundTripper }

func (n noRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "index.docker.io" {
		return nil, errCut
	}
	return n.base.RoundTrip(r)
}

func TestMixedMachines(t *testing.T) {
	t.Parallel()
	add := func(f *fake, name, group string) {
		f.request(http.MethodPost, "/apps/web/machines", map[string]any{"name": name, "region": "nrt", "config": map[string]any{
			"image": "example/web:v1", "metadata": map[string]any{"fly_process_group": group}, "guest": map[string]any{"cpu_kind": "shared", "cpus": 1, "memory_mb": 256},
		}})
		time.Sleep(lag)
	}
	t.Run("a stranger next to ours", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target, _ := f.target(nil)
			deploy(t, target, web(nil))
			add(f, "theirs", "cron")
			p := deploy(t, target, web(func(a *deployer.App) { a.Env["GREETING"] = "hi" }))
			wantChanges(t, p, "update Machine/web-1")
			if !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, "Machine/theirs") }) {
				t.Errorf("warnings are %q", p.Warnings)
			}
			if st := f.status(target); st.Wanted != 1 || st.Ready != 1 {
				t.Errorf("status is %+v", st)
			}
		})
	})
	t.Run("the rest of an adoption", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.apps["web"] = &fakeApp{name: "web", org: "acme"}
			add(f, "sun-1", "app")
			adopting, _ := f.target(func(c *Config) { c.Adopt = true })
			deploy(t, adopting, web(nil))
			add(f, "sun-2", "app")
			add(f, "theirs", "cron")
			target, _ := f.target(nil)
			_, err := target.Plan(t.Context(), web(nil))
			wantError(t, err, deployer.ErrAdoptable, "Machine/sun-2")
			p := deploy(t, adopting, web(nil))
			wantChanges(t, p, "update Machine/sun-2")
			for _, want := range []string{"adopting Machine/sun-2;", "did not create them: Machine/theirs"} {
				if !slices.ContainsFunc(p.Warnings, func(s string) bool { return strings.Contains(s, want) }) {
					t.Errorf("no warning has %q: %q", want, p.Warnings)
				}
			}
			wantChanges(t, mustPlan(t, target, web(nil)))
		})
	})
	t.Run("a console does not make the app theirs", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.apps["web"] = &fakeApp{name: "web", org: "acme"}
			add(f, "console", "fly_app_console")
			target, _ := f.target(nil)
			wantChanges(t, deploy(t, target, web(nil)), "create Machine/web-1")
		})
	})
	t.Run("two process groups", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.apps["web"] = &fakeApp{name: "web", org: "acme"}
			add(f, "a", "app")
			add(f, "b", "worker")
			for _, adopt := range []bool{false, true} {
				target, _ := f.target(func(c *Config) { c.Adopt = adopt })
				_, err := target.Plan(t.Context(), web(nil))
				if wantError(t, err, deployer.ErrNotOwned, "app, worker"); errors.Is(err, deployer.ErrAdoptable) {
					t.Errorf("Adopt %v does not help here, but the error says it does: %v", adopt, err)
				}
			}
		})
	})
	t.Run("destroying an empty app", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			f.apps["web"] = &fakeApp{name: "web", org: "acme"}
			target, _ := f.target(nil)
			_, err := target.PlanDestroy(t.Context(), "web")
			wantError(t, err, deployer.ErrNotOwned, "Adopt")
			target, _ = f.target(func(c *Config) { c.Adopt = true })
			p, err := target.PlanDestroy(t.Context(), "web")
			if err != nil {
				t.Fatal(err)
			}
			mustApply(t, p)
		})
	})
}

// TestHealthIsRemembered checks that a release that worked still counts as healthy when it no longer runs well.
func TestHealthIsRemembered(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		f.request(http.MethodPost, "/apps/web/machines/"+f.machines("web")[0].id+"/stop", nil)
		time.Sleep(lag)
		releases, err := target.Releases(t.Context(), "web")
		if err != nil || len(releases) != 1 || !releases[0].Healthy {
			t.Errorf("releases are %+v, %v", releases, err)
		}
	})
}

// TestPlanDuringCrashLoop plans while a crashing Machine is stopped for a moment. Fly refuses to start it then, and that must not look as if somebody else had changed it.
// slowSecondLook delays the second answer that shows a started Machine.
type slowSecondLook struct {
	http.RoundTripper
	looks *atomic.Int32
}

func (s slowSecondLook) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := s.RoundTripper.RoundTrip(r)
	if err != nil || r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/machines/") {
		return res, err
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	if strings.Contains(string(body), `"state":"started"`) && s.looks.Add(1) == 2 {
		time.Sleep(steady + 2*time.Second)
	}
	return res, err
}

// An answer that took long to arrive describes the Machine as it was when it was asked for, so the travel time does not count as time it stayed up.
func TestCrashBehindASlowAnswer(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:late", "late")
		slow := slowSecondLook{f.transport, new(atomic.Int32)}
		app := web(func(a *deployer.App) { a.Image, a.HealthPath = "example/web:late", "" })
		target, _ := f.target(func(c *Config) { c.Transport = slow })
		p, err := target.Plan(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrUnhealthy, "keeps crashing")
		if slow.looks.Load() < 2 {
			t.Error("no answer was delayed")
		}
	})
}

func TestPlanDuringCrashLoop(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.push("example/web:bad", "crash")
		target, _ := f.target(nil)
		app := web(func(a *deployer.App) { a.Image = "example/web:bad" })
		wantError(t, mustPlan(t, target, app).Apply(t.Context(), nil), deployer.ErrUnhealthy)
		time.Sleep(lag)
		for f.names("web")[0] != "web-1 stopped" {
			time.Sleep(100 * time.Millisecond)
		}
		p := mustPlan(t, target, app)
		if got := fmt.Sprint(p.Changes[0].Fields); got != "[{state stopped started false}]" {
			t.Fatalf("fields are %s", got)
		}
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrUnhealthy, "keeps crashing")
	})
}

// printed is everything a caller could show of a plan.
func printed(t *testing.T, p *deployer.Plan) string {
	t.Helper()
	b, err := json.Marshal(p.Changes)
	if err != nil {
		t.Fatalf("a native object is not JSON: %v", err)
	}
	return string(b) + strings.Join(p.Warnings, "\n")
}

// TestOldEnvOfOthersIsHidden declares a name in App.Env whose live value did not come from App.Env. The new value may be shown, the old one may be a password.
func TestOldEnvOfOthersIsHidden(t *testing.T) {
	const old = "postgres://u:hunter2@db"
	declared := web(func(a *deployer.App) { a.Env["DSN"] = "postgres://localhost" })
	set := func(cfg map[string]any) { object(cfg["env"])["DSN"] = old }
	for name, prepare := range map[string]func(t *testing.T, f *fake) *Target{
		"set outside": func(t *testing.T, f *fake) *Target {
			target, _ := f.target(nil)
			deploy(t, target, web(nil))
			f.edit(f.machines("web")[0], set)
			return target
		},
		"ours, then changed outside": func(t *testing.T, f *fake) *Target {
			target, _ := f.target(nil)
			deploy(t, target, web(func(a *deployer.App) { a.Env["DSN"] = "postgres://first" }))
			f.edit(f.machines("web")[0], set)
			return target
		},
		"from an earlier MachinePatch": func(t *testing.T, f *fake) *Target {
			target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(`{"env": {"DSN": "` + old + `"}}`) })
			deploy(t, target, web(nil))
			return nil
		},
		"App.Env under a MachinePatch": func(t *testing.T, f *fake) *Target {
			target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(`{"env": {"DSN": "` + old + `"}}`) })
			deploy(t, target, declared)
			return nil
		},
		"adopted": func(t *testing.T, f *fake) *Target {
			m := f.foreign("acme", nil)
			set(m.config)
			time.Sleep(lag)
			target, _ := f.target(func(c *Config) { c.Adopt = true })
			return target
		},
	} {
		t.Run(name, func(t *testing.T) {
			inBoth(t, func(t *testing.T, f *fake) {
				target := prepare(t, f)
				if target == nil {
					target, _ = f.target(nil) // another process, which never saw the patch
				}
				p := mustPlan(t, target, declared)
				if got := fieldsOf(p.Changes[0])["env.DSN"]; got.Old != "[secret]" || got.New != "postgres://localhost" {
					t.Errorf("DSN is %+v", got)
				}
				if s := printed(t, p); strings.Contains(s, "hunter2") {
					t.Errorf("the plan shows the old value: %s", s)
				}
				// The container may have printed it.
				f.mu.Lock()
				f.entries = append(f.entries, logEntry{"web", "m1", "cannot reach " + old, time.Now()})
				f.mu.Unlock()
				for line, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
					if err != nil || strings.Contains(line.Text, "hunter2") {
						t.Errorf("log line %q, %v", line.Text, err)
					}
				}
				mustApply(t, p)
				// From now on the value is ours and shown.
				time.Sleep(lag)
				p = mustPlan(t, target, web(func(a *deployer.App) { a.Env["DSN"] = "postgres://other" }))
				if got := fieldsOf(p.Changes[0])["env.DSN"]; got.Old != "postgres://localhost" {
					t.Errorf("DSN is %+v", got)
				}
			})
		})
	}
}

// TestRollbackHidesOldEnvOfOthers is the same for a rollback, where the names come from the release.
func TestRollbackHidesOldEnvOfOthers(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(func(a *deployer.App) { a.Env["DSN"] = "postgres://localhost" }))
		first := f.status(target).Release
		deploy(t, target, web(nil))
		f.edit(f.machines("web")[0], func(cfg map[string]any) { object(cfg["env"])["DSN"] = "postgres://u:hunter2@db" })
		p, err := target.PlanRollback(t.Context(), "web", first)
		if err != nil {
			t.Fatal(err)
		}
		if got := fieldsOf(p.Changes[0])["env.DSN"]; got.Old != "[secret]" || got.New != "postgres://localhost" || strings.Contains(printed(t, p), "hunter2") {
			t.Errorf("DSN is %+v", got)
		}
	})
}

// TestOldCheckPathOfOthersIsHidden covers the only other free text among the settings that are shown.
func TestOldCheckPathOfOthersIsHidden(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(func(c *Config) {
			c.MachinePatch = json.RawMessage(`{"checks": {"nsgo_deployer": {"path": "/up?key=hunter2"}}}`)
		})
		deploy(t, target, web(nil))
		target, _ = f.target(nil)
		if s := printed(t, mustPlan(t, target, web(nil))); strings.Contains(s, "hunter2") || !strings.Contains(s, "/healthz") {
			t.Errorf("the plan is %s", s)
		}
	})
}

// TestHiddenNumbersKeepNativeValid checks that hiding an old value such as 8080 does not cut the same digits out of the native object.
func TestHiddenNumbersKeepNativeValid(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(func(c *Config) { c.Public = true })
		deploy(t, target, web(nil))
		f.edit(f.machines("web")[0], func(cfg map[string]any) { object(cfg["env"])["SIDE"] = "8080" })
		p := mustPlan(t, target, web(func(a *deployer.App) { a.Env["SIDE"] = "none" }))
		if s := printed(t, p); !strings.Contains(s, `"internal_port":8080`) {
			t.Errorf("the plan is %s", s)
		}
	})
}

// TestEnvBecomesSecret declares a secret whose name is a plain env variable now. The fake fails the test if a container starts with both.
func TestEnvBecomesSecret(t *testing.T) {
	declared := web(func(a *deployer.App) {
		a.Secrets = map[string]deployer.Secret{"DSN": deployer.NewSecret("now-a-secret")}
	})
	set := func(cfg map[string]any) { object(cfg["env"])["DSN"] = "plain-value" }
	for name, prepare := range map[string]func(t *testing.T, f *fake){
		"ours": func(t *testing.T, f *fake) {
			target, _ := f.target(nil)
			deploy(t, target, web(func(a *deployer.App) { a.Env["DSN"] = "plain-value" }))
		},
		"set outside": func(t *testing.T, f *fake) {
			target, _ := f.target(nil)
			deploy(t, target, web(nil))
			f.edit(f.machines("web")[0], set)
		},
		"from an earlier MachinePatch": func(t *testing.T, f *fake) {
			target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(`{"env": {"DSN": "plain-value"}}`) })
			deploy(t, target, web(nil))
		},
		"adopted": func(t *testing.T, f *fake) { set(f.foreign("acme", nil).config) },
	} {
		t.Run(name, func(t *testing.T) {
			inBoth(t, func(t *testing.T, f *fake) {
				prepare(t, f)
				time.Sleep(lag)
				target, _ := f.target(func(c *Config) { c.Adopt = true })
				p := mustPlan(t, target, declared)
				if s := printed(t, p); strings.Contains(s, "plain-value") || strings.Contains(s, "left alone: DSN") {
					t.Errorf("the plan is %s", s)
				}
				mustApply(t, p)
				m := f.machines("web")[0]
				if _, plain := object(m.config["env"])["DSN"]; plain || m.sees["DSN"] != "now-a-secret" {
					t.Errorf("env is %v and the container sees %v", m.config["env"], m.sees)
				}
				time.Sleep(lag)
				wantChanges(t, mustPlan(t, target, web(func(a *deployer.App) { a.Secrets = keep("DSN") })))
			})
		})
	}
	t.Run("a MachinePatch cannot bring it back", func(t *testing.T) {
		inFake(t, quirks{}, func(t *testing.T, f *fake) {
			target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(`{"env": {"DSN": "hunter2"}}`) })
			_, err := target.Plan(t.Context(), declared)
			if err == nil || !strings.Contains(err.Error(), "env.DSN") || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("got %v", err)
			}
		})
	})
}

// cmd is what a Machine runs after the entrypoint of its image.
func cmd(m *fakeMachine) string {
	b, _ := json.Marshal(object(m.config["init"])["cmd"])
	return string(b)
}

func TestCommand(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		with := func(command ...string) deployer.App {
			return web(func(a *deployer.App) { a.Command = command })
		}
		shows := func(p *deployer.Plan, want ...string) {
			t.Helper()
			var got []string
			for _, c := range p.Changes {
				for _, f := range c.Fields {
					if strings.HasPrefix(f.Path, "init.") {
						got = append(got, fmt.Sprintf("%s: %s -> %s %v", f.Path, f.Old, f.New, f.Drift))
					}
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("planned %q, want %q", got, want)
			}
		}
		p := deploy(t, target, with("work", "--name=a b"))
		shows(p, "init.cmd[0]:  -> work false", "init.cmd[1]:  -> --name=a b false")
		if s := printed(t, p); !strings.Contains(s, `"cmd":["work","--name=a b"]`) {
			t.Errorf("the plan is %s", s)
		}
		m := f.machines("web")[0]
		if got := cmd(m); got != `["work","--name=a b"]` || object(m.config["init"])["entrypoint"] != nil {
			t.Errorf("init is %v", m.config["init"])
		}
		wantChanges(t, mustPlan(t, target, with("work", "--name=a b")))
		time.Sleep(lag)
		first := f.status(target).Release

		p = deploy(t, target, with("serve"))
		shows(p, "init.cmd[0]: work -> serve false", "init.cmd[1]: --name=a b ->  false")
		time.Sleep(lag)
		second := f.status(target).Release
		p = deploy(t, target, with())
		shows(p, "init.cmd[0]: serve ->  false")
		if got := cmd(m); got != "null" {
			t.Errorf("without a command it runs %s", got)
		}

		for release, want := range map[string]string{first: `["work","--name=a b"]`, second: `["serve"]`} {
			p, err := target.PlanRollback(t.Context(), "web", release)
			if err != nil {
				t.Fatal(err)
			}
			mustApply(t, p)
			if got := cmd(m); got != want {
				t.Errorf("rolled back to %s, want %s", got, want)
			}
		}
		// The rolled back command is ours again.
		deploy(t, target, with())
		if got := cmd(m); got != "null" {
			t.Errorf("after the rollback, without a command, it runs %s", got)
		}

		// One that somebody else set stays and is not shown, as long as the app has none.
		f.edit(m, func(cfg map[string]any) {
			cfg["init"] = map[string]any{"cmd": []any{"theirs", "--password=hunter2"}, "exec": []any{"hunter2"}, "tty": true}
		})
		wantChanges(t, mustPlan(t, target, with()))
		p = deploy(t, target, web(func(a *deployer.App) { a.Image, a.Replicas = "example/web:v2", new(2) }))
		if s := printed(t, p); strings.Contains(s, "hunter2") || strings.Contains(s, "theirs") {
			t.Errorf("the plan shows it: %s", s)
		}
		for _, m := range f.machines("web") {
			if got := cmd(m); got != `["theirs","--password=hunter2"]` {
				t.Errorf("%s runs %s", m.name, got)
			}
		}
		p = mustPlan(t, target, web(func(a *deployer.App) { a.Command, a.Replicas = []string{"work"}, new(1) }))
		shows(p, "init.cmd[0]: [secret] -> work false", "init.cmd[1]: [secret] ->  false", "init.exec[0]: [secret] ->  false")
		if s := printed(t, p); strings.Contains(s, "hunter2") {
			t.Errorf("the plan shows it: %s", s)
		}
		mustApply(t, p)
		if init := object(m.config["init"]); cmd(m) != `["work"]` || init["exec"] != nil || init["tty"] != true {
			t.Errorf("init is %v", init)
		}

		// Changed behind our back, the old one is hidden too.
		f.edit(m, func(cfg map[string]any) { object(cfg["init"])["cmd"] = []any{"hunter2"} })
		shows(mustPlan(t, target, with("work")), "init.cmd[0]: [secret] -> work true")

		// It is often an everyday word, which must stay readable everywhere else.
		f.edit(m, func(cfg map[string]any) {
			cfg["init"] = map[string]any{"cmd": []any{"npm", "start"}, "exec": []any{"start"}}
		})
		p = mustPlan(t, target, with("npm", "run", "start"))
		shows(p, "init.cmd[1]: [secret] -> run true", "init.cmd[2]:  -> start false", "init.exec[0]: [secret] ->  true")
		if got := target.redactor().String("started"); got != "started" || !strings.Contains(printed(t, p), `"cmd":["npm","run","start"]`) {
			t.Errorf("started is shown as %s, and the plan as %s", got, printed(t, p))
		}

		// A command may repeat the value of a secret.
		app := with("work", "--password=swordfish-MARKER")
		app.Secrets = map[string]deployer.Secret{"PASSWORD": deployer.NewSecret("swordfish-MARKER")}
		if s := printed(t, mustPlan(t, target, app)); strings.Contains(s, "MARKER") || !strings.Contains(s, "--password=[secret]") {
			t.Errorf("the plan is %s", s)
		}
	})
}

// A MachinePatch may set the command as long as the app does not, and it can move from one to the other.
func TestCommandInMachinePatch(t *testing.T) {
	inFake(t, quirks{}, func(t *testing.T, f *fake) {
		patched := func(s string) *Target {
			target, _ := f.target(func(c *Config) { c.MachinePatch = json.RawMessage(s) })
			return target
		}
		app := web(func(a *deployer.App) { a.Command = []string{"work"} })
		for _, patch := range []string{`{"init": {"cmd": ["serve"]}}`, `{"init": {"cmd": null}}`, `{"init": null}`, `{"init": {"exec": ["serve"]}}`} {
			if _, err := patched(patch).Plan(t.Context(), app); err == nil || !strings.Contains(err.Error(), "machinePatch must not set init.cmd or init.exec") {
				t.Errorf("patch %s: %v", patch, err)
			}
		}
		deploy(t, patched(`{"init": {"cmd": ["serve", "--all"]}}`), web(nil))
		m := f.machines("web")[0]
		deploy(t, patched(`{"init": {"entrypoint": ["/tini"]}}`), app)
		if init := object(m.config["init"]); cmd(m) != `["work"]` || init["entrypoint"] == nil {
			t.Errorf("init is %v", init)
		}
		deploy(t, patched(`{"init": {"cmd": ["serve"]}}`), web(nil))
		if got := cmd(m); got != `["serve"]` {
			t.Errorf("it runs %s", got)
		}
		deploy(t, patched(`{}`), web(nil))
		if got := cmd(m); got != "null" {
			t.Errorf("it runs %s", got)
		}
	})
}

func TestIsOwnSettingParity(t *testing.T) {
	re := regexp.MustCompile(`^(image|state|region|name|guest\.(cpu_kind|cpus|memory_mb)|restart\.policy|metadata\.` + metaApp +
		`|init\.cmd\[\d+\]|services\[\d+\]\.(protocol|internal_port|autostart|autostop)|services\[\d+\]\.ports\[\d+\]\.(port|force_https|handlers\[\d+\])` +
		`|(services\[\d+\]\.checks\[\d+\]|checks\.` + healthCheck + `)\.(type|method|path|port|interval|timeout|grace_period))$`)
	cases := []string{
		"", "image", "image.foo", "state", "region", "name",
		"guest.cpu_kind", "guest.cpus", "guest.memory_mb", "guest.gpu_kind",
		"restart.policy", "restart.max_retries",
		"metadata." + metaApp, "metadata.other",
		"init.cmd[0]", "init.cmd[12]", "init.cmd[]", "init.cmd[0].x", "init.exec[0]",
		"services[0].protocol", "services[10].internal_port", "services[0].autostart", "services[0].autostop", "services[0].concurrency",
		"services[0].ports[0].port", "services[0].ports[1].force_https", "services[0].ports[0].handlers[0]", "services[0].ports[0].handlers[]", "services[0].ports[0].handlers[0].x",
		"services[0].checks[0].type", "services[0].checks[0].method", "services[0].checks[0].path", "services[0].checks[0].port", "services[0].checks[0].interval", "services[0].checks[0].timeout", "services[0].checks[0].grace_period", "services[0].checks[0].headers",
		"checks." + healthCheck + ".type", "checks." + healthCheck + ".path", "checks." + healthCheck + ".headers", "checks.other.path",
		"services[].protocol", "services[a].protocol", "services[0]protocol",
	}
	for _, c := range cases {
		if got, want := isOwnSetting(c), re.MatchString(c); got != want {
			t.Errorf("isOwnSetting(%q) = %v, want %v", c, got, want)
		}
	}
}
