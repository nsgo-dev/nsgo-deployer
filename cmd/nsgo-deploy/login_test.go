package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignsInWithTheTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("FLY_CONFIG_DIR", dir)
	for _, name := range []string{"FLY_API_TOKEN", "RAILWAY_TOKEN", "RAILWAY_API_TOKEN"} {
		t.Setenv(name, "") // so that it is restored
		os.Unsetenv(name)
	}
	path := filepath.Join(dir, "nsgo-deployer.yaml")
	if err := os.WriteFile(path, []byte("app: {name: web, image: ghcr.io/acme/web:v1}\ntargets:\n  fly: {fly: {org: acme, region: nrt}}\n  rail: {railway: {project: p, environment: e}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"fly": "run fly auth login, or set FLY_API_TOKEN", "rail": "run railway login, or set RAILWAY_TOKEN"} {
		if _, _, err := f.Open(name, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte("access_token: from-the-tool\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Open("fly", ""); err != nil {
		t.Error(err)
	}
	t.Setenv("RAILWAY_TOKEN", "from-the-environment")
	if _, _, err := f.Open("rail", ""); err != nil {
		t.Error(err)
	}
}
