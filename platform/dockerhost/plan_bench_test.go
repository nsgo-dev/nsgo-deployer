package dockerhost

import (
	"fmt"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

func benchRelease(ver string, envCount int) (release, map[string]string) {
	env := make(map[string]string, envCount)
	values := make(map[string]string, envCount+4)
	for i := range envCount {
		k := fmt.Sprintf("APP_VAR_%02d", i)
		v := fmt.Sprintf("val-%s-%d", ver, i)
		env[k] = v
		values[k] = v
	}
	secrets := []string{"API_KEY", "DB_URL", "JWT_KEY", "STRIPE_KEY"}
	for _, k := range secrets {
		values[k] = "secret-" + k
	}
	rel := release{
		ID:         "20261229-120000-abcdef12",
		Time:       time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		Image:      "ghcr.io/acme/web:" + ver,
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		ImageID:    "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		Env:        env,
		Secrets:    secrets,
		Command:    []string{"/app/web", "--addr", ":8080"},
		Port:       8080,
		HealthPath: "/healthz",
		MemoryMB:   512,
		CPUs:       1.5,
	}
	return rel, values
}

func BenchmarkCompare(b *testing.B) {
	oldRel, oldValues := benchRelease("v1", 40)
	wantRel, wantValues := benchRelease("v2", 40)
	info := &container.InspectResponse{
		ID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Config: &container.Config{
			Image: oldRel.Image,
		},
		HostConfig: &container.HostConfig{
			Resources: container.Resources{
				Memory:   int64(oldRel.MemoryMB) << 20,
				NanoCPUs: nanoCPUs(oldRel.CPUs),
			},
		},
	}
	b.ReportAllocs()
	for b.Loop() {
		fields, err := compare(oldRel, info, oldValues, wantRel, wantValues)
		if err != nil || len(fields) == 0 {
			b.Fatal(fields, err)
		}
	}
}

func BenchmarkContainerSpecAndNative(b *testing.B) {
	rel, values := benchRelease("v2", 40)
	history := []release{rel, rel, rel}
	b.ReportAllocs()
	for b.Loop() {
		spec := containerSpec("web", "web.2.1", 2, rel, history, values, policyTrial)
		if raw := native(spec); len(raw) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkSettings(b *testing.B) {
	cfg := &container.Config{
		User:       "1000",
		Hostname:   "shop",
		Cmd:        []string{"serve", "--port", "8080"},
		Entrypoint: []string{"/run.sh"},
		WorkingDir: "/srv",
		Env:        []string{"PATH=/bin", "LOG_LEVEL=info"},
		Labels:     map[string]string{"app": "shop", "tier": "backend"},
	}
	b.ReportAllocs()
	for b.Loop() {
		if out := settings(cfg); len(out) == 0 {
			b.Fatal("empty")
		}
	}
}
