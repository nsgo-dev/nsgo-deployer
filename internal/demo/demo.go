// Package demo is a platform that exists only in memory. The example and the app's demo build deploy to it, so both can be tried without an account.
package demo

import (
	"context"
	"encoding/json"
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
)

// Target holds one app. An image whose name contains "broken" never becomes healthy.
type Target struct {
	mu       sync.Mutex
	step     time.Duration
	live     deployer.App
	state    deployer.State
	ready    int
	problems []string
	drift    map[string]bool // paths changed outside this library
	releases []deployer.Release
	version  int // changes with every write, so a plan can tell that it is out of date
	started  time.Time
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
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if app.Replicas == nil {
		app.Replicas = t.live.Replicas
	}
	var warnings []string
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
	add("Deployment/"+app.Name, map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": app.Name}, "spec": map[string]any{
		"image": app.Image, "replicas": replicas(app), "healthPath": app.HealthPath, "env": app.Env}}, fields...)

	version := t.version
	return deployer.NewPlan(changes, warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		return t.apply(ctx, version, changes, app, emit)
	})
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
	t.mu.Unlock()
	event := func(change int, done bool, message string) {
		emit(deployer.Event{Time: time.Now(), Change: change, Done: done, Message: message})
	}
	for i, c := range changes {
		event(i, false, "writing "+c.Resource)
		if err := t.wait(ctx); err != nil {
			return err
		}
		event(i, true, c.Resource+" written")
	}
	wanted := replicas(app)
	if len(changes) > 0 {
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
		event(-1, false, fmt.Sprintf("%d of %d replicas ready", n+1, wanted))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state = deployer.Running; wanted == 0 {
		t.state = deployer.Idle
	}
	t.releases[0].Healthy = true
	return nil
}

func (t *Target) PlanRollback(ctx context.Context, _, release string) (*deployer.Plan, error) {
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	i := slices.IndexFunc(t.releases, func(r deployer.Release) bool { return r.ID == release })
	if i < 0 || t.releases[i].NoRollback != "" {
		return nil, fmt.Errorf("%s: %w", release, deployer.ErrNoRelease)
	}
	back := t.live
	back.Image, back.Secrets = t.releases[i].Image, nil
	return t.plan(back, []string{"secrets are not rolled back; today's stay"}), nil
}

func (t *Target) PlanDestroy(ctx context.Context, app string) (*deployer.Plan, error) {
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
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
