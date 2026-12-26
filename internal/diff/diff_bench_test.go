package diff

import (
	"fmt"
	"strings"
	"testing"
)

func sampleK8sDeployment(image string, replicas int, envCount int, mutateEnv bool) map[string]any {
	env := make([]any, 0, envCount)
	for i := range envCount {
		val := fmt.Sprintf("val-%d", i)
		if mutateEnv && i%10 == 0 {
			val = fmt.Sprintf("val-%d-updated", i)
		}
		if i%5 == 0 {
			env = append(env, map[string]any{
				"name": fmt.Sprintf("SECRET_%02d", i),
				"valueFrom": map[string]any{
					"secretKeyRef": map[string]any{
						"name": "web-secret-20261226",
						"key":  fmt.Sprintf("SECRET_%02d", i),
					},
				},
			})
		} else {
			env = append(env, map[string]any{
				"name":  fmt.Sprintf("VAR_%02d", i),
				"value": val,
			})
		}
	}
	return map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name": "web",
			"labels": map[string]any{
				"app.kubernetes.io/name":       "web",
				"app.kubernetes.io/managed-by": "nsgo-deployer",
				"nsgo-deployer/release":        "20261226-120000-abcdef",
			},
			"annotations": map[string]any{
				"nsgo-deployer/release": "20261226-120000-abcdef",
			},
		},
		"spec": map[string]any{
			"replicas":        replicas,
			"minReadySeconds": 5,
			"selector": map[string]any{
				"matchLabels": map[string]any{
					"app.kubernetes.io/name": "web",
				},
			},
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{
						"app.kubernetes.io/name":       "web",
						"app.kubernetes.io/managed-by": "nsgo-deployer",
						"nsgo-deployer/release":        "20261226-120000-abcdef",
					},
				},
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name":  "web",
							"image": image,
							"args":  []any{"serve", "--port", "8080", "--workers", "4"},
							"ports": []any{
								map[string]any{"name": "http", "containerPort": 8080, "protocol": "TCP"},
							},
							"env": env,
							"readinessProbe": map[string]any{
								"httpGet": map[string]any{
									"path": "/healthz",
									"port": 8080,
								},
							},
							"resources": map[string]any{
								"requests": map[string]any{"cpu": "250m", "memory": "256Mi"},
								"limits":   map[string]any{"cpu": "1000m", "memory": "512Mi"},
							},
						},
					},
				},
			},
		},
	}
}

func BenchmarkFields_K8sUpdate(b *testing.B) {
	before := sampleK8sDeployment("ghcr.io/acme/web:v1", 3, 40, false)
	after := sampleK8sDeployment("ghcr.io/acme/web:v2", 4, 40, true)
	show := func(p string) bool { return !strings.Contains(p, "SECRET_") }
	b.ReportAllocs()
	for b.Loop() {
		changes, err := Fields(before, after, show)
		if err != nil || len(changes) == 0 {
			b.Fatal(changes, err)
		}
	}
}

func BenchmarkFields_K8sIdentical(b *testing.B) {
	before := sampleK8sDeployment("ghcr.io/acme/web:v1", 3, 40, false)
	after := sampleK8sDeployment("ghcr.io/acme/web:v1", 3, 40, false)
	show := func(string) bool { return true }
	b.ReportAllocs()
	for b.Loop() {
		changes, err := Fields(before, after, show)
		if err != nil || len(changes) != 0 {
			b.Fatal(changes, err)
		}
	}
}

func BenchmarkFields_Create(b *testing.B) {
	after := sampleK8sDeployment("ghcr.io/acme/web:v1", 3, 40, false)
	show := func(string) bool { return true }
	b.ReportAllocs()
	for b.Loop() {
		changes, err := Fields(nil, after, show)
		if err != nil || len(changes) == 0 {
			b.Fatal(changes, err)
		}
	}
}

func BenchmarkFields_Struct(b *testing.B) {
	type doc struct {
		Image      string            `json:"image"`
		Command    []string          `json:"command,omitempty"`
		Port       int               `json:"port,omitempty"`
		HealthPath string            `json:"healthPath,omitempty"`
		MemoryMB   int               `json:"memoryMB,omitempty"`
		CPUs       float64           `json:"cpus,omitempty"`
		Env        map[string]string `json:"env,omitempty"`
	}
	envA := make(map[string]string, 30)
	envB := make(map[string]string, 30)
	for i := range 30 {
		k := fmt.Sprintf("VAR_%02d", i)
		envA[k] = fmt.Sprintf("value-%d", i)
		envB[k] = fmt.Sprintf("value-%d", i)
	}
	envB["VAR_05"] = "changed"
	envB["VAR_NEW"] = "added"
	before := doc{Image: "ghcr.io/acme/web:v1", Command: []string{"serve", "--port", "8080"}, Port: 8080, HealthPath: "/up", MemoryMB: 512, CPUs: 1.5, Env: envA}
	after := doc{Image: "ghcr.io/acme/web:v2", Command: []string{"serve", "--port", "8080"}, Port: 8080, HealthPath: "/up", MemoryMB: 1024, CPUs: 2.0, Env: envB}
	show := func(string) bool { return true }
	b.ReportAllocs()
	for b.Loop() {
		changes, err := Fields(before, after, show)
		if err != nil || len(changes) == 0 {
			b.Fatal(changes, err)
		}
	}
}
