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
			c.RegistryPass, c.RegistryServer = secret(pass), "ghcr.io"
		}
	}
}

func loginAt(server, user, pass string) func(*Config) {
	return func(c *Config) { c.RegistryServer, c.RegistryUser, c.RegistryPass = server, user, secret(pass) }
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
		target := f.target(loginAt("evil.example", "acme", "pass-2-MARKER"))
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
	t.Run("with a password for the old registry", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		before := len(f.requests)
		_, err := f.target(withLogin("acme", "pass-1-MARKER")).Plan(testContext(t), on("evil.example"))
		wantError(t, err, nil, "registry password is for ghcr.io", "on evil.example")
		if len(f.requests) != before {
			t.Error("asked Railway about a password that may not be sent")
		}
		_, err = f.target(loginAt("evil.example", "acme", "pass-1-MARKER")).Plan(testContext(t), on("ghcr.io"))
		wantError(t, err, nil, "registry password is for evil.example", "on ghcr.io")
	})
	t.Run("with a new password, stopped halfway", func(t *testing.T) {
		t.Parallel()
		// Whatever Railway gets done, no registry may be left with the password of the other one.
		for done, want := range map[int]struct{ image, login string }{1: {"ghcr.io", "null"}, 2: {"evil.example", "null"}} {
			f := start(t)
			app := on("evil.example")
			app.HealthPath = "/new"
			target := f.target(loginAt("evil.example", "acme", "pass-2-MARKER"))
			p := plan(t, target, app)
			f.applyLimit = done
			wantError(t, p.Apply(testContext(t), nil), nil, "partially_applied")
			unlock := f.lock()
			_, svc := f.find("web")
			image := svc["source"].(map[string]any)["image"].(string)
			unlock()
			if login := asJSON(f.login()); !strings.HasPrefix(image, want.image) || login != want.login {
				t.Errorf("after %d changes %s is left with %s", done, image, login)
			}
			if done == 1 {
				back := plan(t, f.target(withLogin("acme", "")), on("ghcr.io"))
				if !warned(back, "shows no registry login") {
					t.Errorf("going back does not say that the login is gone: %q", back.Warnings)
				}
			}
			deploy(t, target, app)
			if login := asJSON(f.login()); !strings.Contains(login, "pass-2-MARKER") {
				t.Errorf("after the second try the login is %s", login)
			}
			unlock = f.lock()
			if path := svc["deploy"].(map[string]any)["healthcheckPath"]; path != "/new" {
				t.Errorf("the health path is %v", path)
			}
			unlock()
		}
	})
	t.Run("with a new password, if Railway takes one update per block", func(t *testing.T) {
		t.Parallel()
		for which, want := range map[string]string{"first": "null", "last": "pass-2-MARKER"} {
			f := start(t)
			f.oneUpdate = which
			target := f.target(loginAt("evil.example", "acme", "pass-2-MARKER"))
			deploy(t, target, on("evil.example"))
			if login := asJSON(f.login()); !strings.Contains(login, want) {
				t.Errorf("with the %s update the login is %s", which, login)
			}
			deploy(t, target, on("evil.example"))
			if login := asJSON(f.login()); !strings.Contains(login, "pass-2-MARKER") {
				t.Errorf("after planning again the login is %s", login)
			}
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
	deploy(t, f.target(loginAt("index.docker.io", "acme", "pass-1-MARKER")), on("docker.io"))
	for _, image := range []string{"index.docker.io/acme/web" + digest, "acme/web" + digest, "docker.io/acme/other" + digest, "registry-1.docker.io/acme/web" + digest} {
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
	if !warned(p, "does not show is removed") || !warned(p, "no password for quay.io") {
		t.Errorf("warnings are %q", p.Warnings)
	}
	apply(t, p)
	if got := f.login(); got != nil {
		t.Errorf("the login is still %v", got)
	}
}

// Railway takes image names that a strict parser does not.
func TestUnparsableImage(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	app := webApp()
	app.Image = "ghcr.io/Acme/web:1"
	deploy(t, f.target(withLogin("acme", "pass-1-MARKER")), app)
	app.Image = "ghcr.io/Acme/web:2"
	p := plan(t, f.target(withLogin("acme", "")), app)
	wantFields(t, p, "update Service/web source.image: ghcr.io/Acme/web:1 -> ghcr.io/Acme/web:2")
	apply(t, p)
	if f.login() == nil {
		t.Error("the login is gone")
	}
}

func TestRegistry(t *testing.T) {
	t.Parallel()
	for want, images := range map[string][]string{
		"":               {""},
		"docker.io":      {"nginx", "nginx:1", "acme/web:1", "docker.io/library/nginx", "index.docker.io/acme/web", "registry-1.docker.io/acme/web"},
		"ghcr.io":        {"ghcr.io/acme/web" + digest, "GHCR.IO/acme/web:1", "ghcr.io/Acme/web:1"},
		"localhost:5000": {"localhost:5000/web"},
	} {
		if i := slices.IndexFunc(images, func(image string) bool { return registry(image) != want }); i >= 0 {
			t.Errorf("registry(%q) is %q, want %q", images[i], registry(images[i]), want)
		}
	}
}
