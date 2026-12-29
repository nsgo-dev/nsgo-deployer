// Package diff compares two JSON documents field by field.
package diff

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"

	segjson "github.com/segmentio/encoding/json"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

var indexSegs = [10]string{"[0]", "[1]", "[2]", "[3]", "[4]", "[5]", "[6]", "[7]", "[8]", "[9]"}

var walkerPool = sync.Pool{
	New: func() any {
		return &diffWalker{
			buf:     make([]byte, 0, 128),
			keysBuf: make([]string, 0, 32),
		}
	},
}

// Fields returns the fields that differ between before and after, sorted by path. Either may be nil. Values are shown only where show returns true for the path; everything else is masked. An empty string that is there is written as "", with the quotes, because an empty Old or New means that there is no such field.
//
// Array elements that all carry a unique "name" are matched by it and written as path[name], so inserting one variable does not show every later one as changed.
func Fields(before, after any, show func(path string) bool) ([]deployer.FieldChange, error) {
	if before == nil && after == nil {
		return nil, nil
	}
	w := walkerPool.Get().(*diffWalker)
	w.show = show
	w.buf = w.buf[:0]
	w.keysBuf = w.keysBuf[:0]
	w.out = nil
	err := w.walk(before, after)
	out := w.out
	w.show = nil
	w.out = nil
	clear(w.keysBuf[:cap(w.keysBuf)])
	if cap(w.buf) <= 4096 && cap(w.keysBuf) <= 256 {
		walkerPool.Put(w)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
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

// normalizeNode converts a single value to its JSON-native representation without recursing into map/slice children.
func normalizeNode(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string, bool:
		return v, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			out, _, err := normalizeJSON(v)
			return out, err
		}
		return v, nil
	case int:
		if int64(x) >= -(1<<53) && int64(x) <= (1<<53) {
			return v, nil
		}
		out, _, err := normalizeJSON(v)
		return out, err
	case int64:
		if x >= -(1<<53) && x <= (1<<53) {
			return v, nil
		}
		out, _, err := normalizeJSON(v)
		return out, err
	case map[string]any:
		if x == nil {
			return nil, nil
		}
		return v, nil
	case []any:
		if x == nil {
			return nil, nil
		}
		return v, nil
	case json.RawMessage:
		if len(x) == 0 {
			return nil, nil
		}
		var out any
		return out, segjson.Unmarshal(x, &out)
	default:
		out, _, err := normalizeJSON(v)
		return out, err
	}
}

var jsonBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 512)
		return &b
	},
}

func normalizeJSON(v any) (any, bool, error) {
	bp := jsonBufPool.Get().(*[]byte)
	b, err := segjson.Append((*bp)[:0], v, 0)
	if err != nil {
		if cap(b) <= 64<<10 {
			*bp = b
			jsonBufPool.Put(bp)
		}
		return nil, false, err
	}
	var out any
	err = segjson.Unmarshal(b, &out)
	if cap(b) <= 64<<10 {
		*bp = b
		jsonBufPool.Put(bp)
	}
	return out, true, err
}

func isShallowNative(v any) bool {
	switch x := v.(type) {
	case nil, string, bool:
		return true
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0)
	case int:
		return int64(x) >= -(1<<53) && int64(x) <= (1<<53)
	case int64:
		return x >= -(1<<53) && x <= (1<<53)
	case map[string]any:
		return x != nil
	case []any:
		return x != nil
	default:
		return false
	}
}

func normalizeSliceShallow(s []any) ([]any, error) {
	var out []any
	for i, c := range s {
		if isShallowNative(c) {
			continue
		}
		nc, err := normalizeNode(c)
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = slices.Clone(s)
		}
		out[i] = nc
	}
	if out != nil {
		return out, nil
	}
	return s, nil
}

