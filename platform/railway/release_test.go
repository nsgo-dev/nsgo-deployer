package railway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

func migrating(args ...string) deployer.App {
	app := single()
	app.ReleaseCommand = args
	return app
}

// ran lists the pre-deploy commands that the fake ran, without the digest of the image.
func (f *fake) ran() (out []string) {
	defer f.lock()()
	for _, c := range f.commands {
		out = append(out, strings.ReplaceAll(c, digest, ""))
	}
	return out
}

// preDeploy is the pre-deploy command of the service.
func (f *fake) preDeploy(app string) string {
	defer f.lock()()
	_, svc := f.find(app)
	return asJSON(object(svc["deploy"])["preDeployCommand"])
}

func TestReleaseCommand(t *testing.T) {
	t.Parallel()
	for _, noEvents := range []bool{false, true} {
		f := newFake(t)
		f.noEvents, f.echo = noEvents, true
		target := f.target()
		app := migrating("migrate", "--key=key-1-MARKER", "a b")
		p := plan(t, target, app)
		if got := p.Changes[1]; len(p.Changes) != 2 || got.Resource != "ReleaseCommand/web" || got.Fields[0].New != "migrate" || got.Fields[1].New != "--key=[secret]" || string(got.Native) != `{"preDeployCommand":["migrate --key=[secret] \"a b\""]}` {
			t.Errorf("planned %+v", p.Changes)
		}
		if text := asJSON(p.Changes); strings.Contains(text, "MARKER") || !strings.Contains(text, `deploy.preDeployCommand`) {
			t.Errorf("the plan is %s", text)
		}
		var lines []string
		for _, e := range apply(t, p) {
			if e.Change == 1 {
				lines = append(lines, e.Message)
			}
		}
		want := []string{"release command: one table changed API_KEY=[secret] MODE=live PORT=8080", "the release command has succeeded"}
		if noEvents { // then nobody can tell its output from the app's
			want = want[1:]
		}
		if !slices.Equal(lines, want) {
			t.Errorf("progress is %q", lines)
		}
		if got := f.preDeploy("web"); got != `["migrate --key=key-1-MARKER \"a b\""]` {
			t.Errorf("Railway has %s", got)
		}
		first := f.newest().id
		wantEmpty(t, target, app)

		app.Image, app.ReleaseCommand = "ghcr.io/acme/web:v2", []string{"migrate"}
		p = plan(t, target, app)
		wantFields(t, p, "update Service/web source.image: "+single().Image+" -> "+app.Image, `update Service/web deploy.preDeployCommand: migrate --key=[secret] "a b" -> migrate`, "create ReleaseCommand/web command[0]:  -> migrate")
		apply(t, p)
		second := f.newest().id
		if got := f.ran(); !slices.Equal(got, []string{`ghcr.io/acme/web: migrate --key=key-1-MARKER "a b"`, "ghcr.io/acme/web:v2: migrate"}) {
			t.Errorf("ran %q", got)
		}

		// A rollback takes it out in the same change set, or the old image would run it.
		p, err := target.PlanRollback(testContext(t), "web", first)
		if err != nil {
			t.Fatal(err)
		}
		wantFields(t, p, "update Service/web source.image: "+app.Image+" -> "+single().Image, "update Service/web deploy.preDeployCommand: migrate -> ")
		if !warned(p, "a rollback runs no release command") || !warned(p, "the release command is taken away") {
			t.Errorf("warnings are %q", p.Warnings)
		}
		apply(t, p)
		if len(f.ran()) != 2 || f.preDeploy("web") != "null" {
			t.Errorf("ran %q, Railway has %s", f.ran(), f.preDeploy("web"))
		}

		// Forward again is no way back over a release command, and the next deploy sets it again.
		if p, err = target.PlanRollback(testContext(t), "web", second); err != nil || warned(p, "a rollback runs no release command") {
			t.Errorf("warnings are %q, %v", p.Warnings, err)
		}
		deploy(t, target, app)
		if got := f.ran(); len(got) != 3 || f.preDeploy("web") != `["migrate"]` {
			t.Errorf("ran %q", got)
		}
		app.ReleaseCommand = nil
		wantFields(t, plan(t, target, app), "update Service/web deploy.preDeployCommand: migrate -> ")
	}
}

