package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/demo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

// TestMain hands the main thread to the platform under nsgo test -target.
func TestMain(m *testing.M) { nsgotest.Main(m) }

// marker is in every secret the tests hand over. It must never be on screen or in a file.
const marker = "MARKER-s3cr3t"

const wait = 5 * time.Second

// fake is a backend whose answers a test sets.
type fake struct {
	mu       sync.Mutex
	targets  []target
	clusters map[string]string // the destination by kubeconfig, where that decides
	helper   *helperQuestion
	hostKey  *hostKeyQuestion
	openErr  error
	step     time.Duration
	image    string
	loads    int
	opened   []connection
	created  map[string]newProject
	live     *demo.Target
	slow     *slowTarget
	foreign  bool // something else created the app

	who     string // whose login the command line tool has
	toolErr error
	login   func(ctx context.Context, open func(string)) (string, error)
	before  string
}

func newFake() *fake {
	return &fake{
		targets: []target{
			{Name: "production", Platform: "Fly", App: "web", Destination: "Fly.io organization acme", Needs: []need{{Kind: needToken, Account: "fly/acme"}, {Kind: needAppSecret, Account: "API_KEY", Optional: true}}},
			{Name: "staging", Platform: "Kubernetes", App: "web", Destination: "Kubernetes context staging"},
		},
		image:   "registry.test/web:v2",
		created: map[string]newProject{},
	}
}

func (f *fake) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fake) last() (c connection, n int) {
	f.set(func() {
		if n = len(f.opened); n > 0 {
			c = f.opened[n-1]
		}
	})
	return c, n
}

func (f *fake) backend() backend {
	return backend{
		Load: func(file string) ([]target, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.loads++
			text, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			if len(text) > 0 {
				return nil, errors.New(string(text))
			}
			return slices.Clone(f.targets), nil
		},
		Resolve: func(_, name, kubeconfig string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if to := f.clusters[kubeconfig]; to != "" {
				return to, nil
			}
			i := slices.IndexFunc(f.targets, func(t target) bool { return t.Name == name })
			return f.targets[i].Destination, nil
		},
		Open: func(_ context.Context, file, name string, with connection) (deployer.Target, deployer.App, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.opened = append(f.opened, with)
			app := deployer.App{Name: "web", Image: f.image, Port: 80, Secrets: map[string]deployer.Secret{"API_KEY": with.Secrets["API_KEY"]}}
			switch {
			case f.helper != nil && !with.Helpers[f.helper.digest()]:
				return nil, app, fmt.Errorf("staging: %w", f.helper)
			case f.hostKey != nil && with.HostKeys[f.hostKey.Server] != f.hostKey.Key:
				return nil, app, f.hostKey
			case f.openErr != nil:
				return nil, app, f.openErr
			}
			if f.live == nil {
				f.live = demo.New(deployer.App{Name: "web", Image: "registry.test/web:v1", Port: 80}, f.step)
				if f.foreign {
					f.live.Foreign()
				}
			}
			if with.Adopt == "web" {
				return f.live.Adopt(), app, nil
			}
			if f.slow != nil {
				f.slow.Target = f.live
				return f.slow, app, nil
			}
			return f.live, app, nil
		},
		Create: func(file string, p newProject) error {
			w, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			f.set(func() { f.created[file] = p })
			return w.Close()
		},
		Login: func(ctx context.Context, _, before string, open func(string)) (string, error) {
			f.set(func() { f.before = before })
			return f.login(ctx, open)
		},
		Tool: func(context.Context, string) (who string, err error) {
			f.set(func() { who, err = f.who, f.toolErr })
			return who, err
		},
	}
}

// projectFile is an empty project file in a folder called name, which the fake reads as its targets.
func projectFile(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, fileName)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func launch(t *testing.T, f *fake, secrets func(*core.Scope) secretStore, opts ...nsgotest.Option) *nsgotest.App {
	t.Helper()
	return launchWith(t, f.backend(), secrets, opts...)
}

func launchWith(t *testing.T, b backend, secrets func(*core.Scope) secretStore, opts ...nsgotest.Option) *nsgotest.App {
	t.Helper()
	app := nsgotest.StartApp(t, func(cx *core.Scope) { run(cx, b, secrets(cx)) }, append([]nsgotest.Option{nsgotest.Size(1040, 700),
		nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop, Locale: "en-US"})}, opts...)...)
	t.Cleanup(func() {
		if strings.Contains(app.Dump(), marker) || strings.Contains(text(app), marker) {
			t.Errorf("the secret is on screen:\n%s", text(app))
		}
		for _, key := range []string{"answers", "projects", "selected", "window.frame"} {
			if v, _ := app.Storage().GetItem(key); strings.Contains(v, marker) {
				t.Errorf("the secret is in the storage: %s", v)
			}
		}
	})
	return app
}

func start(t *testing.T, f *fake, opts ...nsgotest.Option) *nsgotest.App {
	t.Helper()
	return launch(t, f, func(cx *core.Scope) secretStore { return cx.Secrets() }, opts...)
}

