package deployview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/deployview/locales"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/i18n"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

// TestMain hands the main thread to the platform under nsgo test -target. The app's catalog decides which languages an app shows, so the tests stand for a host that speaks both.
func TestMain(m *testing.M) {
	i18n.SetApp(locales.Catalog)
	nsgotest.Main(m)
}

// marker is in every secret the tests hand over, and must never be on screen.
const marker = "MARKER-s3cr3t"

// fake is a target whose answers a test sets. Its methods run on goroutines of their own, as a real target's do.
type fake struct {
	mu        sync.Mutex
	status    deployer.Status
	statusErr error
	releases  []deployer.Release
	relErr    error         // of the releases
	hold      chan struct{} // if set, the releases are not answered before it is closed
	changes   []deployer.Change
	warnings  []string
	waits     bool // the plan's NotRunning
	planErr   error
	apply     func(ctx context.Context, emit func(deployer.Event)) error
	logs      []deployer.LogLine
	logsErr   error
	logsEnd   bool // nothing runs, so even a followed stream ends
	calls     []string
	logOpts   []deployer.LogOptions
	open      int // calls that have not returned
}

func (f *fake) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fake) call(name string) {
	f.set(func() { f.calls = append(f.calls, name) })
}

func (f *fake) called(name string) (n int) {
	f.set(func() {
		for _, c := range f.calls {
			if c == name {
				n++
			}
		}
	})
	return n
}

func (f *fake) plan(name string) (*deployer.Plan, error) {
	f.call(name)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.planErr != nil {
		return nil, f.planErr
	}
	apply := f.apply
	p := deployer.NewPlan(slices.Clone(f.changes), f.warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		f.call("apply")
		return apply(ctx, emit)
	})
	p.NotRunning = f.waits
	return p, nil
}

func (f *fake) Plan(_ context.Context, app deployer.App) (*deployer.Plan, error) {
	if v, _ := app.Secrets["TOKEN"].Reveal(); v != marker {
		return nil, errors.New("the secret did not arrive")
	}
	return f.plan("plan")
}
func (f *fake) PlanRollback(_ context.Context, _, release string) (*deployer.Plan, error) {
	return f.plan("rollback " + release)
}
func (f *fake) PlanDestroy(_ context.Context, app string) (*deployer.Plan, error) {
	return f.plan("destroy " + app)
}
func (f *fake) Status(context.Context, string) (deployer.Status, error) {
	f.call("status")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.statusErr
}
func (f *fake) Releases(context.Context, string) ([]deployer.Release, error) {
	f.call("releases")
	var hold chan struct{}
	if f.set(func() { hold = f.hold }); hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.releases), f.relErr
}
func (f *fake) Logs(ctx context.Context, _ string, o deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		var lines []deployer.LogLine
		var err error
		var end bool
		f.set(func() {
			end = f.logsEnd
			lines, err, f.open, f.logOpts = slices.Clone(f.logs), f.logsErr, f.open+1, append(f.logOpts, o)
		})
		defer f.set(func() { f.open-- })
		for _, l := range lines {
			if !yield(l, nil) {
				return
			}
		}
		if err != nil {
			yield(deployer.LogLine{}, err)
			return
		}
		if o.Follow && !end {
			<-ctx.Done()
			yield(deployer.LogLine{}, ctx.Err())
		}
	}
}

func newFake() *fake {
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	return &fake{
		status: deployer.Status{State: deployer.Running, Release: "r3", Image: "registry.test/web:v3", Ready: 2, Wanted: 3, URLs: []string{"https://web.test"}},
		releases: []deployer.Release{
			{ID: "r3", Image: "registry.test/web:v3", Time: at, Current: true, Healthy: true},
			{ID: "r2", Image: "registry.test/web:v2", Time: at.Add(-time.Hour)},
			{ID: "r1", Image: "registry.test/web:v1", Time: at.Add(-2 * time.Hour), Healthy: true},
			{ID: "r0", Image: "registry.test/web:v0", Time: at.Add(-3 * time.Hour), Healthy: true, NoRollback: "the image is gone"},
		},
		changes: []deployer.Change{
			{Action: deployer.Create, Resource: "Secret/web", Fields: []deployer.FieldChange{{Path: "data.TOKEN", New: "[secret]"}}, Native: json.RawMessage(`{"kind":"Secret","data":{"TOKEN":"[secret]"}}`)},
			{Action: deployer.Update, Resource: "Deployment/web", Fields: []deployer.FieldChange{
				{Path: "spec.image", Old: "registry.test/web:v3", New: "registry.test/web:v4"},
				{Path: "spec.replicas", Old: "5", New: "3", Drift: true},
				{Path: "env.OLD", Old: "gone"},
			}, Native: json.RawMessage(`{"kind":"Deployment"}`)},
		},
		warnings: []string{"the image is a tag and can move"},
		apply: func(_ context.Context, emit func(deployer.Event)) error {
			emit(deployer.Event{Change: 0, Done: true, Message: "created Secret/web"})
			emit(deployer.Event{Change: 1, Done: true, Message: "updated Deployment/web"})
			emit(deployer.Event{Change: -1, Message: "2 of 3 ready"})
			return nil
		},
	}
}

func testApp() deployer.App {
	return deployer.App{Name: "web", Image: "registry.test/web:v4", Secrets: map[string]deployer.Secret{"TOKEN": deployer.NewSecret(marker)}}
}

const wait = 5 * time.Second

// start shows f and, when the test ends, looks for the secret in what is on screen then.
func start(t *testing.T, f *fake, opts ...nsgotest.Option) *nsgotest.App {
	t.Helper()
	return startWith(t, f, testApp(), opts...)
}

func startWith(t *testing.T, f *fake, deployed deployer.App, opts ...nsgotest.Option) *nsgotest.App {
	t.Helper()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return core.View{Style: core.Style{FlexGrow: 1}, Children: []core.Node{Panel{Model: Bind(cx, f, deployed)}}}
	}, append([]nsgotest.Option{nsgotest.Size(900, 700), nsgotest.Idiom(core.IdiomDesktop)}, opts...)...)
	app.WaitUntil(wait, func() bool { return f.called("status") > 0 && f.called("releases") > 0 })
	app.WaitFor("id:release-r3", wait)
	t.Cleanup(func() { noMarker(t, app) })
	return app
}

func noMarker(t *testing.T, app *nsgotest.App) {
	t.Helper()
	if strings.Contains(app.Dump(), marker) || strings.Contains(strings.Join(app.Texts(), "\n"), marker) {
		t.Errorf("the secret is on screen:\n%s", strings.Join(app.Texts(), "\n"))
	}
}

func shows(app *nsgotest.App, s string) bool {
	return strings.Contains(strings.Join(app.Texts(), "\n"), s)
}

func mustShow(t *testing.T, app *nsgotest.App, want ...string) {
	t.Helper()
	for _, w := range want {
		if !shows(app, w) {
			t.Errorf("%q is not on screen:\n%s", w, strings.Join(app.Texts(), "\n"))
		}
	}
}

// openPlan asks for the deploy's plan and waits for it.
func openPlan(t *testing.T, app *nsgotest.App) {
	t.Helper()
	app.Press("id:review-changes")
	app.WaitFor("id:changes", wait)
}

