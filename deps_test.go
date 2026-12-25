package deployer_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestDependencies keeps the promise that a program links only the platforms it imports, and no UI unless it asks for one.
func TestDependencies(t *testing.T) {
	const module = "github.com/nsgo-dev/nsgo-deployer"
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Deps " "}}`, module+"/...").Output()
	if err != nil {
		t.Fatal(err)
	}
	mayUse := map[string][]string{
		"k8s.io/":                   {"/platform/k8s", "/platform/argocd", "/internal/kube", "/project", "/cmd/", "/apps/"},
		"github.com/superfly/":      {"/platform/fly", "/login", "/project", "/cmd/", "/apps/"},
		"github.com/moby/":          {"/platform/dockerhost", "/project", "/cmd/", "/apps/"},
		"github.com/nsgo-dev/nsgo/": {"/deployview", "/apps/", "/examples/"},
	}
	for line := range strings.Lines(string(out)) {
		deps := strings.Fields(line)
		pkg := strings.TrimPrefix(deps[0], module)
		for prefix, allowed := range mayUse {
			if slices.ContainsFunc(allowed, func(a string) bool { return strings.HasPrefix(pkg, a) }) {
				continue
			}
			if i := slices.IndexFunc(deps[1:], func(d string) bool { return strings.HasPrefix(d, prefix) }); i >= 0 {
				t.Errorf("%s must not depend on %s", deps[0], deps[i+1])
			}
		}
	}
}