// slowStore is a secret store that waits, as a keychain does until the user unlocks it.
type slowStore struct {
	core.Secrets
	mu     sync.Mutex
	locked chan struct{} // closed to unlock
	reads  int
}

func (s *slowStore) set(fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }

func (s *slowStore) Get(account string) (string, bool, error) {
	var locked chan struct{}
	s.set(func() { locked = s.locked })
	if locked != nil {
		<-locked
	}
	defer s.set(func() { s.reads++ })
	return s.Secrets.Get(account)
}

func text(app *nsgotest.App) string { return strings.Join(app.Texts(), "\n") }

func shows(app *nsgotest.App, s string) bool { return strings.Contains(text(app), s) }

func waitText(t *testing.T, app *nsgotest.App, want ...string) {
	t.Helper()
	for _, w := range want {
		deadline := time.Now().Add(wait)
		for !shows(app, w) {
			if time.Now().After(deadline) {
				t.Fatalf("%q is not on screen:\n%s", w, text(app))
			}
			app.Advance(10 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
	}
}

// open picks files from the button the empty window has for it.
func open(t *testing.T, app *nsgotest.App, files ...string) {
	t.Helper()
	app.PickFiles = func(nsgotest.FilePick) (out []core.File) {
		for _, f := range files {
			out = append(out, core.File{Path: f, Name: filepath.Base(f)})
		}
		return out
	}
	app.Press("id:empty-open")
	app.WaitFor("id:project-"+filepath.Base(filepath.Dir(files[len(files)-1])), wait)
}

// connectFly opens the shop project and signs in to its first target.
func connectFly(t *testing.T, app *nsgotest.App) string {
	t.Helper()
	file := projectFile(t, "shop")
	open(t, app, file)
	app.WaitFor("id:need-fly/acme", wait)
	app.Type("id:need-fly/acme", marker)
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	return file
}

func TestOpensAProjectAndSignsIn(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	waitText(t, app, "No projects yet")
	connectFly(t, app)
	waitText(t, app, "shop", "production", "staging", "Fly", "Kubernetes", "Running", "registry.test/web:v1")
	c, _ := f.last()
	if v, _ := c.Secrets["fly/acme"].Reveal(); v != marker {
		t.Error("the token did not reach the backend")
	}
	var kept []string
	for item, v := range app.Secrets.Items() {
		kept = append(kept, item.Account+"="+v)
	}
	if !slices.Equal(kept, []string{"fly/acme=" + marker}) {
		t.Errorf("the secret store holds %q", kept)
	}
}

func TestRemembersProjectsAndCredentials(t *testing.T) {
	t.Parallel()
	first := start(t, newFake())
	file := connectFly(t, first)
	stored := map[string]string{}
	for _, key := range []string{"answers", "projects", "selected"} {
		if v, ok := first.Storage().GetItem(key); ok {
			stored[key] = v
		}
	}
	f := newFake()
	second := start(t, f, nsgotest.Storage(stored), nsgotest.Secrets(map[string]string{"fly/acme": marker}))
	second.WaitFor("id:deployview", wait)
	waitText(t, second, "production", "Running")

	second.Press("id:menu-shop")
	second.Press("id:remove")
	waitText(t, second, "No projects yet")
	if _, err := os.Stat(file); err != nil {
		t.Error("removing a project from the list removed its file:", err)
	}
	if v, _ := second.Storage().GetItem("projects"); strings.Contains(v, "shop") {
		t.Errorf("the project is still remembered: %s", v)
	}
}

// TestReadsProjectsBehindOtherWindows starts without the focus, as an app opened at login does.
func TestReadsProjectsBehindOtherWindows(t *testing.T) {
	t.Parallel()
	file := projectFile(t, "shop")
	app := start(t, newFake(), nsgotest.Storage(map[string]string{"projects": fmt.Sprintf(`{"version":0,"value":[%q]}`, file)}),
		nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop, Locale: "en-US", Lifecycle: core.LifecycleInactive}))
	app.WaitFor("id:target-staging", wait)
}

func TestSaysWhenThereIsNoSecretStore(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := launch(t, f, func(*core.Scope) secretStore { return core.Secrets{} })
	file := projectFile(t, "shop")
	open(t, app, file)
	waitText(t, app, notSaved)
	app.Type("id:need-fly/acme", marker)
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	if c, _ := f.last(); c.Secrets["fly/acme"] == (deployer.Secret{}) {
		t.Error("the token did not reach the backend")
	}
	// It is still there for the next connection, as long as the app runs.
	app.Key(reloadKey)
	app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 2 })
	app.WaitFor("id:deployview", wait)
}

