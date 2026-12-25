package argocd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
)

const (
	poll = 2 * time.Second
	// grace is how long something has to be wrong before it counts. One crash or one state between two others often passes.
	grace = 15 * time.Second
	// broken is how long Argo CD may be unable to compare, or busy with another sync that does not move.
	broken = time.Minute
	// limit is how long to wait without any progress.
	limit = 10 * time.Minute
	// tries is how many attempts to sync count as progress: the one before ours, ours, and the five retries Argo CD makes by default. With unlimited retries they never end.
	tries = 7

	pushes = 5
)

func (j *job) apply(ctx context.Context, emit func(deployer.Event)) error {
	err := j.run(ctx, func(e deployer.Event) {
		e.Message = j.text(e.Message)
		emit(e)
	})
	return j.error(err)
}

func (j *job) run(ctx context.Context, emit func(deployer.Event)) error {
	if j.waiting != "" {
		return fmt.Errorf("pull request %s waits to be merged: %w", j.waiting, deployer.ErrPending)
	}
	a, err := j.current(ctx)
	if err != nil {
		return err
	}
	w := &wait{job: j, emit: func(s string) { emit(deployer.Event{Change: -1, Message: s}) }, began: a, mayAsk: true, named: map[string]verdict{}}
	drop := func() {
		if w.repo == nil {
			return
		}
		if left := w.repo.close(); left != nil {
			w.emit(fmt.Sprintf("the clone of the repository could not be deleted: %v", left))
		}
		w.repo = nil
	}
	defer drop()
	before, err := w.read(ctx)
	if err != nil {
		return err
	}
	if len(j.fields) > 0 {
		if w.repo, err = openRepo(ctx, j.t.address.String(), a.Spec.Source.TargetRevision); err != nil {
			return err
		}
		if w.commit, err = j.write(ctx, w.repo, emit); err != nil {
			return err
		}
		// The wait can take minutes, and a program that is killed in it would leave the clone behind.
		drop()
	}
	w.ill = w.wasIll(ctx, before, w.commit != "")
	return w.healthy(ctx)
}

// current reads the Application again and makes sure that it is still the one of the plan.
func (j *job) current(ctx context.Context) (*application, error) {
	a, err := j.t.load(ctx, j.app)
	if err != nil {
		return nil, err
	}
	switch {
	case a == nil || a.Metadata.DeletionTimestamp != nil:
		return nil, fmt.Errorf("%s was deleted: %w", j.before, deployer.ErrStale)
	case a.Metadata.UID != j.before.Metadata.UID:
		return nil, fmt.Errorf("%s was deleted and made again: %w", a, deployer.ErrStale)
	case !reflect.DeepEqual(a.Source, j.before.Source) || len(a.Spec.Sources) > 0 || a.Spec.SourceHydrator != nil:
		return nil, fmt.Errorf("the source of %s was changed: %w", a, deployer.ErrStale)
	}
	return a, nil
}