func TestShowsWhatRuns(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.status.State = deployer.Failing
	f.status.Problems = []string{"ImagePullBackOff: not found"}
	app := start(t, f)
	mustShow(t, app, "web", "Failing", "2 of 3 ready", "registry.test/web:v3", "https://web.test", "ImagePullBackOff: not found")
	if app.Exists("id:changes") || f.called("plan") != 0 {
		t.Error("a plan was made before anyone asked")
	}
}

func TestStatusFollowsAndKeepsTheLastAnswer(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	f.set(func() { f.status.Ready = 3 })
	app.Press("id:refresh")
	app.WaitUntil(wait, func() bool { return shows(app, "3 of 3 ready") })

	// A shown panel reads again by itself, and a failure keeps what was known.
	f.set(func() { f.statusErr = errors.New("connection refused") })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return shows(app, "connection refused") })
	mustShow(t, app, "Running", "3 of 3 ready", "Could not read what is running")
}

// TestFollowsADeployMadeElsewhere has someone deploy a release that crashes. The one to go back to is then the one the list still shows as current.
func TestFollowsADeployMadeElsewhere(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	hold := make(chan struct{})
	f.set(func() {
		f.hold = hold
		f.status.State, f.status.Release = deployer.Failing, "r4"
		f.releases[0].Current = false
		f.releases = slices.Insert(f.releases, 0, deployer.Release{ID: "r4", Image: "registry.test/web:v4", Current: true})
	})
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return shows(app, "Failing") })
	app.Press("id:more")
	if app.Enabled("id:roll-back-last") {
		t.Error("the menu goes by a list from before the deploy")
	}
	close(hold)
	app.WaitUntil(wait, func() bool { return app.Exists("id:release-r4") && app.Enabled("id:roll-back-last") })
	app.Press("id:roll-back-last")
	app.WaitFor("text:Roll back web to r3", wait)
	app.WaitFor("id:changes", wait)
	app.Press("id:leave")

	// It recovers by itself, which only the list says of a release.
	if n := len(app.Query("id:release-r4 >> label:Healthy")); n != 0 {
		t.Fatal("r4 is healthy already")
	}
	f.set(func() { f.status.State, f.releases[0].Healthy = deployer.Running, true })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return app.Exists("id:release-r4 >> label:Healthy") })
}

// TestReadsTheReleasesUntilTheyFit has a list that fails, at any time and just when something was deployed, and one that comes later than the status.
func TestReadsTheReleasesUntilTheyFit(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	const failed = "Could not read the releases"
	f.set(func() { f.relErr = errors.New("connection refused") })
	app.Press("id:refresh")
	app.WaitUntil(wait, func() bool { return shows(app, failed) })
	f.set(func() { f.relErr = nil })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return !shows(app, failed) })

	deployed := func(id string) {
		f.releases[0].Current = false
		f.releases = slices.Insert(f.releases, 0, deployer.Release{ID: id, Image: "registry.test/web:" + id, Current: true, Healthy: true})
	}
	f.set(func() { f.status.Release, f.relErr = "r4", errors.New("connection refused"); deployed("r4") })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return shows(app, failed) })
	f.set(func() { f.relErr = nil })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return app.Exists("id:release-r4") })

	// The status names r5 and the list does not have it yet. The other image shows that this list has arrived.
	f.set(func() { f.status.Release, f.releases[1].Image = "r5", "registry.test/web:again" })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return shows(app, "registry.test/web:again") })
	f.set(func() { deployed("r5") })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return app.Exists("id:release-r5") })

	// One that fits is left alone.
	n := f.called("releases")
	for ready := range 2 {
		f.set(func() { f.status.Ready = ready })
		app.Advance(pollStill + time.Second)
		app.WaitUntil(wait, func() bool { return shows(app, fmt.Sprintf("%d of 3 ready", ready)) })
	}
	if got := f.called("releases"); got != n {
		t.Errorf("read the releases %d more times although nothing changed", got-n)
	}
}

// TestLastHealthyWhileFailing has a current release that is not the newest: on Railway it still serves while a newer one failed, and on Kubernetes someone brought it back and it is what fails.
func TestLastHealthyWhileFailing(t *testing.T) {
	t.Parallel()
	for newerFailed, want := range map[bool]string{true: "r3", false: "r1"} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.status.State, f.status.NewerFailed = deployer.Failing, newerFailed
			f.releases = slices.Insert(f.releases, 0, deployer.Release{ID: "r4", Image: "registry.test/web:v4"})
			app := start(t, f)
			app.Press("id:more")
			app.Press("id:roll-back-last")
			app.WaitFor("text:Roll back web to "+want, wait)
		})
	}
}

// TestKeepsUpWithoutAPanel shows only the dot, as a host does for the apps in its list that are not on screen.
func TestKeepsUpWithoutAPanel(t *testing.T) {
	t.Parallel()
	f := newFake()
	var shown *core.Signal[bool]
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, f, testApp())
		shown = core.NewSignal(cx, false)
		return core.View{Style: core.Style{FlexGrow: 1}, Children: []core.Node{
			core.Show{When: shown.Get, Then: func(*core.Scope) core.Node { return Panel{Model: m} }, Else: func(*core.Scope) core.Node { return Dot{Model: m} }},
		}}
	}, nsgotest.Size(900, 700), nsgotest.Idiom(core.IdiomDesktop))
	app.WaitFor("label:Running", wait)
	f.set(func() { f.status.State = deployer.Failing })
	app.Advance(pollStill + time.Second)
	app.WaitFor("label:Failing", wait)

	// What a panel shows when it comes back is read at once.
	f.set(func() { f.status.State, f.status.Image = deployer.Running, "registry.test/web:v4" })
	n := f.called("releases")
	app.Post(func() { shown.Set(true) })
	app.WaitUntil(wait, func() bool { return shows(app, "Running") && app.Find("id:image").Text == "registry.test/web:v4" })
	app.WaitUntil(wait, func() bool { return f.called("releases") > n })
}

// TestMasksWhatThePlatformDoesNot has a target that cannot know the value of a secret, as after a restart without a plan.
func TestMasksWhatThePlatformDoesNot(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.status.State, f.status.Problems = deployer.Failing, []string{"cannot use " + marker}
	f.logs = []deployer.LogLine{{Instance: "web-1", Text: "using " + marker}}
	f.warnings = []string{"could not check " + marker}
	f.apply = func(_ context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Message: "sent " + marker})
		return fmt.Errorf("%w\nlast log lines:\n  printed %s", deployer.ErrUnhealthy, marker)
	}
	app := start(t, f)
	mustShow(t, app, "cannot use [secret]")
	noMarker(t, app)
	app.Press("id:tab-logs")
	app.WaitFor("text:using [secret]", wait)
	noMarker(t, app)
	app.Press("id:copy")
	if app.Clipboard != "web-1 using [secret]\n" {
		t.Errorf("copied %q", app.Clipboard)
	}
	app.Press("id:tab-releases")
	app.Press("id:release-r2 >> id:roll-back")
	app.WaitFor("id:changes", wait)
	mustShow(t, app, "could not check [secret]")
	noMarker(t, app)
	app.Press("id:apply")
	app.WaitFor("text:The new release did not become healthy", wait)
	mustShow(t, app, "sent [secret]", "printed [secret]")
	noMarker(t, app)
	app.Press("id:leave")
	f.set(func() { f.statusErr = errors.New("refused " + marker) })
	app.Press("id:refresh")
	app.WaitUntil(wait, func() bool { return shows(app, "refused [secret]") })
}

