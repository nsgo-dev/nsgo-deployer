package fly

import (
	"fmt"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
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

func BenchmarkRenderAndRedactJSON(b *testing.B) {
	t := &Target{
		cfg: Config{
			Org:          "personal",
			Region:       "nrt",
			CPUs:         2,
			MemoryMB:     512,
			Public:       true,
			MachinePatch: []byte(`{"auto_destroy":false,"metrics":{"port":9091,"path":"/metrics"}}`),
		},
	}
	t.hide("sk_live_0123456789abcdef", "postgres://user:pass@host/db", "jwt-secret-key-value")
	live := sampleMachineConfig("ghcr.io/acme/web:v1", 30, false)
	env := make(map[string]string, 30)
	for i := range 30 {
		env[fmt.Sprintf("APP_VAR_%02d", i)] = fmt.Sprintf("val-%d", i)
	}
	app := deployer.App{
		Name:       "web",
		Image:      "ghcr.io/acme/web:v2",
		Env:        env,
		Secrets:    map[string]deployer.Secret{"API_KEY": deployer.NewSecret("sk_live_0123456789abcdef")},
		Command:    []string{"/app/web", "--addr", ":8080"},
		Port:       8080,
		HealthPath: "/healthz",
	}
	b.Run("Render", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cfg, err := t.render(app, live)
			if err != nil || cfg == nil {
				b.Fatal(cfg, err)
			}
		}
	})
	envNames := sortedKeys(env)
	show := visible(envNames, patchPaths(t.cfg.MachinePatch), true)
	doc := masked(live, show)
	b.Run("RedactJSON_Clean", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if out := t.redactJSON(doc); len(out) == 0 {
				b.Fatal("empty")
			}
		}
	})
}
