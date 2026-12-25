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
