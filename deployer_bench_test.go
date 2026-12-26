package deployer

import (
	"fmt"
	"testing"
)

func BenchmarkValidateName(b *testing.B) {
	names := []string{"web", "billing-api-v2", "my-service-01", "a", "x-0-y-1-z-2"}
	b.ReportAllocs()
	for b.Loop() {
		for _, n := range names {
			if err := ValidateName(n); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkAppValidate(b *testing.B) {
	env := make(map[string]string, 24)
	for i := range 24 {
		env[fmt.Sprintf("APP_CONFIG_VAR_%02d", i)] = fmt.Sprintf("value-%d", i)
	}
	secrets := make(map[string]Secret, 12)
	for i := range 12 {
		secrets[fmt.Sprintf("APP_SECRET_KEY_%02d", i)] = NewSecret(fmt.Sprintf("super-secret-value-%d", i))
	}
	replicas := 3
	app := App{
		Name:           "billing-api-v2",
		Image:          "ghcr.io/acme/billing@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Env:            env,
		Secrets:        secrets,
		Command:        []string{"/app/server", "--addr", ":8080", "--workers", "4"},
		ReleaseCommand: []string{"/app/migrate", "up"},
		Port:           8080,
		HealthPath:     "/healthz",
		Replicas:       &replicas,
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := app.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}
