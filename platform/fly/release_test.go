package fly

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

func migrating(image string, args ...string) deployer.App {
	return web(func(a *deployer.App) { a.Image, a.ReleaseCommand = "example/web:"+image, args })
}

func warned(p *deployer.Plan, text string) bool {
	return slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, text) })
}

// ran returns what the fake wrote down about the release commands.
func (f *fake) ran() []ranCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.commands)
}

func TestReleaseCommand(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.logDelay = 3 * time.Second
		target, _ := f.target(func(c *Config) { c.Public, c.MemoryMB = true, 512 })
		app := migrating("v1", "migrate", "--password=swordfish-MARKER", "")
		app.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("swordfish-MARKER")}
		p := mustPlan(t, target, app)
		wantChanges(t, p, "create App/web", "create IPAddress/shared_v4", "create IPAddress/v6", "create Secrets/web", "create Machine/web-release-command", "create Machine/web-1")
		if got := fmt.Sprintf("%+v", p.Changes[4].Fields); got != `[{Path:command[0] Old: New:migrate Drift:false} {Path:command[1] Old: New:--password=[secret] Drift:false} {Path:command[2] Old: New:"" Drift:false}]` {
			t.Errorf("the plan shows %s", got)
		}
		if s := string(p.Changes[4].Native); strings.Contains(printed(t, p), "MARKER") || !strings.Contains(s, `"cmd":["migrate","--password=[secret]",""]`) || !strings.Contains(s, `"GREETING":"hello"`) {
			t.Errorf("the plan is %s", s)
		}
		var said []string
		if err := p.Apply(t.Context(), func(e deployer.Event) {
			if e.Change == 4 {
				said = append(said, e.Message)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if want := []string{"creating Machine/web-release-command", "release command: started hello", "release command: one table changed", "the release command has ended with exit code 0"}; !slices.Equal(said, want) {
			t.Errorf("progress is %q", said)
		}
		if len(f.ran()) != 1 {
			t.Fatalf("ran %+v", f.ran())
		}
		got := f.ran()[0]
		for _, k := range []string{"services", "checks", "mounts"} {
			if got.config[k] != nil {
				t.Errorf("its Machine has %s: %v", k, got.config[k])
			}
		}
		if fmt.Sprint(got.sees) != "map[API_KEY:swordfish-MARKER GREETING:hello PORT:8080]" || str(object(got.config["restart"])["policy"]) != "no" || num(object(got.config["guest"])["memory_mb"]) != 512 ||
			metaOf(got.config, metaApp) != "" || fmt.Sprint(object(got.config["init"])["cmd"]) != "[migrate --password=swordfish-MARKER ]" || len(got.beside) != 0 {
			t.Errorf("ran %+v", got)
		}
		f.wantMachines("web", "web-1 started")

		// Only a new release runs it, and to change it makes none.
		time.Sleep(lag)
		app.Secrets = keep("API_KEY")
		wantChanges(t, mustPlan(t, target, app))
		other := app
		other.ReleaseCommand = []string{"migrate", "--twice"}
		wantChanges(t, mustPlan(t, target, other))
		app.Replicas = new(2)
		wantChanges(t, deploy(t, target, app), "create Machine/web-2")
		if len(f.ran()) != 1 {
			t.Error("scaling ran the command")
		}

		// The old version runs untouched while the command does.
		time.Sleep(lag)
		app.Image = "example/web:v2"
		wantChanges(t, deploy(t, target, app), "create Machine/web-release-command", "update Machine/web-1", "update Machine/web-2")
		if got := f.ran(); len(got) != 2 || got[1].image != "example/web:v2" || !slices.Equal(got[1].beside, []string{"web-1 example/web:v1 started", "web-2 example/web:v1 started"}) {
			t.Errorf("ran %+v", got)
		}
		f.wantMachines("web", "web-1 started", "web-2 started")

		// Fly says only after writing a value whether it is new.
		time.Sleep(lag)
		app.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("swordfish-MARKER")}
		p = deploy(t, target, app)
		if summary(p)[1] != "create Machine/web-release-command" || !warned(p, "only if Fly reports that one of the secret values given is new") {
			t.Errorf("planned %q, warned %q", summary(p), p.Warnings)
		}
		if want := map[bool]int{false: 2, true: 3}[f.saltedDigests]; len(f.ran()) != want {
			t.Errorf("ran %d times, want %d", len(f.ran()), want)
		}

		time.Sleep(lag)
		app.Image, app.ReleaseCommand, app.Secrets = "example/web:v3", nil, keep("API_KEY")
		deploy(t, target, app)
		time.Sleep(lag)
		list, err := target.Releases(t.Context(), "web")
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range list {
			p, err := target.PlanRollback(t.Context(), "web", r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if want := i > 1; warned(p, "a rollback runs no release command") != want || strings.Contains(strings.Join(summary(p), " "), "release-command") {
				t.Errorf("rolling back to release %d plans %q and warns %q", i, summary(p), p.Warnings)
			}
		}
		before := len(f.ran())
		p, err = target.PlanRollback(t.Context(), "web", list[len(list)-1].ID)
		if err != nil {
			t.Fatal(err)
		}
		mustApply(t, p)
		if len(f.ran()) != before {
			t.Error("the rollback ran the command")
		}
	})
}