// write puts the change on the branch and returns the commit. It returns "" if somebody else has made the same change.
func (j *job) write(ctx context.Context, r *repo, emit func(deployer.Event)) (string, error) {
	changed := map[string]bool{}
	for _, f := range j.fields {
		changed[f.file] = true
	}
	made := len(changed) + 1 // the files and the commit
	done := func(n int, message string) {
		for i := range n {
			emit(deployer.Event{Change: i, Done: true, Message: message})
			message = ""
		}
	}
	if r.branch() != j.base {
		return "", fmt.Errorf("the default branch is %s now and was %s: %w", r.branch(), j.base, deployer.ErrStale)
	}
	var refused error
	for round := 1; ; round++ {
		tip, err := r.tip(ctx)
		if err != nil {
			return "", errors.Join(refused, err)
		}
		t, err := r.at(ctx, tip)
		if err != nil {
			return "", err
		}
		e, err := edit(ctx, t, j.from, j.set, j.image)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if lost(err) {
			return "", err
		}
		if err != nil {
			return "", fmt.Errorf("%s has changed at commit %s: %w: %w", r.branch(), short(tip), err, deployer.ErrStale)
		}
		j.set = e.set
		if len(e.files) == 0 {
			if refused != nil { // our push arrived after all, or somebody made the same change
				done(made, fmt.Sprintf("%s names %s, by this commit or by somebody else's", r.branch(), j.image))
			} else {
				emit(deployer.Event{Change: -1, Message: fmt.Sprintf("%s names %s already, by another commit", r.branch(), j.image)})
			}
			return "", nil
		}
		if !slices.Equal(e.fields, j.fields) {
			return "", fmt.Errorf("somebody changed the same image on %s, seen at commit %s: %w", r.branch(), short(tip), deployer.ErrStale)
		}
		if _, err := j.followed(ctx, t, e); err != nil {
			return "", err
		}
		body := fmt.Sprintf("Image: %s, before %s\nMade with nsgo-deployer for the Argo CD application %s/%s.", j.image, j.live, j.before.Metadata.Namespace, j.before.Metadata.Name)
		commit, err := r.commit(ctx, tip, e.files, j.title+"\n\n"+body)
		if err != nil {
			return "", err
		}
		if j.branch != "" {
			p, err := r.openPull(ctx, commit, j.branch, j.title, body)
			if err != nil {
				return "", err
			}
			if p.made {
				made++
			}
			done(made, p.text)
			return "", fmt.Errorf("%s: %w", p.text, deployer.ErrPending)
		}
		err = r.push(ctx, commit, r.branch())
		if err == nil {
			done(made, fmt.Sprintf("commit %s is on %s", short(commit), r.branch()))
			return commit, nil
		}
		if _, ok := errors.AsType[*unknownPush](err); ok || ctx.Err() != nil {
			return "", err
		}
		now, lookErr := r.tip(ctx)
		if lookErr != nil || now == tip || round == pushes {
			return "", err
		}
		// Somebody else was faster.
		refused = err
		if err := j.t.clock.sleep(ctx, time.Duration(round)*(200*time.Millisecond+rand.N(800*time.Millisecond))); err != nil {
			return "", err
		}
	}
}

// wait follows a change until it runs.
//
// What Argo CD does, from controller/appcontroller.go v3.4.4: a comparison and the removal of the refresh annotation are one write, and if it starts a sync by itself, .operation is set before that. A sync stays at its commit, and no other starts before it ends. When a sync has failed, only a newer commit is tried.
type wait struct {
	*job
	emit   func(string)
	repo   *repo        // nil until Git has to explain something
	commit string       // ours, or empty
	began  *application // before the commit
	ill    bool         // the app was not healthy before the change, so its health says nothing about it

	mayAsk  bool   // set the refresh annotation
	asked   bool   // and have no answer yet
	at      string // reconciledAt when we asked, for when we may not
	askedAt time.Time
	looks   int // comparisons that ended after we asked for them

	state string // what holds sees
	since time.Time
	look  int

	trouble map[types.UID]time.Time // since when a pod or a Deployment is in trouble
	moved   time.Time               // when progress was last seen
	seen    map[string]bool         // what watch has seen
	attempt string                  // the last attempt to sync
	tried   int                     // how many of them there were
	there   bool                    // the image is in the cluster, so a later sync is not about it
	said    string
	named   map[string]verdict
}

type verdict int

const (
	unknown verdict = iota
	yes
	no
)

// followedNow is one Deployment and what it does.
type followedNow struct {
	resource
	d    *appsv1.Deployment // nil if it is not there
	runs bool               // the wanted image is in its template
	done bool
	note string
}

func (w *wait) healthy(ctx context.Context) error {
	w.trouble, w.seen = map[types.UID]time.Time{}, map[string]bool{}
	w.moved = w.t.clock.now()
	if err := w.ask(ctx, w.began); err != nil {
		return err
	}
	for {
		note, done, err := w.step(ctx)
		if err != nil {
			return err
		}
		if note != w.said {
			w.said = note
			w.emit(note)
		}
		if done {
			return nil
		}
		if err := w.t.clock.sleep(ctx, poll); err != nil {
			return err
		}
	}
}

