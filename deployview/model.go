// Package deployview shows one app on one target with NSGo's ui: what is running, the plan for a deploy, a rollback or a destroy before anything changes, its progress, the releases and the logs. A host binds a [Model] and places a [Panel]; the look follows the host's theme and the words its language.
package deployview

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/distribution/reference"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/nsgo-dev/nsgo/core"
)

// How often the status is read again: often while a panel shows something moving, rarely otherwise, as platforms limit how often they answer.
const (
	pollMoving = 3 * time.Second
	pollStill  = 30 * time.Second
)

// Model follows one app on one target. Its methods belong to the engine's goroutine; every call to the target runs on a goroutine of its own.
type Model struct {
	// Destination says where the target deploys to, in words for a person to check. It is shown beside the button that confirms a plan. Set it before the first Panel shows the model.
	Destination string

	// TakeOver opens the target once more with the Adopt setting of its Config on. If it is set, a deploy refused with [deployer.ErrAdoptable] offers to take the app over: the model then plans on the target it returns, and that plan is shown and confirmed like any other. It runs on a goroutine of its own, and its target is used for that plan and its apply only, so that a later destroy cannot remove what others made. Set it before the first Panel shows the model; without it there is no such button.
	TakeOver func(context.Context) (deployer.Target, error)

	cx       *core.Scope
	target   deployer.Target
	app      deployer.App
	status   *core.Resource[deployer.Status]
	releases *core.Resource[[]deployer.Release]
	review   *core.Signal[*review]
	work     []chan struct{}  // each closed once a plan being made or applied has returned
	hidden   *redact.Redactor // the values of app's secrets: not every platform gives them back, so its target may not know them
}

// Bind follows app on target for as long as cx lives, with or without a Panel, and cancels every call to the target when cx goes. That includes an apply: it makes no further change and undoes nothing, which can leave a deploy half made, so a host that lets the user move between apps binds in a scope that outlives the Panel.
func Bind(cx *core.Scope, target deployer.Target, app deployer.App) *Model {
	var secrets []string
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			secrets = append(secrets, v)
		}
	}
	m := &Model{cx: cx, target: target, app: app, hidden: redact.New(secrets...)}
	// Run, as a host may bind from a handler, whose own scope ends long before cx.
	cx.Run(func() {
		m.status = core.NewResource(cx, nil, func(ctx context.Context, _ struct{}, _ core.ResourceInfo) (deployer.Status, error) {
			return target.Status(ctx, app.Name)
		})
		m.releases = core.NewResource(cx, nil, func(ctx context.Context, _ struct{}, _ core.ResourceInfo) ([]deployer.Release, error) {
			return target.Releases(ctx, app.Name)
		})
		m.review = core.NewSignal[*review](cx, nil)
		cx.Effect(func() {
			if !m.status.Loading() {
				cx.AfterFunc(pollStill, m.status.Refetch)
			}
		})
		// Another release or state means that something was deployed, here or elsewhere, or that a release turned out healthy. A list that could not be read, or that came back without the release the status names, is asked for again with every status.
		var last deployer.Status
		cx.Effect(func() {
			s, ok := m.status.Get()
			if !ok {
				return
			}
			cx.Untrack(func() {
				releases, _ := m.releases.Get()
				old := m.releases.Err() != nil || outdated(releases, s)
				if last.State != "" && (s.Release != last.Release || s.State != last.State) || old && !m.releases.Loading() {
					m.releases.Refetch()
				}
			})
			last = s
		})
	})
	return m
}

// State is the app's state as last read, and false before the first answer; the caller follows it.
func (m *Model) State() (deployer.State, bool) {
	s, ok := m.status.Get()
	return s.State, ok
}

// Applying reports whether a plan is being applied; the caller follows it. Closing the model then stops it half way.
func (m *Model) Applying() bool {
	r := m.review.Get()
	return r != nil && r.phase.Get() == applying
}

