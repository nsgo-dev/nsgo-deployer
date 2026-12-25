package diff

import (
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

type m = map[string]any

func TestFields(t *testing.T) {
	before := m{"image": "a", "same": 1, "env": []any{m{"name": "A", "value": "1"}, m{"name": "K", "value": "old"}}, "args": []any{"x"}, "gone": m{"deep": true}}
	after := m{"image": "b", "same": 1, "env": []any{m{"name": "NEW", "value": ""}, m{"name": "A", "value": "1"}, m{"name": "K", "value": "new"}}, "args": []any{"x", "y"}, "empty": m{}}
	got, err := Fields(before, after, func(p string) bool { return !strings.HasPrefix(p, "env[K]") })
	if err != nil {
		t.Fatal(err)
	}
	want := []deployer.FieldChange{
		{Path: "args[1]", New: "y"},
		{Path: "empty", New: "{}"},
		{Path: "env[K].value", Old: redact.Mask, New: redact.Mask},
		{Path: "env[NEW].name", New: "NEW"},
		{Path: "env[NEW].value", New: `""`},
		{Path: "gone.deep", Old: "true"},
		{Path: "image", Old: "a", New: "b"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// An empty value is not a missing one.
	got, err = Fields(m{"set": "a", "unset": "a", "was": ""}, m{"set": "", "was": "b"}, func(string) bool { return true })
	want = []deployer.FieldChange{{Path: "set", Old: "a", New: `""`}, {Path: "unset", Old: "a"}, {Path: "was", Old: `""`, New: "b"}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got  %+v, %v\nwant %+v", got, err, want)
	}
	if same, _ := Fields(before, before, func(string) bool { return true }); len(same) != 0 {
		t.Errorf("identical documents differ: %+v", same)
	}
	if all, _ := Fields(nil, before, func(string) bool { return true }); len(all) == 0 {
		t.Error("a created object has no fields")
	}
}
