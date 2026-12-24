package redact

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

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
	var none *Redactor
	if none.String("x") != "x" || New().String("x") != "x" || none.Error(nil) != nil {
		t.Error("an empty Redactor changed something")
	}
}