// Stop cancels the plan being made or applied, and returns a channel that closes once the target has returned from it, which is at once if there is nothing to wait for. A target may have to end a program and delete its files first, so a host waits for this before it ends.
func (m *Model) Stop() <-chan struct{} {
	m.work = slices.DeleteFunc(m.work, func(ended chan struct{}) bool {
		select {
		case <-ended:
			return true
		default:
			return false
		}
	})
	all := make(chan struct{})
	if len(m.work) == 0 {
		close(all)
		return all
	}
	if r := m.review.GetUntracked(); r != nil && r.cancel != nil {
		r.stop()
	}
	work := slices.Clone(m.work)
	go func() {
		defer close(all)
		for _, ended := range work {
			<-ended
		}
	}()
	return all
}

// start runs f, which makes or applies a plan, on a goroutine of its own. See Stop.
func (m *Model) start(f func()) {
	ended := make(chan struct{})
	m.work = append(m.work, ended)
	go func() {
		defer close(ended)
		f()
	}()
}

// Refresh reads the status and the releases again.
func (m *Model) Refresh() {
	m.status.Refetch()
	m.releases.Refetch()
}

// outdated reports whether releases marks another release as current than s names.
func outdated(releases []deployer.Release, s deployer.Status) bool {
	i := slices.IndexFunc(releases, func(r deployer.Release) bool { return r.Current })
	return i >= 0 && releases[i].ID != s.Release
}

// lastHealthy is the release a person means by "go back": the newest one that worked before the current one. If a newer one failed and the current one still serves, it is the current one. The caller follows it.
func (m *Model) lastHealthy() (deployer.Release, bool) {
	releases, _ := m.releases.Get()
	s, known := m.status.Get()
	current := slices.IndexFunc(releases, func(r deployer.Release) bool { return r.Current })
	from := current + 1
	switch {
	case current < 0:
	case known && outdated(releases, s):
		// The list is from before the last deploy, and about to be read again.
		return deployer.Release{}, false
	case s.NewerFailed:
		from = current
	}
	for _, r := range releases[from:] {
		if r.Healthy && r.NoRollback == "" {
			return r, true
		}
	}
	return deployer.Release{}, false
}

func (m *Model) reviewDeploy() {
	m.open(m.newReview(Deploy, deployer.Release{}), (*review).plan)
}

func (m *Model) reviewRollback(to deployer.Release) {
	m.open(m.newReview(Rollback, to), (*review).plan)
}

func (m *Model) reviewDestroy() {
	m.open(m.newReview(Destroy, deployer.Release{}), (*review).plan)
}

// Resume shows plan as already confirmed and calls its Apply at once. It is for a target that hands its plans to a server, where an apply goes on while the host is closed: make plan with [deployer.NewPlan] from the changes of that apply, and let its run follow the apply instead of starting it. The events run no longer has may be missing: the first one that belongs to a change, and does not undo it, also says that the changes before that one are done. If the apply has already ended, run returns its outcome at once.
//
// kind is what the plan is for, and release the ID of the release a rollback goes back to. Resume takes the place of a plan on screen that nobody has confirmed, and does nothing while another one is being applied. Call it on the engine's goroutine, right after [Bind] for example.
func (m *Model) Resume(kind Kind, release string, plan *deployer.Plan) {
	m.open(m.newReview(kind, deployer.Release{ID: release}), func(r *review) {
		r.made = plan
		r.done.Set(make([]bool, len(plan.Changes)))
		r.unknown.Set(!plan.Empty())
		r.run()
	})
}

func (m *Model) newReview(kind Kind, release deployer.Release) *review {
	return &review{m: m, kind: kind, release: release}
}

// open puts r on screen in place of the review there, unless that one is being applied. start gives it its plan.
func (m *Model) open(r *review, start func(*review)) {
	old := m.review.GetUntracked()
	if old != nil && old.phase.GetUntracked() == applying {
		return
	}
	// The button that asked goes as the review shows, so the review's scope hangs from the model's.
	m.cx.Run(func() { r.cx = m.cx.Child() })
	r.cx.Run(func() {
		r.phase = core.NewSignal(r.cx, planning)
		r.stopping = core.NewSignal(r.cx, false)
		r.unknown = core.NewSignal(r.cx, false)
		r.done = core.NewSignalFunc[[]bool](r.cx, nil, nil)
		r.events = core.NewSignalFunc[[]deployer.Event](r.cx, nil, nil)
		r.typed = core.NewSignal(r.cx, "")
	})
	start(r)
	m.review.Set(r)
	old.dispose()
}

