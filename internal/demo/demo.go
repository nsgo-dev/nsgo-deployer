// Package demo is a platform that exists only in memory. The example and the app's demo build deploy to it, so both can be tried without an account.
package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
)

// Target holds one app. An image whose name contains "broken" never becomes healthy, and a release command with that word in it fails.
type Target struct {
	mu       sync.Mutex
	step     time.Duration
	live     deployer.App
	state    deployer.State
	ready    int
	problems []string
	drift    map[string]bool // paths changed outside this library
	releases []deployer.Release
	migrated bool // a release command ran
	version  int  // changes with every write, so a plan can tell that it is out of date
	started  time.Time
	git      string // the image Git names, or "" for a platform without Git
	foreign  bool   // something else created what runs
}

var _ deployer.Target = (*Target)(nil)

// New is a platform on which live runs after some releases. Each step of an apply takes step.
func New(live deployer.App, step time.Duration) *Target {
	now := time.Now()
	repo, _, _ := strings.Cut(live.Image, ":")
	t := &Target{step: step, live: live, state: deployer.Running, ready: replicas(live), started: now}
	for i, r := range []struct {
		tag, id    string
		age        time.Duration
		healthy    bool
		noRollback string
	}{
		{"", "web-7c9f4d", 2 * time.Hour, true, ""},
		{"2.8.0", "web-6b51ae", 26 * time.Hour, false, ""},
		{"2.7.3", "web-59d0c2", 3 * 24 * time.Hour, true, ""},
		{"2.7.2", "web-48aa17", 9 * 24 * time.Hour, true, ""},
		{"2.6.0", "web-31f6e8", 41 * 24 * time.Hour, true, "the image is no longer in the registry"},
	} {
		image := live.Image
		if i > 0 {
			image = repo + ":" + r.tag
		}
		t.releases = append(t.releases, deployer.Release{ID: r.id, Image: image, Time: now.Add(-r.age), Current: i == 0, Healthy: r.healthy, NoRollback: r.noRollback})
	}
	return t
}

// Drift records that someone else changed the replica count to n.
func (t *Target) Drift(n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live.Replicas, t.ready = &n, n
	t.drift = map[string]bool{"spec.replicas": true}
	t.version++
}

// UseGit makes t run what Git names, as Argo CD does: a plan commits another image and changes nothing else, and nobody knows whether an earlier release was healthy. An image whose name contains "pending" is committed and does not run. The texts are those of package argocd.
func (t *Target) UseGit() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.git = t.live.Image
	for i := range t.releases {
		t.releases[i].Healthy = t.releases[i].Current
	}
	t.version++
}

// Foreign makes t refuse everything, as a platform does while something else than this library runs the app, until a plan of the target that Adopt returns is applied.
func (t *Target) Foreign() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.foreign = true
	t.version++
}

// owned fails while the app is foreign. The caller holds the lock.
func (t *Target) owned() error {
	if t.foreign {
		return fmt.Errorf("Deployment/%s: %w", t.live.Name, deployer.ErrAdoptable)
	}
	return nil
}

// Adopt returns t with the Adopt setting of the platforms on.
func (t *Target) Adopt() deployer.Target { return adopting{t} }

type adopting struct{ *Target }

func (t adopting) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	return t.planDeploy(ctx, app, true)
}

// SetStep changes how long each step takes from now on.
func (t *Target) SetStep(step time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.step = step
}

func replicas(a deployer.App) int {
	if a.Replicas == nil {
		return 1
	}
	return *a.Replicas
}

// wait is one step of work, which ends early with ctx.
func (t *Target) wait(ctx context.Context) error {
	t.mu.Lock()
	step := t.step
	t.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(step):
		return nil
	}
}

func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	return t.planDeploy(ctx, app, false)
}

func (t *Target) planDeploy(ctx context.Context, app deployer.App, adopt bool) (*deployer.Plan, error) {
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.owned(); err != nil && !adopt {
		return nil, err
	}
	if t.git != "" {
		return t.gitPlan(app.Image, "Deploy "+app.Name+" ", []string{"only the image is deployed here: env, port, healthPath, replicas of this app come from its manifests in Git"}), nil
	}
	if app.Replicas == nil {
		app.Replicas = t.live.Replicas
	}
	var warnings []string
	if t.foreign {
		warnings = append(warnings, "Deployment/"+app.Name+" was not created by this library and will be taken over")
	}
	if !strings.Contains(app.Image, "@sha256:") {
		warnings = append(warnings, "the image is a tag, which can move; a digest names one image for good")
	}
	return t.plan(app, warnings), nil
}

