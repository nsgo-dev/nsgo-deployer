package argocd

import (
	"fmt"
	"strings"
	"testing"
)

func benchManifestYAML(name, image string, envCount int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  labels:
    app: %s
    tier: backend
spec:
  replicas: 3
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
    spec:
      initContainers:
        - name: migrate
          image: %s
          args: ["migrate", "up"]
      containers:
        - name: %s
          image: %s
          args: ["serve", "--port", "8080", "--workers", "4"]
          ports:
            - name: http
              containerPort: 8080
              protocol: TCP
          env:
`, name, name, name, name, image, name, image)
	for i := range envCount {
		fmt.Fprintf(&b, "            - name: APP_VAR_%02d\n              value: val-%02d\n", i, i)
	}
	b.WriteString(`          resources:
            requests:
              cpu: 250m
              memory: 256Mi
            limits:
              memory: 512Mi
          volumeMounts:
            - name: config
              mountPath: /etc/app
      volumes:
        - name: config
          configMap:
            name: app-config
`)
	return b.String()
}

func BenchmarkFindAndEdit_Kustomize(b *testing.B) {
	m := memory{
		"apps/web/kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../base
images:
  - name: ghcr.io/acme/web
    newTag: 2.8.1
  - name: ghcr.io/acme/sidecar
    newTag: 1.4.0
`,
		"base/kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - deployment.yaml
  - worker.yaml
`,
		"base/deployment.yaml": benchManifestYAML("web", "ghcr.io/acme/web:2.8.1", 40),
		"base/worker.yaml":     benchManifestYAML("worker", "ghcr.io/acme/web:2.8.1", 40),
	}
	rs, err := find(b.Context(), m, kustomized)
	if err != nil {
		b.Fatal(err)
	}
	set, err := choose(rs, "ghcr.io/acme/web:2.8.1")
	if err != nil {
		b.Fatal(err)
	}
	targetIDs := ids(set)

	b.Run("Find", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got, err := find(b.Context(), m, kustomized)
			if err != nil || len(got) == 0 {
				b.Fatal(got, err)
			}
		}
	})
	b.Run("Edit", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got, err := edit(b.Context(), m, kustomized, targetIDs, "ghcr.io/acme/web:2.9.0")
			if err != nil || len(got.files) != 1 {
				b.Fatal(got, err)
			}
		}
	})
}

func BenchmarkParseTree(b *testing.B) {
	var sb strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&sb, "100644 blob %040x\tapps/service-%02d/manifests/file-%04d.yaml\x00", i+1, i%20, i)
	}
	out := sb.String()
	b.ReportAllocs()
	for b.Loop() {
		got := parseTree(out)
		if len(got) != 2000 {
			b.Fatalf("len=%d", len(got))
		}
	}
}

func BenchmarkEditsOffset(b *testing.B) {
	data := []byte(benchManifestYAML("web", "ghcr.io/acme/web:2.8.1", 200))
	b.ReportAllocs()
	for b.Loop() {
		f := &edits{data: data, eol: "\n"}
		for line := 10; line <= 400; line += 20 {
			if off := f.offset(line, 15); off <= 0 {
				b.Fatalf("line %d off=%d", line, off)
			}
		}
	}
}