// ask makes Argo CD look at Git, or remembers when it did so last if that is not allowed.
func (w *wait) ask(ctx context.Context, a *application) error {
	if w.asked {
		return nil
	}
	if w.mayAsk {
		err := w.t.ask(ctx, w.app)
		var refused apierrors.APIStatus
		if errors.As(err, &refused) {
			w.mayAsk = false
			w.emit(fmt.Sprintf("Argo CD cannot be asked to look at Git now, so this waits until it does by itself, every few minutes: %v", err))
		} else if err != nil {
			return fmt.Errorf("asking Argo CD to look at Git: %w", err)
		}
	}
	w.asked, w.at, w.askedAt = true, a.Status.ReconciledAt, w.t.clock.now()
	return nil
}

// holds reports whether a state has lasted for d, and longer than a comparison that began after it. So nothing is decided by an answer from before the commit, or by a moment between two states.
func (w *wait) holds(ctx context.Context, a *application, state string, d time.Duration) (bool, error) {
	if w.state != state {
		w.state, w.since, w.look = state, w.t.clock.now(), w.looks
		return false, w.ask(ctx, a)
	}
	return w.looks > w.look && w.t.clock.now().Sub(w.since) >= d, nil
}

// step looks once. The order of the cases is what makes them true: each one relies on the ones before it not to apply.
func (w *wait) step(ctx context.Context) (note string, finished bool, err error) {
	a, err := w.current(ctx)
	if err != nil {
		return "", false, err
	}
	all, err := w.read(ctx)
	if err != nil {
		return "", false, err
	}

	last := a.Status.OperationState
	busy := a.Operation != nil
	live, synced, complete := true, a.Status.Sync.Status != "Unknown", true
	for _, f := range all {
		live = live && f.runs
		complete = complete && f.done
		synced = synced && a.status(f.resource) == "Synced"
	}
	if _, waiting := a.Metadata.Annotations[refreshAnnotation]; w.asked && (w.mayAsk && !waiting || !w.mayAsk && a.Status.ReconciledAt != w.at) {
		w.asked = false
		if since := w.askedAt; a.Status.Sync.Status != "Unknown" && !(live && synced) && w.names(ctx, a.Status.Sync.Revision) == no {
			// A comparison with the commit before ours: one that had begun already, or that knew the branch from Argo CD's cache of three minutes.
			if err := w.replaced(ctx); err != nil {
				return "", false, err
			}
			if err := w.ask(ctx, a); err != nil {
				return "", false, err
			}
			w.askedAt = since
		} else {
			w.looks++
		}
	}
	fresh := w.looks > 0
	w.there = w.there || fresh && live && !busy
	w.watch(a, all, fresh)
	idle := w.t.clock.now().Sub(w.moved)
	health := a.Status.Health.Status
	well := health == "Healthy" || w.ill

	// This comes before success, so that a failed hook after the rollout is one, also when the command runs again.
	if !busy && last.failed() && (last.StartedAt != w.began.Status.OperationState.StartedAt || w.commit == "" && fresh) && w.names(ctx, a.syncing()) == yes {
		return "", false, w.syncFailed(ctx, a, live, complete)
	}
	if fresh && !busy && live && synced && complete && well {
		return w.success(a, all), true, nil
	}
	if fresh {
		if err := w.podsFail(ctx, a, all); err != nil {
			return "", false, err
		}
	}

	if w.asked && w.t.clock.now().Sub(w.askedAt) >= limit {
		return "", false, w.noAnswer(a, live)
	}

	const again = "never in sync"
	state := ""
	switch {
	case !fresh:
		note = "waiting for Argo CD to look at " + w.what()

	case busy:
		note = w.syncing(ctx, a)
		if live && complete && w.state == again {
			state = again // a sync that repairs what differs does not start the time anew
		}
		if a.blocked() && idle >= broken && (!live || complete) {
			then := ""
			if w.names(ctx, a.syncing()) == no {
				then = ", and Argo CD looks at this change after that"
			}
			return "", false, cmp.Or(w.replaced(ctx), fmt.Errorf("%s; it goes on by itself when the window opens%s: %w", note, then, deployer.ErrPending))
		}
		if idle >= broken && w.names(ctx, a.syncing()) == no {
			return "", false, cmp.Or(w.replaced(ctx), fmt.Errorf("%s and looks at this change when that ends; terminate that sync in Argo CD to go on now: %w", note, deployer.ErrPending))
		}

	case live && !complete:
		// Argo CD has done its part, so what it sees meanwhile does not matter. The pods decide.
		for _, f := range all {
			if !f.done {
				note = f.String() + ": " + f.note
				break
			}
		}

	case w.condition(a) != nil:
		c := w.condition(a)
		state = "condition"
		note = "Argo CD: " + c.Type + ": " + w.message(ctx, c.Message)
		if over, err := w.holds(ctx, a, state, broken); err != nil || over {
			return "", false, cmp.Or(err, w.replaced(ctx), fmt.Errorf("%w: Argo CD cannot deploy it: %s: %s. %s; Argo CD looks again by itself every few minutes", deployer.ErrUnhealthy, c.Type, w.message(ctx, c.Message), w.stays()))
		}

	case !synced && live && last.Phase == "Succeeded" && w.names(ctx, a.syncing()) == yes:
		// Something in the cluster changes the Deployment after every sync. The release runs all the same.
		state = again
		note = fmt.Sprintf("Argo CD has applied commit %s and still sees a difference", short(a.syncing()))
		over, err := w.holds(ctx, a, state, grace)
		switch {
		case err != nil:
			return "", false, err
		case over && well:
			return w.success(a, all) + "; Argo CD still sees a difference to Git that is not the image", true, nil
		case over && health == "Degraded":
			return "", false, w.degraded(a)
		}

	case !synced:
		state = "not synced"
		note = "waiting for Argo CD to start a sync"
		if over, err := w.holds(ctx, a, state, grace); err != nil || over {
			return "", false, cmp.Or(err, w.replaced(ctx), w.notSynced(ctx, a, all))
		}

	case !live:
		state = "another image"
		note = fmt.Sprintf("Argo CD sees no difference to Git, but %s", w.running(all))
		if over, err := w.holds(ctx, a, state, grace); err != nil || over {
			return "", false, cmp.Or(err, w.replaced(ctx), fmt.Errorf("%w: Argo CD sees no difference to Git, but %s: something else decides the image. %s", deployer.ErrUnhealthy, w.running(all), w.stays()))
		}

	default:
		note = fmt.Sprintf("%s: rolled out; waiting for %s, which is %s", names(w.follow), a, cmp.Or(health, "without a health status"))
		if health == "Degraded" {
			state = "degraded"
			if over, err := w.holds(ctx, a, state, grace); err != nil || over {
				return "", false, cmp.Or(err, w.degraded(a))
			}
		}
	}
	if state == "" {
		w.state = ""
	}
	if fresh {
		if err := w.stuck(ctx, a, all, idle, note); err != nil {
			return "", false, err
		}
	}
	return note, false, nil
}

