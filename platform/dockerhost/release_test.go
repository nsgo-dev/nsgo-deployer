package dockerhost

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
)

// A release with 0 replicas has never shown that it works, so a rollback must not pick it by itself.
func TestStoppedReleaseIsNotHealthy(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a", "b", "c")
	healthy := func(want ...string) {
		t.Helper()
		list, err := target.Releases(t.Context(), "app")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range list {
			got = append(got, fmt.Sprintf("%s %v", r.Image, r.Healthy))
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	deployed(t, target, worker("a", 1))
	deployed(t, target, worker("a", 0))
	healthy("app:a true") // it ran before it was stopped
	deployed(t, target, worker("b", 0))
	healthy("app:b false", "app:a true")
	deployed(t, target, worker("c", 0))
	healthy("app:c false", "app:b false", "app:a true")
	deployed(t, target, worker("c", 1))
	healthy("app:c true", "app:b false", "app:a true")
	deployed(t, target, worker("a", 1))
	healthy("app:a true", "app:c true", "app:b false", "app:a true")
}

// An image that no registry has can still change under the same tag.
func TestRebuiltLocalImage(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.change(func() { f.images[fullName("app:local")] = imageID("a") })
	app := worker("local", 1)
	runs := func(letter string) {
		t.Helper()
		f.change(func() {
			if len(f.containers) != 1 || f.containers[0].Image != imageID(letter) {
				t.Errorf("%d containers, the first of image %s", len(f.containers), f.containers[0].Image)
			}
		})
	}
	deployed(t, target, app)
	runs("a")
	if p := planned(t, target, app); !p.Empty() {
		t.Errorf("the same image plans %s", resources(p))
	}
	f.change(func() {
		delete(f.images, fullName("app:local"))
		f.images["<none>@"+digest("a")] = imageID("a")
	})
	if p := planned(t, target, app); !p.Empty() || !strings.Contains(fmt.Sprint(p.Warnings), "the running image is kept") {
		t.Errorf("without the tag it plans %s, warnings %v", resources(p), p.Warnings)
	}
	f.change(func() { f.images[fullName("app:local")] = imageID("b") })
	deployed(t, target, app)
	runs("b")

	// The server's copy says nothing about an image that came from the registry.
	f.push("c")
	deployed(t, target, worker("c", 1))
	f.change(func() {
		delete(f.registry, fullName("app:c"))
		f.images[fullName("app:c")] = imageID("d")
	})
	if p := planned(t, target, worker("c", 1)); !p.Empty() {
		t.Errorf("without the registry it plans %s", resources(p))
	}
}

func TestStatusAfterAnInterruptedDeploy(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a", "b")
	status := func(state deployer.State, image string, problems ...string) {
		t.Helper()
		s, err := target.Status(t.Context(), "app")
		if err != nil {
			t.Fatal(err)
		}
		if s.State != state || s.Image != image || !slices.Equal(s.Problems, problems) {
			t.Errorf("got %+v, want %s of %s with problems %q", s, state, image, problems)
		}
	}
	interrupted(t, target, worker("a", 1))
	status(deployer.Updating, "app:a")
	f.crash(t, "app.1.1")
	status(deployer.Failing, "app:a", "app.1.1: crashed (exit code 1)")

	deployed(t, target, worker("a", 1))
	interrupted(t, target, worker("b", 1))
	status(deployer.Updating, "app:a")
	f.crash(t, "app.3.1")
	left := "app.3.1: crashed (exit code 1); left behind by a deploy that broke off"
	status(deployer.Running, "app:a", left)
	f.crash(t, "app.2.1")
	status(deployer.Failing, "app:a", "app.2.1: crashed (exit code 1)", left)
}

func TestImageOfAnInterruptedDeploy(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		next string
		left bool // whether the image of the interrupted deploy stays
	}{
		"another release":     {"c", false},
		"the current release": {"a", false},
		"the same release":    {"b", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, target := newFake(t)
			f.push("a", "b", "c")
			deployed(t, target, worker("a", 1))
			interrupted(t, target, worker("b", 1))
			if !f.has("b") {
				t.Fatal("the image was not pulled")
			}
			p := planned(t, target, worker(c.next, 1))
			if got := strings.Contains(resources(p), "delete Image/app:b"); got == c.left {
				t.Errorf("the plan is %s", resources(p))
			}
			if err := p.Apply(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			if a, next, b := f.has("a"), f.has(c.next), f.has("b"); !a || !next || b != c.left {
				t.Errorf("the server has the image of a: %v, of %s: %v, of b: %v", a, c.next, next, b)
			}
			if p := planned(t, target, worker(c.next, 1)); !p.Empty() {
				t.Errorf("then plans %s", resources(p))
			}
		})
	}
}

// The command is part of a release: it goes to the container next to the image's ENTRYPOINT, the label keeps it for a rollback, and leaving it out gives the image's own back.
func TestCommand(t *testing.T) {
	t.Parallel()
	f, target := newFake(t)
	f.push("a")
	runs := func(want ...string) {
		t.Helper()
		f.change(func() {
			if c := f.containers[0].Config; len(f.containers) != 1 || !slices.Equal(c.Cmd, want) || c.Entrypoint != nil {
				t.Errorf("%d containers, the first runs %q %q, want %q", len(f.containers), c.Entrypoint, c.Cmd, want)
			}
		})
	}
	plans := func(app deployer.App, want ...string) *deployer.Plan {
		t.Helper()
		p := planned(t, target, app)
		var got []string
		for _, c := range p.Changes {
			for _, f := range c.Fields {
				got = append(got, fmt.Sprintf("%s: %s -> %s", f.Path, f.Old, f.New))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("planned %q, want %q", got, want)
		}
		return p
	}
	apply := func(p *deployer.Plan) {
		t.Helper()
		if err := p.Apply(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	plain := worker("a", 1)
	deployed(t, target, plain)
	runs()
	// This is also what a label from before there was a command looks like.
	f.change(func() {
		if l := f.containers[0].Config.Labels[labelRelease]; strings.Contains(l, "command") {
			t.Errorf("the label is %s", l)
		}
	})
	app := worker("a", 1)
	app.Command = []string{"work", "--name=a b", "$HOME"}
	p := plans(app, "command[0]:  -> work", "command[1]:  -> --name=a b", "command[2]:  -> $HOME")
	app.Command[0] = "other" // the caller may use its list again before it applies the plan
	apply(p)
	app.Command[0] = "work"
	runs(app.Command...)
	plans(app)
	app.Replicas = new(2) // a container added to the release runs the same
	deployed(t, target, app)
	f.change(func() {
		if len(f.containers) != 2 || !slices.Equal(f.containers[1].Config.Cmd, app.Command) {
			t.Errorf("the second of %d containers runs %q", len(f.containers), f.containers[1].Config.Cmd)
		}
	})
	app.Replicas = new(1)
	deployed(t, target, app)

	apply(plans(plain, "command[0]: work -> ", "command[1]: --name=a b -> ", "command[2]: $HOME -> "))
	runs()
	list, err := target.Releases(t.Context(), "app")
	if err != nil || len(list) != 3 {
		t.Fatalf("releases are %v, %v", list, err)
	}
	for i, want := range map[int][]string{1: app.Command, 2: nil} {
		p, err := target.PlanRollback(t.Context(), "app", list[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		apply(p)
		runs(want...)
	}

	// A command may repeat the value of a secret.
	const password = "hunter2-MARKER"
	app.Command, app.Secrets = []string{"work", "--password=" + password}, map[string]deployer.Secret{"PASSWORD": deployer.NewSecret(password)}
	p = planned(t, target, app)
	if text := fmt.Sprintf("%+v", p.Changes) + string(p.Changes[0].Native); strings.Contains(text, "MARKER") || !strings.Contains(text, "--password=[secret]") {
		t.Errorf("the plan shows %s", text)
	}
	apply(p)
	runs(app.Command...)
}
