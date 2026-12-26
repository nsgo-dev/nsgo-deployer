package demo

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
)

// TestEmptyVariable sets variables to nothing, which is not the same as removing them.
func TestEmptyVariable(t *testing.T) {
	t.Parallel()
	app := deployer.App{Name: "web", Image: "registry.test/web:v1", Env: map[string]string{"MODE": "live", "GONE": "a"}}
	target := New(app, 0)
	app.Env = map[string]string{"MODE": "", "NEW": ""}
	p, err := target.Plan(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	want := []deployer.FieldChange{{Path: "env.GONE", Old: "a"}, {Path: "env.MODE", Old: "live", New: `""`}, {Path: "env.NEW", New: `""`}}
	if len(p.Changes) != 1 || !slices.Equal(p.Changes[0].Fields, want) {
		t.Errorf("got %+v, want %+v", p.Changes, want)
	}
}

// TestForeign takes over an app that something else created. Afterwards it is like any other.
func TestForeign(t *testing.T) {
	t.Parallel()
	app := deployer.App{Name: "web", Image: "registry.test/web:v1"}
	target := New(app, 0)
	target.Foreign()
	app.Image = "registry.test/web:v2"
	_, plan := target.Plan(t.Context(), app)
	_, rollback := target.PlanRollback(t.Context(), "web", "x")
	_, destroy := target.Adopt().PlanDestroy(t.Context(), "web")
	_, status := target.Status(t.Context(), "web")
	_, releases := target.Releases(t.Context(), "web")
	for name, err := range map[string]error{"Plan": plan, "PlanRollback": rollback, "PlanDestroy": destroy, "Status": status, "Releases": releases} {
		if !errors.Is(err, deployer.ErrAdoptable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p, err := target.Adopt().Plan(t.Context(), app)
	if err != nil || !slices.Contains(p.Warnings, "Deployment/web was not created by this library and will be taken over") {
		t.Fatalf("got %+v, %v", p, err)
	}
	if err := p.Apply(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if p, err := target.Plan(t.Context(), app); err != nil || !p.Empty() {
		t.Errorf("got %+v, %v, want nothing to change", p, err)
	}
}

// TestGit commits an image that waits for someone, then one whose rollout is stopped between the commit and the sync.
func TestGit(t *testing.T) {
	t.Parallel()
	const v1, v2 = "registry.test/web:v1", "registry.test/web:v2"
	app := deployer.App{Name: "web", Image: v1}
	target := New(app, 0)
	target.UseGit()
	plan := func(image string, changes int) *deployer.Plan {
		t.Helper()
		app.Image = image
		p, err := target.Plan(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Changes) != changes {
			t.Fatalf("%s: %+v, want %d changes", image, p.Changes, changes)
		}
		return p
	}
	runs := func(image string) {
		t.Helper()
		if s, err := target.Status(t.Context(), "web"); err != nil || s.State != deployer.Running || s.Image != image {
			t.Errorf("got %+v, %v, want %s", s, err, image)
		}
	}
	plan(v1, 0)

	const waits = v2 + "-pending"
	for _, changes := range []int{2, 0} {
		p := plan(waits, changes)
		if p.NotRunning != (changes == 0) {
			t.Errorf("%d changes, NotRunning %v", changes, p.NotRunning)
		}
		if changes == 0 && !slices.Contains(p.Warnings, "Git already names "+waits+"; the cluster still runs "+v1) {
			t.Errorf("warnings %q", p.Warnings)
		}
		if err := p.Apply(t.Context(), nil); !errors.Is(err, deployer.ErrPending) {
			t.Errorf("got %v, want ErrPending", err)
		}
		runs(v1)
	}

	ctx, stop := context.WithCancel(t.Context())
	err := plan(v2, 2).Apply(ctx, func(e deployer.Event) {
		if e.Change < 0 {
			target.SetStep(time.Hour)
			stop()
		}
	})
	var failed *deployer.ApplyError
	if !errors.As(err, &failed) || !errors.Is(err, context.Canceled) || len(failed.Done) != 2 {
		t.Fatalf("got %v, want both changes done and an interrupt", err)
	}
	runs(v1)
	target.SetStep(0)
	if err := plan(v2, 0).Apply(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	runs(v2)

	releases, err := target.Releases(t.Context(), "web")
	if err != nil {
		t.Fatal(err)
	}
	back, err := target.PlanRollback(t.Context(), "web", releases[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := back.Apply(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	runs(v1)
	if _, err := target.PlanDestroy(t.Context(), "web"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("destroy: %v", err)
	}
}

// TestReleaseCommand runs one with each new release, and stops the deploy when it fails.
func TestReleaseCommand(t *testing.T) {
	t.Parallel()
	app := deployer.App{Name: "web", Image: "registry.test/web:v1"}
	target := New(app, 0)
	plan := func(want ...string) *deployer.Plan {
		t.Helper()
		p, err := target.Plan(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range p.Changes {
			got = append(got, c.Resource)
		}
		if !slices.Equal(got, want) {
			t.Errorf("planned %q, want %q", got, want)
		}
		return p
	}
	app.Replicas, app.ReleaseCommand = new(2), []string{"migrate"}
	plan("Deployment/web")
	app.Image, app.ReleaseCommand = "registry.test/web:v2", []string{"migrate-broken"}
	if err := plan("Job/web-release-command", "Deployment/web").Apply(t.Context(), nil); !errors.Is(err, deployer.ErrReleaseCommand) {
		t.Errorf("got %v", err)
	}
	if s, err := target.Status(t.Context(), "web"); err != nil || s.Image != "registry.test/web:v1" || s.State != deployer.Running {
		t.Errorf("status %+v, %v", s, err)
	}
	app.ReleaseCommand = []string{"migrate"}
	if err := plan("Job/web-release-command", "Deployment/web").Apply(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	plan()
	p, err := target.PlanRollback(t.Context(), "web", "web-7c9f4d")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Changes) != 1 || !slices.Contains(p.Warnings, oneoff.Stays) {
		t.Errorf("the rollback plans %+v and warns %q", p.Changes, p.Warnings)
	}
}
