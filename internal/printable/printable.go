// Package printable makes text from project files and platforms safe to show. Such text is untrusted: a control or bidirectional character could reorder or hide part of a plan that a person is about to confirm.
package printable

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var colour = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// LogLine is Text for a line of a program's output. Programs colour theirs, and Fly colours its own, so codes that only set a colour or a weight are left out.
func LogLine(s string) string { return Text(colour.ReplaceAllString(s, ""), "\t") }

// Text shows every character of s that would not appear as itself as an escape, except those in keep. The wide space of Chinese and Japanese text is one that does.
func Text(s, keep string) string {
	hidden := func(r rune) bool { return !unicode.IsPrint(r) && r != '\u3000' && !strings.ContainsRune(keep, r) }
	if !strings.ContainsFunc(s, hidden) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if hidden(r) {
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