// plan is the difference between what is live and app. The caller holds the lock.
func (t *Target) plan(app deployer.App, warnings []string) *deployer.Plan {
	absent := t.state == deployer.Absent
	live := t.live
	if absent {
		live = deployer.App{}
	}
	var changes []deployer.Change
	add := func(resource string, native any, fields ...deployer.FieldChange) {
		if len(fields) == 0 {
			return
		}
		action := deployer.Update
		if absent {
			action = deployer.Create
		}
		raw, _ := json.Marshal(native) // maps of strings and numbers always marshal
		changes = append(changes, deployer.Change{Action: action, Resource: resource, Fields: fields, Native: raw})
	}

	var secrets []deployer.FieldChange
	names := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(app.Secrets)) {
		names[name] = "(hidden)"
		if _, set := app.Secrets[name].Reveal(); set {
			secrets = append(secrets, deployer.FieldChange{Path: name, New: "(hidden)"})
		}
	}
	add("Secret/"+app.Name, map[string]any{"kind": "Secret", "metadata": map[string]any{"name": app.Name}, "data": names}, secrets...)

	if live.Port != app.Port {
		add("Service/"+app.Name, map[string]any{"kind": "Service", "metadata": map[string]any{"name": app.Name}, "spec": map[string]any{"port": app.Port}},
			deployer.FieldChange{Path: "spec.port", Old: number(live.Port), New: number(app.Port)})
	}

	var fields []deployer.FieldChange
	field := func(path, before, after string) {
		if before != after {
			fields = append(fields, deployer.FieldChange{Path: path, Old: before, New: after, Drift: t.drift[path]})
		}
	}
	field("spec.image", live.Image, app.Image)
	before := ""
	if !absent {
		before = strconv.Itoa(replicas(live))
	}
	field("spec.replicas", before, strconv.Itoa(replicas(app)))
	field("spec.healthPath", live.HealthPath, app.HealthPath)
	env := maps.Clone(live.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, app.Env)
	for _, name := range slices.Sorted(maps.Keys(env)) {
		field("env."+name, shown(live.Env, name), shown(app.Env, name))
	}
	// Another number of replicas is not a new release.
	if len(app.ReleaseCommand) > 0 && slices.ContainsFunc(fields, func(f deployer.FieldChange) bool { return f.Path != "spec.replicas" }) {
		var args []deployer.FieldChange
		for i, arg := range app.ReleaseCommand {
			args = append(args, deployer.FieldChange{Path: fmt.Sprintf("command[%d]", i), New: diff.Shown(arg)})
		}
		raw, _ := json.Marshal(map[string]any{"kind": "Job", "metadata": map[string]any{"name": app.Name + "-release-command"}, "spec": map[string]any{"image": app.Image, "args": app.ReleaseCommand, "env": app.Env}}) // strings and maps of them always marshal
		changes = append(changes, deployer.Change{Action: deployer.Create, Resource: "Job/" + app.Name + "-release-command", Fields: args, Native: raw})
	}
	add("Deployment/"+app.Name, map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": app.Name}, "spec": map[string]any{
		"image": app.Image, "replicas": replicas(app), "healthPath": app.HealthPath, "env": app.Env}}, fields...)

	version := t.version
	return deployer.NewPlan(changes, warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		return t.apply(ctx, version, changes, app, emit)
	})
}

const demoRepository = "git@github.com:acme/deploy.git"

// gitPlan is the commit that makes Git name image. The caller holds the lock.
func (t *Target) gitPlan(image, title string, warnings []string) *deployer.Plan {
	app := t.live
	app.Image = image
	repo, tag, _ := strings.Cut(image, ":")
	_, before, _ := strings.Cut(t.git, ":")
	var changes []deployer.Change
	add := func(action deployer.Action, resource string, fields ...deployer.FieldChange) {
		type value struct {
			Path string `json:"path"`
			Old  string `json:"old,omitempty"`
			New  string `json:"new,omitempty"`
		}
		var values []value
		for _, f := range fields {
			values = append(values, value{f.Path, f.Old, f.New})
		}
		raw, _ := json.Marshal(struct {
			Repository string  `json:"repository"`
			Branch     string  `json:"branch"`
			Changes    []value `json:"changes"`
		}{demoRepository, "main", values}) // strings always marshal
		changes = append(changes, deployer.Change{Action: action, Resource: resource, Fields: fields, Native: raw})
	}
	switch {
	case t.git != image:
		add(deployer.Update, "File/apps/"+app.Name+"/kustomization.yaml", deployer.FieldChange{Path: "images[" + repo + "].newTag", Old: before, New: tag})
		add(deployer.Create, "Commit/main",
			deployer.FieldChange{Path: "repository", New: demoRepository},
			deployer.FieldChange{Path: "author", New: "Ann <ann@example.com>"},
			deployer.FieldChange{Path: "signed", New: "no"},
			deployer.FieldChange{Path: "message", New: title + tag})
		if strings.Contains(image, "pending") {
			warnings = append(warnings, "automated sync is off: after the commit, sync Application argocd/"+app.Name+" in Argo CD")
		}
	case t.live.Image != image:
		warnings = append(warnings, "Git already names "+image+"; the cluster still runs "+t.live.Image)
	}
	warnings = append(warnings, image+" is a tag, and a tag can move; use a digest to always get the same image")
	version := t.version
	p := deployer.NewPlan(changes, warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		return t.apply(ctx, version, changes, app, emit)
	})
	p.NotRunning = p.Empty() && t.live.Image != image
	return p
}