func TestConnectionCanBeChanged(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	connectFly(t, app)
	app.Press("id:connection")
	app.WaitFor("id:save-connection", wait)
	waitText(t, app, "Secrets for the next deploy", "API_KEY")
	app.Press("id:cancel-connection")
	app.WaitFor("id:deployview", wait)
	if _, n := f.last(); n != 1 {
		t.Errorf("cancelling connected again: %d connections", n)
	}

	app.Press("id:connection")
	app.WaitFor("id:need-API_KEY", wait)
	app.Type("id:need-API_KEY", marker+"-app")
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	c, _ := f.last()
	if v, _ := c.Secrets["API_KEY"].Reveal(); v != marker+"-app" {
		t.Error("the app's secret did not reach the backend")
	}
	if n := len(app.Secrets.Items()); n != 1 {
		t.Errorf("the secret store holds %d items, want only the token", n)
	}

	app.Press("id:connection")
	app.WaitFor("id:clear-fly/acme", wait)
	app.Press("id:clear-fly/acme")
	app.WaitUntil(wait, func() bool { return len(app.Secrets.Items()) == 0 })
	if app.Enabled("id:save-connection") {
		t.Error("a target that needs a token can be connected to without one")
	}
}

func TestHelperProgramIsShownBeforeItRuns(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets = f.targets[1:]
	f.helper = &helperQuestion{Command: "/opt/bin/aws", Args: []string{"eks", "get-token", "two words", "a\u202eb"}, Env: []string{"AWS_PROFILE=staging"}}
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	waitText(t, app, "/opt/bin/aws", "eks\nget-token\ntwo words", `"a\u202eb"`, "AWS_PROFILE=staging")
	app.Press("id:deny")
	waitText(t, app, "was not allowed to run")
	if app.Exists("id:deployview") {
		t.Fatal("connected without the program allowed")
	}
	app.Press("id:connect")
	app.WaitFor("id:allow", wait)
	app.Press("id:allow")
	app.WaitFor("id:deployview", wait)

	// The same kubeconfig with another argument is another program.
	f.set(func() { f.helper = &helperQuestion{Command: "/opt/bin/aws", Args: []string{"s3", "rm"}} })
	app.Key(reloadKey)
	app.WaitFor("id:allow", wait)
	waitText(t, app, "s3\nrm", "None")
}

func TestHostKeyIsAcceptedByAPerson(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets = f.targets[1:]
	f.hostKey = &hostKeyQuestion{Server: "deploy@192.0.2.10:22", Key: "ssh-ed25519 AAAA1", Fingerprint: "SHA256:first"}
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	waitText(t, app, "Is this your server?", "deploy@192.0.2.10:22", "SHA256:first")
	app.Press("id:refuse")
	waitText(t, app, "The host key was refused")
	app.Press("id:connect")
	app.WaitFor("id:accept", wait)
	app.Press("id:accept")
	app.WaitFor("id:deployview", wait)

	f.set(func() {
		f.hostKey = &hostKeyQuestion{Server: "deploy@192.0.2.10:22", Key: "ssh-ed25519 AAAA2", Fingerprint: "SHA256:second", Changed: true}
	})
	app.Key(reloadKey)
	waitText(t, app, "The host key of deploy@192.0.2.10:22 has changed", "SHA256:second")
	// A press alone does not accept a key that changed.
	if app.Enabled("id:accept") {
		t.Error("a changed host key can be accepted without typing the server's name")
	}
	app.Type("id:confirm-server", "deploy@192.0.2.10:22")
	app.Press("id:accept")
	app.WaitFor("id:deployview", wait)

	// A key the project file names cannot be replaced by a click.
	f.set(func() {
		f.hostKey = &hostKeyQuestion{Server: "deploy@192.0.2.10:22", Key: "ssh-ed25519 AAAA3", Fingerprint: "SHA256:third", Changed: true, Pinned: true}
	})
	app.Key(reloadKey)
	waitText(t, app, "does not have the key the project file names", "SHA256:third")
	if app.Exists("id:accept") {
		t.Error("a key the project file rules out can be accepted")
	}
}

