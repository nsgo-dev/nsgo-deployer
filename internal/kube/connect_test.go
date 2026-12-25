package kube

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKubeconfigHelper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	ran := filepath.Join(t.TempDir(), "ran")
	config := `{"apiVersion": "v1", "kind": "Config", "current-context": "c",
		"clusters": [{"name": "c", "cluster": {"server": "https://127.0.0.1:1"}}],
		"contexts": [{"name": "c", "context": {"cluster": "c", "user": "u", "namespace": "shop"}}],
		"users": [{"name": "u", "user": {"exec": {"apiVersion": "client.authentication.k8s.io/v1", "interactiveMode": "Never", "command": "touch", "args": ["` + ran + `"]}}}]}`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "none"))
	if _, _, _, err := Connect(Config{Kubeconfig: path}); err == nil || !strings.Contains(err.Error(), "touch") || !strings.Contains(err.Error(), "AllowExec") {
		t.Errorf("a helper in another file: %v", err)
	}
	if _, _, namespace, err := Connect(Config{Kubeconfig: path, AllowExec: true}); err != nil || namespace != "shop" {
		t.Errorf("AllowExec: %v", err)
	}
	t.Setenv("KUBECONFIG", path)
	for _, cfg := range []Config{{}, {Kubeconfig: path}} {
		if _, _, _, err := Connect(cfg); err != nil {
			t.Errorf("the standard kubeconfig: %v", err)
		}
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("Connect ran the helper")
	}
}
