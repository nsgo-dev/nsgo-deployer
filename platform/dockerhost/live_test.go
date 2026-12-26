package dockerhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
)

type app = deployer.App

func secret(s string) deployer.Secret { return deployer.NewSecret(marker + s) }

func with[T any](p T) *T { return &p }

// TestIntegration runs the tests that need the server to themselves first, and then all others at once.
func TestIntegration(t *testing.T) {
	keeper := newTester(t, "keeper", func(c *Config) { c.Domains = []string{"keeper.test"} })
	t.Run("FirstAndLastApp", testFirstAndLastApp)
	if t.Failed() {
		return
	}
	// While this app is there, no other test removes the proxy by destroying the last app.
	keeper.deploy(app{Name: keeper.name, Image: image("v1"), Replicas: with(0)})
	t.Run("Parallel", func(t *testing.T) {
		for name, test := range map[string]func(*testing.T){
			"Lifecycle": testLifecycle, "NoFailedRequests": testNoFailedRequests, "BrokenRelease": testBrokenRelease, "Crash": testCrash,
			"TwoAtOnce": testTwoAtOnce, "Superseded": testSuperseded, "Cancel": testCancel, "Frozen": testFrozen, "Rollback": testRollback, "History": testHistory,
			"TwoApps": testTwoApps, "Worker": testWorker, "ScaleAndStop": testScaleAndStop, "Logs": testLogs, "HostKey": testHostKey,
			"StrictServer": testStrictServer, "Adopt": testAdopt, "Drift": testDrift, "Restarts": testRestarts, "LostRelease": testLostRelease, "ReleaseCommand": testReleaseCommand, "Registry": testRegistry, "TLS": testTLS,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				test(t)
			})
		}
	})
	keeper.destroy()
	keeper.nothingLeft(false)
}

// nothingLeft checks that the server holds nothing of ours. After many apps ended at once an image may be left, see (*builder).images.
func (x *tester) nothingLeft(images bool) {
	x.Helper()
	ctx := context.WithoutCancel(x.Context())
	cs, err := x.h.docker.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		x.Fatal(err)
	}
	for _, c := range cs.Items {
		if c.Names[0] != "/registry" {
			x.Errorf("container %s is left", c.Names[0])
		}
	}
	vs, err := x.h.docker.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		x.Fatal(err)
	}
	for _, v := range vs.Items {
		if v.Name == proxyName {
			x.Errorf("volume %s is left", v.Name)
		}
	}
	if _, err := x.h.docker.NetworkInspect(ctx, networkName, client.NetworkInspectOptions{}); err == nil {
		x.Error("the network is left")
	}
	if !images {
		return
	}
	is, err := x.h.docker.ImageList(ctx, client.ImageListOptions{All: true})
	if err != nil {
		x.Fatal(err)
	}
	for _, i := range is.Items {
		if !slices.ContainsFunc(append(i.RepoTags, i.RepoDigests...), func(s string) bool { return strings.HasPrefix(s, "registry") }) {
			x.Errorf("image %v %v is left", i.RepoTags, i.RepoDigests)
		}
	}
}