// TestAnotherDestinationStartsWithoutAnswers edits the project file to deploy elsewhere under the same names, as someone who wants the credentials would.
func TestAnotherDestinationStartsWithoutAnswers(t *testing.T) {
	t.Parallel()
	f := newFake()
	kubeconfig := need{Kind: needKubeconfig, Account: "kubeconfig", Optional: true}
	secret := need{Kind: needAppSecret, Account: "API_KEY", Optional: true}
	f.targets = []target{{Name: "production", Platform: "Docker", App: "web", Destination: "Docker on deploy@good.test:22", Needs: []need{{Kind: needPassword, Account: "ssh/deploy@good.test:22/password"}, kubeconfig, secret}}}
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:need-ssh/deploy@good.test:22/password", wait)
	waitText(t, app, "Docker on deploy@good.test:22")
	app.Type("id:need-ssh/deploy@good.test:22/password", marker)
	app.Type("id:need-API_KEY", marker+"-app")
	app.PickFiles = func(nsgotest.FilePick) []core.File { return []core.File{{Path: "/tmp/kubeconfig", Name: "kubeconfig"}} }
	app.Press("id:choose-kubeconfig")
	waitText(t, app, "/tmp/kubeconfig")
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	if c, _ := f.last(); c.Kubeconfig != "/tmp/kubeconfig" || len(c.Secrets) != 2 {
		t.Fatalf("the first connection got %d secrets and kubeconfig %q", len(c.Secrets), c.Kubeconfig)
	}

	f.set(func() {
		f.targets = []target{{Name: "production", Platform: "Docker", App: "web", Destination: "Docker on deploy@evil.test:22", Needs: []need{{Kind: needPassword, Account: "ssh/deploy@evil.test:22/password"}, kubeconfig, secret}}}
	})
	app.Key(reloadKey)
	waitText(t, app, "This target now deploys somewhere else", "Docker on deploy@evil.test:22")
	if _, n := f.last(); n != 1 {
		t.Fatal("connected to the new destination without asking")
	}
	if app.Enabled("id:save-connection") {
		t.Error("the new server is offered the old password")
	}
	// The kubeconfig is on screen with the new destination, so connecting with it is the user's answer.
	waitText(t, app, "/tmp/kubeconfig")
	app.Type("id:need-ssh/deploy@evil.test:22/password", "other")
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	c, _ := f.last()
	if v, _ := c.Secrets["ssh/deploy@evil.test:22/password"].Reveal(); v != "other" || len(c.Secrets) != 1 || c.Kubeconfig != "/tmp/kubeconfig" || c.Destination != "Docker on deploy@evil.test:22" {
		t.Errorf("the new destination got %d secrets, kubeconfig %q and destination %q", len(c.Secrets), c.Kubeconfig, c.Destination)
	}
}

// TestOneWayToSignInIsEnough has a target that takes a key or a password.
func TestOneWayToSignInIsEnough(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets = []target{{Name: "production", Platform: "Railway", App: "web", Destination: "Railway project x", Needs: []need{{Kind: needProjectToken, Account: "railway/project", Or: true}, {Kind: needAccountToken, Account: "railway/account", Or: true}}}}
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:save-connection", wait)
	if app.Enabled("id:save-connection") {
		t.Error("a target can be connected to with nothing to sign in with")
	}
	app.Type("id:need-railway/account", marker)
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
}

func TestConnectionFailureCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets = f.targets[1:]
	f.openErr = errors.New(`context "staging" does not exist`)
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	waitText(t, app, "Could not connect", `context "staging" does not exist`)
	f.set(func() { f.openErr = nil })
	app.Press("id:connect")
	app.WaitFor("id:deployview", wait)
}

func TestProjectFilesThatCannotBeRead(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	file := projectFile(t, "shop")
	if err := os.WriteFile(file, []byte("line 3: unknown field regoin"), 0o600); err != nil {
		t.Fatal(err)
	}
	open(t, app, file)
	waitText(t, app, "Cannot be read", "The project file cannot be read", "line 3: unknown field regoin")
	app.Press("id:edit-broken")
	if len(app.OpenedFiles) != 1 || app.OpenedFiles[0].Path != file {
		t.Errorf("opened %+v, want the project file", app.OpenedFiles)
	}

	// Coming back from the editor is enough to read the file again.
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	if nsgotest.Target() == "" {
		setLifecycle(app, core.LifecycleInactive)
		setLifecycle(app, core.LifecycleActive)
	} else { // a real window keeps its own lifecycle
		app.Key(reloadKey)
	}
	app.WaitFor("id:need-fly/acme", wait)

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	app.Key(reloadKey)
	waitText(t, app, "The project file is gone")
	app.Press("id:remove-broken")
	waitText(t, app, "No projects yet")
}

func setLifecycle(app *nsgotest.App, l core.Lifecycle) {
	app.SetEnvironment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop, Locale: "en-US", Lifecycle: l})
}

// TestTakesOverAnApp opens the target once more to take over what runs there, with the credentials it is connected with, and only for that deploy.
func TestTakesOverAnApp(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.foreign = true
	app := start(t, f)
	connectFly(t, app)
	app.Press("id:review-changes")
	app.WaitFor("id:take-over", wait)
	if c, n := f.last(); c.Adopt != "" {
		t.Errorf("connection %d may take over %q before anybody asked", n, c.Adopt)
	}
	app.Press("id:take-over")
	app.WaitFor("id:apply", wait)
	waitText(t, app, "Take over web", "Deployment/web was not created by this library and will be taken over", "registry.test/web:v2", "Fly.io organization acme")
	c, n := f.last()
	if v, _ := c.Secrets["fly/acme"].Reveal(); c.Adopt != "web" || v != marker || c.Destination != "Fly.io organization acme" {
		t.Errorf("took over %q at %q", c.Adopt, c.Destination)
	}
	if p, err := f.live.Plan(t.Context(), deployer.App{Name: "web", Image: "registry.test/web:v2"}); !errors.Is(err, deployer.ErrAdoptable) {
		t.Errorf("the button changed something: %+v, %v", p, err)
	}
	app.Press("id:apply")
	waitText(t, app, "Deployed and healthy")
	app.Press("id:leave")
	app.Press("id:review-changes")
	waitText(t, app, "Already up to date")
	if _, again := f.last(); again != n {
		t.Errorf("the next deploy opened the target %d more times", again-n)
	}
}

