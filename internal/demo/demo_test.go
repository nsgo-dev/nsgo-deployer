package demo

import (
	"slices"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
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