// what is what Argo CD has to look at.
func (w *wait) what() string {
	if w.commit == "" {
		return "Git"
	}
	return "commit " + short(w.commit)
}

func (w *wait) noAnswer(a *application, live bool) error {
	then := fmt.Sprintf("it deploys %s as soon as it runs again. Take the change back in Git if you do not want that", w.image)
	switch {
	case live:
		then = fmt.Sprintf("%s has the image, but whether Argo CD agrees is not known", names(w.follow))
	case !a.automated():
		then = fmt.Sprintf("automated sync is off for %s, so sync it in Argo CD when it runs again", a)
	}
	return fmt.Errorf("Argo CD has not looked at %s for %v; %s: %w", w.what(), limit, then, deployer.ErrPending)
}

// wasIll reports whether the app was unhealthy before the change, going by what w.began and all said when this wait began. before says that the change was not made yet. If it was, that is known only as long as Argo CD has not begun with it.
func (w *wait) wasIll(ctx context.Context, all []followedNow, before bool) bool {
	health := w.began.Status.Health.Status
	if health == "Healthy" {
		return false
	}
	begun, complete := false, true
	for _, f := range all {
		begun = begun || f.runs
		complete = complete && f.done
	}
	if !before && (begun || w.names(ctx, w.began.syncing()) != no) {
		return false
	}
	return health != "Progressing" || complete // else it may be the rollout before that goes on
}