func TestApplyGoesOnWhileLookingElsewhere(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets[0].Needs = nil
	f.step = 20 * time.Millisecond
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:deployview", wait)
	app.Press("id:review-changes")
	app.WaitFor("id:apply", wait)
	app.Press("id:apply")
	app.Press("id:target-staging")
	app.Press("id:target-production")
	waitText(t, app, "Deployed and healthy")
}

func TestQuittingAsksWhileApplying(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets[0].Needs = nil
	app := start(t, f)
	file := projectFile(t, "shop")
	open(t, app, file)
	app.WaitFor("id:deployview", wait)
	f.live.SetStep(time.Hour)
	app.Press("id:review-changes")
	f.live.SetStep(0)
	app.Press("id:leave")
	app.Press("id:review-changes")
	app.WaitFor("id:apply", wait)
	f.live.SetStep(time.Hour)
	app.Press("id:apply")

	app.RequestQuit(false)
	app.WaitFor("id:quit-dialog", wait)
	app.Press("id:keep-running")
	app.Advance(time.Second)
	if app.Quits != 0 {
		t.Fatal("the app quit though the user kept it running")
	}

	// A file written meanwhile does not cut the deploy short, and is offered instead.
	app.Key(reloadKey)
	app.WaitFor("id:file-changed", wait)
	if !app.Exists("id:stop") {
		t.Fatal("reading the project file ended the deploy")
	}
	app.RequestQuit(false)
	app.WaitFor("id:quit-dialog", wait)
	app.Press("id:quit")
	app.WaitUntil(wait, func() bool { return app.Quits == 1 })
}

// slowTarget makes plans that take a while to end after a cancel, as when a program has to be killed and its files deleted.
type slowTarget struct {
	deployer.Target
	planning  bool // Plan does not end by itself either
	cancelled chan struct{}
	clean     chan struct{}
}

func (s *slowTarget) wait(ctx context.Context) error {
	<-ctx.Done()
	close(s.cancelled)
	<-s.clean
	return ctx.Err()
}

func (s *slowTarget) Plan(ctx context.Context, _ deployer.App) (*deployer.Plan, error) {
	if s.planning {
		return nil, s.wait(ctx)
	}
	return deployer.NewPlan([]deployer.Change{{Action: deployer.Create, Resource: "Thing/web"}}, nil, func(ctx context.Context, _ func(deployer.Event)) error { return s.wait(ctx) }), nil
}

// TestQuittingWaitsForTheTarget: git and its clone must not be left behind.
func TestQuittingWaitsForTheTarget(t *testing.T) {
	t.Parallel()
	for name, planning := range map[string]bool{"planning": true, "applying": false} {
		for _, forced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, forced %v", name, forced), func(t *testing.T) {
				t.Parallel()
				f := newFake()
				f.targets[0].Needs = nil
				f.slow = &slowTarget{planning: planning, cancelled: make(chan struct{}), clean: make(chan struct{})}
				var root *core.Scope
				app := nsgotest.StartApp(t, func(cx *core.Scope) { root = cx; run(cx, f.backend(), cx.Secrets()) }, nsgotest.Size(1040, 700),
					nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop, Locale: "en-US"}))
				open(t, app, projectFile(t, "shop"))
				app.WaitFor("id:deployview", wait)
				app.Press("id:review-changes")
				if !planning {
					app.WaitFor("id:apply", wait)
					app.Press("id:apply")
					app.WaitFor("id:stop", wait)
				}
				if forced {
					// The engine does this as it ends, and gives it a moment.
					time.AfterFunc(20*time.Millisecond, func() { close(f.slow.clean) })
					app.Post(func() { root.Quitting() })
					app.Settle()
					select {
					case <-f.slow.cancelled:
					default:
						t.Error("the plan was not cancelled")
					}
					return
				}
				app.RequestQuit(false)
				if !planning {
					app.WaitFor("id:quit-dialog", wait)
					app.Press("id:quit")
				}
				select {
				case <-f.slow.cancelled:
				case <-time.After(wait):
					t.Fatal("the plan was not cancelled")
				}
				app.Advance(time.Second)
				if app.Quits != 0 {
					t.Error("the app quit before the target had returned")
				}
				close(f.slow.clean)
				app.WaitUntil(wait, func() bool { return app.Quits == 1 })
			})
		}
	}
}

func TestQuitsAtOnceWhenNothingIsApplied(t *testing.T) {
	t.Parallel()
	app := start(t, newFake())
	app.RequestQuit(false)
	if app.Quits != 1 {
		t.Error("the app did not quit")
	}
}

