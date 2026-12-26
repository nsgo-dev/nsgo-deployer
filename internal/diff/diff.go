// Package diff compares two JSON documents field by field.
package diff

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

var indexSegs = [10]string{"[0]", "[1]", "[2]", "[3]", "[4]", "[5]", "[6]", "[7]", "[8]", "[9]"}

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
		var f deployer.FieldChange
		f.Path = path
		if show(path) {
			f.Old, f.New = value(old), value(new)
		} else {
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
	if v == nil {
		return nil, nil
	}
	out, _, err := normalizeValue(v)
	return out, err
}

// normalizeValue converts JSON-native trees in place without a marshal/unmarshal round trip, falling back to encoding/json for structs and other Go types.
func normalizeValue(v any) (any, bool, error) {
	switch v := v.(type) {
	case nil:
		return nil, false, nil
	case string, bool:
		return v, false, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return normalizeJSON(v)
		}
		return v, false, nil
	case int:
		return float64(v), true, nil
	case int64:
		if v >= -(1<<53) && v <= (1<<53) {
			return float64(v), true, nil
		}
		return normalizeJSON(v)
	case map[string]any:
		if v == nil {
			return nil, true, nil
		}
		var out map[string]any
		for k, c := range v {
			nv, changed, err := normalizeValue(c)
			if err != nil {
				return nil, false, err
			}
			if changed {
				if out == nil {
					out = maps.Clone(v)
				}
				out[k] = nv
			}
		}
		if out != nil {
			return out, true, nil
		}
		return v, false, nil
	case []any:
		if v == nil {
			return nil, true, nil
		}
		var out []any
		for i, c := range v {
			nv, changed, err := normalizeValue(c)
			if err != nil {
				return nil, false, err
			}
			if changed {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = nv
			}
		}
		if out != nil {
			return out, true, nil
		}
		return v, false, nil
	case json.RawMessage:
		if len(v) == 0 {
			return nil, true, nil
		}
		var out any
		return out, true, json.Unmarshal(v, &out)
	default:
		return normalizeJSON(v)
	}
}

func normalizeJSON(v any) (any, bool, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false, err
	}
	var out any
	return out, true, json.Unmarshal(b, &out)
}

func needsKeyEscape(m map[string]any) bool {
	for k := range m {
		if k == "" || k[0] == '[' {
			return true
		}
	}
	return false
}

func isNamedSlice(s []any) bool {
	if len(s) == 0 {
		return false
	}
	m, ok := s[0].(map[string]any)
	if !ok {
		return false
	}
	name, _ := m["name"].(string)
	return name != ""
}

func walk(path string, before, after any, emit func(path string, old, new any)) {
	// Fast path for plain JSON objects without keys that require bracket escaping.
	bmRaw, bIsObj := before.(map[string]any)
	amRaw, aIsObj := after.(map[string]any)
	if (bIsObj || before == nil) && (aIsObj || after == nil) && (bIsObj || aIsObj) {
		if len(bmRaw) == 0 && len(amRaw) == 0 {
			if (before == nil) != (after == nil) {
				emit(path, before, after)
			}
			return
		}
		if !needsKeyEscape(bmRaw) && !needsKeyEscape(amRaw) {
			keys := make([]string, 0, max(len(bmRaw), len(amRaw)))
			for k := range bmRaw {
				keys = append(keys, k)
			}
			for k := range amRaw {
				if _, ok := bmRaw[k]; !ok {
					keys = append(keys, k)
				}
			}
			slices.Sort(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, bmRaw[k], amRaw[k], emit)
			}
			return
		}
	}

	// Fast path for small indexed slices where numeric order matches lexicographical "[0]".."[9]" order.
	bsRaw, bIsSlice := before.([]any)
	asRaw, aIsSlice := after.([]any)
	if (bIsSlice || before == nil) && (aIsSlice || after == nil) && (bIsSlice || aIsSlice) {
		if len(bsRaw) == 0 && len(asRaw) == 0 {
			if (before == nil) != (after == nil) {
				emit(path, before, after)
			}
			return
		}
		n := max(len(bsRaw), len(asRaw))
		if n <= len(indexSegs) && !isNamedSlice(bsRaw) && !isNamedSlice(asRaw) {
			for i := range n {
				var bv, av any
				if i < len(bsRaw) {
					bv = bsRaw[i]
				}
				if i < len(asRaw) {
					av = asRaw[i]
				}
				walk(path+indexSegs[i], bv, av, emit)
			}
			return
		}
	}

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
		keys := make([]string, 0, max(len(bm), len(am)))
		for k := range bm {
			keys = append(keys, k)
		}
		for k := range am {
			if _, ok := bm[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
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
	if leafEqual(before, after) {
		return
	}
	if text(before) != text(after) || (before == nil) != (after == nil) {
		emit(path, before, after)
	}
}

func leafEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case float64:
		bv, ok := b.(float64)
		return ok && av == bv && (av != 0 || math.Signbit(av) == math.Signbit(bv))
	}
	return false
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
		if !isNamedSlice(v) {
			return byIndex(v), true
		}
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
		if i < len(indexSegs) {
			out[indexSegs[i]] = c
		} else {
			out["["+strconv.Itoa(i)+"]"] = c
		}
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
	case bool:
		return strconv.FormatBool(v)
	case float64:
		if v == math.Trunc(v) && v >= -1e15 && v <= 1e15 && (v != 0 || !math.Signbit(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
	case map[string]any:
		if len(v) == 0 {
			return "{}"
		}
	case []any:
		if len(v) == 0 {
			return "[]"
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}