// close takes the review away; its plan, which holds secret values, goes with it.
func (m *Model) close() {
	old := m.review.GetUntracked()
	m.review.Set(nil)
	old.dispose()
}

// Kind is what a plan is for.
type Kind uint8

const (
	Deploy Kind = iota
	Rollback
	Destroy
)

type phase uint8

const (
	planning phase = iota
	planFailed
	ready    // the plan is on screen and nothing has changed
	applying // the only phase the user cannot leave without stopping it
	applied
	pending // the changes are made and wait for something else before they run
	stopped
	failed
)

// maxEvents bounds the progress kept: a rollout that waits for an hour reports far more than anyone reads.
const maxEvents = 200

// review is a plan on its way from being made to being applied.
type review struct {
	m       *Model
	cx      *core.Scope // ends with the review, and cancels what it started
	kind    Kind
	release deployer.Release   // what a rollback goes back to
	cancel  context.CancelFunc // ends the plan being made or applied; see stop

	phase    *core.Signal[phase]
	stopping *core.Signal[bool] // the user stopped the apply and it has not returned yet
	unknown  *core.Signal[bool] // the apply was already running and has not said yet how far it is
	// made and err are set before the phase that shows them.
	made   *deployer.Plan
	err    error
	seen   string // the image that ran when made was first shown, if the host does not say which image it deploys
	adopt  bool   // the plan takes over an app that something else created
	done   *core.Signal[[]bool]
	events *core.Signal[[]deployer.Event]
	typed  *core.Signal[string] // the app's name, typed to allow a destroy
}

func (r *review) dispose() {
	if r != nil {
		r.cx.Dispose()
	}
}

// context is one that ends with the review. The scope running now may be a button's, which goes as soon as the phase changes.
func (r *review) context() (ctx context.Context) {
	r.cx.Run(func() { ctx = r.cx.Context() })
	return ctx
}

// make asks the target for the plan.
func (r *review) make(ctx context.Context, adopt bool) (*deployer.Plan, error) {
	switch {
	case adopt:
		target, err := r.m.TakeOver(ctx)
		if err != nil {
			return nil, err
		}
		return target.Plan(ctx, r.m.app)
	case r.kind == Rollback:
		return r.m.target.PlanRollback(ctx, r.m.app.Name, r.release.ID)
	case r.kind == Destroy:
		return r.m.target.PlanDestroy(ctx, r.m.app.Name)
	default:
		return r.m.target.Plan(ctx, r.m.app)
	}
}

// plan asks the target for the changes. It never takes an app over, not even after a plan that did: that is asked for each time.
func (r *review) plan() { r.ask(false) }

// takeOver asks for the changes of a deploy that takes over the app.
func (r *review) takeOver() { r.ask(true) }

// adoptable reports whether the plan failed only because something else created the app, and the host lets the user take it over.
func (r *review) adoptable() bool {
	return r.kind == Deploy && r.m.TakeOver != nil && errors.Is(r.err, deployer.ErrAdoptable)
}

func (r *review) ask(adopt bool) {
	r.made, r.err, r.seen, r.adopt = nil, nil, "", adopt
	r.typed.Set("")
	r.unknown.Set(false)
	r.done.Set(nil)
	r.events.Set(nil)
	r.phase.Set(planning)
	ctx, cancel := context.WithCancel(r.context())
	r.cancel = cancel
	r.m.start(func() {
		p, err := r.make(ctx, adopt)
		cancel()
		r.cx.Post(func() {
			if err != nil {
				r.err = err
				r.phase.Set(planFailed)
				return
			}
			r.made = p
			// Only the ID is known of a release that Resume named.
			releases, _ := r.m.releases.Get()
			if i := slices.IndexFunc(releases, func(l deployer.Release) bool { return l.ID == r.release.ID }); i >= 0 {
				r.release = releases[i]
			}
			r.done.Set(make([]bool, len(p.Changes)))
			r.phase.Set(ready)
		})
	})
}

