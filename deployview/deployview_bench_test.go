package deployview

import (
	"fmt"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

func BenchmarkLinesWith_SteadyState(b *testing.B) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	init := make([]deployer.LogLine, maxLines)
	for i := range init {
		init[i] = deployer.LogLine{Time: now.Add(time.Duration(i) * time.Millisecond), Instance: "web-1", Text: "GET /api/v1/health 200 OK"}
	}
	batch := make([]deployer.LogLine, 10)
	for i := range batch {
		batch[i] = deployer.LogLine{Time: now.Add(time.Duration(i) * time.Second), Instance: "web-1", Text: "POST /api/v1/orders 201 Created duration=12ms"}
	}
	k := lines{}.with(init)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		k = k.with(batch)
	}
	if len(k.all) != maxLines {
		b.Fatalf("len=%d", len(k.all))
	}
}

func BenchmarkLinesText(b *testing.B) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	init := make([]deployer.LogLine, maxLines)
	for i := range init {
		init[i] = deployer.LogLine{Time: now.Add(time.Duration(i) * time.Second), Instance: "web-7f8b9c-abcde", Text: "INFO request completed status=200 path=/api/v1/items"}
	}
	k := lines{}.with(init)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if s := k.text(); len(s) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkTailAddTake(b *testing.B) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	red := redact.New("sk_live_0123456789abcdef", "postgres://user:pass@host/db", "jwt-secret-key-value")
	raw := []deployer.LogLine{
		{Time: now, Instance: "web-1", Text: "2026-12-26 INFO handled GET /api/v1/status 200 4ms"},
		{Time: now, Instance: "web-1", Text: "\x1b[32mINFO\x1b[0m worker heartbeat queue=default depth=0"},
		{Time: now, Instance: "web-2", Text: "2026-12-26 WARN slow query duration=215ms table=orders"},
		{Time: now, Instance: "web-2", Text: "2026-12-26 ERROR auth rejected token=sk_live_0123456789abcdef"},
	}
	var t tail
	t.hidden = red
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for i := range 250 {
			t.add(raw[i%len(raw)])
		}
		got := t.take()
		if len(got) != 250 {
			b.Fatalf("len=%d", len(got))
		}
	}
}

func BenchmarkClock(b *testing.B) {
	ts := time.Date(2026, 12, 26, 15, 4, 5, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		if s := clock(ts); len(s) != 8 {
			b.Fatal(s)
		}
	}
}

func BenchmarkStatusShownCompare(b *testing.B) {
	a := statusShown{
		Status: deployer.Status{
			State:    deployer.Running,
			Release:  "20261226-120000-abcdef",
			Image:    "ghcr.io/acme/web@sha256:0123456789abcdef",
			Ready:    3,
			Wanted:   3,
			URLs:     []string{"https://web.example.com", "https://api.example.com"},
			Problems: nil,
		},
		known: true,
	}
	c := a
	c.URLs = append([]string(nil), a.URLs...)
	b.ReportAllocs()
	for b.Loop() {
		if !statusShownEqual(a, c) {
			b.Fatal("not equal")
		}
	}
}

func BenchmarkReleasesCompare(b *testing.B) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	a := make([]deployer.Release, 50)
	c := make([]deployer.Release, 50)
	for i := range a {
		r := deployer.Release{
			ID:      fmt.Sprintf("20261226-1200%02d-abcdef", i),
			Image:   fmt.Sprintf("ghcr.io/acme/web:v1.%d.0", i),
			Time:    now.Add(-time.Duration(i) * time.Hour),
			Current: i == 0,
			Healthy: i%3 != 1,
		}
		a[i], c[i] = r, r
	}
	b.ReportAllocs()
	for b.Loop() {
		if !releasesEqual(a, c) {
			b.Fatal("not equal")
		}
	}
}
