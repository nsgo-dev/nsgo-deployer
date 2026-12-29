// Package printable makes text from project files and platforms safe to show. Such text is untrusted: a control or bidirectional character could reorder or hide part of a plan that a person is about to confirm.
package printable

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var colour = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// LogLine is Text for a line of a program's output. Programs colour theirs, and Fly colours its own, so codes that only set a colour or a weight are left out.
func LogLine(s string) string { return Text(stripColor(s), "\t") }

func stripColor(s string) string {
	if strings.IndexByte(s, '\x1b') < 0 {
		return s
	}
	return colour.ReplaceAllString(s, "")
}

// Text shows every character of s that would not appear as itself as an escape, except those in keep. The wide space of Chinese and Japanese text is one that does.
func Text(s, keep string) string {
	first := -1
	for i, r := range s {
		if r >= 0x20 && r <= 0x7e {
			continue
		}
		if !unicode.IsPrint(r) && r != '\u3000' && !strings.ContainsRune(keep, r) {
			first = i
			break
		}
	}
	if first < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	start := 0
	if utf8.ValidString(s[:first]) {
		b.WriteString(s[:first])
		start = first
	}
	var qbuf [16]byte
	for _, r := range s[start:] {
		if r >= 0x20 && r <= 0x7e {
			b.WriteByte(byte(r))
		} else if !unicode.IsPrint(r) && r != '\u3000' && !strings.ContainsRune(keep, r) {
			q := strconv.AppendQuoteRune(qbuf[:0], r)
			b.Write(q[1 : len(q)-1])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