func (w *wait) success(a *application, all []followedNow) string {
	var text []string
	for _, f := range all {
		text = append(text, f.String()+": "+f.note)
	}
	if h := a.Status.Health.Status; h != "Healthy" {
		text = append(text, fmt.Sprintf("%s is not Healthy, and was not before: %s", a, cmp.Or(h, "no status")))
	}
	return strings.Join(text, "; ")
}

// read looks at the Deployments that change.
func (w *wait) read(ctx context.Context) ([]followedNow, error) {
	var all []followedNow
	for i, r := range w.follow {
		d, err := w.t.deployment(ctx, r)
		if err != nil {
			return nil, err
		}
		f := followedNow{resource: r, d: d, note: "it is not in the cluster"}
		if d != nil {
			f.done, f.note = kube.Progress(d)
			spec := d.Spec.Template.Spec
			if main, err := kube.MainContainer(d.Spec.Template, d.Name); i == 0 && err == nil {
				f.runs = sameImage(spec.Containers[main].Image, w.image)
			} else {
				f.runs = slices.ContainsFunc(slices.Concat(spec.InitContainers, spec.Containers), func(c corev1.Container) bool { return sameImage(c.Image, w.image) })
			}
		}
		all = append(all, f)
	}
	return all, nil
}

// watch notes whether anything moved. Only what was not there before counts, or two things that undo each other would keep the wait alive for ever. The commit Argo CD compared with and the time of it do not count: others commit to the same branch all the time.
func (w *wait) watch(a *application, all []followedNow, fresh bool) {
	var b strings.Builder
	fmt.Fprint(&b, fresh, a.Status.Health.Status)
	if s := a.Status.OperationState; !w.there {
		if attempt := fmt.Sprint(s.StartedAt, " ", s.RetryCount); s.StartedAt != "" && attempt != w.attempt {
			w.attempt = attempt
			w.tried++
		}
		fmt.Fprintln(&b, s.Phase, min(w.tried, tries))
		for _, r := range s.SyncResult.Resources {
			fmt.Fprintln(&b, r.Kind, r.Status, r.HookPhase, r.SyncPhase) // no name, because a hook can get a new one each time
		}
	}
	for _, f := range all {
		fmt.Fprintln(&b, f.String(), a.status(f.resource), f.runs)
		if f.d != nil {
			s := f.d.Status
			fmt.Fprintln(&b, kube.Observed(f.d), s.Replicas, s.UpdatedReplicas, s.ReadyReplicas, s.AvailableReplicas)
		}
	}
	if !w.seen[b.String()] {
		w.seen[b.String()], w.moved = true, w.t.clock.now()
	}
}

// condition returns why Argo CD cannot deploy, or nil. An old error of a sync stays while a sync window is closed, so it counts only if it is new.
func (w *wait) condition(a *application) *condition {
	for i, c := range a.Status.Conditions {
		if c.bad() && (c.Type != "SyncError" || !slices.Contains(w.began.Status.Conditions, c)) {
			return &a.Status.Conditions[i]
		}
	}
	return nil
}

// git opens the repository if it is not open yet.
func (w *wait) git(ctx context.Context) (*repo, error) {
	if w.repo == nil {
		r, err := openRepo(ctx, w.t.address.String(), w.began.Spec.Source.TargetRevision)
		if err != nil {
			return nil, err
		}
		w.repo = r
	}
	return w.repo, nil
}

// names reports whether a commit gives the app the wanted image.
func (w *wait) names(ctx context.Context, commit string) verdict {
	if commit != "" && commit == w.commit {
		return yes
	}
	if !fullSHA.MatchString(commit) {
		return unknown
	}
	if v, ok := w.named[commit]; ok {
		return v
	}
	if image, err := w.imageAt(ctx, commit); err != nil {
		w.named[commit] = unknown
	} else if sameImage(image, w.image) {
		w.named[commit] = yes
	} else {
		w.named[commit] = no
	}
	return w.named[commit]
}

// imageAt returns the image that a commit names, another one than the wanted one if there are several.
func (w *wait) imageAt(ctx context.Context, commit string) (string, error) {
	r, err := w.git(ctx)
	if err != nil {
		return "", err
	}
	t, err := r.at(ctx, commit)
	if err != nil {
		return "", err
	}
	rs, err := find(ctx, t, w.from)
	if err != nil {
		return "", err
	}
	found := ""
	for _, r := range rs {
		if slices.Contains(w.set, r.id) && (found == "" || !sameImage(r.image(), w.image)) {
			found = r.image()
		}
	}
	return cmp.Or(found, "no image for this app"), nil
}