func TestPlanThenApply(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	openPlan(t, app)
	mustShow(t, app, "Deploy web", "2 changes", "the image is a tag and can move", "Secret/web", "registry.test/web:v3  \u2192  registry.test/web:v4", "Changed outside", "gone  \u2192  removed", "[secret]")
	if f.called("apply") != 0 {
		t.Fatal("applied without a confirmation")
	}
	if app.Exists("id:native-object") {
		t.Error("the native object shows unasked")
	}
	app.Press("id:native-Deployment/web")
	if got := app.Find("id:native-object").Text; !strings.Contains(got, `"kind": "Deployment"`) {
		t.Errorf("native object %q", got)
	}
	noMarker(t, app)

	f.set(func() { f.status.Image = "registry.test/web:v4" })
	app.Press("role:button Apply 2 changes")
	app.WaitFor("text:Deployed and healthy", wait)
	mustShow(t, app, "created Secret/web", "2 of 3 ready")
	if n := len(app.Query("id:steps >> label:Done")); n != 3 {
		t.Errorf("%d steps are done, want both changes and the wait", n)
	}
	app.Press("role:button Close")
	app.WaitUntil(wait, func() bool { return app.Exists("id:image") && app.Find("id:image").Text == "registry.test/web:v4" })
}

func TestCancelChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	openPlan(t, app)
	app.Press("role:button Cancel")
	app.WaitFor("id:review-changes", wait)
	if f.called("apply") != 0 {
		t.Error("cancelling applied the plan")
	}
}

func TestProgressAndStop(t *testing.T) {
	t.Parallel()
	f := newFake()
	next, stopped := make(chan struct{}), make(chan struct{}, 2)
	outcome := fmt.Errorf("client rate limiter: %w", errors.New("the server did not confirm the stop"))
	f.apply = func(ctx context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Message: "creating Secret/web"})
		<-next
		emit(deployer.Event{Change: 0, Done: true, Message: "created Secret/web"})
		<-ctx.Done()
		<-stopped
		return outcome
	}
	app := start(t, f)
	openPlan(t, app)
	app.Press("id:apply")
	app.WaitFor("text:creating Secret/web", wait)
	if n := len(app.Query("id:steps >> label:Applying")); n != 1 {
		t.Errorf("%d steps are running, want 1", n)
	}
	if app.Exists("id:leave") || app.Exists("id:review-changes") {
		t.Error("the user can leave a running apply without stopping it")
	}
	close(next)
	app.WaitUntil(wait, func() bool { return len(app.Query("id:steps >> label:Done")) == 1 })
	app.Press("role:button Stop")
	app.WaitFor("role:button Stopping…", wait)
	if app.Enabled("id:stop") {
		t.Error("an apply that is stopping can be stopped again")
	}
	stopped <- struct{}{}
	app.WaitFor("role:button Plan again", wait)
	mustShow(t, app, "Changes already made stay", "the server did not confirm the stop")
	if n := len(app.Query("id:steps >> label:Done")); n != 1 {
		t.Errorf("%d steps are done after stopping, want 1", n)
	}
	app.Press("role:button Plan again")
	app.WaitFor("id:changes", wait)
	if f.called("plan") != 2 {
		t.Errorf("planned %d times", f.called("plan"))
	}

	// A plain cancellation says nothing the user does not know.
	outcome = fmt.Errorf("wait: %w", context.Canceled)
	app.Press("id:apply")
	app.WaitFor("role:button Stop", wait)
	app.Press("role:button Stop")
	stopped <- struct{}{}
	app.WaitFor("role:button Plan again", wait)
	if shows(app, "context canceled") {
		t.Error("the user is told of the cancellation they asked for")
	}
}

// resume shows an app whose host was started again while run was going on, which it follows from the start.
func resume(t *testing.T, f *fake, kind Kind, release string, run func(ctx context.Context, emit func(deployer.Event)) error) (*nsgotest.App, *Model) {
	t.Helper()
	var m *Model
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m = Bind(cx, f, testApp())
		m.Resume(kind, release, deployer.NewPlan(slices.Clone(f.changes), nil, run))
		return core.View{Style: core.Style{FlexGrow: 1}, Children: []core.Node{Panel{Model: m}}}
	}, nsgotest.Size(900, 700), nsgotest.Idiom(core.IdiomDesktop))
	app.WaitUntil(wait, func() bool { return f.called("releases") > 0 })
	return app, m
}

// TestResume follows an apply that a server went on with while the host was closed.
func TestResume(t *testing.T) {
	t.Parallel()
	f := newFake()
	events, end := make(chan deployer.Event), make(chan error)
	app, m := resume(t, f, Deploy, "", func(ctx context.Context, emit func(deployer.Event)) error {
		for {
			select {
			case e := <-events:
				emit(e)
			case err := <-end:
				return err
			}
		}
	})
	mustShow(t, app, "Deploy web", "Secret/web", "Deployment/web")
	if app.Exists("id:apply") || app.Exists("id:leave") || !app.Exists("id:stop") {
		t.Error("a running apply asks to be confirmed, or cannot be stopped")
	}
	if !m.Applying() {
		t.Error("the model does not say that it applies")
	}
	// Until something is heard, no change is said to be done, waiting or the one being made.
	for _, label := range []string{"Done", "Not done", "Applying"} {
		if app.Exists("id:steps >> label:" + label) {
			t.Errorf("before the first event a step is shown as %q", label)
		}
	}
	mustShow(t, app, "Applying")

	events <- deployer.Event{Change: 1, Message: "updating Deployment/web"}
	app.WaitFor("text:updating Deployment/web", wait)
	if done, running := len(app.Query("id:steps >> label:Done")), len(app.Query("id:steps >> label:Applying")); done != 1 || running != 1 {
		t.Errorf("%d steps are done and %d running, want the first done and the second running", done, running)
	}

	// Another plan does not take its place.
	app.Post(func() {
		m.Resume(Destroy, "", deployer.NewPlan(nil, nil, func(context.Context, func(deployer.Event)) error {
			t.Error("a second plan was applied")
			return nil
		}))
	})
	app.Settle()
	mustShow(t, app, "Deploy web")

	before := f.called("releases")
	events <- deployer.Event{Change: 1, Done: true}
	end <- nil
	app.WaitFor("text:Deployed and healthy", wait)
	if n := len(app.Query("id:steps >> label:Done")); n != 3 {
		t.Errorf("%d steps are done at the end, want 3", n)
	}
	app.WaitUntil(wait, func() bool { return f.called("releases") > before })
	if m.Applying() || f.called("plan") != 0 {
		t.Error("it still applies, or asked for a plan")
	}
}