func TestReleaseCommandFails(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		version := f.machines("web")[0].version
		for how, want := range map[string]string{
			"fail": "the release command failed with exit code 3; nothing of the new release was started\nlast log lines:\nstarted hello\none table changed\npanic: no config, token is [secret]",
			"oom":  "the release command failed with exit code 137 (it ran out of memory); nothing of the new release was started\nlast log lines:\nstarted hello\none table changed",
			"hang": "the release command failed: somebody stopped Machine/web-release-command; nothing of the new release was started\nlast log lines:\nstarted hello\none table changed",
		} {
			app := migrating("v2", how)
			app.Secrets = map[string]deployer.Secret{"API_KEY": deployer.NewSecret("swordfish-MARKER")}
			time.Sleep(lag)
			err := mustPlan(t, target, app).Apply(t.Context(), func(e deployer.Event) {
				if how == "hang" && strings.Contains(e.Message, "one table changed") {
					f.request(http.MethodPost, "/apps/web/machines/"+f.machines("web")[1].id+"/stop", map[string]any{})
				}
			})
			if !errors.Is(err, deployer.ErrReleaseCommand) || !strings.HasPrefix(err.Error(), want) || strings.Contains(err.Error(), "MARKER") {
				t.Errorf("%s: %v", how, err)
			}
			f.wantMachines("web", "web-1 started")
		}
		if got := f.machines("web")[0]; got.version != version || got.boots != 1 {
			t.Errorf("the running Machine was touched: version %s, %d boots", got.version, got.boots)
		}
		time.Sleep(lag)
		app := migrating("v2", "migrate")
		app.Secrets = keep("API_KEY")
		deploy(t, target, app)
		if n := len(f.ran()); n != 4 {
			t.Errorf("ran %d times", n)
		}
	})
}

// A migration goes on while Fly's API does not answer, and nobody stops it for that.
func TestReleaseCommandOutlivesAnOutage(t *testing.T) {
	inFake(t, quirks{}, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		var since time.Time
		f.answer = func(pattern string, r *http.Request) (*apiError, bool) {
			if len(f.commands) == 0 {
				return nil, false
			}
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) < 4*time.Minute {
				return fail(http.StatusInternalServerError, "try again"), false
			}
			return nil, false
		}
		deploy(t, target, migrating("v1", "migrate"))
		f.wantMachines("web", "web-1 started")
	})
}

func TestReleaseCommandStops(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		deploy(t, target, web(nil))
		time.Sleep(lag)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := mustPlan(t, target, migrating("v2", "hang")).Apply(ctx, func(e deployer.Event) {
			if strings.Contains(e.Message, "one table changed") {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("got %v", err)
		}
		f.wantMachines("web", "web-1 started")
	})
}