// allowed reports whether the user has confirmed enough to apply; the caller follows it.
func (r *review) allowed() bool { return r.kind != Destroy || r.typed.Get() == r.m.app.Name }

// apply makes the changes on screen.
func (r *review) apply() {
	if r.phase.GetUntracked() == ready && core.Untracked(r.cx, r.allowed) {
		r.run()
	}
}

// run applies the plan.
func (r *review) run() {
	ctx, cancel := context.WithCancel(r.context())
	r.cancel = cancel
	r.stopping.Set(false)
	r.phase.Set(applying)
	plan := r.made
	r.m.start(func() {
		err := plan.Apply(ctx, func(e deployer.Event) { r.cx.Post(func() { r.progress(e) }) })
		wasStopped := ctx.Err() != nil
		cancel()
		r.cx.Post(func() { r.finish(err, wasStopped) })
	})
}

// stop ends the apply. A call to a platform out of reach can take a while to return, so the button says meanwhile that it was heard.
func (r *review) stop() {
	r.stopping.Set(true)
	r.cancel()
}

func (r *review) progress(e deployer.Event) {
	// Changes are made in order, but may be undone in another one. An event of no change can come at any time, such as while the image is pulled.
	if r.unknown.GetUntracked() && !e.Undone && e.Change >= 0 && e.Change < len(r.made.Changes) {
		r.madeBefore(e.Change)
	}
	if done := r.done.GetUntracked(); (e.Done || e.Undone) && e.Change >= 0 && e.Change < len(done) {
		done = slices.Clone(done)
		done[e.Change] = !e.Undone
		r.done.Set(done)
	}
	if e.Message = printable.Text(r.m.hidden.String(e.Message), "\t"); e.Message != "" {
		events := r.events.GetUntracked()
		if len(events) >= maxEvents {
			drop := len(events) - maxEvents + 1
			copy(events, events[drop:])
			clear(events[maxEvents:])
			events = events[:maxEvents]
			events[maxEvents-1] = e
		} else {
			events = append(events, e)
		}
		r.events.Set(events)
	}
}

// madeBefore marks the changes before change i as done, which an apply that was already running did not say itself.
func (r *review) madeBefore(i int) {
	done := make([]bool, len(r.made.Changes))
	for j := range done {
		done[j] = j < i
	}
	r.done.Set(done)
	r.unknown.Set(false)
}

// finish takes the outcome. A platform's client may word a cancelled call in its own way, so whether the user stopped it comes from the context and not from the error.
func (r *review) finish(err error, wasStopped bool) {
	r.err = err
	switch {
	case err == nil:
		if r.unknown.GetUntracked() {
			r.madeBefore(len(r.made.Changes))
		}
		r.phase.Set(applied)
	case errors.Is(err, deployer.ErrPending):
		r.phase.Set(pending)
	case wasStopped:
		r.phase.Set(stopped)
	default:
		r.phase.Set(failed)
	}
	r.m.Refresh()
}

// notRunning reports whether what the plan is for does not run yet although nothing is left to change. The target says so when it makes the plan, and the image that runs tells when it arrives; alone it is no sign, as a platform may pin a tag to its digest. The caller follows it.
func (r *review) notRunning() bool {
	want := r.m.app.Image
	switch r.kind {
	case Rollback:
		want = r.release.Image
	case Destroy:
		return false
	}
	s, _ := r.m.status.Get()
	if !r.made.NotRunning || s.Image == "" {
		return false
	}
	if want == "" {
		// The host leaves the image to its target, so any other one than now is the one that arrives.
		r.seen = cmp.Or(r.seen, s.Image)
		return sameImage(s.Image, r.seen)
	}
	return !sameImage(s.Image, want)
}

// sameImage reports whether a and b name one image, as acme/web:1 and docker.io/acme/web:1 do.
func sameImage(a, b string) bool {
	if a == b {
		return true
	}
	x, errA := reference.ParseDockerRef(a)
	y, errB := reference.ParseDockerRef(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return x.String() == y.String()
}

// step is the change being made: the first one not done, or len(Changes) while waiting for health. The caller follows it.
func (r *review) step() int {
	done := r.done.Get()
	if i := slices.Index(done, false); i >= 0 {
		return i
	}
	return len(done)
}
