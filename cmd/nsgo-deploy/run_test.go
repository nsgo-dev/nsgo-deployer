package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/dockerhost"
	"github.com/nsgo-dev/nsgo-deployer/project"
)

type fakeTarget struct {
	deployer.Target
	planned  deployer.App
	rollback string
	applied  bool
	fail     error
	empty    bool
	events   []deployer.Event
	releases []deployer.Release
	status   deployer.Status
	says     string // progress of an apply
	foreign  error  // what a plan fails with until the app is adopted
	adopt    string // the app that Open was told may be adopted
}

func (f *fakeTarget) Status(context.Context, string) (deployer.Status, error) {
	return f.status, nil
}

func (f *fakeTarget) plan() *deployer.Plan {
	changes := []deployer.Change{{Action: deployer.Update, Resource: "Thing/web", Fields: []deployer.FieldChange{{Path: "image", Old: "a", New: "b", Drift: true}}}}
	if f.empty {
		changes = nil
	}
	return deployer.NewPlan(changes, []string{"careful"}, func(_ context.Context, emit func(deployer.Event)) error {
		f.applied = true
		emit(deployer.Event{Change: -1, Message: "waiting" + f.says})
		for _, e := range f.events {
			emit(e)
		}
		return f.fail
	})
}
func (f *fakeTarget) err() error {
	if f.foreign != nil && f.adopt != "web" {
		return fmt.Errorf("%w: Thing/web", f.foreign)
	}
	return nil
}
func (f *fakeTarget) Plan(_ context.Context, app deployer.App) (*deployer.Plan, error) {
	f.planned = app
	return f.plan(), f.err()
}
func (f *fakeTarget) PlanRollback(_ context.Context, _, release string) (*deployer.Plan, error) {
	f.rollback = release
	return f.plan(), f.err()
}
func (f *fakeTarget) PlanDestroy(context.Context, string) (*deployer.Plan, error) {
	return f.plan(), f.err()
}
func (f *fakeTarget) Releases(context.Context, string) ([]deployer.Release, error) {
	return f.releases, nil
}
func (f *fakeTarget) Logs(_ context.Context, _ string, o deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		if yield(deployer.LogLine{Instance: "web-1", Text: "hello with s3cr3t-value"}, nil) {
			yield(deployer.LogLine{}, errors.New("stream broke"))
		}
	}
}

type fakeProject struct{ t *fakeTarget }

func (p fakeProject) Targets() []string { return []string{"prod", "staging"} }
func (p fakeProject) Destination(name string, _ deployer.Target) string {
	return "the " + name + " place"
}
func (p fakeProject) Open(name, adopt string) (deployer.Target, deployer.App, error) {
	p.t.adopt = adopt
	if name != "prod" {
		return nil, deployer.App{}, errors.New("no target " + name)
	}
	return p.t, deployer.App{Name: "web", Image: "a", Secrets: map[string]deployer.Secret{"TOKEN": deployer.NewSecret("s3cr3t-value"), "KEPT": {}}}, nil
}

func runWith(t *testing.T, f *fakeTarget, tty bool, in string, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	c := command{in: strings.NewReader(in), out: &out, err: &out, tty: tty, load: func(string) (targets, error) { return fakeProject{f}, nil }}
	err := c.run(t.Context(), args)
	return out.String(), err
}

func TestApplyAsksFirst(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		tty      bool
		args     []string
		applied  bool
	}{
		{"yes", "y\n", true, []string{"apply", "prod"}, true},
		{"no", "\n", true, []string{"apply", "prod"}, false},
		{"end of input", "", true, []string{"apply", "prod"}, false},
		{"no terminal", "y\n", false, []string{"apply", "prod"}, false},
		{"flag after target", "", false, []string{"apply", "prod", "-yes"}, true},
		{"plan never applies", "y\n", true, []string{"plan", "-yes", "prod"}, false},
	} {
		f := &fakeTarget{}
		out, err := runWith(t, f, tc.tty, tc.in, tc.args...)
		if f.applied != tc.applied || (err == nil) != (tc.applied || tc.args[0] == "plan") {
			t.Errorf("%s: applied %v, error %v", tc.name, f.applied, err)
		}
		if !strings.Contains(out, "target: the prod place\n") || !strings.Contains(out, "warning: careful") || !strings.Contains(out, "image: a -> b  (changed outside nsgo-deploy)") {
			t.Errorf("%s: the plan was not shown: %s", tc.name, out)
		}
	}
}

