package printable

import "testing"

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io/acme/web:2.8.1": "ghcr.io/acme/web:2.8.1",
		"部署 déjà":                "部署 déjà",
		"a\u202eb":               `a\u202eb`,
		"a\u200bb":               `a\u200bb`,
		"a\x1b[2Kb":              `a\x1b[2Kb`,
		"a\rb\x00":               `a\rb\x00`,
		"a\nb\tc":                "a\nb" + `\t` + "c",
	} {
		if got := Text(in, "\n"); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}