func testFirstAndLastApp(t *testing.T) {
	x, y := newTester(t, "first"), newTester(t, "second")
	if s := x.status(); s.State != deployer.Absent {
		t.Fatalf("got %+v", s)
	}
	if p, err := x.PlanDestroy(t.Context(), x.name); err != nil || !p.Empty() {
		t.Fatalf("destroying nothing: %v, %v", p, err)
	}

	// Something else has port 80: first a container, then a program Docker knows nothing about.
	port80 := network.MustParsePort("80/tcp")
	if err := x.h.run(t.Context(), "registry:2", client.ContainerCreateOptions{Name: "squatter", Config: &container.Config{Image: "registry:2", Entrypoint: []string{"sleep", "60"}, ExposedPorts: network.PortSet{port80: {}}}, HostConfig: &container.HostConfig{PortBindings: network.PortMap{port80: {{HostPort: "80"}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Plan(t.Context(), x.app()); err == nil || !strings.Contains(err.Error(), "container squatter already uses port 80") {
		t.Errorf("got %v", err)
	}
	p := x.plan(x.app(func(a *app) { a.Port, a.HealthPath = 0, "" }))
	if strings.Contains(resources(p), "Proxy") {
		t.Error("a worker needs no proxy")
	}
	if _, err := x.h.docker.ContainerRemove(t.Context(), "squatter", client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}

	// A registry that accepts the connection and then says nothing.
	x.Target.stall, x.Target.timeout = 2*time.Second, time.Second
	if _, err := x.h.docker.ContainerPause(t.Context(), "registry", client.ContainerPauseOptions{}); err != nil {
		t.Fatal(err)
	}
	err := x.apply(p)
	if _, err := x.h.docker.ContainerUnpause(t.Context(), "registry", client.ContainerUnpauseOptions{}); err != nil {
		t.Fatal(err)
	}
	if err == nil || !strings.Contains(err.Error(), "while pulling "+image("v1")+": nothing happened for 3s") {
		t.Errorf("a stalled pull gives %v", err)
	}
	x.Target = x.target()
	x.destroy()

	stop, err := docker(nil, "exec", "-d", testHost, "nc", "-lk", "-p", "443", "-e", "true")
	if err != nil {
		t.Fatal(stop, err)
	}
	poll(t, func() bool {
		_, err = x.Plan(t.Context(), x.app())
		return err != nil && strings.Contains(err.Error(), "already uses port 443")
	})
	if _, err := docker(nil, "exec", testHost, "pkill", "-x", "nc"); err != nil {
		t.Fatal(err)
	}

	// Two apps set up the proxy at the same moment.
	var wg sync.WaitGroup
	px, py := x.plan(x.app()), y.plan(y.app())
	if got := resources(px); !strings.Contains(got, "create Network/nsgo-deployer") || !strings.Contains(got, "create Proxy/nsgo-deployer-proxy") {
		t.Errorf("got %s", got)
	}
	errs := make([]error, 2)
	wg.Go(func() { errs[0] = x.apply(px) })
	wg.Go(func() { errs[1] = y.apply(py) })
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	x.settled(x.app())
	y.settled(y.app())
	x.serves("v1 first")
	y.serves("v1 first")

	// However often two apps change their routes at the same moment, the proxy keeps both on disk.
	both := func(do func(*tester) error) {
		wg.Go(func() { errs[0] = do(x) })
		wg.Go(func() { errs[1] = do(y) })
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	routes, _, err := x.h.routes(t.Context(), x.name)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		both(func(z *tester) error { return z.h.forget(t.Context(), z.name) })
		both(func(z *tester) error {
			return z.h.switchTo(t.Context(), z.name, 1, z.deployArgs(z.name, routes[z.name].Targets, release{HealthPath: "/healthz"}))
		})
		saved, _, err := x.h.exec(t.Context(), `cat "$1/kamal-proxy.state"`)
		if err != nil || !json.Valid([]byte(saved)) || !strings.Contains(saved, x.domain) || !strings.Contains(saved, y.domain) {
			t.Fatalf("round %d: %v, the proxy saved %q", i, err, saved)
		}
	}

	// The proxy remembers everything over a restart, and it stays while an app needs it.
	if _, err := x.h.docker.ContainerRestart(t.Context(), proxyName, client.ContainerRestartOptions{}); err != nil {
		t.Fatal(err)
	}
	x.settled(x.app())
	x.serves("v1 first")
	x.destroy()
	y.serves("v1 first")
	y.settled(y.app())

	// A stopped proxy is started again.
	if _, err := x.h.docker.ContainerStop(t.Context(), proxyName, client.ContainerStopOptions{}); err != nil {
		t.Fatal(err)
	}
	if s := y.status(); s.State != deployer.Failing || !strings.Contains(fmt.Sprint(s.Problems), "proxy") {
		t.Errorf("without a proxy: %+v", s)
	}
	if got := resources(y.deploy(y.app())); !strings.Contains(got, "update Proxy/") {
		t.Errorf("got %s", got)
	}
	y.serves("v1 first")

	// Somebody removes every container, but the volume of the proxy still knows revision 2. While the proxy is away a plan cannot see that, so the first one may be refused, but not the second.
	y.deploy(y.app(func(a *app) { a.Env["NOTE"] = "second" }))
	for _, name := range append(y.containers(), proxyName) {
		if err := y.h.remove(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	if err := y.apply(y.plan(y.app())); err != nil && !errors.Is(err, deployer.ErrStale) {
		t.Errorf("got %v", err)
	}
	y.deploy(y.app())
	y.serves("v1 first")
	y.destroy()
	y.nothingLeft(true)
}

func poll(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func testLifecycle(t *testing.T) {
	x := newTester(t, "life")
	p := x.deploy(x.app())
	if !strings.Contains(fmt.Sprint(p.Warnings), "is a tag") {
		t.Errorf("no warning about the tag: %v", p.Warnings)
	}
	created := p.Changes[slices.IndexFunc(p.Changes, func(c deployer.Change) bool { return strings.HasPrefix(c.Resource, "Container/") })]
	if native := string(created.Native); !strings.Contains(native, `"TOKEN=[secret]"`) || !strings.Contains(native, `"NOTE=first"`) {
		t.Errorf("native: %s", native)
	}
	x.serves("v1 first")
	if _, got := x.get("/env/PORT"); got != "8080" {
		t.Errorf("PORT is %q", got)
	}
	s := x.status()
	if s.State != deployer.Running || s.Ready != 1 || s.Wanted != 1 || !slices.Equal(s.URLs, []string{"http://life.test"}) || s.Image != image("v1") || len(s.Problems) > 0 {
		t.Errorf("got %+v", s)
	}

	// Somebody without the secret changes one variable.
	keep := x.app(func(a *app) { a.Env["NOTE"] = "second"; a.Secrets["TOKEN"] = deployer.Secret{} })
	p = x.deploy(keep)
	if f := p.Changes[0].Fields; len(f) != 1 || f[0] != (deployer.FieldChange{Path: "env.NOTE", Old: "first", New: "second"}) {
		t.Errorf("fields: %+v", f)
	}
	x.serves("v1 second")
	if _, got := x.get("/env/TOKEN"); got != marker+"-token-1" {
		t.Errorf("the secret was lost: %q", got)
	}

	// Another secret value, one that nobody has, and one that is removed again.
	rotated := x.app(func(a *app) { a.Env["NOTE"] = "second"; a.Secrets["TOKEN"] = secret("-token-2") })
	p = x.deploy(rotated)
	if f := p.Changes[0].Fields; len(f) != 1 || f[0] != (deployer.FieldChange{Path: "env.TOKEN", Old: "[secret]", New: "[secret]"}) {
		t.Errorf("fields: %+v", f)
	}
	if _, got := x.get("/env/TOKEN"); got != marker+"-token-2" {
		t.Errorf("got %q", got)
	}
	keep.Secrets["OTHER"] = deployer.Secret{}
	if _, err := x.Plan(t.Context(), keep); err == nil || !strings.Contains(err.Error(), "OTHER") {
		t.Errorf("a missing secret gives %v", err)
	}
	none := x.app(func(a *app) { a.Env = nil; a.Secrets = nil })
	x.deploy(none)
	if _, got := x.get("/env/TOKEN"); got != "" {
		t.Errorf("the removed secret is still there: %q", got)
	}
	if _, got := x.get("/env/FROM_IMAGE"); got != "yes" {
		t.Errorf("a variable of the image is %q", got)
	}

	// A variable that becomes a secret must not stay readable in the history.
	x.deploy(x.app(func(a *app) { a.Env = map[string]string{"KEY": marker + "-plain"}; a.Secrets = nil }))
	x.out.Reset()
	x.deploy(x.app(func(a *app) { a.Env = nil; a.Secrets = map[string]deployer.Secret{"KEY": secret("-plain")} }))
	info, err := x.h.docker.ContainerInspect(t.Context(), x.containers()[0], client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if labels := fmt.Sprint(info.Container.Config.Labels); strings.Contains(labels, marker) {
		t.Errorf("a secret is in a label: %s", labels)
	}

	// And back: the same value again, but now everybody may see it.
	x.deploy(x.app(func(a *app) {
		a.Env = nil
		a.Secrets = map[string]deployer.Secret{"KEY": deployer.NewSecret("harmless")}
	}))
	p = x.deploy(x.app(func(a *app) { a.Env = map[string]string{"KEY": "harmless"}; a.Secrets = nil }))
	if f := p.Changes[0].Fields; len(f) != 1 || f[0] != (deployer.FieldChange{Path: "env.KEY", Old: "[secret]", New: "[secret]"}) {
		t.Errorf("fields: %+v", f)
	}
	if info, err := x.h.docker.ContainerInspect(t.Context(), x.containers()[0], client.ContainerInspectOptions{}); err != nil {
		t.Error(err)
	} else if rel := info.Container.Config.Labels[labelRelease]; strings.Contains(rel, `"secrets"`) || !strings.Contains(rel, `"KEY":"harmless"`) {
		t.Errorf("the record still calls it a secret: %s", rel)
	}

	// Another health path or port is a new release, another domain is not.
	x.deploy(none)
	moved := x.app(func(a *app) { a.Env = nil; a.Secrets = nil; a.Port = 9090; a.HealthPath = "" })
	x.deploy(moved)
	id := x.status().Release
	x.Target = x.target(func(c *Config) { c.Domains = []string{"life2.test", "life3.test"} })
	if got := resources(x.deploy(moved)); !strings.HasPrefix(got, "update Route/life") || strings.Contains(got, "Container") {
		t.Errorf("got %s", got)
	}
	if x.status().Release != id {
		t.Error("a new domain made a new release")
	}
	if code, _ := x.get("/"); code != 404 {
		t.Errorf("the old domain gives %d", code)
	}
	x.domain = "life3.test"
	x.serves("v1")
	x.Target = x.target(func(c *Config) { c.Domains, c.MemoryMB, c.CPUs = []string{x.domain}, 64, 0.3333 })
	x.deploy(moved)
	x.destroy()
}

// load asks the app all the time and counts what goes wrong.
func (x *tester) load() (stop func() (int64, int64)) {
	var total, failed atomic.Int64
	ctx, cancel := context.WithCancel(x.Context())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for ctx.Err() == nil {
				code, body, err := get(x.domain, "/")
				total.Add(1)
				if err != nil || code != 200 {
					failed.Add(1)
					x.Logf("%s: %d %q %v", time.Now().Format("05.000"), code, body, err)
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	return func() (int64, int64) {
		cancel()
		wg.Wait()
		return total.Load(), failed.Load()
	}
}

func testNoFailedRequests(t *testing.T) {
	x := newTester(t, "busy")
	x.deploy(x.app())
	first := x.status().Release
	stop := x.load()
	x.deploy(x.app(func(a *app) { a.Image = image("v2") }))
	x.serves("v2 first")
	x.deploy(x.app(func(a *app) { a.Image = image("v2"); a.Replicas = with(3) }))
	x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "three" }))
	x.serves("v1 three")
	x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "three"; a.Replicas = with(1) }))
	p, err := x.PlanRollback(t.Context(), x.name, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.apply(x.seen(p)); err != nil {
		t.Fatal(err)
	}
	total, failed := stop()
	t.Logf("%d requests, %d failed", total, failed)
	if failed > 0 || total < 100 {
		t.Errorf("%d of %d requests failed", failed, total)
	}
	x.serves("v1 first")
	x.destroy()
}

func testBrokenRelease(t *testing.T) {
	x := newTester(t, "broken")
	x.deploy(x.app())
	good, id := x.containers(), x.status().Release
	for name, c := range map[string]struct {
		edit func(*app)
		want string
	}{
		"crash":    {func(a *app) { a.Image = image("crash") }, "exit code 3"},
		"sick":     {func(a *app) { a.Env["SICK"] = "1" }, "500 Internal Server Error"},
		"broken":   {func(a *app) { a.Image = image("broken") }, "/missing"},
		"no route": {func(a *app) { a.HealthPath = "/nope" }, "404 Not Found"},
		"dies":     {func(a *app) { a.HealthPath = ""; a.Env["EXIT_AFTER"] = "2s"; a.Env["EXIT_CODE"] = "1" }, "lost the database"},
	} {
		if name == "sick" || name == "no route" {
			x.Target = x.target(func(c *Config) { c.TimeoutSeconds = 3 })
		} else {
			x.Target = x.target()
		}
		err := x.apply(x.plan(x.app(c.edit)))
		if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v", name, err)
		}
		if name == "crash" && !strings.Contains(err.Error(), "cannot use token [secret]") {
			t.Errorf("the last output is missing: %v", err)
		}
		x.serves("v1 first")
		if got := x.containers(); !slices.Equal(got, good) {
			t.Errorf("%s: containers are %v, not %v", name, got, good)
		}
	}
	if s := x.status(); s.State != deployer.Running || s.Release != id {
		t.Errorf("got %+v", s)
	}
	if _, err := x.Plan(t.Context(), x.app(func(a *app) { a.Image = image("never-pushed") })); err == nil || !strings.Contains(err.Error(), "never-pushed") {
		t.Errorf("a missing image gives %v", err)
	}
	x.Target = x.target()
	x.settled(x.app())
	x.destroy()

	// The same on the first deploy: nothing stays, and the next one works.
	err := x.apply(x.plan(x.app(func(a *app) { a.Image = image("crash") })))
	if !errors.Is(err, deployer.ErrUnhealthy) {
		t.Errorf("got %v", err)
	}
	if s := x.status(); s.State != deployer.Absent {
		t.Errorf("got %+v", s)
	}
	x.deploy(x.app())
	x.destroy()
}

// testCrash breaks the connection after every event of a deploy in turn, plans and applies again, and expects the same end every time.
func testCrash(t *testing.T) {
	worker := func(a *app) { a.Port, a.HealthPath = 0, "" }
	v2 := func(a *app) { a.Image = image("v2"); a.Secrets["TOKEN"] = secret("-token-2") }
	// steps is one more than the events there can be, so the last run of each shows that none was missed.
	scenarios := map[string]struct {
		steps         int
		before, after []func(*app)
	}{
		"first":     {9, nil, []func(*app){v2}},
		"update":    {11, []func(*app){func(a *app) { a.Replicas = with(2) }}, []func(*app){v2}},
		"worker":    {7, []func(*app){worker}, []func(*app){v2, worker}},
		"to-worker": {8, []func(*app){}, []func(*app){v2, worker}},
		"stop":      {8, []func(*app){func(a *app) { a.Replicas = with(2) }}, []func(*app){v2, func(a *app) { a.Replicas = with(0) }}},
		"scale":     {7, []func(*app){}, []func(*app){func(a *app) { a.Replicas = with(2) }}},
		"start":     {8, []func(*app){func(a *app) { a.Replicas = with(0) }}, []func(*app){func(a *app) { a.Replicas = with(2) }}},
		"destroy":   {5, []func(*app){}, nil},
	}
	for scenario, s := range scenarios {
		for n := range s.steps {
			t.Run(fmt.Sprintf("%s/%d", scenario, n), func(t *testing.T) {
				t.Parallel()
				x := newTester(t, fmt.Sprintf("crash-%s-%d", scenario, n))
				if s.before != nil {
					x.deploy(x.app(s.before...))
				}
				plan := func(target *Target) *deployer.Plan {
					var p *deployer.Plan
					var err error
					if s.after == nil {
						p, err = target.PlanDestroy(t.Context(), x.name)
					} else {
						p, err = target.Plan(t.Context(), x.app(s.after...))
					}
					if err != nil {
						t.Fatal(err)
					}
					return x.seen(p)
				}
				line := newLine(t)
				p := plan(x.target(func(c *Config) { c.Port = port(line.Addr().String()) }))
				events := 0
				err := p.Apply(t.Context(), func(e deployer.Event) {
					x.record(e)
					if events == n {
						line.Cut()
					}
					events++
				})
				x.record(err)
				if err == nil && events > n+1 {
					t.Error("nothing noticed the crash")
				}
				if n == s.steps-1 && events > n {
					t.Errorf("there are more than %d steps", n)
				}
				if s.after == nil {
					x.destroy()
					return
				}
				after := x.app(s.after...)
				x.deploy(after)

				// What must be true in the end, wherever it broke off.
				count := 1
				for _, a := range []app{x.app(s.before...), after} {
					if a.Replicas != nil {
						count = *a.Replicas
					}
				}
				st := x.status()
				state := deployer.Running
				if count == 0 {
					state = deployer.Idle
				}
				if st.State != state || st.Ready != count || st.Image != after.Image || len(x.containers()) != max(count, 1) {
					t.Errorf("%+v, containers %v", st, x.containers())
				}
				code, body := x.get("/")
				if routed := after.Port != 0 && count > 0; routed != (code == 200) {
					t.Errorf("GET / gives %d %q", code, body)
				}
				x.destroy()
			})
		}
	}
}

func testTwoAtOnce(t *testing.T) {
	for name, edit := range map[string]func(*app){"proxied": func(*app) {}, "worker": func(a *app) { a.Port, a.HealthPath = 0, "" }} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newTester(t, "race-"+name)
			// The first round is a first deploy, the second an update.
			for round := range 2 {
				apps := []app{x.app(edit), x.app(edit)}
				apps[0].Env["NOTE"], apps[1].Env["NOTE"] = fmt.Sprintf("a%d", round), fmt.Sprintf("b%d", round)
				plans := []*deployer.Plan{x.plan(apps[0]), x.plan(apps[1])}
				errs := make([]error, 2)
				var wg sync.WaitGroup
				for i := range 2 {
					wg.Go(func() { errs[i] = x.apply(plans[i]) })
				}
				wg.Wait()
				winner := slices.Index(errs, nil)
				if winner < 0 || !errors.Is(errs[1-winner], deployer.ErrStale) {
					t.Fatalf("round %d: got %v and %v", round, errs[0], errs[1])
				}
				x.settled(apps[winner])
				if len(x.containers()) != 1 {
					t.Errorf("containers: %v", x.containers())
				}
			}
			// A plan that is simply old.
			old, now := x.app(edit), x.app(edit)
			p := x.plan(old)
			now.Env["NOTE"] = "quicker"
			x.deploy(now)
			if err := x.apply(p); !errors.Is(err, deployer.ErrStale) {
				t.Errorf("an old plan gives %v", err)
			}
			if err := x.apply(p); !errors.Is(err, deployer.ErrPlanUsed) {
				t.Errorf("got %v", err)
			}
			x.settled(now)
			x.destroy()
		})
	}
}

// testSuperseded lets a second deploy start and finish while the first still waits for its release to get healthy.
func testSuperseded(t *testing.T) {
	x := newTester(t, "slow")
	x.deploy(x.app())
	slow := x.plan(x.app(func(a *app) { a.Env["NOTE"] = "slow"; a.Env["HEALTHY_AFTER"] = "15s" }))
	started, done := make(chan bool), make(chan error)
	go func() {
		var once sync.Once
		done <- slow.Apply(t.Context(), func(e deployer.Event) {
			if strings.HasPrefix(e.Message, "waiting") {
				once.Do(func() { close(started) })
			}
		})
	}()
	<-started
	if s := x.status(); s.State != deployer.Updating || s.Ready != 1 {
		t.Errorf("got %+v", s)
	}
	quick := x.app(func(a *app) { a.Env["NOTE"] = "quick" })
	x.deploy(quick)
	if err := <-done; !errors.Is(err, deployer.ErrStale) {
		t.Errorf("the slow deploy gives %v", err)
	}
	x.serves("v1 quick")
	x.settled(quick)

	// The proxy itself refuses a switch that comes too late.
	if err := x.h.switchTo(t.Context(), x.name, 1, []string{"remove", x.name}); !errors.Is(err, deployer.ErrStale) {
		t.Errorf("got %v", err)
	}
	x.serves("v1 quick")
	x.destroy()
}

func testCancel(t *testing.T) {
	x := newTester(t, "cancel")
	x.deploy(x.app())
	next := x.app(func(a *app) { a.Env["HEALTHY_AFTER"] = "1s"; a.Image = image("v2") })
	ctx, cancel := context.WithCancel(t.Context())
	err := x.plan(next).Apply(ctx, func(e deployer.Event) {
		if strings.HasPrefix(e.Message, "waiting") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if got := x.containers(); len(got) != 2 {
		t.Errorf("the started rollout was not left alone: %v", got)
	}
	x.serves("v1 first")
	x.deploy(next)
	x.serves("v2 first")
	x.destroy()
}

func testReleaseCommand(t *testing.T) {
	x := newTester(t, "migrates")
	runs := func(build, note string, command ...string) app {
		return x.app(func(a *app) { a.Image, a.Env["NOTE"], a.ReleaseCommand = image(build), note, command })
	}
	left := func() int {
		t.Helper()
		res, err := x.h.docker.ContainerList(context.WithoutCancel(t.Context()), client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", labelCommand+"="+x.name)})
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Items)
	}
	x.deploy(runs("v1", "first", "1s", "0"))
	x.serves("v1 first")
	before := x.containers()

	err := x.apply(x.plan(runs("v2", "second", "0s", "3")))
	if !errors.Is(err, deployer.ErrReleaseCommand) || !strings.Contains(err.Error(), "exit code 3") || !strings.Contains(err.Error(), "migrating to v2 with [secret]") {
		t.Errorf("a command that fails: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = x.plan(runs("v2", "second", "1h", "0")).Apply(ctx, func(e deployer.Event) {
		if x.record(e); strings.Contains(e.Message, "migrating to v2") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a command that is stopped: %v", err)
	}
	if after := x.containers(); !slices.Equal(after, before) || left() != 0 {
		t.Errorf("%v became %v, and %d containers of release commands are left", before, after, left())
	}
	x.serves("v1 first")

	x.deploy(runs("v2", "second", "1s", "0"))
	x.serves("v2 second")
	if left() != 0 {
		t.Error("the container of the release command is left")
	}
	x.destroy()
}

// testFrozen loses the network without a word while it waits.
func testFrozen(t *testing.T) {
	x := newTester(t, "frozen")
	line := newLine(t)
	target := x.target(func(c *Config) { c.Port = port(line.Addr().String()) })
	target.keepalive = 2 * time.Second
	next := x.app(func(a *app) { a.Env["HEALTHY_AFTER"] = "1m" })
	p, err := target.Plan(t.Context(), next)
	if err != nil {
		t.Fatal(err)
	}
	var since time.Time
	err = p.Apply(t.Context(), func(e deployer.Event) {
		x.record(e)
		if strings.HasPrefix(e.Message, "waiting") {
			line.frozen.Store(true)
			since = time.Now()
		}
	})
	x.record(err)
	if err == nil || !strings.Contains(err.Error(), "while waiting until frozen.1.1 is healthy: the server stopped answering") {
		t.Errorf("got %v", err)
	}
	if took := time.Since(since); took > 15*time.Second {
		t.Errorf("it took %s to notice", took)
	}
	x.deploy(x.app())
	x.destroy()
}

func testRollback(t *testing.T) {
	x := newTester(t, "back")
	x.deploy(x.app(func(a *app) { a.Secrets["GONE"] = secret("-gone") }))
	good := x.releases()[0]
	bad := x.app(func(a *app) { a.Image = image("v2"); a.Env["NOTE"] = "bad"; a.Secrets["TOKEN"] = secret("-token-2") })
	x.deploy(bad)
	rels := x.releases()
	if len(rels) != 2 || !rels[0].Current || rels[1].ID != good.ID || rels[1].Current || !rels[1].Healthy || rels[1].NoRollback != "" || rels[1].Image != image("v1") {
		t.Fatalf("got %+v", rels)
	}
	// Even if a cleanup job removed the old image.
	if err := x.h.dropImage(t.Context(), good, rels); err != nil {
		t.Fatal(err)
	}
	p, err := x.PlanRollback(t.Context(), x.name, good.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(p.Warnings), "GONE") {
		t.Errorf("warnings: %v", p.Warnings)
	}
	if err := x.apply(x.seen(p)); err != nil {
		t.Fatal(err)
	}
	x.serves("v1 first")
	if _, got := x.get("/env/TOKEN"); got != marker+"-token-2" {
		t.Errorf("the rollback brought back an old secret: %q", got)
	}
	x.settled(x.app(func(a *app) { a.Secrets["TOKEN"] = deployer.Secret{} }))
	if s := x.status(); s.Release != x.releases()[0].ID || s.Image != image("v1") {
		t.Errorf("got %+v", s)
	}
	if _, err := x.PlanRollback(t.Context(), x.name, "20200101-000000-00000000"); !errors.Is(err, deployer.ErrNoRelease) {
		t.Errorf("got %v", err)
	}
	if p, err := x.PlanRollback(t.Context(), x.name, x.status().Release); err != nil || !p.Empty() {
		t.Errorf("rolling back to the current release: %v", err)
	}
	x.destroy()
	if _, err := x.PlanRollback(t.Context(), x.name, good.ID); !errors.Is(err, deployer.ErrNoRelease) {
		t.Errorf("got %v", err)
	}
}

// dropImage removes the image of a release, unless another test runs a container from it right now.
func (h *host) dropImage(ctx context.Context, _ deployer.Release, _ []deployer.Release) error {
	_, err := h.docker.ImageRemove(ctx, image("v1"), client.ImageRemoveOptions{Force: true})
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such image") {
		return err
	}
	return nil
}

// testHistory uses images no other test uses, to see when they disappear.
func testHistory(t *testing.T) {
	x := newTester(t, "history")
	stopped := func(tag string, note int) app {
		return x.app(func(a *app) { a.Image = image(tag); a.Env["NOTE"] = fmt.Sprint(note); a.Replicas = with(0) })
	}
	x.deploy(stopped("old1", 0))
	old := x.releases()[0]
	for i := range maxHistory {
		x.deploy(stopped("old2", i))
	}
	if rels := x.releases(); len(rels) != maxHistory+1 || rels[maxHistory].ID != old.ID {
		t.Fatalf("got %+v", rels)
	}
	has := func(tag string) bool {
		res, err := x.h.docker.ImageList(t.Context(), client.ImageListOptions{All: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range res.Items {
			img, err := x.h.docker.ImageInspect(t.Context(), i.ID)
			if err == nil && slices.Contains(img.Config.Env, "BUILD="+tag) {
				return true
			}
		}
		return false
	}
	if !has("old1") || !has("old2") {
		t.Error("an image that can still be rolled back to is gone")
	}
	p := x.deploy(stopped("old2", 100))
	if !strings.Contains(resources(p), "delete Image/"+image("old1")) {
		t.Errorf("got %s", resources(p))
	}
	if len(x.releases()) != maxHistory+1 {
		t.Errorf("got %+v", x.releases())
	}
	if has("old1") {
		t.Error("the image of a forgotten release is still there")
	}
	if _, err := x.PlanRollback(t.Context(), x.name, old.ID); !errors.Is(err, deployer.ErrNoRelease) {
		t.Errorf("got %v", err)
	}
	x.destroy()
	if has("old2") {
		t.Error("destroy left an image")
	}
}

func testTwoApps(t *testing.T) {
	x, y := newTester(t, "app-one"), newTester(t, "app-two")
	x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "one" }))
	y.deploy(y.app(func(a *app) { a.Env["NOTE"] = "two" }))
	x.serves("v1 one")
	y.serves("v1 two")
	if code, _, err := get("nobody.test", "/"); err != nil || code != 404 {
		t.Errorf("an unknown domain gives %d, %v", code, err)
	}
	greedy := x.target(func(c *Config) { c.Domains = []string{x.domain, y.domain} })
	if _, err := greedy.Plan(t.Context(), x.app()); err == nil || !strings.Contains(err.Error(), `app "app-two" on this server already serves app-two.test`) {
		t.Errorf("got %v", err)
	}
	x.destroy()
	y.serves("v1 two")
	y.settled(y.app(func(a *app) { a.Env["NOTE"] = "two" }))
	y.destroy()
}

func testWorker(t *testing.T) {
	x := newTester(t, "worker")
	worker := x.app(func(a *app) { a.Port, a.HealthPath = 0, "" })
	if got := resources(x.deploy(worker)); strings.Contains(got, "Route") {
		t.Errorf("a worker has a route: %s", got)
	}
	if s := x.status(); s.State != deployer.Running || len(s.URLs) > 0 {
		t.Errorf("got %+v", s)
	}
	worker.Env["NOTE"] = "second"
	x.deploy(worker)
	worker.Image = image("crash")
	if err := x.apply(x.plan(worker)); !errors.Is(err, deployer.ErrUnhealthy) {
		t.Errorf("got %v", err)
	}
	worker.Image = image("v1")
	for _, code := range []string{"0", "1"} { // Docker restarts only the second one
		worker.Env["EXIT_AFTER"], worker.Env["EXIT_CODE"] = "2s", code
		if err := x.apply(x.plan(worker)); !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "lost the database") {
			t.Errorf("a worker that ends with code %s after a moment gives %v", code, err)
		}
	}
	delete(worker.Env, "EXIT_AFTER")
	delete(worker.Env, "EXIT_CODE")
	x.settled(worker)

	// It gets a port and loses it again.
	x.deploy(x.app())
	x.serves("v1 first")
	x.deploy(worker)
	if code, _ := x.get("/"); code != 404 {
		t.Errorf("the route is still there: %d", code)
	}
	x.destroy()
}

func testScaleAndStop(t *testing.T) {
	x := newTester(t, "scale")
	replicas := func(n int) app {
		return x.app(func(a *app) { a.Replicas = with(n); a.Secrets["TOKEN"] = deployer.Secret{} })
	}
	x.deploy(x.app())
	id := x.status().Release
	x.deploy(replicas(3))
	if s := x.status(); s.Release != id || s.Ready != 3 || s.Wanted != 3 {
		t.Errorf("got %+v", s)
	}
	hosts := map[string]bool{}
	for range 12 {
		_, body := x.get("/")
		hosts[body] = true
	}
	if len(hosts) != 3 {
		t.Errorf("not every replica gets requests: %v", hosts)
	}
	// nil keeps the count, also for a new release.
	x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "second" }))
	if s := x.status(); s.Ready != 3 {
		t.Errorf("got %+v", s)
	}
	x.deploy(x.app())
	id = x.status().Release

	x.deploy(replicas(0))
	if s := x.status(); s.State != deployer.Idle || s.Wanted != 0 || s.Release != id || len(x.containers()) != 1 {
		t.Errorf("got %+v, %v", s, x.containers())
	}
	if code, _ := x.get("/"); code != 404 {
		t.Errorf("a stopped app gives %d", code)
	}
	// A new release of a stopped app stays stopped and keeps the secret.
	x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "asleep"; a.Secrets["TOKEN"] = deployer.Secret{} }))
	if s := x.status(); s.State != deployer.Idle {
		t.Errorf("got %+v", s)
	}
	x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "asleep"; a.Secrets["TOKEN"] = deployer.Secret{}; a.Replicas = with(2) }))
	x.serves("v1 asleep")
	if _, got := x.get("/env/TOKEN"); got != marker+"-token-1" {
		t.Errorf("the secret was lost: %q", got)
	}
	x.destroy()

	// The first deploy can be a stopped one.
	x.deploy(x.app(func(a *app) { a.Replicas = with(0) }))
	x.deploy(replicas(1))
	x.serves("v1 first")
	x.destroy()
}