// replaced returns an error if the branch names another image by now.
func (w *wait) replaced(ctx context.Context) error {
	r, err := w.git(ctx)
	if err != nil {
		return nil // then what the cluster says has to do
	}
	tip, err := r.tip(ctx)
	if err != nil {
		return nil
	}
	image, err := w.imageAt(ctx, tip)
	if err != nil || sameImage(image, w.image) {
		return nil
	}
	after := "the plan was made"
	if w.commit != "" {
		after = w.what()
	}
	return fmt.Errorf("%s now names %s, seen at commit %s; somebody changed it after %s: %w", r.branch(), image, short(tip), after, deployer.ErrStale)
}

// stays says what is left behind when a deploy did not work out.
func (w *wait) stays() string {
	if w.commit == "" {
		return "Git still names " + w.image
	}
	return "Commit " + short(w.commit) + " stays in Git"
}

// next says what a person can do about a release that does not work.
func (w *wait) next(a *application) string {
	text := w.stays() + ". Roll back or deploy a fix"
	if a.Operation != nil {
		text += "; Argo CD starts that only when its present sync ends, so terminate that one in Argo CD if it does not end"
	}
	return text
}

func (w *wait) syncFailed(ctx context.Context, a *application, live, complete bool) error {
	s := a.Status.OperationState
	text := w.message(ctx, s.Message)
	n := 0
	for _, r := range s.SyncResult.Resources {
		if r.Status != "SyncFailed" && r.HookPhase != "Failed" && r.HookPhase != "Error" || r.Message == "" {
			continue
		}
		if n++; n <= 5 {
			text += fmt.Sprintf("\n%s/%s: %s", r.Kind, r.Name, w.message(ctx, r.Message))
		}
	}
	if live {
		where := "runs in"
		if !complete {
			where = "is already in"
		}
		return fmt.Errorf("%w: %s %s %s, but the sync of commit %s failed: %s\n%s. Sync %s again in Argo CD, roll back or deploy a fix", deployer.ErrUnhealthy, w.image, where, names(w.follow), short(a.syncing()), text, w.stays(), a)
	}
	after := w.stays()
	if a.automated() {
		after += ", and Argo CD tries again with the next commit to the branch"
	}
	return fmt.Errorf("%w: Argo CD could not apply commit %s: %s\n%s. Roll back or deploy a fix", deployer.ErrUnhealthy, short(a.syncing()), text, after)
}

// running says which image runs instead of the wanted one.
func (w *wait) running(all []followedNow) string {
	for _, f := range all {
		if f.runs {
			continue
		}
		if f.d == nil {
			return f.String() + " is not in the cluster"
		}
		if i, err := kube.MainContainer(f.d.Spec.Template, f.d.Name); err == nil {
			return f.String() + " runs " + f.d.Spec.Template.Spec.Containers[i].Image
		}
		return f.String() + " does not run " + w.image
	}
	return ""
}

// notSynced is for when Argo CD has seen the change and does nothing.
func (w *wait) notSynced(ctx context.Context, a *application, all []followedNow) error {
	last := a.Status.OperationState
	for _, f := range all {
		if a.status(f.resource) == "" {
			return fmt.Errorf("%s does not have %s any more: %w", a, f, deployer.ErrStale)
		}
	}
	if last.Phase == "Succeeded" && w.names(ctx, a.syncing()) == yes {
		for _, f := range all {
			if !f.runs {
				return fmt.Errorf("%w: Argo CD has applied commit %s, but %s: something else decides the image. %s", deployer.ErrUnhealthy, short(a.syncing()), w.running(all), w.stays())
			}
		}
	}
	why := "Argo CD has seen the change and did not start a sync; look at " + a.String() + " in Argo CD"
	if !a.automated() {
		why = "automated sync is off for " + a.String() + "; sync it in Argo CD"
	} else if windows, _, _, err := w.t.project(ctx, a); err != nil {
		return err
	} else if windows {
		why = fmt.Sprintf("Argo CD does not sync %s now, and project %s has sync windows", a, cmp.Or(a.Spec.Project, "default"))
	}
	if last.failed() {
		why += fmt.Sprintf("; its last sync, of commit %s, has failed: %s", short(a.syncing()), w.message(ctx, last.Message))
	}
	return fmt.Errorf("%s: %w", why, deployer.ErrPending)
}

