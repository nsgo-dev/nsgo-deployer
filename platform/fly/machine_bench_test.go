package fly

import (
	"fmt"
	"testing"
)

func sampleMachineConfig(image string, envCount int, mutate bool) map[string]any {
	env := make(map[string]any, envCount)
	for i := range envCount {
		v := fmt.Sprintf("val-%d", i)
		if mutate && i%5 == 0 {
			v = fmt.Sprintf("val-%d-new", i)
		}
		env[fmt.Sprintf("APP_VAR_%02d", i)] = v
	}
	return map[string]any{
		"image": image,
		"env":   env,
		"guest": map[string]any{
			"cpu_kind":  "shared",
			"cpus":      2,
			"memory_mb": 512,
		},
		"restart": map[string]any{"policy": "always"},
		"init":    map[string]any{"cmd": []any{"/app/web", "--addr", ":8080"}},
		"services": []any{
			map[string]any{
				"protocol":      "tcp",
				"internal_port": 8080,
				"autostart":     true,
				"autostop":      "stop",
				"ports": []any{
					map[string]any{"port": 80, "handlers": []any{"http"}, "force_https": true},
					map[string]any{"port": 443, "handlers": []any{"tls", "http"}},
				},
			},
		},
		"metadata": map[string]any{
			metaApp: "web",
		},
	}
}

func BenchmarkCompareAndMasked(b *testing.B) {
	before := sampleMachineConfig("ghcr.io/acme/web:v1", 30, false)
	after := sampleMachineConfig("ghcr.io/acme/web:v2", 30, true)
	envNames := make([]string, 30)
	for i := range 30 {
		envNames[i] = fmt.Sprintf("APP_VAR_%02d", i)
	}
	patched := []string{"guest/cpus", "services/0/concurrency", "mounts"}
	show := visible(envNames, patched, true)
	b.ReportAllocs()
	for b.Loop() {
		fields, err := compare(before, after, show)
		if err != nil || len(fields) == 0 {
			b.Fatal(fields, err)
		}
		if raw := masked(after, show); len(raw) == 0 {
			b.Fatal("empty")
		}
	}
}