func testLogs(t *testing.T) {
	x := newTester(t, "logs")
	for _, err := range x.Logs(t.Context(), x.name, deployer.LogOptions{Follow: true}) {
		t.Errorf("an absent app has logs: %v", err)
	}
	worker := x.app(func(a *app) { a.Port, a.HealthPath, a.Replicas = 0, "", with(2) })
	x.deploy(worker)
	var all []deployer.LogLine
	for line, err := range x.Logs(t.Context(), x.name, deployer.LogOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		x.record(line)
		all = append(all, line)
	}
	if len(all) < 20 || !slices.IsSortedFunc(all, func(a, b deployer.LogLine) int { return a.Time.Compare(b.Time) }) {
		t.Fatalf("%d lines, or not in order", len(all))
	}
	if all[0].Text != "starting v1 first" || !strings.HasPrefix(all[0].Instance, "logs.1.") || !strings.Contains(all[10].Text, "first [secret]") {
		t.Errorf("got %+v and %+v", all[0], all[10])
	}
	middle := all[len(all)/2].Time
	for line, err := range x.Logs(t.Context(), x.name, deployer.LogOptions{Since: middle}) {
		if err != nil || line.Time.Before(middle) {
			t.Fatalf("since %v gave %+v, %v", middle, line, err)
		}
		break
	}

	// Follow goes on through a deploy, and gives each line once.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	worker.Env["NOTE"] = "second"
	deployed := make(chan error, 1)
	seen := map[string]int{}
	var last error
	for line, err := range x.Logs(ctx, x.name, deployer.LogOptions{Follow: true}) {
		if err != nil {
			last = err
			break
		}
		x.record(line)
		seen[line.Instance+" "+line.Text]++
		if len(seen) == 30 {
			go func() { deployed <- x.apply(x.plan(worker)) }()
		}
		if strings.Contains(line.Text, "tick 40 second") {
			cancel()
		}
	}
	if !errors.Is(last, context.Canceled) {
		t.Errorf("following ended with %v", last)
	}
	if err := <-deployed; err != nil {
		t.Error(err)
	}
	for text, n := range seen {
		if n != 1 {
			t.Errorf("%q came %d times", text, n)
		}
	}
	for i := range 40 {
		if text := fmt.Sprintf("logs.2.1 tick %d second [secret]", i); seen[text] != 1 {
			t.Errorf("%q is missing", text)
		}
	}
	x.destroy()
}

