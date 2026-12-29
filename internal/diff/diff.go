// Package diff compares two JSON documents field by field.
package diff

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"

	segjson "github.com/segmentio/encoding/json"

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
	var stackBuf [128]byte
	var keysArr [16]string
	w := diffWalker{
		show:    show,
		buf:     stackBuf[:0],
		keysBuf: keysArr[:0],
	}
	w.walk(b, a)
	return w.out, nil
}

type diffWalker struct {
	show    func(path string) bool
	buf     []byte
	keysBuf []string
	out     []deployer.FieldChange
}

func (w *diffWalker) emit(old, new any) {
	path := string(w.buf)
	var f deployer.FieldChange
	f.Path = path
	if w.show(path) {
		f.Old, f.New = value(old), value(new)
	} else {
		if old != nil {
			f.Old = redact.Mask
		}
		if new != nil {
			f.New = redact.Mask
		}
	}
	w.out = append(w.out, f)
}

func normalize(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	out, _, err := normalizeValue(v)
	return out, err
}

// normalizeValue validates JSON-native trees in place without cloning maps/slices or round-tripping through encoding/json, falling back to encoding/json for structs and other Go types.
func normalizeValue(v any) (any, bool, error) {
	switch x := v.(type) {
	case nil:
		return nil, false, nil
	case string, bool:
		return v, false, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return normalizeJSON(v)
		}
		return v, false, nil
	case int:
		if int64(x) >= -(1<<53) && int64(x) <= (1<<53) {
			return v, false, nil
		}
		return normalizeJSON(v)
	case int64:
		if x >= -(1<<53) && x <= (1<<53) {
			return v, false, nil
		}
		return normalizeJSON(v)
	case map[string]any:
		if x == nil {
			return nil, true, nil
		}
		var out map[string]any
		for k, c := range x {
			nv, changed, err := normalizeValue(c)
			if err != nil {
				return nil, false, err
			}
			if changed {
				if out == nil {
					out = maps.Clone(x)
				}
				out[k] = nv
			}
		}
		if out != nil {
			return out, true, nil
		}
		return v, false, nil
	case []any:
		if x == nil {
			return nil, true, nil
		}
		var out []any
		for i, c := range x {
			nv, changed, err := normalizeValue(c)
			if err != nil {
				return nil, false, err
			}
			if changed {
				if out == nil {
					out = slices.Clone(x)
				}
				out[i] = nv
			}
		}
		if out != nil {
			return out, true, nil
		}
		return v, false, nil
	case json.RawMessage:
		if len(x) == 0 {
			return nil, true, nil
		}
		var out any
		return out, true, segjson.Unmarshal(x, &out)
	default:
		return normalizeJSON(v)
	}
}

