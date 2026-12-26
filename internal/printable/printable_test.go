package printable

import "testing"

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io/acme/web:2.8.1": "ghcr.io/acme/web:2.8.1",
		"部署 déjà":                "部署 déjà",
		"部署\u3000完成":             "部署\u3000完成",
		"a\u00a0b":               `a\u00a0b`,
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

func TestLogLine(t *testing.T) {
	for in, want := range map[string]string{
		"\x1b[32m INFO\x1b[0m Starting\tinit": " INFO Starting\tinit",
		"\x1b[1;38;5;9mred\x1b[m":             "red",
		"a\x1b[2Kb\x1b[1Ac\r":                 `a\x1b[2Kb\x1b[1Ac\r`,
		"\x1b\x1b[32mhi\x1b[0m":               `\x1bhi`,
		"plain log line\tno color":            "plain log line\tno color",
		"broken\x1b[32":                       `broken\x1b[32`,
	} {
		if got := LogLine(in); got != want {
			t.Errorf("LogLine(%q) = %q, want %q", in, got, want)
		}
	}
}