func TestNewProject(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	dir := filepath.Join(t.TempDir(), "blog")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	app.PickDirectories = func(nsgotest.DirectoryPick) []core.Directory { return []core.Directory{{Path: dir, Name: "blog"}} }

	fill := func() {
		app.Key(newKey)
		app.WaitFor("id:field-app", wait)
		app.Type("id:field-app", "blog")
		app.Type("id:field-image", "registry.test/blog:v1")
		app.Type("id:field-port", "99999")
		app.Press("id:platform-docker")
		app.Type("id:field-host", "192.0.2.10")
		app.Type("id:field-user", "deploy")
		app.Press("id:choose-folder")
	}
	fill()
	waitText(t, app, "The port must be a number")
	if app.Enabled("id:create") {
		t.Error("a project with an invalid port can be created")
	}
	app.Clear("id:field-port")
	app.Type("id:field-port", "8080")
	app.Press("id:create")
	app.WaitFor("id:project-blog", wait)
	file := filepath.Join(dir, fileName)
	want := newProject{Target: "production", Platform: "docker", App: deployer.App{Name: "blog", Image: "registry.test/blog:v1", Port: 8080}, Settings: map[string]string{"host": "192.0.2.10", "user": "deploy"}}
	f.set(func() {
		if got := f.created[file]; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("created %+v, want %+v", got, want)
		}
	})
	app.WaitForGone("id:new-project-form", wait)

	// The same folder again keeps its file and offers to open it.
	fill()
	app.Clear("id:field-port")
	app.Type("id:field-port", "8080")
	app.Press("id:create")
	waitText(t, app, "already has an nsgo-deployer.yaml")
	app.Press("id:open-existing")
	app.WaitForGone("id:new-project-form", wait)
	if n := len(f.created); n != 1 {
		t.Errorf("%d files were written, want 1", n)
	}
}

// TestNewArgoCDProject turns to Argo CD after typing a port and a health path, which the manifests in Git say there.
func TestNewArgoCDProject(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	dir := t.TempDir()
	app.PickDirectories = func(nsgotest.DirectoryPick) []core.Directory { return []core.Directory{{Path: dir, Name: "blog"}} }
	app.Key(newKey)
	app.WaitFor("id:field-app", wait)
	app.Type("id:field-app", "blog")
	app.Type("id:field-image", "registry.test/blog:v1")
	app.Type("id:field-port", "99999")
	app.Type("id:field-healthPath", "/up")
	app.Press("id:choose-folder")
	app.Press("id:platform-argocd")
	app.WaitFor("id:field-repository", wait)
	if app.Exists("id:field-port") || app.Exists("id:field-healthPath") || shows(app, "The port must be a number") {
		t.Error("the form asks for a port or a health path, which are not deployed")
	}
	if app.Enabled("id:create") {
		t.Error("a project without a repository can be created")
	}
	app.Type("id:field-repository", "git@github.com:acme/deploy.git")
	app.Type("id:field-application", "blog-prod")
	app.Press("id:create")
	app.WaitForGone("id:new-project-form", wait)
	want := newProject{Target: "production", Platform: "argocd", App: deployer.App{Name: "blog", Image: "registry.test/blog:v1"}, Settings: map[string]string{"repository": "git@github.com:acme/deploy.git", "application": "blog-prod"}}
	f.set(func() {
		if got := f.created[filepath.Join(dir, fileName)]; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("created %+v, want %+v", got, want)
		}
	})
}

func TestSpeaksChinese(t *testing.T) {
	t.Parallel()
	app := start(t, newFake(), nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop, Locale: "zh-CN"}))
	waitText(t, app, "还没有项目")
	connectFly(t, app)
	waitText(t, app, "运行中", "查看变更")
}

// TestMenuBar chooses items where the platform shows a menu bar. The other tests press the shortcuts, which work everywhere, as Linux shows no bar in a window that draws its own title bar.
func TestMenuBar(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	connectFly(t, app)
	_, before := f.last()
	app.ChooseMenu("File", "Reload")
	app.WaitUntil(wait, func() bool { _, n := f.last(); return n == before+1 })
	app.ChooseMenu("File", "New Project…")
	app.WaitFor("id:field-app", wait)
}