// TestResumeKnowsOnlyWhatItHears resumes at events that do not say how far the apply is: an image is pulled before the first change, and changes are not undone in reverse.
func TestResumeKnowsOnlyWhatItHears(t *testing.T) {
	t.Parallel()
	events := make(chan deployer.Event)
	app, _ := resume(t, newFake(), Rollback, "r1", func(ctx context.Context, emit func(deployer.Event)) error {
		for {
			select {
			case e := <-events:
				emit(e)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	mustShow(t, app, "Roll back web to r1")
	marks := func(when string, done, running int) {
		t.Helper()
		if d, r := len(app.Query("id:steps >> label:Done")), len(app.Query("id:steps >> label:Applying")); d != done || r != running {
			t.Errorf("%s: %d steps are done and %d running, want %d and %d", when, d, r, done, running)
		}
	}
	events <- deployer.Event{Change: -1, Message: "pulling registry.test/web:v1"}
	app.WaitFor("text:pulling registry.test/web:v1", wait)
	marks("while pulling", 0, 0)
	events <- deployer.Event{Change: 1, Undone: true, Message: "undone: update Deployment/web"}
	app.WaitFor("text:undone: update Deployment/web", wait)
	marks("after an undone change", 0, 0)
	events <- deployer.Event{Change: 0, Message: "creating Secret/web"}
	app.WaitFor("text:creating Secret/web", wait)
	marks("at the first change", 0, 1)

	app.Press("id:stop")
	app.WaitFor("role:button Plan again", wait)
	mustShow(t, app, "Changes already made stay")
	app.Press("id:plan-again")
	app.WaitFor("id:changes", wait)
	if shows(app, "not known whether this release was healthy") {
		t.Error("a release known to be healthy is called unhealthy, as only its ID was given")
	}
}

// TestResumeAfterTheEnd has an apply that ended while the host was closed.
func TestResumeAfterTheEnd(t *testing.T) {
	t.Parallel()
	f := newFake()
	app, _ := resume(t, f, Rollback, "r2", func(context.Context, func(deployer.Event)) error { return nil })
	app.WaitFor("id:leave", wait)
	if n := len(app.Query("id:steps >> label:Done")); n != 3 {
		t.Errorf("%d steps are done, want 3", n)
	}

	app, _ = resume(t, f, Rollback, "r2", func(context.Context, func(deployer.Event)) error {
		return fmt.Errorf("%w: 0 of 3 ready", deployer.ErrUnhealthy)
	})
	app.WaitFor("role:button Plan again", wait)
	mustShow(t, app, "0 of 3 ready", "Deployment/web")
	if app.Exists("id:steps >> label:Done") || app.Exists("id:steps >> label:Not done") {
		t.Error("it says how far an apply came that did not say so")
	}
	app.Press("id:plan-again")
	app.WaitFor("id:changes", wait)
	if f.called("rollback r2") != 1 {
		t.Error("planning again did not ask for the same rollback")
	}
}

// TestUndoneChange has a target that removes what it made when the release fails.
func TestUndoneChange(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.apply = func(_ context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Done: true})
		emit(deployer.Event{Change: 1, Done: true})
		emit(deployer.Event{Change: 1, Undone: true, Message: "undone: update Deployment/web"})
		return deployer.ErrUnhealthy
	}
	app := start(t, f)
	openPlan(t, app)
	app.Press("id:apply")
	app.WaitFor("role:button Plan again", wait)
	mustShow(t, app, "undone: update Deployment/web")
	if n := len(app.Query("id:steps >> label:Done")); n != 1 {
		t.Errorf("%d steps are done, want the one that was not undone", n)
	}
}

func TestStalePlanOffersANewOne(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.apply = func(_ context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Done: true})
		return fmt.Errorf("Deployment/web: %w", deployer.ErrStale)
	}
	app := start(t, f)
	openPlan(t, app)
	app.Press("id:apply")
	app.WaitFor("text:The live state changed after this plan was made", wait)
	mustShow(t, app, "Deployment/web: live state changed")
	f.set(func() { f.changes = f.changes[1:] })
	app.Press("role:button Plan again")
	app.WaitFor("role:button Apply 1 change", wait)
	if f.called("apply") != 1 {
		t.Error("planning again applied the plan")
	}
}

// TestTakeOver follows an app that something else created. The button only plans, on the target the host opens for it, and nothing after that plan uses this target again.
func TestTakeOver(t *testing.T) {
	t.Parallel()
	refused := fmt.Errorf("Deployment/web: %w", deployer.ErrAdoptable)
	launch := func(t *testing.T, takeOver func(context.Context) (deployer.Target, error)) (*nsgotest.App, *fake) {
		f := newFake()
		f.planErr = refused
		app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
			m := Bind(cx, f, testApp())
			m.TakeOver = takeOver
			return core.View{Style: core.Style{FlexGrow: 1}, Children: []core.Node{Panel{Model: m}}}
		}, nsgotest.Size(900, 700), nsgotest.Idiom(core.IdiomDesktop))
		app.WaitFor("id:release-r3", wait)
		app.Press("id:review-changes")
		app.WaitFor("text:Could not plan", wait)
		return app, f
	}

	t.Run("apply", func(t *testing.T) {
		t.Parallel()
		taker := newFake()
		app, f := launch(t, func(context.Context) (deployer.Target, error) { return taker, nil })
		app.Press("role:button Take over\u2026")
		app.WaitFor("id:changes", wait)
		mustShow(t, app, "Take over web", "the image is a tag and can move", "registry.test/web:v4", "Apply 2 changes")
		if taker.called("plan") != 1 || taker.called("apply")+f.called("apply") != 0 {
			t.Errorf("the button called %q", taker.calls)
		}
		app.Press("id:apply")
		app.WaitFor("text:Deployed and healthy", wait)
		if taker.called("apply") != 1 {
			t.Errorf("applying called %q", taker.calls)
		}
		app.Press("id:leave")
		f.set(func() { f.planErr = nil })
		app.Press("id:more")
		app.Press("id:destroy")
		app.WaitFor("id:confirm-name", wait)
		if f.called("destroy web") != 1 || taker.called("destroy web") != 0 {
			t.Errorf("the destroy called %q and %q", f.calls, taker.calls)
		}
	})
	t.Run("planned again", func(t *testing.T) {
		t.Parallel()
		taker := newFake()
		taker.apply = func(context.Context, func(deployer.Event)) error { return deployer.ErrStale }
		app, f := launch(t, func(context.Context) (deployer.Target, error) { return taker, nil })
		app.Press("id:take-over")
		app.WaitFor("id:apply", wait)
		app.Press("id:apply")
		app.WaitFor("role:button Plan again", wait)
		app.Press("role:button Plan again")
		app.WaitFor("id:take-over", wait)
		mustShow(t, app, "Deploy web")
		if f.called("plan") != 2 || taker.called("plan") != 1 {
			t.Errorf("planning again called %q and %q", f.calls, taker.calls)
		}
	})
	t.Run("the target cannot be opened", func(t *testing.T) {
		t.Parallel()
		app, _ := launch(t, func(context.Context) (deployer.Target, error) { return nil, errors.New("signed out, not " + marker) })
		app.Press("id:take-over")
		app.WaitUntil(wait, func() bool { return shows(app, "signed out") })
		noMarker(t, app)
		if app.Exists("id:take-over") {
			t.Error("the button is offered for an error it does not help with")
		}
	})
	for name, tc := range map[string]struct {
		takeOver func(context.Context) (deployer.Target, error)
		err      error
	}{
		"a host that does not offer it": {nil, refused},
		"an app that cannot be adopted": {func(context.Context) (deployer.Target, error) { return newFake(), nil }, fmt.Errorf("Deployment/web is managed by Flux: %w", deployer.ErrNotOwned)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, f := launch(t, tc.takeOver)
			f.set(func() { f.planErr = tc.err })
			app.Press("role:button Try again")
			app.WaitUntil(wait, func() bool { return f.called("plan") == 2 && shows(app, tc.err.Error()) })
			if app.Exists("id:take-over") {
				t.Error("the app can be taken over")
			}
		})
	}
	t.Run("a destroy", func(t *testing.T) {
		t.Parallel()
		app, _ := launch(t, func(context.Context) (deployer.Target, error) { return newFake(), nil })
		app.Press("id:leave")
		app.Press("id:more")
		app.Press("id:destroy")
		app.WaitFor("text:Could not plan", wait)
		if app.Exists("id:take-over") {
			t.Error("a destroy offers to take the app over")
		}
	})
}