func testHostKey(t *testing.T) {
	x := newTester(t, "hostkey")
	other := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	for _, known := range []string{"", other} {
		target := x.target(func(c *Config) { c.HostKey = known })
		_, planErr := target.Plan(t.Context(), x.app())
		_, statusErr := target.Status(t.Context(), x.name)
		for _, err := range []error{planErr, statusErr} {
			var bad *HostKeyError
			if !errors.As(err, &bad) {
				t.Fatalf("got %v", err)
			}
			if bad.Known != (known != "") || !strings.HasPrefix(bad.Fingerprint, "SHA256:") || !strings.Contains(err.Error(), bad.Fingerprint) || bad.Key != server.hostKey {
				t.Errorf("got %+v: %v", bad, err)
			}
			if _, err := x.target(func(c *Config) { c.HostKey = bad.Key }).Status(t.Context(), x.name); err != nil {
				t.Errorf("the key from the error does not work: %v", err)
			}
		}
	}
	// It also works with a key of another type the server has.
	rsa, err := docker(nil, "exec", testHost, "cat", "/etc/ssh/ssh_host_rsa_key.pub")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.target(func(c *Config) { c.HostKey = rsa }).Status(t.Context(), x.name); err != nil {
		t.Errorf("RSA host key: %v", err)
	}
	if _, err := x.target(func(c *Config) { c.User = "nobody" }).Status(t.Context(), x.name); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
		t.Errorf("got %v", err)
	}
}

