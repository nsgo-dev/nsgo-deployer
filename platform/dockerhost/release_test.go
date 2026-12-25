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