func TestFailures(t *testing.T) {
	t.Parallel()
	t.Run("plan", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.planErr = fmt.Errorf("Service/web: %w", deployer.ErrNotOwned)
		app := start(t, f)
		app.Press("id:review-changes")
		app.WaitFor("text:Could not plan", wait)
		mustShow(t, app, "Service/web: resource exists and was not created by this library")
		f.set(func() { f.planErr = nil })
		app.Press("role:button Try again")
		app.WaitFor("id:changes", wait)
	})
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"unhealthy":       {fmt.Errorf("%w: CrashLoopBackOff", deployer.ErrUnhealthy), "The new release did not become healthy"},
		"release command": {fmt.Errorf("%w with exit code 3; nothing of the new release was started", deployer.ErrReleaseCommand), "The release command failed"},
		"other":           {errors.New("403 forbidden"), "Could not finish"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.apply = func(_ context.Context, emit func(deployer.Event)) error {
				emit(deployer.Event{Change: 0, Done: true})
				return tc.err
			}
			app := start(t, f)
			openPlan(t, app)
			app.Press("id:apply")
			app.WaitFor("text:"+tc.want, wait)
			// What was already changed is part of the error, as the user has to know it.
			mustShow(t, app, tc.err.Error(), "already done: create Secret/web")
			app.Press("role:button Close")
			app.WaitFor("id:review-changes", wait)
		})
	}
}

func TestEmptyPlan(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.changes, f.status.Image = nil, testApp().Image
	app := start(t, f)
	app.Press("id:review-changes")
	app.WaitFor("text:Already up to date", wait)
	if app.Exists("id:apply") {
		t.Error("there is something to apply in an empty plan")
	}
	app.Press("role:button Close")

	// A rollout that is still moving can be followed through an empty plan.
	f.set(func() { f.status.State = deployer.Updating })
	app.Press("id:refresh")
	app.WaitUntil(wait, func() bool { return shows(app, "Updating") })
	app.Press("id:review-changes")
	app.WaitFor("role:button Wait until healthy", wait)
	app.Press("role:button Wait until healthy")
	app.WaitFor("text:Deployed and healthy", wait)
}

// TestPending has a change that someone has to act on: it is neither healthy nor a failure, and what to do is on screen without the words every such error ends with.
func TestPending(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.apply = func(_ context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Done: true})
		return fmt.Errorf("https://git.test/acme/deploy/pull/7 waits to be merged for %s: %w", marker, deployer.ErrPending)
	}
	app := start(t, f)
	openPlan(t, app)
	app.Press("id:apply")
	app.WaitFor("text:Not deployed yet", wait)
	mustShow(t, app, "https://git.test/acme/deploy/pull/7 waits to be merged for [secret]")
	for _, wrong := range []string{"Deployed and healthy", "Could not finish", "already done", deployer.ErrPending.Error()} {
		if shows(app, wrong) {
			t.Errorf("%q is on screen", wrong)
		}
	}
	if done, failed := len(app.Query("id:steps >> label:Done")), len(app.Query("id:steps >> label:Not done")); done != 1 || failed != 2 {
		t.Errorf("%d steps are done and %d are not, want 1 and 2", done, failed)
	}
	f.set(func() { f.changes, f.waits = nil, true })
	app.Press("role:button Plan again")
	app.WaitFor("role:button Wait until healthy", wait)
}

// TestPendingAfterStop has the answer arrive just as the user stops waiting. It says more than that the user stopped.
func TestPendingAfterStop(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.apply = func(ctx context.Context, _ func(deployer.Event)) error {
		<-ctx.Done()
		return fmt.Errorf("the pull request waits to be merged: %w", deployer.ErrPending)
	}
	app := start(t, f)
	openPlan(t, app)
	app.Press("id:apply")
	app.Press("id:stop")
	app.WaitFor("text:Not deployed yet", wait)
	mustShow(t, app, "the pull request waits to be merged")
}

// TestEmptyPlanNotRunningYet has a plan with nothing to change while the platform still runs another image, as between a commit and its rollout.
func TestEmptyPlanNotRunningYet(t *testing.T) {
	t.Parallel()
	const caution, good = "Nothing to change, not running yet", "Already up to date"
	open := func(t *testing.T, image string, opts ...nsgotest.Option) (*fake, *nsgotest.App) {
		f := newFake()
		f.changes, f.status.Image, f.waits = nil, image, true
		app := start(t, f, opts...)
		app.WaitUntil(wait, func() bool { return image == "" || app.Exists("id:image") })
		return f, app
	}
	t.Run("deploy", func(t *testing.T) {
		t.Parallel()
		f, app := open(t, "registry.test/web:v3")
		app.Press("id:review-changes")
		app.WaitFor("text:"+caution, wait)
		if shows(app, good) {
			t.Error("the plan is called up to date as well")
		}
		app.WaitFor("role:button Wait until healthy", wait)

		// It arrives while the plan is on screen.
		f.set(func() { f.status.Image = "registry.test/web:v4" })
		app.Advance(pollStill + time.Second)
		app.WaitFor("text:"+good, wait)
		if shows(app, caution) || app.Exists("id:apply") {
			t.Error("there is still something to wait for")
		}
		f.set(func() { f.status.Image = "registry.test/web:v3" })
		app.Advance(pollStill + time.Second)
		app.WaitFor("role:button Wait until healthy", wait)
		app.Press("role:button Wait until healthy")
		app.WaitFor("text:Deployed and healthy", wait)
	})
	t.Run("image of the target", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.changes, f.status.Image, f.waits = nil, "registry.test/web:v3", true
		target := testApp()
		target.Image = ""
		app := startWith(t, f, target)
		app.WaitFor("id:image", wait)
		app.Press("id:review-changes")
		app.WaitFor("text:"+caution, wait)
		app.Advance(pollStill + time.Second)
		app.WaitFor("text:"+caution, wait)
		f.set(func() { f.status.Image = "registry.test/web:v4" })
		app.Advance(pollStill + time.Second)
		app.WaitFor("text:"+good, wait)
	})
	t.Run("rollback", func(t *testing.T) {
		t.Parallel()
		// The image of the release decides, not the one the app would deploy.
		_, app := open(t, "registry.test/web:v2")
		app.Press("id:release-r2 >> id:roll-back")
		app.WaitFor("text:"+good, wait)
		app.Press("id:leave")
		app.Press("id:release-r1 >> id:roll-back")
		app.WaitFor("text:"+caution, wait)
	})
	t.Run("destroy", func(t *testing.T) {
		t.Parallel()
		_, app := open(t, "registry.test/web:v3")
		app.Press("id:more")
		app.Press("id:destroy")
		app.WaitFor("text:"+good, wait)
	})
	t.Run("unknown image", func(t *testing.T) {
		t.Parallel()
		_, app := open(t, "")
		app.Press("id:review-changes")
		app.WaitFor("text:"+good, wait)
	})
	t.Run("Chinese", func(t *testing.T) {
		t.Parallel()
		_, app := open(t, "registry.test/web:v3", nsgotest.Locale("zh-CN"))
		app.Press("id:release-r2 >> id:roll-back")
		app.WaitFor("text:无需变更，但尚未运行", wait)
		mustShow(t, app, "不清楚这个版本是否健康过。", "等待健康")
	})
}