func (w *wait) degraded(a *application) error {
	before := ""
	if h := w.began.Status.Health.Status; h != "Healthy" {
		before = fmt.Sprintf("It was %s at the start already; whether that comes from this change is not known. ", cmp.Or(h, "without a health status"))
	}
	return fmt.Errorf("%w: %s rolled out, but %s is %s; look at its other resources in Argo CD. %s%s", deployer.ErrUnhealthy, names(w.follow), a, cmp.Or(a.Status.Health.Status, "without a health status"), before, w.stays())
}

// stuck ends the wait when nothing has moved for too long.
func (w *wait) stuck(ctx context.Context, a *application, all []followedNow, idle time.Duration, note string) error {
	most := limit
	complete := true
	for _, f := range all {
		complete = complete && f.done && f.runs
		if f.d != nil {
			most = max(most, kube.Patience(f.d, grace, limit))
		}
	}
	if idle < most {
		return nil
	}
	if a.Operation == nil && complete && a.Status.Health.Status != "Healthy" {
		return w.degraded(a)
	}
	return fmt.Errorf("%w: no progress for %v: %s. %s", deployer.ErrUnhealthy, most, note, w.next(a))
}

// podsFail returns an error if a Deployment that has the image cannot run it. Pods of the release before do not count.
func (w *wait) podsFail(ctx context.Context, a *application, all []followedNow) error {
	overdue := func(id types.UID) bool {
		if w.trouble[id].IsZero() {
			w.trouble[id] = w.t.clock.now()
		}
		return w.t.clock.now().Sub(w.trouble[id]) >= grace
	}
	for i := range all {
		f := &all[i]
		if f.d == nil || !f.runs || f.done {
			continue
		}
		if f.d.Spec.Paused {
			return fmt.Errorf("%w: %s is paused, so Kubernetes does not roll it out. %s", deployer.ErrUnhealthy, f, w.stays())
		}
		if c := kube.Condition(f.d, appsv1.DeploymentReplicaFailure); c.Status == corev1.ConditionTrue {
			f.note = c.Reason + ": " + w.message(ctx, c.Message)
			if overdue(f.d.UID) {
				return w.unhealthy(ctx, a, f, nil)
			}
		}
		sets, err := ofDeployment[appsv1.ReplicaSet](ctx, w.t, replicaSets, f.d)
		if err != nil {
			return err
		}
		set := kube.Current(f.d, sets)
		if set == nil {
			continue
		}
		pods, err := ofDeployment[corev1.Pod](ctx, w.t, pods, f.d)
		if err != nil {
			return err
		}
		late := kube.Condition(f.d, appsv1.DeploymentProgressing)
		var waiting *corev1.Pod
		for i := range pods {
			p := &pods[i]
			if !metav1.IsControlledBy(p, set) || p.DeletionTimestamp != nil {
				continue
			}
			if waiting == nil && !kube.Ready(p) {
				waiting = p
			}
			tr := kube.Diagnose(p)
			if tr.Text == "" {
				continue
			}
			f.note = w.message(ctx, tr.Text)
			if tr.Failing && (overdue(p.UID) || tr.Final) {
				return w.unhealthy(ctx, a, f, p)
			}
		}
		if late.Reason == "ProgressDeadlineExceeded" {
			f.note = strings.TrimPrefix(f.note+"\n", "\n") + late.Reason + ": " + w.message(ctx, late.Message)
			return w.unhealthy(ctx, a, f, waiting)
		}
	}
	return nil
}

func (w *wait) unhealthy(ctx context.Context, a *application, f *followedNow, p *corev1.Pod) error {
	more := ""
	if p != nil {
		more = w.t.evidence(ctx, f.resource, p)
	}
	return fmt.Errorf("%w: %s: %s%s\n%s", deployer.ErrUnhealthy, f, f.note, more, w.next(a))
}
