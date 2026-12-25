package dockerhost

import (
	"fmt"
	"strings"
	"testing"
)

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