func TestReleaseCommandWarnings(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	app := migrating("migrate")
	app.Replicas = new(2)
	if p := plan(t, target, app); !warned(p, "needs a second deployment for the others, which runs the release command again") || !warned(p, "replaces the image's ENTRYPOINT too") {
		t.Errorf("warnings are %q", p.Warnings)
	}
	app.Replicas = new(1)
	deploy(t, target, app)
	app.Replicas = new(2)
	p := plan(t, target, app)
	wantFields(t, p, "update Service/web deploy.replicas: 1 -> 2")
	if !warned(p, "every new deployment runs the release command") {
		t.Errorf("warnings are %q", p.Warnings)
	}
	app.ReleaseCommand = []string{"migrate", ""}
	_, err := target.Plan(testContext(t), app)
	wantError(t, err, errors.ErrUnsupported, "argument 2 of the release command is empty")
}

func TestReleaseCommandFails(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.echo = true
	target := f.target()
	deploy(t, target, single())
	first := f.newest().id
	app := migrating("fail")
	app.Image = "ghcr.io/acme/web:v2"
	err := plan(t, target, app).Apply(testContext(t), nil)
	wantError(t, err, deployer.ErrReleaseCommand, "the release command failed; nothing of the new release was started", "pre deploy command: Pre-deploy command failed with exit code 3", "last log lines: one table changed API_KEY=[secret]")
	if errors.Is(err, deployer.ErrUnhealthy) || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("got %v", err)
	}
	if failed, _ := errors.AsType[*deployer.ApplyError](err); len(failed.Done) != 1 || failed.Done[0].Resource != "Service/web" {
		t.Errorf("done: %v", failed.Done)
	}
	if s, err := target.Status(testContext(t), "web"); err != nil || s.Release != first || !s.NewerFailed {
		t.Errorf("status is %+v, %v", s, err)
	}

	// To try again is all that is left, and it runs the command again.
	p := plan(t, target, app)
	wantFields(t, p, "create Deployment/web status: FAILED -> SUCCESS", "create ReleaseCommand/web command[0]:  -> fail")
	wantError(t, p.Apply(testContext(t), nil), deployer.ErrReleaseCommand)
	if len(f.ran()) != 2 {
		t.Errorf("ran %q", f.ran())
	}
}

// The migration went well, so an app that does not stay up afterwards is a release that failed.
func TestReleaseCommandBeforeACrash(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.fate = func(d *fakeDeployment) { d.instances[0].status = "CRASHED" }
	app := migrating("migrate")
	app.HealthPath = ""
	err := plan(t, unhurried(f), app).Apply(testContext(t), nil)
	wantError(t, err, deployer.ErrUnhealthy, "a replica was crashed")
	if errors.Is(err, deployer.ErrReleaseCommand) {
		t.Errorf("got %v", err)
	}
}

func TestReleaseCommandStops(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		f := newFake(t)
		target := f.target()
		target.api.unit = 100 * time.Microsecond // so that a limit on the wait would strike long before the test gives up
		deploy(t, target, single())
		first := f.newest().id
		if refused {
			f.refuse["CancelDeployment"] = "Not Authorized"
		}
		ctx, cancel := context.WithCancel(testContext(t))
		app := migrating("hang")
		app.Image = "ghcr.io/acme/web:v2"
		result := make(chan error, 1)
		seen := make(chan struct{})
		go func() {
			result <- plan(t, target, app).Apply(ctx, func(e deployer.Event) {
				if strings.Contains(e.Message, "one table changed") {
					close(seen)
				}
			})
		}()
		<-seen
		select {
		case err := <-result:
			t.Fatalf("gave up by itself: %v", err)
		case <-time.After(300 * time.Millisecond): // more than twice the limit for a deployment without a release command
		}
		cancel()
		err := <-result
		if refused {
			if errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "could not be removed and may still run: ") {
				t.Errorf("got %v", err)
			}
			unlock := f.lock()
			close(f.newest().stop)
			unlock()
			continue
		}
		wantError(t, err, context.Canceled)
		if s, err := target.Status(testContext(t), "web"); err != nil || s.Release != first {
			t.Errorf("status is %+v, %v", s, err)
		}
		wantFields(t, plan(t, target, app), "create Deployment/web status: REMOVED -> SUCCESS", "create ReleaseCommand/web command[0]:  -> hang")
	}
}

