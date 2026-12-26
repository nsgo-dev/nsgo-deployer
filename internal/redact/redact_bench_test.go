package redact

import (
	"fmt"
	"testing"
)

func sampleSecrets(n int) []string {
	out := make([]string, 0, n)
	for i := range n {
		switch i % 4 {
		case 0:
			out = append(out, fmt.Sprintf("sk_live_0123456789abcdef_%02d", i))
		case 1:
			out = append(out, fmt.Sprintf("postgres://app:p@ss/word+%02d@db.internal:5432/prod", i))
		case 2:
			out = append(out, fmt.Sprintf(`token"with\quotes_%02d`, i))
		case 3:
			out = append(out, fmt.Sprintf("-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC%02d\n-----END PRIVATE KEY-----", i))
		}
	}
	return out
}

const benchLogLineClean = `2026-12-26T12:34:56.789Z INFO http.server handled request method=GET path=/api/v1/deployments/web status=200 duration_ms=14.2`
const benchLogLineDirty = `2026-12-26T12:34:56.789Z ERROR auth failed for bearer=sk_live_0123456789abcdef_00 retry=1`

func BenchmarkNew(b *testing.B) {
	secrets := sampleSecrets(12)
	b.ReportAllocs()
	for b.Loop() {
		if r := New(secrets...); r == nil {
			b.Fatal("nil")
		}
	}
}

func BenchmarkString_Empty(b *testing.B) {
	r := New()
	b.ReportAllocs()
	for b.Loop() {
		if got := r.String(benchLogLineClean); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkString_Clean(b *testing.B) {
	for _, n := range []int{1, 5, 20} {
		b.Run(fmt.Sprintf("secrets=%d", n), func(b *testing.B) {
			r := New(sampleSecrets(n)...)
			b.ReportAllocs()
			for b.Loop() {
				if got := r.String(benchLogLineClean); len(got) == 0 {
					b.Fatal("empty")
				}
			}
		})
	}
}

func BenchmarkString_Match(b *testing.B) {
	r := New(sampleSecrets(10)...)
	b.ReportAllocs()
	for b.Loop() {
		if got := r.String(benchLogLineDirty); got == benchLogLineDirty {
			b.Fatal("not redacted")
		}
	}
}