func TestPlanCannotHideItself(t *testing.T) {
	var out strings.Builder
	c := command{out: &out}
	c.show(deployer.NewPlan([]deployer.Change{{Action: deployer.Create, Resource: "Thing/web", Fields: []deployer.FieldChange{
		{Path: "env.API_KEY", New: "[secret]"},
		{Path: "env.X", New: "a\x1b[4A\x1b[J\r\ncreate Nothing/else\u202e\u4f60\u597d"},
	}}}, nil, nil), "prod")
	want := "target: prod\ncreate Thing/web\n  env.API_KEY: [secret]\n  env.X: a\\x1b[4A\\x1b[J\\r\\ncreate Nothing/else\\u202e\u4f60\u597d\n"
	if out.String() != want {
		t.Errorf("got  %q\nwant %q", out.String(), want)
	}
}

func TestEmptyPlanStillWaits(t *testing.T) {
	f := &fakeTarget{empty: true}
	if _, err := runWith(t, f, false, "", "apply", "prod"); err != nil || !f.applied {
		t.Errorf("applied %v, error %v", f.applied, err)
	}
}

func TestUndoneChangeIsShown(t *testing.T) {
	f := &fakeTarget{fail: deployer.ErrUnhealthy, events: []deployer.Event{{Change: 0, Done: true, Message: "update Thing/web"}, {Change: 0, Undone: true}}}
	out, err := runWith(t, f, false, "", "apply", "-yes", "prod")
	if !errors.Is(err, deployer.ErrUnhealthy) || strings.Contains(err.Error(), "already done") || !strings.Contains(out, "\nupdate Thing/web\nundone: update Thing/web\n") {
		t.Errorf("output %q, error %v", out, err)
	}
}

func TestImageFlagAndStaleHint(t *testing.T) {
	f := &fakeTarget{fail: deployer.ErrStale}
	_, err := runWith(t, f, false, "", "apply", "-yes", "-image", "b", "prod")
	if !errors.Is(err, deployer.ErrStale) || !strings.Contains(err.Error(), "again") || f.planned.Image != "b" {
		t.Errorf("image %q, error %v", f.planned.Image, err)
	}
}

// In a pipeline an empty -image is a build whose name got lost. Deploying the image in the file would report success for the wrong one.
func TestEmptyImageFlag(t *testing.T) {
	for _, args := range [][]string{{"apply", "prod", "-yes", "-image", ""}, {"apply", "-image=", "-yes", "prod"}, {"plan", "-image", "", "prod"}} {
		f := &fakeTarget{}
		out, err := runWith(t, f, false, "", args...)
		if !errors.Is(err, errUsage) || !strings.Contains(out, "-image is empty") || f.applied || f.planned.Name != "" {
			t.Errorf("%q: applied %v, planned %q, error %v, output %q", args, f.applied, f.planned.Name, err, out)
		}
	}
}

func TestAdoptFlag(t *testing.T) {
	const hint = "To take it over, add -adopt web, and read the plan before you apply it"
	for _, args := range [][]string{{"plan", "prod"}, {"apply", "prod", "-yes"}} {
		f := &fakeTarget{foreign: deployer.ErrAdoptable}
		if _, err := runWith(t, f, false, "", args...); !errors.Is(err, deployer.ErrNotOwned) || !strings.HasSuffix(err.Error(), "\n"+hint) || f.applied {
			t.Errorf("%q: applied %v, error %v", args, f.applied, err)
		}
		out, err := runWith(t, f, false, "", append(args, "-adopt", "web")...)
		if err != nil || f.applied != (args[0] == "apply") || !strings.Contains(out, "warning: careful") {
			t.Errorf("%q: applied %v, error %v, output %q", args, f.applied, err, out)
		}
		// The flag cannot help here, so nobody should be told to try it.
		f = &fakeTarget{foreign: deployer.ErrNotOwned}
		if _, err := runWith(t, f, false, "", args...); !errors.Is(err, deployer.ErrNotOwned) || strings.Contains(err.Error(), "-adopt") {
			t.Errorf("%q: %v", args, err)
		}
	}
	// On Fly.io adopting also allows deleting the app of someone else, so only what deploys may do it, and nothing else speaks of it.
	for _, args := range [][]string{{"destroy", "prod", "-yes"}, {"rollback", "prod", "r1", "-yes"}, {"status", "prod"}, {"releases", "prod"}, {"logs", "prod"}, {"targets"}} {
		f := &fakeTarget{foreign: deployer.ErrAdoptable}
		out, err := runWith(t, f, false, "", append(args, "-adopt", "web")...)
		if !errors.Is(err, errUsage) || !strings.Contains(out, "-adopt works only with plan and apply, not with "+args[0]) || f.applied || f.adopt != "" {
			t.Errorf("%q: applied %v, error %v, output %q", args, f.applied, err, out)
		}
		if out, err := runWith(t, f, false, "", args...); strings.Contains(out+fmt.Sprint(err), "-adopt") {
			t.Errorf("%q: error %v, output %q", args, err, out)
		}
	}
	if out, err := runWith(t, &fakeTarget{}, false, "", "apply", "prod", "-yes", "-adopt", ""); !errors.Is(err, errUsage) || !strings.Contains(out, "-adopt is empty") {
		t.Errorf("error %v, output %q", err, out)
	}
}

