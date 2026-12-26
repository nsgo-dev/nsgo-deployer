package project

import "testing"

const benchProjectYAML = `
app:
  name: web
  image: ghcr.io/example/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  env:
    LOG_LEVEL: info
    REGION: eu
    HTTP_TIMEOUT: "30s"
    WORKERS: "4"
    FEATURE_A: "true"
    FEATURE_B: "false"
    CACHE_TTL: "300"
    METRICS_ADDR: ":9090"
    OTEL_SERVICE: web-api
    TZ: UTC
  secrets:
    - API_KEY
    - DATABASE_URL
    - REDIS_PASSWORD
    - JWT_SIGNING_KEY
    - STRIPE_SECRET
  command: ["/app/web", "--addr", ":8080"]
  releaseCommand: ["/app/migrate", "up"]
  port: 8080
  healthPath: /up
targets:
  production:
    fly: {org: personal, region: nrt, public: true}
    env: {LOG_LEVEL: warn, WORKERS: "8"}
    replicas: 3
  box:
    dockerhost: {host: box.example.com, user: deploy, registry: {server: ghcr.io, username: me}}
    env: {LOG_LEVEL: info}
  staging:
    k8s: {context: kind-dev, namespace: web, deploymentPatch: {spec: {minReadySeconds: 5}}}
    env: {LOG_LEVEL: debug}
    replicas: 2
  cluster:
    argocd: {repository: "git@github.com:acme/deploy.git", context: prod, application: shop-prod, deployment: storefront, pullRequest: true}
  railway-prod:
    railway: {project: proj-123, environment: production, registryUser: me}
    env: {LOG_LEVEL: warn}
`

func BenchmarkParse(b *testing.B) {
	data := []byte(benchProjectYAML)
	b.ReportAllocs()
	for b.Loop() {
		f, err := Parse(data)
		if err != nil || len(f.Targets) != 5 {
			b.Fatal(f, err)
		}
	}
}
