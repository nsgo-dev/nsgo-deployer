// Package printable makes text from project files and platforms safe to show. Such text is untrusted: a control or bidirectional character could reorder or hide part of a plan that a person is about to confirm.
package printable

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// LogLine is Text for a line of a program's output. Programs colour theirs, and Fly colours its own, so codes that only set a colour or a weight are left out.
func LogLine(s string) string { return Text(stripColor(s), "\t") }

// stripColor removes ANSI SGR sequences (\x1b\[[0-9;]*m) without regex overhead or allocation when none are present.
func stripColor(s string) string {
	i := strings.IndexByte(s, '\x1b')
	if i < 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for i < len(s) {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
				j++
			}
			if j < len(s) && s[j] == 'm' {
				if b.Cap() == 0 {
					b.Grow(len(s))
				}
				b.WriteString(s[last:i])
				last = j + 1
				i = last
				if next := strings.IndexByte(s[i:], '\x1b'); next < 0 {
					break
				} else {
					i += next
				}
				continue
			}
		}
		i++
		if next := strings.IndexByte(s[i:], '\x1b'); next < 0 {
			break
		} else {
			i += next
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// Text shows every character of s that would not appear as itself as an escape, except those in keep. The wide space of Chinese and Japanese text is one that does.
func Text(s, keep string) string {
	validUTF8 := true
	i := 0
	for i < len(s) {
		c := s[i]
		if c >= 0x20 && c <= 0x7e {
			i++
			continue
		}
		if c < utf8.RuneSelf {
			if strings.IndexByte(keep, c) >= 0 {
				i++
				continue
			}
			break
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			validUTF8 = false
		}
		if !unicode.IsPrint(r) && r != '\u3000' && !strings.ContainsRune(keep, r) {
			break
		}
		i += size
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	start := 0
	if validUTF8 {
		b.WriteString(s[:i])
		start = i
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
