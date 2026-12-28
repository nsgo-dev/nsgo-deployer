// Package redact removes known secret values from text that leaves the library.
package redact

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
)

// Mask replaces a hidden value.
const Mask = "[secret]"

// minLen keeps a secret such as "1" from blanking every digit in a message. Shorter values are too weak to protect this way.
const minLen = 4

type patEntry struct {
	prefix uint32
	s      string
}

// Redactor replaces a fixed set of values. The zero value and nil replace nothing.
type Redactor struct {
	all      []string
	r        atomic.Pointer[strings.Replacer]
	minLen   int
	patterns []string
	byFirst  *[256]uint32
	entries  []patEntry
}

func needsJSONEscape(s string) bool {
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return true
		}
	}
	return false
}

func isURLUnreserved(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~') {
			return false
		}
	}
	return true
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
	for _, v := range values {
		if len(v) < minLen {
			continue
		}
		all = append(all, v, encodeBase64(v))
		if !isURLUnreserved(v) {
			if q := url.QueryEscape(v); q != v {
				all = append(all, q)
			}
			if p := url.PathEscape(v); p != v {
				all = append(all, p)
			}
		}
		if needsJSONEscape(v) {
			if b, err := json.Marshal(v); err == nil {
				if j := string(b[1 : len(b)-1]); j != v {
					all = append(all, j)
				}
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
	} else if len(all) <= 65535 {
		var counts [256]uint32
		for _, p := range all {
			counts[p[0]]++
		}
		var byFirst [256]uint32
		var off [256]uint32
		var pos uint32
		for b, c := range counts {
			if c > 0 {
				byFirst[b] = (pos << 16) | (pos + c)
				off[b] = pos
				pos += c
			}
		}
		entries := make([]patEntry, len(all))
		for _, p := range all {
			b := p[0]
			idx := off[b]
			off[b] = idx + 1
			entries[idx] = patEntry{
				prefix: uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16 | uint32(p[3])<<24,
				s:      p,
			}
		}
		red.byFirst = &byFirst
		red.entries = entries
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

func (r *Redactor) hasMatch(s string) bool {
	if len(r.patterns) > 0 {
		for _, p := range r.patterns {
			if strings.Index(s, p) >= 0 {
				return true
			}
		}
		return false
	}
	if r.byFirst == nil {
		return true
	}
	limit := len(s) - r.minLen
	if limit < 0 {
		return false
	}
	byFirst := r.byFirst
	entries := r.entries
	_ = s[limit+3]
	for i := 0; i <= limit; i++ {
		span := byFirst[s[i]]
		if span == 0 {
			continue
		}
		start, end := span>>16, span&0xffff
		w := uint32(s[i+3])<<24 | uint32(s[i+2])<<16 | uint32(s[i+1])<<8 | uint32(s[i])
		for j := start; j < end; j++ {
			e := entries[j]
			if e.prefix == w && len(s)-i >= len(e.s) && s[i:i+len(e.s)] == e.s {
				return true
			}
		}
	}
	return false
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
