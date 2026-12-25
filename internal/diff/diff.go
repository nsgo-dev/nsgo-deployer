// Package diff compares two JSON documents field by field.
package diff

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// Fields returns the fields that differ between before and after, sorted by path. Either may be nil. Values are shown only where show returns true for the path; everything else is masked. An empty string that is there is written as "", with the quotes, because an empty Old or New means that there is no such field.
//
// Array elements that all carry a unique "name" are matched by it and written as path[name], so inserting one variable does not show every later one as changed.
func Fields(before, after any, show func(path string) bool) ([]deployer.FieldChange, error) {
	b, err := normalize(before)
	if err != nil {
		return nil, err
	}
	a, err := normalize(after)
	if err != nil {
		return nil, err
	}
	var out []deployer.FieldChange
	walk("", b, a, func(path string, old, new any) {
		f := deployer.FieldChange{Path: path, Old: value(old), New: value(new)}
		if !show(path) {
			if old != nil {
				f.Old = redact.Mask
			}
			if new != nil {
				f.New = redact.Mask
			}
		}
		out = append(out, f)
	})
	return out, nil
}

func normalize(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	return out, json.Unmarshal(b, &out)
}

func walk(path string, before, after any, emit func(path string, old, new any)) {
	bm, bIsMap := children(before)
	am, aIsMap := children(after)
	if (bIsMap || before == nil) && (aIsMap || after == nil) && (bIsMap || aIsMap) {
		// An empty container that appears or disappears has no leaf to report it.
		if len(bm) == 0 && len(am) == 0 {
			if (before == nil) != (after == nil) {
				emit(path, before, after)
			}
			return
		}
		keys := maps.Clone(bm)
		if keys == nil {
			keys = map[string]any{}
		}
		maps.Copy(keys, am)
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			p := k
			if path != "" && k[0] != '[' {
				p = path + "." + k
			} else if path != "" {
				p = path + k
			}
			walk(p, bm[k], am[k], emit)
		}
		return
	}
	if text(before) != text(after) || (before == nil) != (after == nil) {
		emit(path, before, after)
	}
}

// children returns the parts of an object or array keyed by path segment.
func children(v any) (map[string]any, bool) {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, c := range v {
			if k == "" || k[0] == '[' {
				k = fmt.Sprintf("[%q]", k)
			}
			out[k] = c
		}
		return out, true
	case []any:
		out := make(map[string]any, len(v))
		for _, c := range v {
			m, _ := c.(map[string]any)
			name, _ := m["name"].(string)
			key := "[" + name + "]"
			if _, dup := out[key]; name == "" || dup {
				return byIndex(v), true
			}
			out[key] = c
		}
		return out, true
	}
	return nil, false
}

func byIndex(v []any) map[string]any {
	out := make(map[string]any, len(v))
	for i, c := range v {
		out[fmt.Sprintf("[%d]", i)] = c
	}
	return out
}

// Shown is a string that is there, as a change shows it.
func Shown(s string) string {
	if s == "" {
		return `""`
	}
	return s
}

func value(v any) string {
	if s, ok := v.(string); ok {
		return Shown(s)
	}
	return text(v)
}

func text(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	b, _ := json.Marshal(v)
	return string(b)
}
