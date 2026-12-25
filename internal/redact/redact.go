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
)

// Mask replaces a hidden value.
const Mask = "[secret]"

// minLen keeps a secret such as "1" from blanking every digit in a message. Shorter values are too weak to protect this way.
const minLen = 4

// Redactor replaces a fixed set of values. The zero value and nil replace nothing.
type Redactor struct{ r *strings.Replacer }

// New builds a Redactor for values and the encodings they commonly travel in.
func New(values ...string) *Redactor {
	var all []string
	for _, v := range values {
		if len(v) < minLen {
			continue
		}
		all = append(all, v, base64.StdEncoding.EncodeToString([]byte(v)), url.QueryEscape(v), url.PathEscape(v))
		if b, err := json.Marshal(v); err == nil {
			all = append(all, string(b[1:len(b)-1]))
		}
		// Logs are read line by line, so each line of a multi-line key has to match by itself.
		for line := range strings.Lines(v) {
			if line = strings.TrimSpace(line); len(line) >= 8 {
				all = append(all, line)
			}
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	// Longest first, so a value that contains another is replaced whole.
	slices.SortStableFunc(all, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	pairs := make([]string, 0, 2*len(all))
	for _, v := range all {
		pairs = append(pairs, v, Mask)
	}
	return &Redactor{strings.NewReplacer(pairs...)}
}

// String returns s with every known value replaced.
func (r *Redactor) String(s string) string {
	if r == nil || r.r == nil {
		return s
	}
	return r.r.Replace(s)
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
