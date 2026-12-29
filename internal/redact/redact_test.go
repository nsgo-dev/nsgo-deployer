package redact

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type pathError struct{ path string }

func (e *pathError) Error() string { return "cannot read " + e.path }

func TestRedact(t *testing.T) {
	r := New("p@ss/word 1", "p@ss", `quo"te`, "1", "-----BEGIN KEY-----\nabcdefghijkl\n-----END KEY-----")
	in := strings.Join([]string{"p@ss/word 1", "p%40ss%2Fword+1", base64.StdEncoding.EncodeToString([]byte("p@ss/word 1")), `quo\"te`, "abcdefghijkl"}, "|")
	if got, want := r.String(in), strings.Join([]string{Mask, Mask, Mask, Mask, Mask}, "|"); got != want {
		t.Errorf("got %q", got)
	}
	if got := r.String("port 8081"); got != "port 8081" {
		t.Errorf("a short secret blanked ordinary text: %q", got)
	}
	cause := errors.New("bad p@ss")
	if err := r.Error(cause); strings.Contains(err.Error(), "p@ss") || !errors.Is(err, cause) {
		t.Errorf("got %v", err)
	}
	// Behind another error, as a target returns it. What is found by type is the original, but no step of unwrapping gives its text.
	typed := &pathError{"p@ss"}
	err := fmt.Errorf("applying: %w", r.Error(fmt.Errorf("open: %w", typed)))
	if found, ok := errors.AsType[*pathError](err); !ok || found != typed || !errors.Is(err, typed) {
		t.Errorf("the original is not found in %v", err)
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), "p@ss") {
			t.Errorf("unwrapping leads to %q", e)
		}
	}
	var none *Redactor
	if none.String("x") != "x" || New().String("x") != "x" || none.Error(nil) != nil {
		t.Error("an empty Redactor changed something")
	}
	// Many secrets exercise the bucketed prefix index path (>8 patterns).
	many := make([]string, 0, 15)
	for i := range 15 {
		many = append(many, fmt.Sprintf("secret-token-%02d/val", i))
	}
	mr := New(many...)
	if got := mr.String("ordinary log line without secrets"); got != "ordinary log line without secrets" {
		t.Errorf("changed clean line: %q", got)
	}
	if got := mr.String("leaked secret-token-14/val here"); got != "leaked [secret] here" {
		t.Errorf("did not redact match: %q", got)
	}
	if got := mr.String("short"); got != "short" {
		t.Errorf("short string changed: %q", got)
	}
	// Concurrent calls must be race-free during lazy Aho-Corasick and Replacer init.
	done := make(chan struct{}, 8)
	for range 8 {
		go func() {
			for range 50 {
				if mr.String("ordinary log line without secrets") != "ordinary log line without secrets" {
					t.Error("concurrent clean mismatch")
				}
				if mr.String("leaked secret-token-07/val here") != "leaked [secret] here" {
					t.Error("concurrent dirty mismatch")
				}
			}
			done <- struct{}{}
		}()
	}
	for range 8 {
		<-done
	}
}