// A pull request that waits is neither a deploy nor a failure, and a pipeline has to be able to tell.
func TestPendingIsNotDone(t *testing.T) {
	for _, empty := range []bool{false, true} {
		f := &fakeTarget{empty: empty, events: []deployer.Event{{Change: 0, Done: true, Message: "update Thing/web"}}, fail: fmt.Errorf("https://git.test/acme/deploy/pull/7 waits to be merged for s3cr3t-value\nand more\x1b[A: %w", deployer.ErrPending)}
		out, err := runWith(t, f, false, "", "apply", "prod", "-yes")
		if !strings.HasSuffix(out, "\nNot deployed yet: https://git.test/acme/deploy/pull/7 waits to be merged for [secret]\nand more\\x1b[A\n") || strings.Contains(out, "Done.") {
			t.Errorf("output %q", out)
		}
		var printed strings.Builder
		if code := exitCode(err, &printed); code != 3 || printed.Len() > 0 {
			t.Errorf("exit code %d for %v, printed %q", code, err, printed.String())
		}
	}
}

func TestExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{nil, 0, ""},
		{errUsage, 2, ""},
		{errors.New("no\x1b[A"), 1, "nsgo-deploy: no\\x1b[A\n"},
		// Only an apply ends as pending. Anything else that says so is an error to show.
		{deployer.ErrPending, 1, "nsgo-deploy: the change is made but not deployed yet\n"},
		{&dockerhost.HostKeyError{Key: "ssh-ed25519 AAAA"}, 1, "hostKey: \"ssh-ed25519 AAAA\"\n"},
	} {
		var out strings.Builder
		if code := exitCode(tc.err, &out); code != tc.code || !strings.HasSuffix(out.String(), tc.want) || tc.want == "" && out.Len() > 0 {
			t.Errorf("%v: exit code %d, printed %q", tc.err, code, out.String())
		}
	}
}

// Running apply after an interrupted rollback or destroy would undo it.
func TestInterruptedSaysHowToGoOn(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"apply", "prod", "-yes", "-image", "b"}, "the platform may go on with the rollout; run the same command again to complete it"},
		{[]string{"rollback", "prod", "-yes"}, "run rollback again and name release r4 to complete it"},
		{[]string{"rollback", "prod", "r3", "-yes"}, "run rollback again and name release r3 to complete it"},
		{[]string{"destroy", "prod", "-yes"}, "run the same command again to remove the rest"},
	} {
		f := &fakeTarget{fail: context.Canceled, releases: []deployer.Release{{ID: "r5", Current: true}, {ID: "r4", Healthy: true}, {ID: "r3", Healthy: true}}}
		_, err := runWith(t, f, false, "", tc.args...)
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "run apply") {
			t.Errorf("%q: %v", tc.args, err)
		}
	}
}