// A deploy that was killed leaves its Machine. It is no replica, and it goes as soon as its command is over.
func TestReleaseCommandLeftBehind(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		target, _ := f.target(nil)
		left := func() string {
			cfg, err := oneOffConfig("web", map[string]any{"image": "example/web:v2", "guest": map[string]any{"cpu_kind": "shared", "cpus": 1, "memory_mb": 256}}, []string{"hang"})
			if err != nil {
				t.Fatal(err)
			}
			m := f.request(http.MethodPost, "/apps/web/machines", map[string]any{"name": "web-release-command", "region": "nrt", "config": cfg})
			time.Sleep(lag)
			return "/apps/web/machines/" + str(m["id"])
		}
		stop := func(path string) {
			f.request(http.MethodPost, path+"/stop", map[string]any{})
			time.Sleep(lag)
		}

		// The first deploy of all may have been the one that was killed. What it left shows that the app is ours.
		f.request(http.MethodPost, "/apps", map[string]any{"name": "web", "org_slug": "acme"})
		time.Sleep(lag)
		stop(left())
		wantChanges(t, deploy(t, target, web(nil)), "delete Machine/web-release-command", "create Machine/web-1")

		path := left()
		if s := f.status(target); s.State != deployer.Running || s.Ready != 1 || s.Wanted != 1 {
			t.Errorf("status %+v", s)
		}
		before := len(f.ran())
		p := mustPlan(t, target, migrating("v3", "migrate"))
		wantChanges(t, p, "delete Machine/web-release-command", "create Machine/web-release-command", "update Machine/web-1")
		if !warned(p, "still runs the release command of another deploy") {
			t.Errorf("warned %q", p.Warnings)
		}
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale, "wait until it has ended")
		if len(f.ran()) != before {
			t.Error("ran a second command beside the first")
		}
		stop(path)
		p = mustPlan(t, target, web(nil))
		wantChanges(t, p, "delete Machine/web-release-command")
		if warned(p, "still runs") {
			t.Errorf("warned %q", p.Warnings)
		}
		deploy(t, target, migrating("v3", "migrate"))
		f.wantMachines("web", "web-1 started")

		time.Sleep(lag)
		left()
		p, err := target.PlanDestroy(t.Context(), "web")
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, p, "delete Machine/web-1", "delete Machine/web-release-command", "delete App/web")
		mustApply(t, p)
	})
}

// A whole first deploy fits in before another one makes its Machine. The name is free again by then, and only the replica tells.
func TestReleaseCommandAfterAnotherDeploy(t *testing.T) {
	inBoth(t, func(t *testing.T, f *fake) {
		f.request(http.MethodPost, "/apps", map[string]any{"name": "web", "org_slug": "acme"})
		time.Sleep(lag)
		quick, _ := f.target(nil)
		first := mustPlan(t, quick, migrating("v2", "migrate"))
		late := true
		target, _ := f.target(func(c *Config) {
			c.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
				if late && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/apps/web/machines") {
					late = false
					mustApply(t, first)
				}
				return f.transport.RoundTrip(r)
			})
		})
		p := mustPlan(t, target, migrating("v2", "migrate"))
		wantError(t, p.Apply(t.Context(), nil), deployer.ErrStale, "another deploy created Machine/web-1 first")
		if n := len(f.ran()); n != 1 {
			t.Errorf("ran %d times", n)
		}
		f.wantMachines("web", "web-1 started")
	})
}

// Of two deploys that planned from the same state, one runs its command and the other finds out.
func TestReleaseCommandOnce(t *testing.T) {
	for _, first := range []bool{true, false} {
		for _, apart := range []time.Duration{0, time.Second, 3 * time.Second, 5 * time.Second} {
			t.Run(fmt.Sprintf("first=%t/%s", first, apart), func(t *testing.T) {
				inBoth(t, func(t *testing.T, f *fake) {
					setup, _ := f.target(nil)
					if first {
						f.request(http.MethodPost, "/apps", map[string]any{"name": "web", "org_slug": "acme"})
					} else {
						deploy(t, setup, web(nil))
					}
					time.Sleep(lag)
					var plans [2]*deployer.Plan
					for i := range plans {
						target, _ := f.target(nil)
						plans[i] = mustPlan(t, target, migrating("v2", "migrate"))
					}
					var errs [2]error
					var wg sync.WaitGroup
					for i, p := range plans {
						wg.Go(func() {
							time.Sleep(time.Duration(i) * apart)
							errs[i] = p.Apply(t.Context(), nil)
						})
					}
					wg.Wait()
					winner := slices.Index(errs[:], nil)
					if winner < 0 {
						t.Fatalf("nobody won: %v", errs)
					}
					wantError(t, errs[1-winner], deployer.ErrStale)
					if n := len(f.ran()); n != 1 {
						t.Errorf("ran %d times", n)
					}
					f.wantMachines("web", "web-1 started")
				})
			})
		}
	}
}