// TestEmptyPlanOfAPinnedRelease has a platform that runs a tag by its digest, as Fly.io does after a rollback. The release runs, although the two names differ.
func TestEmptyPlanOfAPinnedRelease(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.changes, f.status.Image = nil, "registry.test/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	app := start(t, f)
	app.Press("id:release-r1 >> id:roll-back")
	app.WaitFor("text:Already up to date", wait)
	if shows(app, "not running yet") || app.Exists("id:apply") {
		t.Errorf("there is something to wait for:\n%s", strings.Join(app.Texts(), "\n"))
	}
}

// TestBackToTheReleaseThatServes has a release that failed before the platform had it, as when Argo CD cannot sync a commit.
func TestBackToTheReleaseThatServes(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	const button = "id:release-r3 >> id:roll-back"
	if app.Exists(button) {
		t.Error("going back to what runs is offered while nothing failed")
	}
	f.set(func() { f.status.State, f.status.NewerFailed = deployer.Failing, true })
	app.Press("id:refresh")
	app.WaitFor(button, wait)
	app.Press("id:more")
	if !app.Enabled("id:roll-back-last") {
		t.Error("the menu does not offer it")
	}
	app.Key("Escape")
	app.Press(button)
	app.WaitFor("text:Roll back web to r3", wait)
	app.WaitUntil(wait, func() bool { return f.called("rollback r3") == 1 })
}

// TestStopWaitsForTheTarget is what a host does before it ends: a target may have files to delete.
func TestStopWaitsForTheTarget(t *testing.T) {
	t.Parallel()
	f := newFake()
	cancelled, clean := make(chan struct{}), make(chan struct{})
	f.apply = func(ctx context.Context, _ func(deployer.Event)) error {
		<-ctx.Done()
		close(cancelled)
		<-clean
		return ctx.Err()
	}
	var m *Model
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m = Bind(cx, f, testApp())
		return core.View{Style: core.Style{FlexGrow: 1}, Children: []core.Node{Panel{Model: m}}}
	}, nsgotest.Size(900, 700), nsgotest.Idiom(core.IdiomDesktop))
	app.WaitFor("id:release-r3", wait)
	stop := func() (ended <-chan struct{}) {
		app.Post(func() { ended = m.Stop() })
		app.Settle()
		return ended
	}
	idle := func() bool {
		select {
		case <-stop():
			return true
		default:
			return false
		}
	}
	if !idle() {
		t.Fatal("there is something to wait for before a plan was asked for")
	}
	openPlan(t, app)
	app.WaitUntil(wait, idle)
	app.Press("id:apply")
	app.WaitUntil(wait, func() bool { return f.called("apply") == 1 })
	ended := stop()
	<-cancelled
	select {
	case <-ended:
		t.Fatal("the target has not returned yet")
	case <-time.After(50 * time.Millisecond):
	}
	close(clean)
	<-ended
	app.WaitFor("text:Stopped", wait)
}

func TestSameImage(t *testing.T) {
	t.Parallel()
	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"acme/web:1", "docker.io/acme/web:1", true},
		{"nginx", "docker.io/library/nginx:latest", true},
		{"acme/web:1" + digest, "acme/web" + digest, true},
		{"acme/web:1", "acme/web:2", false},
		{"acme/web:1", "ghcr.io/acme/web:1", false},
		{"acme/web:1", "acme/web" + digest, false},
		{"Not An Image", "Not An Image", true},
		{"Not An Image", "acme/web:1", false},
	} {
		if got := sameImage(tc.a, tc.b); got != tc.same {
			t.Errorf("%s and %s: %v", tc.a, tc.b, got)
		}
	}
}

func TestRollback(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	mustShow(t, app, "the image is gone", "Current", "Last healthy")
	if app.Exists("id:release-r0 >> id:roll-back") || app.Exists("id:release-r3 >> id:roll-back") {
		t.Error("a release that cannot come back offers to")
	}

	// The menu skips r2, which never worked.
	app.Press("id:more")
	app.Press("id:roll-back-last")
	app.WaitFor("text:Roll back web to r1", wait)
	app.WaitFor("id:changes", wait)
	if f.called("rollback r1") != 1 || shows(app, "whether this release was healthy") {
		t.Errorf("calls %v", f.calls)
	}
	app.Press("role:button Apply 2 changes")
	app.WaitFor("text:Rolled back and healthy", wait)
	app.Press("role:button Close")

	app.WaitFor("id:release-r2 >> id:roll-back", wait)
	app.Press("id:release-r2 >> id:roll-back")
	app.WaitFor("id:changes", wait)
	mustShow(t, app, "It is not known whether this release was healthy.")
}

func TestDestroyNeedsTheName(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.changes = []deployer.Change{{Action: deployer.Delete, Resource: "Deployment/web"}}
	f.apply = func(_ context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Done: true, Message: "deleted"})
		return nil
	}
	app := start(t, f)
	app.Press("id:more")
	app.Press("id:destroy")
	app.WaitFor("id:confirm-name", wait)
	mustShow(t, app, "Destroy web", "Deployment/web")
	if app.Enabled("id:apply") {
		t.Fatal("destroy is allowed without the name")
	}
	app.Type("id:confirm-name", "we")
	app.Submit("id:confirm-name")
	if app.Enabled("id:apply") || f.called("apply") != 0 {
		t.Fatal("half a name is enough to destroy")
	}
	app.Type("id:confirm-name", "b")
	f.set(func() { f.status, f.releases = deployer.Status{State: deployer.Absent}, nil })
	app.Press("id:apply")
	app.WaitFor("text:Destroyed", wait)
	app.Press("role:button Close")
	app.WaitUntil(wait, func() bool { return shows(app, "Not deployed") && shows(app, "No releases yet") })
	app.Press("id:more")
	if app.Enabled("id:destroy") {
		t.Error("an app that is not deployed can be destroyed")
	}
}

