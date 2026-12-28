package railway

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func BenchmarkParseRecord(b *testing.B) {
	msgMatch := "Deploy web: ghcr.io/acme/web:v2 (nsgo-deployer/1 app=web env=LOG_LEVEL,PORT,REGION secrets=API_KEY,DB_URL command release ports=8080 previous=dep-123 worked=dep-100,dep-101)"
	msgMiss := "Dashboard edit: updated environment variables for worker service"
	b.Run("match", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := parseRecord(msgMatch, "web"); !ok {
				b.Fatal("expected match")
			}
		}
	})
	b.Run("miss", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := parseRecord(msgMiss, "web"); ok {
				b.Fatal("unexpected match")
			}
		}
	})
}

func BenchmarkReadHistory(b *testing.B) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	patches := make([]patch, 200)
	otherPatch := json.RawMessage(`{"svc-other":{"variables":{"FOO":"bar"}}}`)
	ourPatch := json.RawMessage(`{"svc-web":{"variables":{"LOG_LEVEL":"info"},"deploy":{"startCommand":"./web"}}}`)
	for i := range patches {
		at := now.Add(-time.Duration(i) * time.Minute)
		p := patch{
			ID:        fmt.Sprintf("patch-%03d", i),
			Status:    "COMMITTED",
			Message:   fmt.Sprintf("Deploy other: v%d (nsgo-deployer/1 app=other env=A,B)", i),
			CreatedAt: at,
			AppliedAt: &at,
			Patch:     environmentTouched{"services": otherPatch},
		}
		if i == 150 {
			p.Message = "Deploy web: v1 (nsgo-deployer/1 app=web env=LOG_LEVEL,PORT secrets=API_KEY command previous=dep-1)"
			p.Patch = environmentTouched{"services": ourPatch}
		} else if i%20 == 0 {
			p.Message = "Manual edit in dashboard"
			p.Patch = environmentTouched{"services": ourPatch}
		}
		patches[i] = p
	}
	b.ReportAllocs()
	for b.Loop() {
		h := readHistory(patches, "web", "svc-web")
		if !h.known || h.others == 0 {
			b.Fatalf("unexpected history: %+v", h)
		}
	}
}
