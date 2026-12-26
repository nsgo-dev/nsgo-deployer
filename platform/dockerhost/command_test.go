package dockerhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/nsgo-dev/nsgo-deployer"
)

func migrating(letter string, args ...string) deployer.App {
	app := worker(letter, 1)
	app.ReleaseCommand = args
	return app
}

// names lists the containers on the server.
func (f *fakeServer) names() (out []string) {
	f.change(func() {
		for _, c := range f.containers {
			out = append(out, strings.TrimPrefix(c.Name, "/"))
		}
	})
	return out
}

// ran returns what the fake wrote down about the release commands.
func (f *fakeServer) ran() (out []string) {
	f.change(func() { out = slices.Clone(f.commands) })
	return out
}

func warned(p *deployer.Plan, text string) bool {
	return slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, text) })
}

// order names what a plan does, one after the other.
func order(p *deployer.Plan) string {
	var out []string
	for _, c := range p.Changes {
		out = append(out, string(c.Action)+" "+c.Resource)
	}
	return strings.Join(out, ", ")
}

func TestReleaseCommand(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	target.cfg.MemoryMB, target.cfg.CPUs = 256, 0.5
	f.push("a", "b", "c")
	const password = "hunter2-MARKER"
	app := migrating("a", "migrate", "--password="+password, "")
	app.Env, app.Secrets = map[string]string{"MODE": "blue"}, map[string]deployer.Secret{"PASSWORD": deployer.NewSecret(password)}
	p := planned(t, target, app)
	if got := order(p); got != "create Container/app.release-command, create Container/app.1.1" {
		t.Fatal(got)
	}
	if got := fmt.Sprintf("%+v", p.Changes[0].Fields); got != `[{Path:command[0] Old: New:migrate Drift:false} {Path:command[1] Old: New:--password=[secret] Drift:false} {Path:command[2] Old: New:"" Drift:false}]` {
		t.Errorf("the plan shows %s", got)
	}
	if text := string(p.Changes[0].Native); strings.Contains(text, "MARKER") || !strings.Contains(text, `"MODE=blue","PASSWORD=[secret]"`) || !strings.Contains(text, `"Cmd":["migrate","--password=[secret]",""]`) {
		t.Errorf("the native object is %s", text)
	}
	var spec container.InspectResponse
	var said []string
	f.change(func() {
		f.created = func(name string) {
			if name == "app.1.1" { // the first container of the release, and the command is over
				f.change(func() { spec = *f.containers[0] })
			}
		}
	})
	if err := p.Apply(t.Context(), func(e deployer.Event) {
		if e.Change == 0 {
			said = append(said, e.Message)
		}
	}); err != nil {
		t.Fatal(err)
	}
	f.change(func() { f.created = nil })
	if want := []string{"starting app.release-command", "release command: connecting with MODE=blue PASSWORD=[secret]", "release command: one table changed", "create Container/app.release-command"}; !slices.Equal(said, want) {
		t.Errorf("progress %q", said)
	}
	if spec.Name != "/app.release-command" || spec.Image != imageID("a") || spec.Config.Entrypoint != nil || !slices.Equal(spec.Config.Cmd, app.ReleaseCommand) || !slices.Equal(spec.Config.Env, []string{"MODE=blue", "PASSWORD=" + password}) ||
		spec.HostConfig.NetworkMode != networkName || spec.HostConfig.Memory != 256<<20 || spec.HostConfig.NanoCPUs != 5e8 || spec.HostConfig.RestartPolicy.Name != container.RestartPolicyDisabled || spec.Config.Labels[labelApp] != "" || spec.Config.Healthcheck.Test[0] != "NONE" {
		t.Errorf("ran %+v %+v", spec.Config, spec.HostConfig)
	}
	if got := f.names(); !slices.Equal(got, []string{"app.1.1"}) {
		t.Errorf("containers %q", got)
	}

	// Only a new release runs it, and to change it makes none.
	other := app
	other.ReleaseCommand = []string{"migrate", "--twice"}
	for what, same := range map[string]deployer.App{"the same app": app, "another release command": other} {
		if p := planned(t, target, same); !p.Empty() {
			t.Errorf("%s plans %s", what, order(p))
		}
	}
	app.Replicas = new(2)
	deployed(t, target, app)
	if len(f.ran()) != 1 {
		t.Errorf("scaling ran the command: %q", f.ran())
	}
	app.Image = "app:b"
	deployed(t, target, app)
	if want := []string{imageID("a"), imageID("b") + " /app.1.1 /app.1.2"}; !slices.Equal(f.ran(), want) {
		t.Errorf("ran %q, want %q", f.ran(), want)
	}
	app.Image, app.ReleaseCommand = "app:c", nil
	deployed(t, target, app)

	list, err := target.Releases(t.Context(), "app")
	if err != nil || len(list) != 3 {
		t.Fatalf("releases are %v, %v", list, err)
	}
	for i, want := range map[int]bool{1: false, 2: true} {
		p, err := target.PlanRollback(t.Context(), "app", list[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		if warned(p, "a rollback runs no release command") != want || strings.Contains(order(p), "release-command") {
			t.Errorf("rolling back to release %d plans %s and warns %q", i, order(p), p.Warnings)
		}
	}
}

func TestReleaseCommandFails(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a", "b")
	deployed(t, target, migrating("a", "migrate"))
	for how, want := range map[string]string{
		"fail":    "the release command failed with exit code 3; nothing of the new release was started\nlast log lines:\nconnecting with TOKEN=[secret]\none table changed",
		"missing": `the release command failed: it does not start: Error response from daemon: exec: "missing": executable file not found in $PATH; nothing of the new release was started`,
	} {
		app := migrating("b", how)
		app.Secrets = map[string]deployer.Secret{"TOKEN": deployer.NewSecret("hunter2-MARKER")}
		p := planned(t, target, app)
		err := p.Apply(t.Context(), nil)
		if !errors.Is(err, deployer.ErrReleaseCommand) || err.Error() != want {
			t.Errorf("%s: %v", how, err)
		}
		if got := f.names(); !slices.Equal(got, []string{"app.1.1"}) || f.has("b") {
			t.Errorf("%s: containers %q, the new image is there: %v", how, got, f.has("b"))
		}
	}
	so := len(f.ran())
	deployed(t, target, migrating("b", "migrate"))
	if len(f.ran()) != so+1 {
		t.Error("the repeated deploy did not run the command again")
	}
}

func TestReleaseCommandStops(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a", "b")
	deployed(t, target, worker("a", 1))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := planned(t, target, migrating("b", "hang")).Apply(ctx, func(e deployer.Event) {
		if strings.Contains(e.Message, "one table changed") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if got := f.names(); !slices.Equal(got, []string{"app.1.1"}) || f.has("b") {
		t.Errorf("containers %q, the new image is there: %v", got, f.has("b"))
	}
}

// Whoever loses the server has to learn that the command may still run there.
func TestReleaseCommandOutOfReach(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	target.stall, target.timeout = 2*time.Second, time.Second
	f.push("a")
	err := planned(t, target, migrating("a", "hang")).Apply(t.Context(), func(e deployer.Event) {
		if strings.Contains(e.Message, "one table changed") {
			f.change(func() { f.frozen = true })
		}
	})
	if err == nil || !strings.Contains(err.Error(), "nothing happened for 3s; container app.release-command could not be removed and may still run: ") {
		t.Errorf("got %v", err)
	}
}

// A deploy that was killed leaves its container. It is no replica, and it goes as soon as its command is over.
func TestReleaseCommandLeftBehind(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a", "b", "c")
	deployed(t, target, worker("a", 1))
	left := func(letter string, running bool) {
		f.change(func() {
			f.images[fullName("app")+"@"+digest(letter)] = imageID(letter)
			c := &container.InspectResponse{ID: strings.Repeat("e", 64), Name: "/app.release-command", Image: imageID(letter), HostConfig: &container.HostConfig{}, State: &container.State{Status: container.StateRunning, Running: true}}
			rel := release{Image: "app:" + letter, Digest: digest(letter), ImageID: imageID(letter)}
			c.Config = commandSpec("app", rel, []string{"hang"}, nil).Config
			if !running {
				stop(c, 0)
			}
			f.containers = append(f.containers, c)
		})
	}
	left("b", true)
	if s, err := target.Status(t.Context(), "app"); err != nil || s.State != deployer.Running || s.Ready != 1 || s.Wanted != 1 {
		t.Errorf("status %+v, %v", s, err)
	}
	p := planned(t, target, migrating("c", "migrate"))
	if got := order(p); got != "delete Container/app.release-command, create Container/app.release-command, create Container/app.2.1, delete Container/app.1.1, delete Image/app:b" || !warned(p, "still runs the release command of another deploy") {
		t.Errorf("plans %s, warns %q", got, p.Warnings)
	}
	if err := p.Apply(t.Context(), nil); !errors.Is(err, deployer.ErrStale) || !strings.Contains(err.Error(), "wait until it has ended") || len(f.ran()) != 0 {
		t.Errorf("got %v, and ran %q", err, f.ran())
	}
	f.change(func() { stop(f.containers[1], 0) })
	if p := planned(t, target, worker("a", 1)); order(p) != "delete Container/app.release-command, delete Image/app:b" || warned(p, "still runs") {
		t.Errorf("without another change it plans %s, warns %q", order(p), p.Warnings)
	}
	deployed(t, target, migrating("c", "migrate"))
	if got := f.names(); !slices.Equal(got, []string{"app.2.1"}) || len(f.ran()) != 1 || f.has("b") {
		t.Errorf("containers %q, ran %q, the image is there: %v", got, f.ran(), f.has("b"))
	}

	left("b", true)
	p, err := target.PlanDestroy(t.Context(), "app")
	if err != nil {
		t.Fatal(err)
	}
	if got := order(p); !strings.Contains(got, "delete Container/app.release-command") || !strings.Contains(got, "delete Image/app:b") {
		t.Errorf("destroying plans %s", got)
	}
}

// Of two deploys that planned from the same state, one runs its command and the other finds out.
func TestReleaseCommandOnce(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a", "b")
	deployed(t, target, worker("a", 1))

	// A whole deploy fits in before the slow one creates its container.
	slow, quick := planned(t, target, migrating("b", "migrate")), planned(t, target, migrating("b", "migrate"))
	var first error
	f.change(func() {
		f.created = func(string) {
			f.change(func() { f.created = nil })
			first = quick.Apply(t.Context(), nil)
		}
	})
	if err := slow.Apply(t.Context(), nil); first != nil || !errors.Is(err, deployer.ErrStale) {
		t.Errorf("got %v and %v", first, err)
	}
	if got := f.names(); len(f.ran()) != 1 || !slices.Equal(got, []string{"app.2.1"}) {
		t.Errorf("ran %q, containers %q", f.ran(), got)
	}

	// While the command of the first one runs, its container keeps the name.
	busy, late := planned(t, target, migrating("a", "hang")), planned(t, target, migrating("a", "hang"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var second error
	_ = busy.Apply(ctx, func(e deployer.Event) {
		if strings.Contains(e.Message, "one table changed") {
			second = late.Apply(t.Context(), nil)
			cancel()
		}
	})
	if !errors.Is(second, deployer.ErrStale) || len(f.ran()) != 2 {
		t.Errorf("got %v, ran %q", second, f.ran())
	}
}