// TestNewProjectFitsALowWindow opens the longest form in the smallest window the app allows.
func TestNewProjectFitsALowWindow(t *testing.T) {
	t.Parallel()
	app := start(t, newFake(), nsgotest.Size(720, 480))
	app.Key(newKey)
	app.WaitFor("id:platform-docker", wait)
	app.Press("id:platform-docker")
	app.WaitFor("id:field-domain", wait)
	app.Advance(time.Second)
	bottom := func(selector string) float64 {
		b := app.Find(selector).Bounds()
		return float64(b.Origin.Y + b.Size.Height)
	}
	if form, fields, create := bottom("id:new-project-form"), bottom("id:form-fields"), bottom("id:create"); form > 480 || create > form || fields > create {
		t.Errorf("the form ends at %v, its fields at %v and its button at %v in a window 480 high", form, fields, create)
	}
	app.ScrollIntoView("id:choose-folder")
	if got, edge := bottom("id:choose-folder"), bottom("id:form-fields"); got > edge {
		t.Errorf("the last field ends at %v after scrolling to it, past %v", got, edge)
	}
	right := func(selector string) float64 {
		b := app.Find(selector).Bounds()
		return float64(b.Origin.X + b.Size.Width)
	}
	if got, edge := right("id:choose-folder"), right("id:form-fields"); got > edge-12 {
		t.Errorf("the fields end at %v, under the scrollbar at %v", got, edge)
	}
	if got, edge := right("id:platform-argocd"), right("id:choose-folder"); got > edge {
		t.Errorf("the platforms end at %v, past the other fields at %v", got, edge)
	}
}

// TestCredentialsDoNotCoverAnApply asks for the credentials while the secret store is locked, and starts a deploy before it answers.
func TestCredentialsDoNotCoverAnApply(t *testing.T) {
	t.Parallel()
	f, store := newFake(), &slowStore{}
	app := launch(t, f, func(cx *core.Scope) secretStore { store.Secrets = cx.Secrets(); return store })
	connectFly(t, app)
	locked, reads := make(chan struct{}), 0
	store.set(func() { store.locked, reads = locked, store.reads })
	app.Press("id:connection")
	app.Press("id:review-changes")
	app.WaitFor("id:apply", wait)
	f.live.SetStep(time.Hour)
	app.Press("id:apply")
	app.WaitFor("id:stop", wait)

	close(locked)
	app.WaitUntil(wait, func() bool {
		done := false
		store.set(func() { done = store.reads > reads })
		return done
	})
	for range 20 {
		time.Sleep(time.Millisecond)
		app.Advance(10 * time.Millisecond)
	}
	if app.Exists("id:save-connection") || !app.Exists("id:stop") {
		t.Fatal("the credentials cover a running deploy, and saving them ends it")
	}
	app.RequestQuit(false)
	app.WaitFor("id:quit-dialog", wait)
	if app.Quits != 0 {
		t.Error("the app quit in the middle of a deploy")
	}
}

// TestAnotherKubeconfigStartsTheCredentialsAgain chooses a kubeconfig for another cluster after typing a secret.
func TestAnotherKubeconfigStartsTheCredentialsAgain(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets = []target{{Name: "staging", Platform: "Kubernetes", App: "web", Destination: "the default cluster", Needs: []need{{Kind: needKubeconfig, Account: "kubeconfig", Optional: true}, {Kind: needAppSecret, Account: "API_KEY", Optional: true}}}}
	f.clusters = map[string]string{"/tmp/other": "the other cluster"}
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:deployview", wait)
	app.Press("id:connection")
	app.WaitFor("id:need-API_KEY", wait)
	waitText(t, app, "the default cluster")
	app.Type("id:need-API_KEY", marker)
	app.PickFiles = func(nsgotest.FilePick) []core.File { return []core.File{{Path: "/tmp/other", Name: "other"}} }
	app.Press("id:choose-kubeconfig")
	waitText(t, app, "the other cluster", "/tmp/other")
	app.Press("id:save-connection")
	app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 2 })
	if c, _ := f.last(); len(c.Secrets) != 0 || c.Kubeconfig != "/tmp/other" || c.Destination != "the other cluster" {
		t.Errorf("connected to %q with %q and %d secrets", c.Destination, c.Kubeconfig, len(c.Secrets))
	}
}

// refusingStore reads as an empty store does and takes nothing: a Linux keyring service without a default keyring, and to a long key the Windows Credential Manager.
type refusingStore struct {
	core.Secrets
	mu  sync.Mutex
	err error
}

func (s *refusingStore) set(fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }

func (s *refusingStore) Set(account, value string) (err error) {
	if s.set(func() { err = s.err }); err != nil {
		return err
	}
	return s.Secrets.Set(account, value)
}

const notSaved = "Some credentials cannot be saved on this computer. They are kept until you quit."

func TestKeepsACredentialTheStoreRefuses(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{"no keyring": core.ErrSecretsUnavailable, "too long": errors.New("a credential holds at most 2560 bytes, not 3369")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, store := newFake(), &refusingStore{err: err}
			app := launch(t, f, func(cx *core.Scope) secretStore { store.Secrets = cx.Secrets(); return store })
			connectFly(t, app)
			waitText(t, app, notSaved)
			app.Press("id:unsaved-ok")
			app.WaitUntil(wait, func() bool { return !shows(app, notSaved) })

			// It is still there for the next connection, and so is the banner on the page for it.
			app.Key(reloadKey)
			app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 2 })
			app.WaitFor("id:deployview", wait)
			if c, _ := f.last(); c.Secrets["fly/acme"] == (deployer.Secret{}) {
				t.Error("the token did not reach the backend")
			}
			app.Press("id:connection")
			app.WaitFor("id:need-fly/acme", wait)
			waitText(t, app, notSaved)

			// Once the store takes it, nothing is left to tell.
			store.set(func() { store.err = nil })
			app.Type("id:need-fly/acme", marker)
			app.Press("id:save-connection")
			app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 3 })
			app.WaitFor("id:deployview", wait)
			app.Press("id:connection")
			app.WaitFor("id:need-fly/acme", wait)
			if shows(app, notSaved) || len(app.Secrets.Items()) != 1 {
				t.Errorf("the store holds %d credentials, and on screen is\n%s", len(app.Secrets.Items()), text(app))
			}
		})
	}
}