func TestRollbackPicksLastHealthy(t *testing.T) {
	f := &fakeTarget{releases: []deployer.Release{
		{ID: "r5", Current: true}, {ID: "r4"}, {ID: "r3", Healthy: true, NoRollback: "image is gone"}, {ID: "r2", Healthy: true, Time: time.Now()}, {ID: "r1", Healthy: true},
	}}
	if _, err := runWith(t, f, false, "", "rollback", "prod", "-yes"); err != nil || f.rollback != "r2" {
		t.Errorf("rolled back to %q, error %v", f.rollback, err)
	}
	if _, err := runWith(t, f, false, "", "rollback", "prod", "r4", "-yes"); err != nil || f.rollback != "r4" {
		t.Errorf("rolled back to %q, error %v", f.rollback, err)
	}
	// The newest release failed and the one before still serves: that is the one to go back to.
	f.releases = []deployer.Release{{ID: "r6"}, {ID: "r5", Current: true, Healthy: true}, {ID: "r4", Healthy: true}}
	for newerFailed, want := range map[bool]string{true: "r5", false: "r4"} {
		// Failing alone can be about r5 itself, for example after kubectl rollout undo brought it back.
		f.status = deployer.Status{State: deployer.Failing, NewerFailed: newerFailed}
		if _, err := runWith(t, f, false, "", "rollback", "prod", "-yes"); err != nil || f.rollback != want {
			t.Errorf("newer failed %v: rolled back to %q, error %v", newerFailed, f.rollback, err)
		}
	}
	f.releases = f.releases[:1]
	if _, err := runWith(t, f, false, "", "rollback", "prod", "-yes"); err == nil {
		t.Error("rolled back to a release that never worked")
	}
	// With Argo CD the one that failed is only in Git, so the current one is the newest in the list.
	f.releases, f.status.NewerFailed = []deployer.Release{{ID: "r2", Current: true, Healthy: true}, {ID: "r1"}}, true
	if _, err := runWith(t, f, false, "", "rollback", "prod", "-yes"); err != nil || f.rollback != "r2" {
		t.Errorf("rolled back to %q, error %v", f.rollback, err)
	}
}

// Once the pull request of a rollback is merged, no newer release has failed any more, so the same command without a name would go back one release further.
func TestPendingRollbackNamesItsRelease(t *testing.T) {
	f := &fakeTarget{releases: []deployer.Release{{ID: "r2", Current: true, Healthy: true}, {ID: "r1"}}, status: deployer.Status{NewerFailed: true}, fail: fmt.Errorf("https://git.test/acme/deploy/pull/7 waits to be merged: %w", deployer.ErrPending)}
	const next = "\nTo wait for it, run rollback again and name release r2\n"
	if out, err := runWith(t, f, false, "", "rollback", "prod", "-yes"); !errors.Is(err, errPending) || f.rollback != "r2" || !strings.HasSuffix(out, next) {
		t.Errorf("rolled back to %q, error %v:\n%s", f.rollback, err, out)
	}
	if out, err := runWith(t, f, false, "", "rollback", "prod", "r2", "-yes"); !errors.Is(err, errPending) || strings.Contains(out, "run rollback again") {
		t.Errorf("error %v:\n%s", err, out)
	}
}

// Argo CD does not say which earlier release was healthy, so a person has to choose.
func TestRollbackListsWhatToName(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	f := &fakeTarget{releases: []deployer.Release{{ID: "r9", Current: true, Healthy: true}, {ID: "r8", NoRollback: "image is gone"}}}
	for _, id := range []string{"r7", "r6", "r5", "r4", "r3", "r2"} {
		f.releases = append(f.releases, deployer.Release{ID: id, Image: "acme/web:" + id + "\nmore", Time: at})
	}
	_, err := runWith(t, f, false, "", "rollback", "prod", "-yes")
	if err == nil || f.applied {
		t.Fatalf("applied %v, error %v", f.applied, err)
	}
	lines := strings.Split(err.Error(), "\n")
	if len(lines) != 6 || lines[1] != `  r7  2026-01-02 03:04:05  acme/web:r7\nmore` || !strings.HasPrefix(lines[5], "  r3  ") || !strings.Contains(lines[0], "rollback again and name one") {
		t.Errorf("got %q", lines)
	}
	f.releases = f.releases[:2]
	if _, err := runWith(t, f, false, "", "rollback", "prod", "-yes"); err == nil || strings.Contains(err.Error(), "name one") {
		t.Errorf("nothing can be restored, and the error is %v", err)
	}
}

