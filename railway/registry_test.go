package railway

import (
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
)

// login returns the registry login Railway holds for web in production.
func (f *fake) login() any {
	defer f.lock()()
	_, svc := f.find("web")
	return svc["deploy"].(map[string]any)["registryCredentials"]
}

func withLogin(user, pass string) func(*Config) {
	return func(c *Config) {
		if c.RegistryUser = user; pass != "" {
			c.RegistryPass = secret(pass)
		}
	}
}

func on(registry string) deployer.App {
	app := webApp()
	app.Image = registry + "/acme/web" + digest
	return app
}

func TestImageMovesToAnotherRegistry(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T) *fake {
		f := newFake(t)
		deploy(t, f.target(withLogin("acme", "pass-1-MARKER")), on("ghcr.io"))
		return f
	}
	moved := "update Service/web source.image: " + on("ghcr.io").Image + " -> " + on("evil.example").Image

	t.Run("with the user but no password", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		_, err := f.target(withLogin("acme", "")).Plan(testContext(t), on("evil.example"))
		wantError(t, err, nil, "registry evil.example", "acme needs a password", "belongs to ghcr.io")
	})
	t.Run("with a new password", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		target := f.target(withLogin("acme", "pass-2-MARKER"))
		p := plan(t, target, on("evil.example"))
		wantFields(t, p, moved, "update Service/web deploy.registryCredentials: [secret] -> [secret]")
		apply(t, p)
		if got := asJSON(f.login()); !strings.Contains(got, "pass-2-MARKER") {
			t.Errorf("the login is %s", got)
		}
	})
	t.Run("without a user", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		p := plan(t, f.target(), on("evil.example"))
		wantFields(t, p, moved, "update Service/web deploy.registryCredentials: [secret] -> ")
		if native := string(p.Changes[0].Native); !strings.Contains(native, `"registryCredentials":null`) {
			t.Errorf("the change set does not show the removal: %s", native)
		}
		apply(t, p)
		if got := f.login(); got != nil {
			t.Errorf("the login is still %v", got)
		}
		wantEmpty(t, f.target(), on("evil.example"))
	})
	t.Run("when Railway hides the login", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		f.hidesLogin = true
		p := plan(t, f.target(), on("evil.example"))
		wantFields(t, p, moved)
		if !warned(p, "does not show is removed") {
			t.Errorf("warnings are %q", p.Warnings)
		}
		apply(t, p)
		if got := f.login(); got != nil {
			t.Errorf("the login is still %v", got)
		}
	})
	t.Run("stopped halfway", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		p := plan(t, f.target(), on("evil.example"))
		f.applyLimit = 1
		wantError(t, p.Apply(testContext(t), nil), nil, "partially_applied")
		if got := f.login(); got != nil {
			t.Errorf("the new registry could get %v", got)
		}
		p = plan(t, f.target(), on("evil.example"))
		wantFields(t, p, moved)
		apply(t, p)
	})
}

func TestSameRegistryKeepsTheLogin(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	deploy(t, f.target(withLogin("acme", "pass-1-MARKER")), on("docker.io"))
	for _, image := range []string{"index.docker.io/acme/web" + digest, "acme/web" + digest, "docker.io/acme/other" + digest} {
		app := webApp()
		app.Image = image
		p := plan(t, f.target(withLogin("acme", "")), app)
		if len(p.Changes) != 1 || len(p.Changes[0].Fields) != 1 || p.Changes[0].Fields[0].Path != "source.image" {
			t.Errorf("%s: planned %+v", image, p.Changes)
		}
		apply(t, p)
	}
	if f.login() == nil {
		t.Error("the login is gone")
	}
}

func TestRollbackToAnotherRegistry(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	deploy(t, f.target(), on("quay.io"))
	deploy(t, f.target(withLogin("acme", "pass-1-MARKER")), on("ghcr.io"))
	first := f.envs[prod].deployments[0].id
	// The password in Config is for today's registry, so having one does not help.
	for _, target := range []*Target{f.target(), f.target(withLogin("acme", "pass-1-MARKER"))} {
		releases, err := target.Releases(testContext(t), "web")
		if err != nil || len(releases) != 2 || releases[0].NoRollback != "" || !strings.Contains(releases[1].NoRollback, "quay.io") {
			t.Errorf("releases are %+v, %v", releases, err)
		}
		_, err = target.PlanRollback(testContext(t), "web", first)
		wantError(t, err, deployer.ErrNoRelease, "on quay.io", "password is for ghcr.io")
	}

	// Without any sign of a login the rollback goes ahead, and takes away one that Railway hides.
	f.hidesLogin = true
	p, err := f.target().PlanRollback(testContext(t), "web", first)
	if err != nil {
		t.Fatal(err)
	}
	if !warned(p, "does not show is removed") {
		t.Errorf("warnings are %q", p.Warnings)
	}
	apply(t, p)
	if got := f.login(); got != nil {
		t.Errorf("the login is still %v", got)
	}
}

func TestRegistry(t *testing.T) {
	t.Parallel()
	for want, images := range map[string][]string{
		"index.docker.io": {"nginx", "acme/web:1", "docker.io/library/nginx", "index.docker.io/acme/web"},
		"ghcr.io":         {"ghcr.io/acme/web" + digest, "GHCR.IO/acme/web:1"},
		"localhost:5000":  {"localhost:5000/web"},
	} {
		if i := slices.IndexFunc(images, func(image string) bool { return registry(image) != want }); i >= 0 {
			t.Errorf("registry(%q) is %q, want %q", images[i], registry(images[i]), want)
		}
	}
}