func TestLogs(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.logs = []deployer.LogLine{{Instance: "web-1", Text: "listening on 8080"}, {Instance: "web-2", Text: "ready"}}
	app := start(t, f)
	if len(f.logOpts) != 0 {
		t.Error("logs are read before anyone looks at them")
	}
	app.Press("id:tab-logs")
	app.WaitFor("text:listening on 8080", wait)
	mustShow(t, app, "web-1", "web-2")
	reading := func() (n int, last deployer.LogOptions) {
		f.set(func() { n, last = f.open, f.logOpts[len(f.logOpts)-1] })
		return n, last
	}
	if n, o := reading(); n != 1 || !o.Follow || o.Since.IsZero() {
		t.Errorf("%d streams, options %+v", n, o)
	}
	app.Press("id:copy")

	app.Press("id:follow")
	app.WaitUntil(wait, func() bool { n, o := reading(); return n == 0 && !o.Follow })
	app.WaitFor("text:listening on 8080", wait)

	f.set(func() { f.logs, f.logsErr = nil, errors.New("container is waiting") })
	app.Press("id:reload-logs")
	app.WaitFor("text:container is waiting", wait)
	mustShow(t, app, "The log stream broke", "No log lines")

	f.set(func() { f.logsErr = nil })
	app.Press("id:follow")
	app.WaitFor("text:Waiting for log lines", wait)
	app.WaitUntil(wait, func() bool { n, _ := reading(); return n == 1 })
	app.Press("id:tab-releases")
	app.WaitUntil(wait, func() bool { n, _ := reading(); return n == 0 })
}

// TestFollowsAfterNothingRan opens the logs of an app that has stopped. The stream ends, and starts again when something is deployed.
func TestFollowsAfterNothingRan(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.logs, f.logsEnd = []deployer.LogLine{{Instance: "web-1", Text: "crashed"}}, true
	streams := func() (n int) { f.set(func() { n = len(f.logOpts) }); return n }
	app := start(t, f)
	app.Press("id:tab-logs")
	app.WaitFor("text:crashed", wait)
	f.set(func() { f.status.Ready = 1 })
	app.Advance(pollStill + time.Second)
	app.WaitUntil(wait, func() bool { return shows(app, "1 of 3 ready") })
	if n := streams(); n != 1 {
		t.Errorf("read %d times although nothing changed", n)
	}
	deploy := func(release, line string) {
		n := f.called("status")
		f.set(func() { f.status.Release, f.logs = release, []deployer.LogLine{{Instance: "web-1", Text: line}} })
		app.Advance(pollStill + time.Second)
		app.WaitUntil(wait, func() bool {
			return f.called("status") > n && app.Exists("id:release") && app.Find("id:release").Text == release
		})
	}
	f.set(func() { f.logsEnd = false })
	deploy("r4", "listening")
	app.WaitFor("text:listening", wait)
	if shows(app, "crashed") || streams() != 2 {
		t.Errorf("%d streams, and on screen is\n%s", streams(), strings.Join(app.Texts(), "\n"))
	}

	// One that goes on is left alone, and so is one the user does not follow.
	deploy("r5", "unseen")
	app.Press("id:follow")
	app.WaitFor("text:unseen", wait)
	deploy("r6", "later")
	if n := streams(); n != 3 || shows(app, "later") {
		t.Errorf("%d streams, want 3", n)
	}
}

func TestLinesStayBounded(t *testing.T) {
	t.Parallel()
	var tl tail
	asked := 0
	for range 3 * maxLines {
		if tl.add(deployer.LogLine{}) {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times for one take", asked)
	}
	k := lines{}.with(tl.take()).with([]deployer.LogLine{{Text: "last"}})
	if len(k.all) != maxLines || k.at(maxLines-1).Text != "last" || k.first == 0 {
		t.Errorf("%d lines from %d", len(k.all), k.first)
	}
	// Verify ring buffer wraparound preserves chronological order in both at() and text().
	ring := lines{}
	batch := make([]deployer.LogLine, maxLines)
	for i := range batch {
		batch[i] = deployer.LogLine{Instance: "a", Text: fmt.Sprintf("line-%d", i)}
	}
	ring = ring.with(batch)
	ring = ring.with([]deployer.LogLine{
		{Instance: "a", Text: "extra-1"},
		{Instance: "a", Text: "extra-2"},
		{Instance: "b", Text: "extra-3"},
	})
	if ring.first != 3 || !ring.several || ring.at(0).Text != "line-3" || ring.at(maxLines-3).Text != "extra-1" || ring.at(maxLines-1).Text != "extra-3" {
		t.Errorf("ring wrap mismatch: first=%d several=%v at0=%q last=%q", ring.first, ring.several, ring.at(0).Text, ring.at(maxLines-1).Text)
	}
	txt := ring.text()
	if !strings.HasPrefix(txt, "a line-3\n") || !strings.HasSuffix(txt, "b extra-3\n") {
		t.Errorf("ring text order wrong")
	}
}

// TestStopsWithTheView takes the panel away in the middle of an apply and of a log stream.
func TestStopsWithTheView(t *testing.T) {
	t.Parallel()
	f := newFake()
	cancelled := make(chan struct{})
	f.apply = func(ctx context.Context, _ func(deployer.Event)) error {
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	}
	var shown *core.Signal[bool]
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		shown = core.NewSignal(cx, true)
		return core.Show{When: shown.Get, Then: func(cx *core.Scope) core.Node { return Panel{Model: Bind(cx, f, testApp())} }}
	}, nsgotest.Size(900, 700))
	app.WaitFor("id:release-r3", wait)
	openPlan(t, app)
	app.Press("id:apply")
	app.WaitUntil(wait, func() bool { return f.called("apply") == 1 })
	app.Post(func() { shown.Set(false) })
	app.WaitUntil(wait, func() bool {
		select {
		case <-cancelled:
			return true
		default:
			return false
		}
	})
	n := f.called("status")
	app.Advance(2 * pollStill)
	if f.called("status") != n {
		t.Error("the status is read without a view")
	}
}

func TestSpeaksChinese(t *testing.T) {
	t.Parallel()
	app := start(t, newFake(), nsgotest.Locale("zh-CN"))
	mustShow(t, app, "运行中", "2/3 就绪")
	openPlan(t, app)
	mustShow(t, app, "部署 web", "应用 2 项变更", "外部修改")
}

// TestImportsNoPlatform keeps the view embeddable: a host that deploys to one platform must not link the others.
// TestShowsWhereAPlanGoes looks for the destination wherever a plan can be confirmed, and only there.
func TestShowsWhereAPlanGoes(t *testing.T) {
	t.Parallel()
	const where = "Docker on deploy@192.0.2.10:22"
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, newFake(), testApp())
		m.Destination = where
		return core.View{Style: core.Style{FlexGrow: 1}, Children: []core.Node{Panel{Model: m}}}
	}, nsgotest.Size(900, 700), nsgotest.Idiom(core.IdiomDesktop))
	app.WaitFor("id:release-r3", wait)
	if shows(app, where) {
		t.Error("the destination is on screen without a plan to confirm")
	}
	openPlan(t, app)
	mustShow(t, app, where)
	app.Press("id:leave")
	app.Press("id:more")
	app.Press("id:destroy")
	app.WaitFor("id:confirm-name", wait)
	mustShow(t, app, where)
}