// isStrictlyBracketSortedNamed reports whether every element of s is a map[string]any
// with a non-empty string "name" and consecutive names are strictly increasing in cmpBracketed order.
func isStrictlyBracketSortedNamed(s []any) bool {
	if len(s) == 0 {
		return true
	}
	var prev string
	for i, c := range s {
		m, ok := c.(map[string]any)
		if !ok {
			return false
		}
		name, ok := m["name"].(string)
		if !ok || name == "" {
			return false
		}
		if i > 0 && cmpBracketed(prev, name) >= 0 {
			return false
		}
		prev = name
	}
	return true
}

// equalNormalized reports whether a and b are both valid JSON-native trees and identical.
// Returns false if either contains a non-native type (struct, json.RawMessage, typed-nil, NaN/Inf, out-of-range int).
func equalNormalized(a, b any) bool {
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
		if math.IsNaN(av) || math.IsInf(av, 0) {
			return false
		}
		bv, ok := toSafeNumber(b)
		return ok && av == bv && (av != 0 || math.Signbit(av) == math.Signbit(bv))
	case int:
		if int64(av) < -(1<<53) || int64(av) > (1<<53) {
			return false
		}
		bv, ok := toSafeNumber(b)
		af := float64(av)
		return ok && af == bv && (af != 0 || !math.Signbit(bv))
	case int64:
		if av < -(1<<53) || av > (1<<53) {
			return false
		}
		bv, ok := toSafeNumber(b)
		af := float64(av)
		return ok && af == bv && (af != 0 || !math.Signbit(bv))
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || av == nil || bv == nil || len(av) != len(bv) {
			return false
		}
		for k, c := range av {
			d, exists := bv[k]
			if !exists || !equalNormalized(c, d) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || av == nil || bv == nil || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !equalNormalized(av[i], bv[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func toSafeNumber(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case int:
		if int64(v) < -(1<<53) || int64(v) > (1<<53) {
			return 0, false
		}
		return float64(v), true
	case int64:
		if v < -(1<<53) || v > (1<<53) {
			return 0, false
		}
		return float64(v), true
	}
	return 0, false
}

// fastLeafEqual returns true only when a and b are provably valid, equal JSON leaf values.
func fastLeafEqual(a, b any) bool {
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
		if math.IsNaN(av) || math.IsInf(av, 0) {
			return false
		}
		bv, ok := toSafeNumber(b)
		return ok && av == bv && (av != 0 || math.Signbit(av) == math.Signbit(bv))
	case int:
		if int64(av) < -(1<<53) || int64(av) > (1<<53) {
			return false
		}
		bv, ok := toSafeNumber(b)
		af := float64(av)
		return ok && af == bv && (af != 0 || !math.Signbit(bv))
	case int64:
		if av < -(1<<53) || av > (1<<53) {
			return false
		}
		bv, ok := toSafeNumber(b)
		af := float64(av)
		return ok && af == bv && (af != 0 || !math.Signbit(bv))
	}
	return false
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

func (w *diffWalker) walk(before, after any) error {
	var err error
	if before, err = normalizeNode(before); err != nil {
		return err
	}
	if after, err = normalizeNode(after); err != nil {
		return err
	}
	if before == nil && after == nil {
		return nil
	}

	// Fast path for plain JSON objects without keys that require bracket escaping.
	bmRaw, bIsObj := before.(map[string]any)
	amRaw, aIsObj := after.(map[string]any)
	if (bIsObj || before == nil) && (aIsObj || after == nil) && (bIsObj || aIsObj) {
		if len(bmRaw) == 0 && len(amRaw) == 0 {
			if (before == nil) != (after == nil) {
				w.emit(before, after)
			}
			return nil
		}
		if !needsKeyEscape(bmRaw) && !needsKeyEscape(amRaw) {
			keyBase := len(w.keysBuf)
			for k, bv := range bmRaw {
				if av := amRaw[k]; !fastLeafEqual(bv, av) {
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
				return nil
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
				if err := w.walk(bmRaw[k], amRaw[k]); err != nil {
					w.buf = w.buf[:prev]
					w.keysBuf = w.keysBuf[:keyBase]
					return err
				}
				w.buf = w.buf[:prev]
			}
			w.keysBuf = w.keysBuf[:keyBase]
			return nil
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
			return nil
		}
		if len(bsRaw) == len(asRaw) && equalNormalized(bsRaw, asRaw) {
			return nil
		}
		if bsRaw, err = normalizeSliceShallow(bsRaw); err != nil {
			return err
		}
		if asRaw, err = normalizeSliceShallow(asRaw); err != nil {
			return err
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
				if fastLeafEqual(bv, av) {
					continue
				}
				w.buf = append(w.buf, indexSegs[i]...)
				if err := w.walk(bv, av); err != nil {
					w.buf = w.buf[:prev]
					return err
				}
				w.buf = w.buf[:prev]
			}
			return nil
		}
		if (bNamed || len(bsRaw) == 0) && (aNamed || len(asRaw) == 0) {
			// Zero-map fast path when both slices are already strictly sorted by cmpBracketed (covers len<=1 and sorted K8s env slices).
			if isStrictlyBracketSortedNamed(bsRaw) && isStrictlyBracketSortedNamed(asRaw) {
				prev := len(w.buf)
				bi, ai := 0, 0
				for bi < len(bsRaw) || ai < len(asRaw) {
					var name string
					var bv, av any
					if bi < len(bsRaw) && ai < len(asRaw) {
						bn := bsRaw[bi].(map[string]any)["name"].(string)
						an := asRaw[ai].(map[string]any)["name"].(string)
						c := cmpBracketed(bn, an)
						switch {
						case c == 0:
							name, bv, av = bn, bsRaw[bi], asRaw[ai]
							bi++
							ai++
						case c < 0:
							name, bv = bn, bsRaw[bi]
							bi++
						default:
							name, av = an, asRaw[ai]
							ai++
						}
					} else if bi < len(bsRaw) {
						name, bv = bsRaw[bi].(map[string]any)["name"].(string), bsRaw[bi]
						bi++
					} else {
						name, av = asRaw[ai].(map[string]any)["name"].(string), asRaw[ai]
						ai++
					}
					w.buf = append(w.buf, '[')
					w.buf = append(w.buf, name...)
					w.buf = append(w.buf, ']')
					if err := w.walk(bv, av); err != nil {
						w.buf = w.buf[:prev]
						return err
					}
					w.buf = w.buf[:prev]
				}
				return nil
			}
			bm, bOK := namedMap(bsRaw)
			am, aOK := namedMap(asRaw)
			if bOK && aOK {
				keyBase := len(w.keysBuf)
				for k, bv := range bm {
					if av := am[k]; !equalNormalized(bv, av) {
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
					return nil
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
					if err := w.walk(bm[k], am[k]); err != nil {
						w.buf = w.buf[:prev]
						w.keysBuf = w.keysBuf[:keyBase]
						return err
					}
					w.buf = w.buf[:prev]
				}
				w.keysBuf = w.keysBuf[:keyBase]
				return nil
			}
		}
		before, after = bsRaw, asRaw
	}

	bm, bIsMap := children(before)
	am, aIsMap := children(after)
	if (bIsMap || before == nil) && (aIsMap || after == nil) && (bIsMap || aIsMap) {
		// An empty container that appears or disappears has no leaf to report it.
		if len(bm) == 0 && len(am) == 0 {
			if (before == nil) != (after == nil) {
				w.emit(before, after)
			}
			return nil
		}
		keyBase := len(w.keysBuf)
		for k, bv := range bm {
			if av := am[k]; !fastLeafEqual(bv, av) {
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
			return nil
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
			if err := w.walk(bm[k], am[k]); err != nil {
				w.buf = w.buf[:prev]
				w.keysBuf = w.keysBuf[:keyBase]
				return err
			}
			w.buf = w.buf[:prev]
		}
		w.keysBuf = w.keysBuf[:keyBase]
		return nil
	}
	if fastLeafEqual(before, after) {
		return nil
	}
	if text(before) != text(after) || (before == nil) != (after == nil) {
		w.emit(before, after)
	}
	return nil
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
