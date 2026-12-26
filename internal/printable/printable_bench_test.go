package printable

import "testing"

const (
	benchCleanASCII = `2026-12-26T12:34:56.789Z INFO http.server handled request method=GET path=/api/v1/deployments/web status=200 duration_ms=14.2`
	benchUnicode    = `2026-12-26T12:34:56Z 部署服务 web-prod 完成，状态：运行中 (2/3 就绪) déjà vu`
	benchHidden     = "2026-12-26 INFO user=alice\u202ebob\x1b[2K status=ok\r\x00"
	benchANSI       = "\x1b[32m INFO\x1b[0m \x1b[1;38;5;9m[http]\x1b[m GET /api/v1/healthz 200 OK\t1.4ms"
)

func BenchmarkText_CleanASCII(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if got := Text(benchCleanASCII, "\t"); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkText_Unicode(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if got := Text(benchUnicode, "\t"); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkText_HiddenChars(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if got := Text(benchHidden, "\t"); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkLogLine_Plain(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if got := LogLine(benchCleanASCII); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkLogLine_ANSI(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if got := LogLine(benchANSI); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}