// testStrictServer logs in with a password on a server that allows no more than it must.
func testStrictServer(t *testing.T) {
	strict := func(c *Config) {
		c.Port, c.PrivateKey, c.Password, c.TimeoutSeconds = port(server.strictSSH), deployer.Secret{}, deployer.NewSecret(server.password), 4
	}
	x := newTester(t, "strict", strict)
	x.deploy(x.app(func(a *app) { a.Replicas = with(2) }))
	x.serves("v1 first")
	if err := x.apply(x.plan(x.app(func(a *app) { a.Env["SICK"] = "1" }))); !errors.Is(err, deployer.ErrUnhealthy) {
		t.Errorf("got %v", err)
	}
	x.serves("v1 first")
	x.settled(x.app())
	_, err := x.target(strict, func(c *Config) { c.Password = secret("-wrong") }).Status(t.Context(), x.name)
	x.record(err)
	if err == nil {
		t.Error("a wrong password was accepted")
	}
	if _, err := x.target(func(c *Config) { c.Port = port(server.closedSSH) }).Status(t.Context(), x.name); err == nil || !strings.Contains(err.Error(), "AllowTcpForwarding") {
		t.Errorf("got %v", err)
	}
	x.destroy()
}

func testAdopt(t *testing.T) {
	x := newTester(t, "adopt")
	foreign := func(name string, binds ...string) {
		t.Helper()
		if err := x.h.run(t.Context(), "registry:2", client.ContainerCreateOptions{Name: name, Config: &container.Config{Image: "registry:2", Entrypoint: []string{"sleep", "600"}, Volumes: nil, Env: []string{"TOKEN=" + marker + "-found", "EXTRA=" + marker + "-extra"}}, HostConfig: &container.HostConfig{Binds: binds}}); err != nil {
			t.Fatal(err)
		}
	}
	foreign("adopt", "/tmp:/data")
	keep := x.app(func(a *app) { a.Secrets["TOKEN"] = deployer.Secret{} })
	if _, err := x.Plan(t.Context(), keep); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("got %v", err)
	}
	owned := x.Target
	x.Target = x.target(func(c *Config) { c.Adopt = true })
	if _, err := x.Plan(t.Context(), keep); err == nil || !strings.Contains(err.Error(), "keep no data") {
		t.Errorf("got %v", err)
	}
	if _, err := x.h.docker.ContainerRemove(t.Context(), "adopt", client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	// The registry image declares an anonymous volume, so use one of ours to stand in for a container without data.
	x.deploy(x.app(func(a *app) { a.Name = "adopt" }))
	img, err := x.h.docker.ContainerInspect(t.Context(), x.containers()[0], client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := x.h.docker.ContainerCreate(t.Context(), client.ContainerCreateOptions{Name: "adopt2", Config: &container.Config{Image: img.Container.Image, Env: []string{"NOTE=" + marker + "-not-ours", "TOKEN=" + marker + "-found", "EXTRA=" + marker + "-extra"}}})
	if err != nil {
		t.Fatal(err)
	}
	x.destroy()

	x.name, keep.Name = "adopt2", "adopt2"
	if _, err := owned.Plan(t.Context(), keep); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("got %v", err)
	}
	if p, err := owned.PlanDestroy(t.Context(), x.name); err != nil || !p.Empty() {
		t.Errorf("destroy wants to touch a container that is not ours: %v, %v", p, err)
	}
	p := x.deploy(keep)
	if !strings.Contains(fmt.Sprint(p.Warnings), "EXTRA") || !strings.Contains(resources(p), "delete Container/adopt2") {
		t.Errorf("%v\n%s", p.Warnings, resources(p))
	}
	if ok, _ := x.h.docker.ContainerInspect(t.Context(), c.ID, client.ContainerInspectOptions{}); ok.Container.ID != "" {
		t.Error("the adopted container is still there")
	}
	for _, note := range []string{"first", "second"} {
		keep.Env["NOTE"] = note
		x.deploy(keep)
		if _, a := x.get("/env/TOKEN"); a != marker+"-found" {
			t.Errorf("TOKEN is %q", a)
		}
		if _, b := x.get("/env/EXTRA"); b != marker+"-extra" {
			t.Errorf("EXTRA is %q", b)
		}
	}
	x.destroy()
}

