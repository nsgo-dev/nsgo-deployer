package k8s

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

func BenchmarkEscape(b *testing.B) {
	plain := []string{"production", "https://api.example.com/v1", "30s", "info", "/healthz"}
	withDollar := []string{"price=$100", "ref=$(OTHER)", "cost=$$50", "utf8=$日本語"}
	b.Run("plain", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, s := range plain {
				if escape(s) == "" {
					b.Fatal("empty")
				}
			}
		}
	})
	b.Run("dollar", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, s := range withDollar {
				if escape(s) == "" {
					b.Fatal("empty")
				}
			}
		}
	})
}

func BenchmarkLiteral(b *testing.B) {
	plain := []string{"production", "https://api.example.com/v1", "30s", "info", "/healthz"}
	withDollar := []string{"price=$$100", "ref=$(OTHER)", "cost=$$$$50"}
	b.Run("plain", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, s := range plain {
				if got, ok := literal(s); !ok || got == "" {
					b.Fatal(got, ok)
				}
			}
		}
	})
	b.Run("dollar", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, s := range withDollar {
				if got, _ := literal(s); got == "" {
					b.Fatal("empty")
				}
			}
		}
	})
}

func benchDeploymentObj(envCount int, ver string) map[string]any {
	env := make([]any, 0, envCount)
	for i := range envCount {
		env = append(env, map[string]any{
			"name":  fmt.Sprintf("VAR_%02d", i),
			"value": fmt.Sprintf("val-%s-%d", ver, i),
		})
	}
	return map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name": "web",
			"labels": map[string]any{
				appLabel:       "web",
				managedByLabel: fieldManager,
				releaseLabel:   "rel-" + ver,
			},
		},
		"spec": map[string]any{
			"replicas": int64(3),
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name":  "web",
							"image": "ghcr.io/acme/web:" + ver,
							"args":  []any{"serve", "--port", "8080"},
							"env":   env,
						},
					},
				},
			},
		},
	}
}

func BenchmarkMaskNative(b *testing.B) {
	m := newMask("web")
	m.red = redact.New("secret-token-value-1234", "another-secret-5678")
	doc := benchDeploymentObj(40, "v1")
	for i := range 40 {
		m.after[m.envPath(fmt.Sprintf("VAR_%02d", i))] = fmt.Sprintf("val-v1-%d", i)
	}
	b.ReportAllocs()
	for b.Loop() {
		if raw := m.native(doc); len(raw) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkFields(b *testing.B) {
	t := &Target{}
	m := newMask("web")
	m.red = redact.New("secret-token-value-1234")
	beforeDoc := benchDeploymentObj(60, "v1")
	afterDoc := benchDeploymentObj(60, "v2")
	for i := range 60 {
		p := m.envPath(fmt.Sprintf("VAR_%02d", i))
		m.before[p] = fmt.Sprintf("val-v1-%d", i)
		m.after[p] = fmt.Sprintf("val-v2-%d", i)
	}
	o := &object{
		kind: deployments,
		name: "web",
		live: &unstructured.Unstructured{Object: beforeDoc},
		want: afterDoc,
	}
	preview := &unstructured.Unstructured{Object: afterDoc}
	l := &live{container: "web"}
	b.ReportAllocs()
	for b.Loop() {
		got, err := t.fields(o, l, preview, m)
		if err != nil || len(got) == 0 {
			b.Fatal(got, err)
		}
	}
}

func BenchmarkVisible(b *testing.B) {
	doc := benchDeploymentObj(60, "v1")
	meta := doc["metadata"].(map[string]any)
	meta["resourceVersion"] = "123456"
	meta["uid"] = "00000000-0000-0000-0000-000000000001"
	meta["generation"] = int64(7)
	meta["namespace"] = "production"
	meta["annotations"] = map[string]any{
		templateAnnotation:                  `{"spec":{"containers":[{"name":"web"}]}}`,
		"deployment.kubernetes.io/revision": "7",
		"custom/keep":                       "yes",
	}
	meta["managedFields"] = []any{
		map[string]any{
			"manager":    fieldManager,
			"operation":  "Apply",
			"apiVersion": "apps/v1",
			"fieldsV1": map[string]any{
				"f:spec": map[string]any{
					"f:replicas": map[string]any{},
					"f:template": map[string]any{"f:spec": map[string]any{"f:containers": map[string]any{}}},
				},
			},
		},
	}
	doc["status"] = map[string]any{
		"observedGeneration": int64(7),
		"replicas":           int64(3),
		"updatedReplicas":    int64(3),
		"readyReplicas":      int64(3),
		"availableReplicas":  int64(3),
	}
	b.ReportAllocs()
	for b.Loop() {
		v := visible(doc)
		if v["status"] != nil {
			b.Fatal("status remained")
		}
	}
}

func BenchmarkPlainEnvAndMixed(b *testing.B) {
	doc := benchDeploymentObj(60, "v1")
	tpl := podTemplate(doc)
	names := make([]any, 60)
	envVars := make([]corev1.EnvVar, 60)
	for i := range 60 {
		n := fmt.Sprintf("VAR_%02d", i)
		names[i] = n
		envVars[i] = corev1.EnvVar{Name: n, Value: fmt.Sprintf("val-v1-%d", i)}
	}
	rec := map[string]any{
		"env":  names,
		"spec": tpl["spec"],
	}
	l := &live{container: "web", env: envVars, record: rec}
	w := &want{deployment: benchDeploymentObj(60, "v2")}
	b.Run("plainEnv", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if out := plainEnv(rec, "web"); len(out) != 60 {
				b.Fatalf("len=%d", len(out))
			}
		}
	})
	b.Run("mixed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if out := l.mixed(w); len(out) != 0 {
				b.Fatalf("len=%d", len(out))
			}
		}
	})
}