func normalizeJSON(v any) (any, bool, error) {
	b, err := segjson.Marshal(v)
	if err != nil {
		return nil, false, err
	}
	var out any
	return out, true, segjson.Unmarshal(b, &out)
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

// namedMap indexes a slice by unique non-empty "name" without allocating "[name]" strings.
// Returns (nil, false) if any element is not an object with a unique non-empty "name".
func namedMap(s []any) (map[string]any, bool) {
	if len(s) == 0 {
		return nil, true
	}
	out := make(map[string]any, len(s))
	for _, c := range s {
		m, ok := c.(map[string]any)
		if !ok {
			return nil, false
		}
		name, ok := m["name"].(string)
		if !ok || name == "" {
			return nil, false
		}
		if _, dup := out[name]; dup {
			return nil, false
		}
		out[name] = c
	}
	return out, true
}

// cmpBracketed compares "["+a+"]" and "["+b+"]" lexicographically without allocations.
func cmpBracketed(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	if len(a) == len(b) {
		return 0
	}
	if len(a) < len(b) {
		if ']' <= b[n] {
			return -1
		}
		return 1
	}
	if a[n] < ']' {
		return -1
	}
	return 1
}

func (w *diffWalker) walk(before, after any) {
	// Fast path for plain JSON objects without keys that require bracket escaping.
	bmRaw, bIsObj := before.(map[string]any)
	amRaw, aIsObj := after.(map[string]any)
	if (bIsObj || before == nil) && (aIsObj || after == nil) && (bIsObj || aIsObj) {
		if len(bmRaw) == 0 && len(amRaw) == 0 {
			if (before == nil) != (after == nil) {
				w.emit(before, after)
			}
			return
		}
		if !needsKeyEscape(bmRaw) && !needsKeyEscape(amRaw) {
			keyBase := len(w.keysBuf)
			for k, bv := range bmRaw {
				if av := amRaw[k]; !equalValue(bv, av) {
					w.keysBuf = append(w.keysBuf, k)
				}
			}
			for k, av := range amRaw {
				if _, ok := bmRaw[k]; !ok && av != nil {
					w.keysBuf = append(w.keysBuf, k)
				}
			}
			keyEnd := len(w.keysBuf)
			if keyEnd == keyBase {
				return
			}
			if keyEnd-keyBase > 1 {
				slices.Sort(w.keysBuf[keyBase:keyEnd])
			}
			prev := len(w.buf)
			for i := keyBase; i < keyEnd; i++ {
				k := w.keysBuf[i]
				if prev > 0 {
					w.buf = append(w.buf, '.')
				}
				w.buf = append(w.buf, k...)
				w.walk(bmRaw[k], amRaw[k])
				w.buf = w.buf[:prev]
			}
			w.keysBuf = w.keysBuf[:keyBase]
			return
		}
	}

	// Fast paths for slices.
	bsRaw, bIsSlice := before.([]any)
	asRaw, aIsSlice := after.([]any)
	if (bIsSlice || before == nil) && (aIsSlice || after == nil) && (bIsSlice || aIsSlice) {
		if len(bsRaw) == 0 && len(asRaw) == 0 {
			if (before == nil) != (after == nil) {
				w.emit(before, after)
			}
			return
		}
		if len(bsRaw) == len(asRaw) && sliceEqual(bsRaw, asRaw) {
			return
		}
		n := max(len(bsRaw), len(asRaw))
		bNamed, aNamed := isNamedSlice(bsRaw), isNamedSlice(asRaw)
		if n <= len(indexSegs) && !bNamed && !aNamed {
			prev := len(w.buf)
			for i := range n {
				var bv, av any
				if i < len(bsRaw) {
					bv = bsRaw[i]
				}
				if i < len(asRaw) {
					av = asRaw[i]
				}
				if equalValue(bv, av) {
					continue
				}
				w.buf = append(w.buf, indexSegs[i]...)
				w.walk(bv, av)
				w.buf = w.buf[:prev]
			}
			return
		}
		if (bNamed || len(bsRaw) == 0) && (aNamed || len(asRaw) == 0) {
			bm, bOK := namedMap(bsRaw)
			am, aOK := namedMap(asRaw)
			if bOK && aOK {
				keyBase := len(w.keysBuf)
				for k, bv := range bm {
					if av := am[k]; !equalValue(bv, av) {
						w.keysBuf = append(w.keysBuf, k)
					}
				}
				for k, av := range am {
					if _, ok := bm[k]; !ok && av != nil {
						w.keysBuf = append(w.keysBuf, k)
					}
				}
				keyEnd := len(w.keysBuf)
				if keyEnd == keyBase {
					return
				}
				if keyEnd-keyBase > 1 {
					slices.SortFunc(w.keysBuf[keyBase:keyEnd], cmpBracketed)
				}
				prev := len(w.buf)
				for i := keyBase; i < keyEnd; i++ {
					k := w.keysBuf[i]
					w.buf = append(w.buf, '[')
					w.buf = append(w.buf, k...)
					w.buf = append(w.buf, ']')
					w.walk(bm[k], am[k])
					w.buf = w.buf[:prev]
				}
				w.keysBuf = w.keysBuf[:keyBase]
				return
			}
		}
	}

	bm, bIsMap := children(before)
	am, aIsMap := children(after)
	if (bIsMap || before == nil) && (aIsMap || after == nil) && (bIsMap || aIsMap) {
		// An empty container that appears or disappears has no leaf to report it.
		if len(bm) == 0 && len(am) == 0 {
			if (before == nil) != (after == nil) {
				w.emit(before, after)
			}
			return
		}
		keyBase := len(w.keysBuf)
		for k, bv := range bm {
			if av := am[k]; !equalValue(bv, av) {
				w.keysBuf = append(w.keysBuf, k)
			}
		}
		for k, av := range am {
			if _, ok := bm[k]; !ok && av != nil {
				w.keysBuf = append(w.keysBuf, k)
			}
		}
		keyEnd := len(w.keysBuf)
		if keyEnd == keyBase {
			return
		}
		if keyEnd-keyBase > 1 {
			slices.Sort(w.keysBuf[keyBase:keyEnd])
		}
		prev := len(w.buf)
		for i := keyBase; i < keyEnd; i++ {
			k := w.keysBuf[i]
			if prev > 0 && k[0] != '[' {
				w.buf = append(w.buf, '.')
			}
			w.buf = append(w.buf, k...)
			w.walk(bm[k], am[k])
			w.buf = w.buf[:prev]
		}
		w.keysBuf = w.keysBuf[:keyBase]
		return
	}
	if leafEqual(before, after) {
		return
	}
	if text(before) != text(after) || (before == nil) != (after == nil) {
		w.emit(before, after)
	}
}

func toNumber(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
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
		bv, ok := toNumber(b)
		return ok && av == bv && (av != 0 || math.Signbit(av) == math.Signbit(bv))
	case int:
		bv, ok := toNumber(b)
		af := float64(av)
		return ok && af == bv && (af != 0 || !math.Signbit(bv))
	case int64:
		bv, ok := toNumber(b)
		af := float64(av)
		return ok && af == bv && (af != 0 || !math.Signbit(bv))
	}
	return false
}

// equalValue reports whether two normalized JSON values are provably identical.
func equalValue(a, b any) bool {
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
	case float64, int, int64:
		return leafEqual(a, b)
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, c := range av {
			d, exists := bv[k]
			if !exists || !equalValue(c, d) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		return sliceEqual(av, bv)
	}
	return false
}

func sliceEqual(a, b []any) bool {
	for i := range a {
		if !equalValue(a[i], b[i]) {
			return false
		}
	}
	return true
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
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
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
	b, _ := segjson.Marshal(v)
	return string(b)
}
