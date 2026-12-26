package railway

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkSeenLinesAdd_SteadyState(b *testing.B) {
	s := newSeen()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	tag := &struct {
		Instance string `json:"deploymentInstanceId"`
	}{Instance: "inst-1"}
	// Fill to capacity (2*maxLogLines = 10000).
	for i := range 2 * maxLogLines {
		s.add(logEntry{
			Timestamp: base.Add(time.Duration(i) * time.Millisecond),
			Message:   fmt.Sprintf("line %d", i),
			Tags:      tag,
		})
	}
	next := 2 * maxLogLines
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		next++
		if !s.add(logEntry{
			Timestamp: base.Add(time.Duration(next) * time.Millisecond),
			Message:   "steady state log line",
			Tags:      tag,
		}) {
			b.Fatal("expected new")
		}
	}
}