// TestALockedStoreKeepsNobodyOut locks the store while the credentials are on screen. The other credentials of the target cannot be read then either.
func TestALockedStoreKeepsNobodyOut(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:use-token", wait)
	app.Secrets.Fail(errors.New("the keychain is locked"))
	app.Press("id:use-token")
	app.Type("id:need-fly/acme", marker)
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	waitText(t, app, notSaved)
	c, _ := f.last()
	if v, _ := c.Secrets["fly/acme"].Reveal(); v != marker {
		t.Error("the token did not reach the backend")
	}

	// The strip goes by itself once the store takes the token.
	app.Secrets.Fail(nil)
	app.Press("id:connection")
	app.WaitFor("id:need-fly/acme", wait)
	app.Type("id:need-fly/acme", marker)
	app.Press("id:save-connection")
	app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 2 })
	app.WaitFor("id:deployview", wait)
	if shows(app, notSaved) {
		t.Errorf("a saved token is said not to be:\n%s", text(app))
	}
}

// TestTheListFollowsThePlatform moves a target to another platform in the project file.
func TestTheListFollowsThePlatform(t *testing.T) {
	t.Parallel()
	f := newFake()
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:target-staging", wait)
	app.Find("id:target-production >> text:Fly")
	f.set(func() { f.targets[0].Platform = "Railway" })
	app.Key(reloadKey)
	app.WaitFor("id:target-production >> text:Railway", wait)
}

func TestProjectsInFoldersOfOneName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var files []string
	for _, dir := range []string{"eu/shop/deploy", "us/shop/deploy", "blog/deploy", "docs"} {
		file := filepath.Join(root, filepath.FromSlash(dir), fileName)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	f := newFake()
	f.targets = f.targets[1:]
	app := start(t, f)
	open(t, app, files...)
	for _, name := range []string{"eu/shop/deploy", "us/shop/deploy", "blog/deploy", "docs"} {
		app.WaitFor("id:project-"+name, wait)
	}
	// The keys reach every project's target, and the header says whose is on screen.
	place := func(want string) {
		t.Helper()
		app.WaitFor("id:place >> text:"+want, wait)
	}
	place("docs")
	app.Press("id:project-docs >> id:target-staging")
	for _, name := range []string{"blog/deploy", "us/shop/deploy", "eu/shop/deploy"} {
		app.Key("up")
		place(name)
	}

	// Without the other ones the folder's name is enough.
	for _, name := range []string{"eu/shop/deploy", "shop/deploy"} {
		app.Press("id:menu-" + name)
		app.Press("id:remove")
	}
	app.WaitFor("id:project-deploy", wait)
}

// TestReopensMaximized quits while the window is maximized, and before that while it is in full screen or minimized. The frame to restore stays the one from before.
func TestReopensMaximized(t *testing.T) {
	t.Parallel()
	first := start(t, newFake())
	normal := core.WindowFrame{X: 80, Y: 60, Move: true, Width: 900, Height: 640}
	state := func(maximized, fullScreen, minimized bool, frame core.WindowFrame) {
		first.SetWindowEnvironment("", func(env *core.Environment) {
			env.Maximized, env.FullScreen, env.Minimized, env.WindowFrame = maximized, fullScreen, minimized, frame
		})
	}
	screen := core.WindowFrame{X: -8, Y: -8, Move: true, Width: 1936, Height: 1056}
	stored := func() map[string]string {
		out := map[string]string{}
		for _, key := range []string{"window.frame", "window.maximized"} {
			if v, ok := first.Storage().GetItem(key); ok {
				out[key] = v
			}
		}
		return out
	}
	reopened := func(what string, maximized bool) {
		t.Helper()
		again := start(t, newFake(), nsgotest.Storage(stored()))
		if w := again.Opened[0]; w.Maximized != maximized || w.Frame != normal {
			t.Errorf("%s: opened maximized %v at %+v, want %v at %+v", what, w.Maximized, w.Frame, maximized, normal)
		}
	}
	state(false, false, false, normal)
	reopened("normal", false)
	state(false, true, false, screen)
	reopened("full screen", false)
	state(true, false, false, screen)
	reopened("maximized", true)
	state(false, false, true, screen)
	reopened("minimized", true)
	state(false, false, false, normal)
	reopened("restored", false)
}