func TestOtherCommands(t *testing.T) {
	if out, err := runWith(t, &fakeTarget{}, false, "", "targets"); err != nil || out != "prod\nstaging\n" {
		t.Errorf("targets: %q, %v", out, err)
	}
	if out, err := runWith(t, &fakeTarget{}, false, "", "logs", "prod"); err == nil || !strings.Contains(out, "web-1 hello") || strings.Contains(out, "s3cr3t") {
		t.Errorf("logs: %q, %v", out, err)
	}
	if out, err := runWith(t, &fakeTarget{}, false, "", "version"); err != nil || !strings.HasPrefix(out, "nsgo-deploy ") || out == "nsgo-deploy \n" {
		t.Errorf("version: %q, %v", out, err)
	}
	for _, args := range [][]string{nil, {"deploy"}, {"plan"}, {"plan", "a", "b"}, {"rollback", "a", "b", "c"}, {"plan", "-nope", "prod"}} {
		if _, err := runWith(t, &fakeTarget{}, false, "", args...); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// The platform does not always know the values it should hide, but whoever runs the command set them here.
func TestMasksTheSecretsSetHere(t *testing.T) {
	for _, args := range [][]string{{"apply", "prod", "-yes"}, {"rollback", "prod", "r1", "-yes"}, {"status", "prod"}} {
		f := &fakeTarget{fail: fmt.Errorf("%w\nlast log lines:\n  using s3cr3t-value", deployer.ErrUnhealthy), says: " with s3cr3t-value", status: deployer.Status{State: deployer.Failing, Problems: []string{"cannot use s3cr3t-value"}}}
		out, err := runWith(t, f, false, "", args...)
		if args[0] != "status" && (!errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "using [secret]")) {
			t.Errorf("%q: error %v", args, err)
		}
		if all := out + fmt.Sprint(err); strings.Contains(all, "s3cr3t") || !strings.Contains(out, "[secret]") {
			t.Errorf("%q shows %s", args, all)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

// The password in the environment is for the registry in the project file. -image must not take it to another one.
func TestImageFlagDoesNotMoveThePassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nsgo-deployer.yaml")
	if err := os.WriteFile(path, []byte("app: {name: web, image: ghcr.io/acme/web:1}\ntargets: {prod: {railway: {project: p, environment: e, registryUser: acme}}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RAILWAY_TOKEN", "token")
	t.Setenv("REGISTRY_SERVER", "ghcr.io")
	t.Setenv("REGISTRY_PASSWORD", "reg-pw")
	sent, transport := 0, http.DefaultTransport
	http.DefaultTransport = roundTrip(func(*http.Request) (*http.Response, error) { sent++; return nil, errors.New("no network") })
	t.Cleanup(func() { http.DefaultTransport = transport })
	var out strings.Builder
	c := command{in: strings.NewReader(""), out: &out, err: &out, load: func(file string) (targets, error) { return load(file) }}
	err := c.run(t.Context(), []string{"apply", "prod", "-f", path, "-yes", "-image", "evil.example/acme/web:1"})
	if err == nil || !strings.Contains(err.Error(), "registry password is for ghcr.io") || sent != 0 {
		t.Errorf("%d requests, %v, output %q", sent, err, out.String())
	}
}

// TestNameOfATarget checks that a command acts on the app the target names, and not on the one that others in the file deploy.
func TestNameOfATarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nsgo-deployer.yaml")
	if err := os.WriteFile(path, []byte("app: {name: web, image: ghcr.io/acme/web:1}\ntargets: {production: {fly: {org: acme, region: nrt}}, staging: {name: web-staging, fly: {org: acme, region: nrt}}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLY_API_TOKEN", "token")
	var asked []string
	transport := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Path)
		return nil, errors.New("no network")
	})
	t.Cleanup(func() { http.DefaultTransport = transport })
	for target, app := range map[string]string{"production": "/apps/web", "staging": "/apps/web-staging"} {
		asked = nil
		var out strings.Builder
		c := command{in: strings.NewReader(""), out: &out, err: &out, load: func(file string) (targets, error) { return load(file) }}
		if err := c.run(t.Context(), []string{"plan", target, "-f", path}); err == nil || len(asked) == 0 || !strings.HasSuffix(asked[0], app) {
			t.Errorf("%s asked for %q, %v", target, asked, err)
		}
	}
}

// TestInterruptAtTheQuestion leaves the input open, as a terminal is when the user presses Ctrl-C.
func TestInterruptAtTheQuestion(t *testing.T) {
	in, typed := io.Pipe()
	defer typed.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := &fakeTarget{}
	c := command{in: in, out: io.Discard, err: io.Discard, tty: true, load: func(string) (targets, error) { return fakeProject{f}, nil }}
	done := make(chan error, 1)
	go func() { done <- c.run(ctx, []string{"apply", "prod"}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "nothing was changed") || f.applied {
			t.Errorf("applied %v, error %v", f.applied, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for an answer after the interrupt")
	}
}

func TestKeepsYourCredentialsFromTheApp(t *testing.T) {
	t.Setenv("FLY_API_TOKEN", "FlyV1 s3cr3t-value")
	// Windows would return the token for the other spellings too.
	for _, name := range []string{"FLY_API_TOKEN", "fly_api_token", "Fly_Api_Token"} {
		p, err := project.Parse([]byte("app: {name: web, image: a, secrets: [" + name + "]}\ntargets: {prod: {fly: {org: acme, region: nrt}}}"))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := (file{p}).Open("prod", ""); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: error %v", name, err)
		}
	}
}