// shown is a variable as a change shows it, and "" if it is not set.
func shown(env map[string]string, name string) string {
	v, ok := env[name]
	if !ok {
		return ""
	}
	return diff.Shown(v)
}

func number(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func (t *Target) apply(ctx context.Context, version int, changes []deployer.Change, app deployer.App, emit func(deployer.Event)) error {
	t.mu.Lock()
	if t.version != version {
		t.mu.Unlock()
		return fmt.Errorf("Deployment/%s was changed by someone else: %w", app.Name, deployer.ErrStale)
	}
	git := t.git != ""
	t.foreign = false
	t.mu.Unlock()
	event := func(change int, done bool, message string) {
		emit(deployer.Event{Time: time.Now(), Change: change, Done: done, Message: message})
	}
	wanted, starts, progress := replicas(app), len(changes) > 0, "%d of %d replicas ready"
	if git {
		progress = "Deployment/" + app.Name + ": %d of %d replicas available"
		var err error
		if starts, err = t.commit(ctx, len(changes), app, event); err != nil {
			return err
		}
	} else {
		for i, c := range changes {
			event(i, false, "writing "+c.Resource)
			if err := t.wait(ctx); err != nil {
				return err
			}
			if strings.HasPrefix(c.Resource, "Job/") {
				if err := t.release(ctx, i, app, event); err != nil {
					return err
				}
				continue
			}
			event(i, true, c.Resource+" written")
		}
	}
	if starts {
		t.mu.Lock()
		t.version++
		t.live, t.state, t.ready, t.problems, t.drift = app, deployer.Updating, 0, nil, nil
		t.live.Secrets = map[string]deployer.Secret{}
		for name := range app.Secrets {
			t.live.Secrets[name] = deployer.Secret{}
		}
		for i := range t.releases {
			t.releases[i].Current = false
		}
		t.releases = slices.Insert(t.releases, 0, deployer.Release{ID: fmt.Sprintf("%s-%06x", app.Name, 0xa3c1f0+t.version), Image: app.Image, Time: time.Now(), Current: true})
		t.mu.Unlock()
	}
	broken := strings.Contains(app.Image, "broken")
	for n := range wanted {
		if err := t.wait(ctx); err != nil {
			return err
		}
		if broken {
			const reason = "container exited with code 1: listen tcp :8080: bind: permission denied"
			t.mu.Lock()
			t.state, t.problems = deployer.Failing, []string{reason}
			t.mu.Unlock()
			return fmt.Errorf("%s: %w", reason, deployer.ErrUnhealthy)
		}
		t.mu.Lock()
		t.ready = n + 1
		t.mu.Unlock()
		event(-1, false, fmt.Sprintf(progress, n+1, wanted))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state = deployer.Running; wanted == 0 {
		t.state = deployer.Idle
	}
	t.releases[0].Healthy = true
	return nil
}

// release runs the release command, which is change i.
func (t *Target) release(ctx context.Context, i int, app deployer.App, event func(change int, done bool, message string)) error {
	var out oneoff.Output
	lines, broken := []string{"connected to the database", "0041_order_notes: adding column orders.note", "0042_cart: creating table carts"}, strings.Contains(strings.Join(app.ReleaseCommand, " "), "broken")
	if broken {
		lines[2] = `0042_cart: relation "carts" already exists`
	}
	for _, line := range lines {
		event(i, false, out.Add(line))
		if err := t.wait(ctx); err != nil {
			return err
		}
	}
	if broken {
		return out.Failed(oneoff.Exited(1, ""))
	}
	t.mu.Lock()
	t.migrated = true
	t.mu.Unlock()
	event(i, true, "the release command has succeeded")
	return nil
}

// commit makes the changes, if there are any, and waits for Argo CD to take them up. starts is false if the image runs already.
func (t *Target) commit(ctx context.Context, changes int, app deployer.App, event func(change int, done bool, message string)) (starts bool, err error) {
	if changes > 0 {
		if err := t.wait(ctx); err != nil {
			return false, err
		}
		t.mu.Lock()
		t.git = app.Image
		t.version++
		t.mu.Unlock()
		// One push makes them all.
		message := "commit 3f9c2a7 is on main"
		for i := range changes {
			event(i, true, message)
			message = ""
		}
	}
	t.mu.Lock()
	starts = t.live.Image != app.Image
	t.mu.Unlock()
	if !starts {
		return false, nil
	}
	event(-1, false, "waiting for Argo CD to start a sync")
	if err := t.wait(ctx); err != nil {
		return false, err
	}
	if strings.Contains(app.Image, "pending") {
		return false, fmt.Errorf("automated sync is off for Application argocd/%s; sync it in Argo CD: %w", app.Name, deployer.ErrPending)
	}
	return true, nil
}

func (t *Target) PlanRollback(ctx context.Context, _, release string) (*deployer.Plan, error) {
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.owned(); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(t.releases, func(r deployer.Release) bool { return r.ID == release })
	if i < 0 || t.releases[i].NoRollback != "" {
		return nil, fmt.Errorf("%s: %w", release, deployer.ErrNoRelease)
	}
	if t.git != "" {
		return t.gitPlan(t.releases[i].Image, "Roll back "+t.live.Name+" to ", []string{"only the image goes back: everything else stays as Git has it today"}), nil
	}
	back := t.live
	back.Image, back.Secrets, back.ReleaseCommand = t.releases[i].Image, nil, nil
	warnings := []string{"secrets are not rolled back; today's stay"}
	if t.migrated {
		warnings = append(warnings, oneoff.Stays)
	}
	return t.plan(back, warnings), nil
}

func (t *Target) PlanDestroy(ctx context.Context, app string) (*deployer.Plan, error) {
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.owned(); err != nil {
		return nil, err
	}
	if t.git != "" {
		return nil, fmt.Errorf("argocd: remove the app's Application and its manifests from Git instead: %w", errors.ErrUnsupported)
	}
	if t.state == deployer.Absent {
		return deployer.NewPlan(nil, nil, func(context.Context, func(deployer.Event)) error { return nil }), nil
	}
	changes := []deployer.Change{{Action: deployer.Delete, Resource: "Deployment/" + app}, {Action: deployer.Delete, Resource: "Service/" + app}, {Action: deployer.Delete, Resource: "Secret/" + app}}
	return deployer.NewPlan(changes, []string{"https://" + app + ".example.com stops answering"}, func(ctx context.Context, emit func(deployer.Event)) error {
		for i, c := range changes {
			if err := t.wait(ctx); err != nil {
				return err
			}
			emit(deployer.Event{Time: time.Now(), Change: i, Done: true, Message: c.Resource + " deleted"})
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		t.version++
		t.state, t.ready, t.problems, t.releases = deployer.Absent, 0, nil, nil
		return nil
	}), nil
}

func (t *Target) Status(ctx context.Context, app string) (deployer.Status, error) {
	if err := ctx.Err(); err != nil {
		return deployer.Status{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.owned(); err != nil {
		return deployer.Status{}, err
	}
	if t.state == deployer.Absent {
		return deployer.Status{State: deployer.Absent}, nil
	}
	s := deployer.Status{State: t.state, Image: t.live.Image, Ready: t.ready, Wanted: replicas(t.live), Problems: slices.Clone(t.problems)}
	if len(t.releases) > 0 {
		s.Release = t.releases[0].ID
	}
	if t.live.Port != 0 {
		s.URLs = []string{"https://" + app + ".example.com"}
	}
	return s, nil
}

func (t *Target) Releases(ctx context.Context, _ string) ([]deployer.Release, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.owned(); err != nil {
		return nil, err
	}
	return slices.Clone(t.releases), ctx.Err()
}

// requests are what the logs repeat.
var requests = []string{
	`level=info msg="GET /" status=200 took=3ms`,
	`level=info msg="GET /assets/app.css" status=200 took=1ms`,
	`level=info msg="POST /api/orders" status=201 took=42ms`,
	`level=warn msg="slow query" table=orders took=812ms`,
	`level=info msg="GET /healthz" status=200 took=0ms`,
	`level=info msg="GET /api/orders/1932" status=200 took=7ms`,
	`level=error msg="GET /api/orders/0" status=404 took=2ms`,
}

func (t *Target) Logs(ctx context.Context, app string, opts deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		line := func(i int, at time.Time) deployer.LogLine {
			return deployer.LogLine{Time: at, Instance: fmt.Sprintf("%s-%d", app, i%2+1), Text: requests[i%len(requests)]}
		}
		const past = 60
		for i := range past {
			if at := t.started.Add(time.Duration(i-past) * 7 * time.Second); at.After(opts.Since) && !yield(line(i, at), nil) {
				return
			}
		}
		for i := past; opts.Follow; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			if !yield(line(i, time.Now()), nil) {
				return
			}
		}
	}
}
