//go:build !demo

package main

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

// TestLive uses the app the way a person does, against the platforms themselves: open a project, sign in, deploy, deploy again, roll back, read the log and destroy. It runs only where the live tests of the platform do, with NSD_FLY_LIVE=1 and FLY_API_TOKEN, or NSD_RAILWAY_LIVE=1 and a project token in RAILWAY_TOKEN together with RAILWAY_PROJECT_ID and RAILWAY_ENVIRONMENT_ID.
func TestLive(t *testing.T) {
	for _, platform := range []struct{ name, on, token, target string }{
		{"fly", "NSD_FLY_LIVE", "FLY_API_TOKEN", "{fly: {org: personal, region: nrt, public: true}}"},
		{"railway", "NSD_RAILWAY_LIVE", "RAILWAY_TOKEN", "{railway: {project: " + os.Getenv("RAILWAY_PROJECT_ID") + ", environment: " + os.Getenv("RAILWAY_ENVIRONMENT_ID") + "}}"},
	} {
		t.Run(platform.name, func(t *testing.T) {
			t.Parallel()
			if os.Getenv(platform.on) == "" {
				t.Skip("set " + platform.on + "=1 to run against the platform itself")
			}
			const long = 5 * time.Minute
			name, token := "nsd-live-"+strings.ToLower(rand.Text()[:8]), os.Getenv(platform.token)
			project := func(image string) []byte {
				return []byte("app:\n  name: " + name + "\n  image: " + image + "\n  port: 8080\n  healthPath: /health\n  env: {WHOAMI_PORT_NUMBER: \"8080\"}\n  secrets: [API_KEY]\ntargets:\n  production: " + platform.target + "\n")
			}
			dir := filepath.Join(t.TempDir(), "shop")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, fileName)
			if err := os.WriteFile(file, project("traefik/whoami:v1.10.4"), 0o600); err != nil {
				t.Fatal(err)
			}
			targets, err := loadTargets(file)
			if err != nil {
				t.Fatal(err)
			}
			destination, err := resolveTarget(file, "production", "")
			if err != nil {
				t.Fatal(err)
			}
			secrets := map[string]deployer.Secret{}
			app := launchWith(t, platforms(), func(cx *core.Scope) secretStore { return cx.Secrets() }, nsgotest.Size(1040, 900))
			defer func() {
				if t.Failed() {
					t.Logf("on screen at the end:\n%s", text(app))
				}
			}()
			t.Cleanup(func() { // whatever is left if the test stops early
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				target, about, err := openTarget(ctx, file, "production", connection{Destination: destination, Secrets: secrets})
				if err != nil {
					t.Errorf("%s may be left behind: %v", name, err)
					return
				}
				for range 5 {
					p, err := target.PlanDestroy(ctx, about.Name)
					if err == nil {
						err = p.Apply(ctx, nil)
					}
					if err == nil {
						return
					}
					t.Logf("destroy %s: %v", name, err)
					time.Sleep(3 * time.Second)
				}
				t.Errorf("%s is left behind", name)
			})
			on := func(what, part string) {
				t.Helper()
				for late := time.Now().Add(long); !strings.Contains(text(app), part); time.Sleep(20 * time.Millisecond) {
					if time.Now().After(late) || shows(app, "did not become healthy") {
						t.Fatalf("%s: %q is not on screen:\n%s", what, part, text(app))
					}
					app.Advance(20 * time.Millisecond)
				}
				if strings.Contains(app.Dump(), token) {
					t.Errorf("%s: the token is on screen", what)
				}
			}
			apply := func(what, done string) {
				t.Helper()
				app.WaitFor("id:changes", long)
				app.Press("id:apply")
				on(what, done)
				app.Press("role:button Close")
			}

			open(t, app, file)
			for _, n := range targets[0].Needs {
				value := marker
				if n.Kind == needToken || n.Kind == needProjectToken {
					value = token
				} else if n.Kind != needAppSecret {
					continue
				}
				app.WaitFor("id:need-"+n.Account, wait)
				app.Type("id:need-"+n.Account, value)
				secrets[n.Account] = deployer.NewSecret(value)
			}
			app.Press("id:save-connection")
			app.WaitFor("id:deployview", long)
			on("before", "Not deployed")

			app.Press("id:review-changes")
			apply("first deploy", "Deployed and healthy")
			on("after the first deploy", "traefik/whoami:v1.10.4")

			if err := os.WriteFile(file, project("traefik/whoami:v1.11.0"), 0o600); err != nil {
				t.Fatal(err)
			}
			app.ChooseMenu("File", "Reload")
			on("reload", "production")
			app.WaitUntil(long, func() bool { // until the file is read again, the old view is there to press
				app.Advance(time.Second)
				if app.Exists("id:review-changes") && app.Enabled("id:review-changes") && !app.Exists("id:changes") {
					app.Press("id:review-changes")
				}
				return shows(app, "traefik/whoami:v1.11.0")
			})
			apply("second deploy", "Deployed and healthy")
			on("after the second deploy", "traefik/whoami:v1.11.0")

			app.Press("id:tab-logs")
			on("log", "Starting up on port 8080")

			if !shows(app, "INFO") && platform.name == "fly" || shows(app, `\x1b[`) {
				t.Errorf("the log is shown with its colour codes:\n%s", text(app))
			}
			app.Press("id:more")
			app.WaitUntil(long, func() bool { app.Advance(20 * time.Millisecond); return app.Enabled("id:roll-back-last") })
			app.Press("id:roll-back-last")
			apply("rollback", "Rolled back and healthy")

			app.Press("id:more")
			app.Press("id:destroy")
			app.WaitFor("id:confirm-name", long)
			app.Type("id:confirm-name", name)
			apply("destroy", "Destroyed")
			on("after the destroy", "Not deployed")
		})
	}
}