// TestReleaseCommandOfOthers has somebody set a pre-deploy command in the dashboard. It stays until the app has one, and is never shown.
func TestReleaseCommandOfOthers(t *testing.T) {
	t.Parallel()
	const left = "the pre-deploy command set on Railway is left alone"
	for name, before := range map[string][]string{"never ours": nil, "in place of ours": {"migrate"}} {
		for form, theirs := range map[string]any{"list": []any{"work --password=theirs-MARKER"}, "string": "work --password=theirs-MARKER"} {
			t.Run(name+"/"+form, func(t *testing.T) {
				t.Parallel()
				f := newFake(t)
				target := f.target()
				app := migrating(before...)
				deploy(t, target, app)
				first := f.newest().id
				func() {
					defer f.lock()()
					env := f.envs[prod]
					id, svc := f.find("web")
					set := map[string]any{"preDeployCommand": theirs}
					merge(svc, map[string]any{"deploy": set})
					env.etag++
					env.patches = append(env.patches, map[string]any{"id": f.next("patch"), "status": "COMMITTED", "message": "", "createdAt": f.tick(), "appliedAt": f.tick(), "patch": map[string]any{"services": map[string]any{id: map[string]any{"deploy": set}}}})
				}()
				app.ReleaseCommand = nil
				if p := wantEmpty(t, target, app); !warned(p, left) || warned(p, "MARKER") {
					t.Errorf("warnings are %q", p.Warnings)
				}
				app.Image = "ghcr.io/acme/web:v2"
				deploy(t, target, app)
				p, err := target.PlanRollback(testContext(t), "web", first)
				if err != nil {
					t.Fatal(err)
				}
				if !warned(p, "runs again, now with the old image") || strings.Contains(asJSON(p.Changes), "preDeploy") {
					t.Errorf("planned %s, warnings %q", asJSON(p.Changes), p.Warnings)
				}
				app.ReleaseCommand = []string{"migrate"}
				p = plan(t, target, app)
				wantFields(t, p, "update Service/web deploy.preDeployCommand: [secret] -> migrate", "create ReleaseCommand/web command[0]:  -> migrate")
				if strings.Contains(asJSON(p.Changes), "MARKER") {
					t.Errorf("planned %s", asJSON(p.Changes))
				}
				apply(t, p)
				app.ReleaseCommand = nil
				wantFields(t, plan(t, target, app), "update Service/web deploy.preDeployCommand: migrate -> ")
			})
		}
	}
}

// A rollback plan shows the release command it takes away, which may repeat a secret.
func TestRollbackHidesSecretInReleaseCommand(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	target := f.target()
	app := migrating("migrate", "--key=key-1-MARKER")
	apply(t, plan(t, target, app))
	first := f.newest().id
	app.Image = "ghcr.io/acme/web:v2"
	apply(t, plan(t, target, app))
	p, err := target.PlanRollback(testContext(t), "web", first)
	if err != nil {
		t.Fatal(err)
	}
	wantFields(t, p, "update Service/web source.image: "+app.Image+" -> "+single().Image, "update Service/web deploy.preDeployCommand: migrate --key=[secret] -> ")
	if text := asJSON(p.Changes) + strings.Join(p.Warnings, "\n"); strings.Contains(text, "MARKER") {
		t.Errorf("the plan is %s", text)
	}
}