// TestShowsHiddenCharacters uses text that a project file or a platform could send to reorder or hide part of a plan.
func TestShowsHiddenCharacters(t *testing.T) {
	t.Parallel()
	const sent, shown = "a\u202eb\x1b[2Kc", `a\u202eb\x1b[2Kc`
	f := newFake()
	f.changes = []deployer.Change{{Action: deployer.Update, Resource: "R" + sent, Native: json.RawMessage("{\"n\":\"n\u202en\"}"), Fields: []deployer.FieldChange{{Path: "p" + sent, Old: "o" + sent, New: "n" + sent}}}}
	f.warnings = []string{"w" + sent}
	f.apply = func(_ context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Change: 0, Message: "e" + sent})
		return errors.New("f" + sent)
	}
	f.logs = []deployer.LogLine{{Instance: "i" + sent, Text: "l" + sent}, {Instance: "other", Text: "x"}}
	app := start(t, f)
	openPlan(t, app)
	mustShow(t, app, "R"+shown, pathBreaks.Replace("p"+shown), "o"+shown, "n"+shown, "w"+shown)
	app.Press("id:native-R" + sent)
	mustShow(t, app, `n\u202en`)
	app.Press("id:apply")
	app.WaitFor("id:plan-again", wait)
	mustShow(t, app, "e"+shown, "f"+shown)
	app.Press("id:leave")
	app.Press("id:tab-logs")
	app.WaitUntil(wait, func() bool { return shows(app, "l"+shown) })
	mustShow(t, app, "i"+shown)
	if text := strings.Join(app.Texts(), "\n"); strings.ContainsAny(text, "\u202e\x1b") {
		t.Errorf("a hidden character is on screen: %q", text)
	}
}

func TestImportsNoPlatform(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skip("go list does not run here:", err)
	}
	const module = "github.com/nsgo-dev/nsgo-deployer"
	for pkg := range strings.Lines(string(out)) {
		pkg = strings.TrimSpace(pkg)
		if strings.HasPrefix(pkg, module) && pkg != module && !strings.HasPrefix(pkg, module+"/deployview") && pkg != module+"/internal/printable" && pkg != module+"/internal/redact" {
			t.Errorf("deployview imports %s", pkg)
		}
	}
}

// TestLongValuesStayInThePlan shows a digest, longer than a line, in a window as narrow as the app allows.
func TestLongValuesStayInThePlan(t *testing.T) {
	t.Parallel()
	f := newFake()
	digest := "registry.test/web@sha256:" + strings.Repeat("0123456789abcdef", 4)
	f.changes = []deployer.Change{{Action: deployer.Update, Resource: "Deployment/web", Fields: []deployer.FieldChange{{Path: "spec.image", Old: "registry.test/web:v3", New: digest}}}}
	app := start(t, f, nsgotest.Size(458, 480))
	openPlan(t, app)
	card, value := app.Find("id:change-Deployment/web").Bounds(), app.Find("id:value-spec.image").Bounds()
	if end, edge := value.Origin.X+value.Size.Width, card.Origin.X+card.Size.Width; end > edge {
		t.Errorf("the value ends at %v, past the plan's edge at %v", end, edge)
	}
	if value.Size.Height < 30 {
		t.Errorf("the value is %v high, too low to show %d characters", value.Size.Height, len(digest))
	}
}

// TestFitsAPhone shows a long name, a long address and every button in a panel as wide as a small phone.
func TestFitsAPhone(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.status.URLs = []string{"https://" + strings.Repeat("a-long-name-", 6) + ".example.com"}
	app := start(t, f, nsgotest.Size(320, 640))
	for _, id := range []string{"app-name", "state", "refresh", "more", "review-changes"} {
		if b := app.Find("id:" + id).Bounds(); b.Origin.X < gutter || b.Origin.X+b.Size.Width > 320-gutter {
			t.Errorf("%s reaches from %v to %v", id, b.Origin.X, b.Origin.X+b.Size.Width)
		}
	}
	if b := app.Find("role:link").Bounds(); b.Origin.X+b.Size.Width > 320-gutter {
		t.Errorf("the address ends at %v", b.Origin.X+b.Size.Width)
	}
}

// TestEventsShowEveryLineOnAPhone reports a message that wraps there: the box of events makes room for all of its lines.
func TestEventsShowEveryLineOnAPhone(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.apply = func(ctx context.Context, emit func(deployer.Event)) error {
		emit(deployer.Event{Message: "create Job/web-release-command"})
		emit(deployer.Event{Message: "release command: " + strings.Repeat("a long line of its output ", 4)})
		<-ctx.Done()
		return ctx.Err()
	}
	app := start(t, f, nsgotest.Size(402, 812))
	openPlan(t, app)
	app.Press("id:apply")
	app.WaitFor("text:create Job/web-release-command", wait)
	var heights []core.Points
	for _, width := range []core.Points{402, 900} { // upright, then turned
		app.Resize(width, 812)
		app.Settle()
		box, first := app.Find("id:events").Bounds(), app.Find("text:create Job/web-release-command").Bounds()
		if above := first.Origin.Y - box.Origin.Y; above < 9 || above > 14 {
			t.Errorf("%v wide: the first event starts %v below the top of the box, want its padding of 10", width, above)
		}
		heights = append(heights, box.Size.Height)
	}
	if heights[0] <= heights[1] {
		t.Errorf("the box is %v high where the message wraps and %v where it does not", heights[0], heights[1])
	}
}

// TestPathsBreakAtTheirSeparators keeps the names in a field's path whole where the path takes more than one line.
func TestPathsBreakAtTheirSeparators(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"kind": "kind",
		"metadata.labels.app.kubernetes.io/managed-by": "metadata.|labels.|app.|kubernetes.|io/|managed-by",
		"spec.ports[http].targetPort":                  "spec.|ports|[http].|targetPort",
	} {
		if got := strings.ReplaceAll(pathBreaks.Replace(path), "\u200b", "|"); got != want {
			t.Errorf("%s breaks as %s, want %s", path, got, want)
		}
	}
}

// TestDestroyFitsANarrowPanel asks for the app's name in a window as narrow as the app allows.
func TestDestroyFitsANarrowPanel(t *testing.T) {
	t.Parallel()
	for _, locale := range []string{"en", "zh-CN"} {
		app := start(t, newFake(), nsgotest.Size(458, 480), nsgotest.Locale(locale))
		app.Press("id:more")
		app.Press("id:destroy")
		app.WaitFor("id:confirm-name", wait)
		name, button := app.Find("id:confirm-name").Bounds(), app.Find("id:apply").Bounds()
		if end := button.Origin.X + button.Size.Width; end > 458-gutter {
			t.Errorf("%s: the button ends at %v, past the gutter at %v", locale, end, 458-gutter)
		}
		if name.Size.Width < 120 {
			t.Errorf("%s: the name has only %v to be typed in", locale, name.Size.Width)
		}
	}
}

// TestCancelOutlivesTheArrivalOfThePlan looks for the same button before and after: one built anew in between a user's press and release never hears of the press.
func TestCancelOutlivesTheArrivalOfThePlan(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	f.mu.Lock() // the platform does not answer
	app.Press("id:review-changes")
	before := app.Find("id:leave").ID
	f.mu.Unlock()
	app.WaitFor("id:changes", wait)
	if after := app.Find("id:leave").ID; after != before {
		t.Errorf("Cancel was view %v while planning and is view %v with the plan", before, after)
	}
}
