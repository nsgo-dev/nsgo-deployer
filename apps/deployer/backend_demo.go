//go:build demo

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/demo"
	"github.com/nsgo-dev/nsgo/core"
)

// openStore keeps what is typed into the demo in memory. The system's store is the one the real app uses, under the same names.
func openStore(*core.Scope) secretStore { return &memoryStore{held: map[string]string{}} }

type memoryStore struct {
	mu   sync.Mutex
	held map[string]string
}

func (s *memoryStore) Get(account string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.held[account]
	return v, ok, nil
}

func (s *memoryStore) Set(account, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[account] = value
	return nil
}

func (s *memoryStore) Delete(account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.held, account)
	return nil
}

// platforms is a build of the app for trying it out: go run -tags demo ./apps/deployer. It reads any project file as one with the targets below, and deploys to memory.
func platforms() backend {
	live := deployer.App{Name: "web", Image: "ghcr.io/acme/web:2.8.1", Env: map[string]string{"LOG_LEVEL": "debug"}, Port: 8080, HealthPath: "/healthz", Replicas: new(3)}
	next := deployer.App{Name: "web", Image: "ghcr.io/acme/web:2.9.0", Env: map[string]string{"LOG_LEVEL": "info", "FEATURE_CART": "on"}, Port: 8080, HealthPath: "/healthz", Replicas: new(3)}
	targets := []target{
		{Name: "production", Platform: "Fly", App: "web", Destination: "Fly.io organization acme, region nrt", Needs: []need{{Kind: needLogin, Account: "login/fly", Or: true}, {Kind: needTool, Account: "tool/fly", For: "fly", Or: true}, {Kind: needToken, Account: "fly/acme", Or: true}, {Kind: needAppSecret, Account: "DATABASE_URL", Optional: true}}},
		{Name: "staging", Platform: "Kubernetes", App: "web", Destination: "Kubernetes context arn:aws:eks:eu-central-1:123456789012:cluster/staging-main at https://0123456789ABCDEF0123456789ABCDEF.gr7.eu-central-1.eks.amazonaws.com, namespace acme-storefront-staging", Needs: []need{{Kind: needKubeconfig, Account: "kubeconfig", Optional: true}, {Kind: needAppSecret, Account: "DATABASE_URL", Optional: true}}},
		{Name: "office", Platform: "Docker", App: "web", Destination: "Docker on deploy@192.0.2.10:22", Needs: []need{{Kind: needKeyFile, Account: "ssh/deploy@192.0.2.10:22/key", Or: true}, {Kind: needPassphrase, Account: "ssh/deploy@192.0.2.10:22/passphrase", Optional: true}, {Kind: needPassword, Account: "ssh/deploy@192.0.2.10:22/password", Or: true}}},
		{Name: "canary", Platform: "Kubernetes", App: "web", Destination: "Kubernetes context acme-canary at https://canary.k8s.example.com, namespace web"},
		{Name: "legacy", Platform: "Kubernetes", App: "web", Destination: "Kubernetes context acme-prod at https://prod.k8s.example.com, namespace web"},
		{Name: "cluster", Platform: "Argo CD", App: "web", Destination: "Argo CD application argocd/web, Kubernetes context acme-prod at https://prod.k8s.example.com, repository github.com/acme/deploy", Needs: []need{{Kind: needKubeconfig, Account: "kubeconfig", Optional: true}}},
	}
	helper := &helperQuestion{Destination: targets[1].Destination, Kubeconfig: "~/.kube/config", Command: "aws", Args: []string{"--region", "eu-central-1", "eks", "get-token", "--cluster-name", "staging-main", "--output", "json"}, Env: []string{"AWS_PROFILE=staging"}}
	hostKey := &hostKeyQuestion{Server: "deploy@192.0.2.10:22", Key: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoDemoDemoDemoDemoDemoDemoDemoDemoDemoDemo", Fingerprint: "SHA256:uNiVztksCsDhcc0u9e8BrsJ9qfTqGJQqMvvZ5GJ4z9w"}

	var mu sync.Mutex
	open := map[string]*demo.Target{}
	return backend{
		Load: func(file string) ([]target, error) {
			if _, err := os.Stat(file); err != nil {
				return nil, err
			}
			if filepath.Base(filepath.Dir(file)) == "broken" {
				return nil, errors.New(`nsgo-deployer.yaml: targets.production: unknown field "regoin"`)
			}
			return slices.Clone(targets), nil
		},
		Resolve: func(_, name, _ string) (string, error) {
			i := slices.IndexFunc(targets, func(t target) bool { return t.Name == name })
			return targets[i].Destination, nil
		},
		Open: func(ctx context.Context, file, name string, with connection) (deployer.Target, deployer.App, error) {
			select {
			case <-ctx.Done():
				return nil, deployer.App{}, ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
			switch {
			case name == "staging" && !with.Helpers[helper.digest()]:
				return nil, deployer.App{}, helper
			case name == "office" && with.HostKeys[hostKey.Server] != hostKey.Key:
				return nil, deployer.App{}, hostKey
			}
			mu.Lock()
			defer mu.Unlock()
			t := open[file+name]
			if t == nil {
				t = demo.New(live, 900*time.Millisecond)
				if name == "production" {
					t.Drift(5)
				}
				if name == "cluster" {
					t.UseGit()
				}
				if name == "legacy" {
					t.Foreign()
				}
				open[file+name] = t
			}
			app := next
			if name == "canary" {
				app.Image = "ghcr.io/acme/web:2.9.1-broken"
			}
			if name == "cluster" {
				app.Image = "ghcr.io/acme/web:2.9.0-pending"
			}
			if name == "production" {
				app.ReleaseCommand = []string{"/app/web", "migrate"}
			}
			if name == "production" || name == "staging" {
				app.Secrets = map[string]deployer.Secret{"DATABASE_URL": with.Secrets["DATABASE_URL"]}
			}
			if with.Adopt != "" {
				return t.Adopt(), app, nil
			}
			return t, app, nil
		},
		Create: func(file string, _ newProject) error {
			f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			return f.Close()
		},
		Login: func(ctx context.Context, _, _ string, _ func(string)) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(3 * time.Second):
				return "demo", nil
			}
		},
		Tool: func(context.Context, string) (string, error) { return "dev@acme.example", nil },
	}
}