func testDrift(t *testing.T) {
	x := newTester(t, "drift")
	x.deploy(x.app(func(a *app) { a.Replicas = with(2) }))
	names := x.containers()
	if _, err := x.h.docker.ContainerStop(t.Context(), names[0], client.ContainerStopOptions{}); err != nil {
		t.Fatal(err)
	}
	if s := x.status(); s.State != deployer.Failing || s.Ready != 1 || s.Wanted != 2 || !strings.Contains(s.Problems[0], names[0]) {
		t.Errorf("got %+v", s)
	}
	p := x.deploy(x.app())
	if c := p.Changes[0]; c.Resource != "Container/"+names[0] || !c.Fields[0].Drift {
		t.Errorf("got %s", resources(p))
	}
	if _, err := x.h.docker.ContainerUpdate(t.Context(), names[0], client.ContainerUpdateOptions{Resources: &container.Resources{Memory: 100 << 20, MemorySwap: 200 << 20}}); err != nil {
		t.Fatal(err)
	}
	p = x.deploy(x.app())
	if f := p.Changes[0].Fields; len(f) != 1 || f[0].Path != "memoryMB" || !f[0].Drift || f[0].Old != "100" {
		t.Errorf("got %+v", f)
	}
	// A tool recreated a container with our labels and another value, which may well be a password: the plan must not show it.
	info, err := x.h.docker.ContainerInspect(t.Context(), x.containers()[0], client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.h.remove(t.Context(), info.Container.ID); err != nil {
		t.Fatal(err)
	}
	info.Container.Config.Env = append(info.Container.Config.Env, "NOTE="+marker+"-by-hand")
	if err := x.h.run(t.Context(), info.Container.Image, client.ContainerCreateOptions{Name: x.name + info.Container.Name[len(x.name)+1:], Config: info.Container.Config, HostConfig: info.Container.HostConfig}); err != nil {
		t.Fatal(err)
	}
	p = x.deploy(x.app())
	if f := p.Changes[slices.IndexFunc(p.Changes, func(c deployer.Change) bool { return len(c.Fields) > 0 })].Fields; len(f) != 1 || f[0].Path != "env.NOTE" || f[0].Old != "[secret]" || !f[0].Drift {
		t.Errorf("got %+v", f)
	}

	// Somebody removes the route behind our back.
	if err := x.h.forget(t.Context(), x.name); err != nil {
		t.Fatal(err)
	}
	if s := x.status(); s.State != deployer.Failing {
		t.Errorf("got %+v", s)
	}
	if got := resources(x.deploy(x.app())); !strings.HasPrefix(got, "create Route/drift") {
		t.Errorf("got %s", got)
	}
	x.serves("v1 first")

	// And a container with one of our names that is not ours.
	x.destroy()
	info, err = x.h.docker.ContainerInspect(t.Context(), "registry", client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := x.h.docker.ContainerCreate(t.Context(), client.ContainerCreateOptions{Name: "drift.1.1", Config: &container.Config{Image: info.Container.Image}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.Plan(t.Context(), x.app()); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("got %v", err)
	}
	if err := x.h.remove(t.Context(), c.ID); err != nil {
		t.Fatal(err)
	}
}

// testRestarts checks that crashes an app has recovered from are not held against it, while a crash loop is still noticed.
func testRestarts(t *testing.T) {
	x := newTester(t, "restarts")
	x.deploy(x.app())
	name := x.containers()[0]
	for n := 1; n <= trialRestarts+1; n++ {
		_, _, _ = get(x.domain, "/exit")
		poll(t, func() bool {
			res, err := x.h.docker.ContainerInspect(t.Context(), name, client.ContainerInspectOptions{})
			return err == nil && res.Container.RestartCount == n && res.Container.State.Running && x.h.probe(t.Context(), address(res.Container), 8080, "/healthz", "") == nil
		})
	}
	if s := x.status(); s.State != deployer.Running || s.Ready != 1 || len(s.Problems) > 0 {
		t.Errorf("a healthy app that crashed long ago gives %+v", s)
	}
	x.settled(x.app())
	x.deploy(x.app(func(a *app) { a.Replicas = with(2) }))
	if s := x.status(); s.State != deployer.Running || s.Ready != 2 {
		t.Errorf("got %+v", s)
	}
	x.destroy()

	// Without a health check a crash in the past only means a longer look.
	bare := x.app(func(a *app) { a.HealthPath = "" })
	x.deploy(bare)
	_, _, _ = get(x.domain, "/exit")
	poll(t, func() bool {
		res, err := x.h.docker.ContainerInspect(t.Context(), x.containers()[0], client.ContainerInspectOptions{})
		return err == nil && res.Container.RestartCount == 1 && res.Container.State.Running
	})
	x.settled(bare)
	x.destroy()

	// A worker of the current release that began to crash: the plan has nothing to change, and one look may find it running.
	worker := x.app(func(a *app) {
		a.Port, a.HealthPath, a.Replicas = 0, "", with(0)
		a.Env["EXIT_AFTER"], a.Env["EXIT_CODE"] = "2s", "1"
	})
	x.deploy(worker)
	id := x.containers()[0]
	if err := x.h.setPolicy(t.Context(), id, policyRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := x.h.docker.ContainerStart(t.Context(), id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	poll(t, func() bool {
		res, err := x.h.docker.ContainerInspect(t.Context(), id, client.ContainerInspectOptions{})
		return err == nil && res.Container.RestartCount > 0 && res.Container.State.Running
	})
	worker.Replicas = with(1)
	p := x.plan(worker)
	if !p.Empty() {
		t.Errorf("got %s", resources(p))
	}
	if err := x.apply(p); !errors.Is(err, deployer.ErrUnhealthy) {
		t.Errorf("an empty plan for a crash loop gives %v", err)
	}
	x.destroy()

	// This container is started under the policy that restarts for ever, so Docker never gives up on it.
	broken := x.app(func(a *app) { a.Image = image("crash"); a.Replicas = with(0) })
	x.deploy(broken)
	broken.Replicas = with(1)
	begin := time.Now()
	if err := x.apply(x.plan(broken)); !errors.Is(err, deployer.ErrUnhealthy) || !errors.Is(err, errCrashed) {
		t.Errorf("a crash loop gives %v", err)
	}
	if took := time.Since(begin); took > x.timeout {
		t.Errorf("it took %s to notice a crash loop", took)
	}
	x.destroy()
}

// testLostRelease interrupts a deploy right after the switch and then loses the new container, so the route is of a later revision than anything that is left.
func testLostRelease(t *testing.T) {
	x := newTester(t, "lost")
	for _, count := range []int{1, 0} {
		x.deploy(x.app())
		ctx, cancel := context.WithCancel(t.Context())
		err := x.plan(x.app(func(a *app) { a.Image = image("v2") })).Apply(ctx, func(e deployer.Event) {
			if e.Done && strings.Contains(e.Message, "Route/") {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
		x.serves("v2 first")
		names := x.containers()
		if len(names) != 2 {
			t.Fatalf("got %v", names)
		}
		if err := x.h.remove(t.Context(), names[1]); err != nil {
			t.Fatal(err)
		}
		if code, _ := x.get("/"); code != 502 {
			t.Errorf("the route should lead nowhere now, got %d", code)
		}
		if s := x.status(); s.State != deployer.Failing || !strings.Contains(fmt.Sprint(s.Problems), "a container that is gone") {
			t.Errorf("got %+v", s)
		}
		x.deploy(x.app(func(a *app) { a.Replicas = with(count) }))
		if count > 0 {
			x.serves("v1 first")
		} else if code, _ := x.get("/"); code != 404 {
			t.Errorf("a stopped app gives %d", code)
		}
		// The next release is later than both.
		x.deploy(x.app(func(a *app) { a.Image = image("v2"); a.Replicas = with(1) }))
		x.serves("v2 first")
		x.destroy()
	}
}

func testRegistry(t *testing.T) {
	x := newTester(t, "private")
	login := func(r *Registry) *Target { return x.target(func(c *Config) { c.Registry = r }) }
	for name, r := range map[string]*Registry{
		"none":           nil,
		"wrong":          {Server: regServer, Username: "tester", Password: secret("-wrong")},
		"no password":    {Server: regServer, Username: "tester"},
		"other registry": {Server: "ghcr.io", Username: "tester", Password: deployer.NewSecret(regPassword)},
	} {
		_, err := login(r).Plan(t.Context(), x.app())
		x.record(err)
		if err == nil || !strings.Contains(err.Error(), "cannot pull") {
			t.Errorf("%s: got %v", name, err)
		}
	}
	x.deploy(x.app())
	// An app that runs can be changed without the login, as long as the image stays.
	x.Target = login(nil)
	p := x.deploy(x.app(func(a *app) { a.Env["NOTE"] = "second" }))
	if !strings.Contains(fmt.Sprint(p.Warnings), "could not say whether") {
		t.Errorf("warnings: %v", p.Warnings)
	}
	x.destroy()
}

// testTLS only checks that TLS is on. A real certificate needs a public server.
func testTLS(t *testing.T) {
	x := newTester(t, "tls", func(c *Config) { c.DisableTLS = false })
	x.deploy(x.app())
	if code, _ := x.get("/"); code != 301 {
		t.Errorf("HTTP gives %d, not a redirect to HTTPS", code)
	}
	if s := x.status(); !slices.Equal(s.URLs, []string{"https://tls.test"}) || s.State != deployer.Running {
		t.Errorf("got %+v", s)
	}
	x.destroy()
}
