// Package redact removes known secret values from text that leaves the library.
package redact

import (
	"cmp"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cloudflare/ahocorasick"
	segjson "github.com/segmentio/encoding/json"
)

// Mask replaces a hidden value.
const Mask = "[secret]"

// minLen keeps a secret such as "1" from blanking every digit in a message. Shorter values are too weak to protect this way.
const minLen = 4

var scanBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 512)
		return &b
	},
}

// Redactor replaces a fixed set of values. The zero value and nil replace nothing.
type Redactor struct {
	all      []string
	r        atomic.Pointer[strings.Replacer]
	ac       atomic.Pointer[ahocorasick.Matcher]
	minLen   int
	patterns []string
}

func encodeBase64(s string) string {
	n := base64.StdEncoding.EncodedLen(len(s))
	if len(s) <= 256 {
		var inBuf [256]byte
		var outBuf [344]byte
		copy(inBuf[:], s)
		base64.StdEncoding.Encode(outBuf[:n], inBuf[:len(s)])
		return string(outBuf[:n])
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// New builds a Redactor for values and the encodings they commonly travel in.
func New(values ...string) *Redactor {
	all := make([]string, 0, len(values)*4)
	var jbuf [256]byte
	for _, v := range values {
		if len(v) < minLen {
			continue
		}
		all = append(all, v, encodeBase64(v))
		if q := url.QueryEscape(v); q != v {
			all = append(all, q)
		}
		if p := url.PathEscape(v); p != v {
			all = append(all, p)
		}
		if b := segjson.AppendEscape(jbuf[:0], v, segjson.EscapeHTML); len(b) >= 2 {
			inner := b[1 : len(b)-1]
			if string(inner) != v {
				all = append(all, string(inner))
			}
		}
		// Logs are read line by line, so each line of a multi-line key has to match by itself.
		if strings.IndexByte(v, '\n') >= 0 {
			for line := range strings.Lines(v) {
				if line = strings.TrimSpace(line); len(line) >= 8 {
					all = append(all, line)
				}
			}
		} else if line := strings.TrimSpace(v); line != v && len(line) >= 8 {
			all = append(all, line)
		}
	}
	if len(all) == 0 {
		return &Redactor{}
	}
	// Longest first, so a value that contains another is replaced whole; equal lengths sorted for dedup.
	slices.SortFunc(all, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	all = slices.Compact(all)
	red := &Redactor{
		all:    all,
		minLen: len(all[len(all)-1]),
	}
	if len(all) <= 8 {
		red.patterns = all
	}
	return red
}

func (r *Redactor) replacer() *strings.Replacer {
	if rep := r.r.Load(); rep != nil {
		return rep
	}
	pairs := make([]string, 0, 2*len(r.all))
	for _, v := range r.all {
		pairs = append(pairs, v, Mask)
	}
	rep := strings.NewReplacer(pairs...)
	if !r.r.CompareAndSwap(nil, rep) {
		return r.r.Load()
	}
	return rep
}

func (r *Redactor) matcher() *ahocorasick.Matcher {
	if m := r.ac.Load(); m != nil {
		return m
	}
	m := ahocorasick.NewStringMatcher(r.all)
	if !r.ac.CompareAndSwap(nil, m) {
		return r.ac.Load()
	}
	return m
}

func (r *Redactor) hasMatch(s string) bool {
	if len(r.patterns) > 0 {
		for _, p := range r.patterns {
			if strings.Index(s, p) >= 0 {
				return true
			}
		}
		return false
	}
	m := r.matcher()
	if len(s) <= 512 {
		var stack [512]byte
		n := copy(stack[:], s)
		return m.Contains(stack[:n])
	}
	bp := scanBufPool.Get().(*[]byte)
	buf := append((*bp)[:0], s...)
	matched := m.Contains(buf)
	if cap(buf) <= 64<<10 {
		*bp = buf
		scanBufPool.Put(bp)
	}
	return matched
}

// HasMatchBytes reports whether b contains any known secret value without allocating.
func (r *Redactor) HasMatchBytes(b []byte) bool {
	if r == nil || len(r.all) == 0 || len(b) < r.minLen {
		return false
	}
	return r.matcher().Contains(b)
}

// String returns s with every known value replaced.
func (r *Redactor) String(s string) string {
	if r == nil || len(r.all) == 0 || len(s) < r.minLen {
		return s
	}
	if !r.hasMatch(s) {
		return s
	}
	return r.replacer().Replace(s)
}

// Error returns err with its message redacted. errors.Is and errors.As still see the original, but unwrapping does not lead to it: an error reporter sends the text of every error in the chain.
func (r *Redactor) Error(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if clean := r.String(msg); clean != msg {
		return &redacted{clean, err}
	}
	return err
}

type redacted struct {
	msg string
	err error
}

func (e *redacted) Error() string { return e.msg }

func (e *redacted) Is(target error) bool { return errors.Is(e.err, target) }
func (e *redacted) As(target any) bool   { return errors.As(e.err, target) }
