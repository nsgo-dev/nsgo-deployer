package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer/internal/login"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

// newLoginFake has a target with the ways to sign in that Fly and Railway have.
func newLoginFake(appSecrets ...string) *fake {
	f := newFake()
	f.targets = []target{{Name: "production", Platform: "Fly", App: "web", Destination: "Fly.io organization acme", Needs: []need{
		{Kind: needLogin, Account: "login/fly", Or: true}, {Kind: needTool, Account: "tool/fly", For: "fly", Or: true}, {Kind: needToken, Account: "fly/acme", Or: true}}}}
	for _, name := range appSecrets {
		f.targets[0].Needs = append(f.targets[0].Needs, need{Kind: needAppSecret, Account: name, Optional: true})
	}
	f.login = func(_ context.Context, open func(string)) (string, error) {
		open("https://fly.test/approve")
		return marker, nil
	}
	return f
}

func items(app *nsgotest.App) []string {
	var out []string
	for item := range app.Secrets.Items() {
		out = append(out, item.Account)
	}
	slices.Sort(out)
	return out
}

func TestSignsInWithTheBrowser(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:sign-in-login/fly", wait)
	if app.Exists("id:save-connection") || app.Exists("id:need-fly/acme") || app.Exists("id:sign-in-tool/fly") {
		t.Errorf("more than the ways to sign in is on screen:\n%s", text(app))
	}
	app.Press("id:sign-in-login/fly")
	app.WaitFor("id:deployview", wait)
	if !slices.Equal(app.OpenedURLs, []string{"https://fly.test/approve"}) {
		t.Errorf("the browser was sent to %q", app.OpenedURLs)
	}
	c, _ := f.last()
	if v, _ := c.Secrets["login/fly"].Reveal(); v != marker || c.SignIn != "login/fly" {
		t.Errorf("connected with %q", c.SignIn)
	}
	if got := items(app); !slices.Equal(got, []string{"login/fly"}) {
		t.Errorf("the secret store holds %q", got)
	}

	// Signing in again tells the backend what there was, and signing out asks anew.
	app.Press("id:connection")
	app.WaitFor("id:signed-in", wait)
	waitText(t, app, "Signed in with the browser")
	app.Press("id:clear-login/fly")
	app.WaitUntil(wait, func() bool { return len(app.Secrets.Items()) == 0 })
	app.WaitFor("id:sign-in-login/fly", wait)
}

func TestALoginCanBeCancelledOrFail(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	ended := make(chan error, 1)
	f.login = func(ctx context.Context, open func(string)) (string, error) {
		open("https://fly.test/approve")
		<-ctx.Done()
		ended <- ctx.Err()
		return marker, nil // approved a moment too late
	}
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:sign-in-login/fly", wait)
	app.Press("id:sign-in-login/fly")
	waitText(t, app, "Approve the login in the browser")
	app.Press("id:cancel-sign-in")
	app.WaitFor("id:sign-in-login/fly", wait)
	<-ended
	f.login = func(context.Context, func(string)) (string, error) {
		return "", errors.New("the login was refused in the browser")
	}
	app.Press("id:sign-in-login/fly")
	waitText(t, app, "The login was not finished", "the login was refused in the browser")
	if n := len(app.Secrets.Items()); n != 0 {
		t.Errorf("%d logins were kept", n)
	}
	if _, n := f.last(); n != 0 {
		t.Error("connected without a login")
	}
}

func TestNoBrowser(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	ended := make(chan struct{})
	f.login = func(ctx context.Context, open func(string)) (string, error) {
		open("https://fly.test/approve")
		<-ctx.Done()
		close(ended)
		return "", ctx.Err()
	}
	app := start(t, f)
	app.OpenURL = func(string) bool { return false }
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:sign-in-login/fly", wait)
	app.Press("id:sign-in-login/fly")
	waitText(t, app, "The browser did not open")
	<-ended
}

func TestUsesTheToolsLogin(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	f.who = "dev@acme.test"
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	waitText(t, app, "Use the fly CLI's login", "dev@acme.test")
	app.Press("id:sign-in-tool/fly")
	app.WaitFor("id:deployview", wait)
	if c, _ := f.last(); c.SignIn != "tool/fly" || len(c.Secrets) != 0 {
		t.Errorf("connected with %q and %d secrets", c.SignIn, len(c.Secrets))
	}
	if n := len(app.Secrets.Items()); n != 0 {
		t.Error("the tool's login was copied")
	}

	// The next launch goes on with it, also for another project.
	stored, _ := app.Storage().GetItem("answers")
	next := start(t, f, nsgotest.Storage(map[string]string{"answers": stored}))
	open(t, next, projectFile(t, "other"))
	next.WaitFor("id:deployview", wait)
	next.Press("id:connection")
	waitText(t, next, "fly CLI · dev@acme.test")
	next.Press("id:clear-tool/fly")
	next.WaitFor("id:sign-in-tool/fly", wait)
	if v, _ := next.Storage().GetItem("answers"); strings.Contains(v, "tool/fly") {
		t.Errorf("the choice is still kept: %s", v)
	}
}

func TestSaysThatTheToolsLoginExpired(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	f.toolErr = fmt.Errorf("railway tool: %w", login.ErrExpired)
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	waitText(t, app, "The fly CLI's login has expired")
	if app.Exists("id:sign-in-tool/fly") {
		t.Error("an expired login is offered")
	}
}

// TestATokenTypedLaterWins signs in with the browser first. The last thing the user did decides, and the login stays for other targets.
func TestATokenTypedLaterWins(t *testing.T) {
	t.Parallel()
	f := newLoginFake("API_KEY")
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:sign-in-login/fly", wait)
	// What is typed for the app survives the login, which must not connect before the user is done.
	app.Type("id:need-API_KEY", marker+"-app")
	app.Press("id:sign-in-login/fly")
	app.WaitFor("id:signed-in", wait)
	if _, n := f.last(); n != 0 {
		t.Error("connected before the user was done")
	}
	app.Press("id:save-connection")
	app.WaitFor("id:deployview", wait)
	c, _ := f.last()
	if v, _ := c.Secrets["API_KEY"].Reveal(); v != marker+"-app" || c.SignIn != "login/fly" {
		t.Errorf("connected with %q and %d secrets", c.SignIn, len(c.Secrets))
	}

	app.Press("id:connection")
	app.WaitFor("id:use-token", wait)
	app.Press("id:use-token")
	app.Type("id:need-fly/acme", marker+"-token")
	app.Press("id:save-connection")
	app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 2 })
	if c, _ := f.last(); c.SignIn != "fly/acme" {
		t.Errorf("connected with %q, want the token", c.SignIn)
	}
	if got := items(app); !slices.Equal(got, []string{"fly/acme", "login/fly"}) {
		t.Errorf("the secret store holds %q", got)
	}
}

func TestALoginWithoutASecretStore(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	app := launch(t, f, func(*core.Scope) secretStore { return core.Secrets{} })
	open(t, app, projectFile(t, "shop"))
	waitText(t, app, notSaved)
	app.Press("id:sign-in-login/fly")
	app.WaitFor("id:deployview", wait)
	c, _ := f.last()
	// A login that was renewed goes to the same place.
	if err := c.Logins.keep("login/fly", marker+"2"); err != nil {
		t.Fatal(err)
	}
	app.Key(reloadKey)
	app.WaitUntil(wait, func() bool { _, n := f.last(); return n == 2 })
	c, _ = f.last()
	if v, _ := c.Secrets["login/fly"].Reveal(); v != marker+"2" {
		t.Error("the renewed login is gone")
	}
}

func TestALoginTheStoreRefuses(t *testing.T) {
	t.Parallel()
	f := newLoginFake()
	app := start(t, f)
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:sign-in-login/fly", wait)
	app.Secrets.Fail(errors.New("the keychain is locked"))
	app.Press("id:sign-in-login/fly")
	app.WaitFor("id:deployview", wait)
	waitText(t, app, notSaved)
	c, _ := f.last()
	if v, _ := c.Secrets["login/fly"].Reveal(); v != marker {
		t.Error("the login did not reach the backend")
	}

	// Once the store takes a renewed one, the login held before is out of its way.
	app.Secrets.Fail(nil)
	for _, save := range []func(account, value string) error{c.Logins.keep, c.Logins.Set} {
		value := marker + fmt.Sprint(len(app.Secrets.Items()))
		if err := save("login/fly", value); err != nil {
			t.Fatal(err)
		}
		if got, _, err := c.Logins.Get("login/fly"); err != nil || got != value {
			t.Errorf("got %q, %v, want %q", got, err, value)
		}
	}
}

// lateStore is a secret store that is not there at first.
type lateStore struct {
	secretStore
	there  bool
	values map[string]string
}

func (s *lateStore) Get(account string) (string, bool, error) {
	v, ok := s.values[account]
	return v, ok, nil
}

func (s *lateStore) Set(account, value string) error {
	if !s.there {
		return core.ErrSecretsUnavailable
	}
	s.values[account] = value
	return nil
}

// TestASecretStoreThatComesLate renews a login that had to be held in memory. The old one can no longer be used, so it must not come back.
func TestASecretStoreThatComesLate(t *testing.T) {
	t.Parallel()
	store := &lateStore{values: map[string]string{}}
	v := &vault{secretStore: store, refused: func() {}, held: map[string]string{}}
	for _, value := range []string{"first", "second"} {
		if err := v.keep("login", value); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := v.Get("login"); got != value || !ok || err != nil {
			t.Errorf("got %q, %t, %v, want the %s login", got, ok, err, value)
		}
		store.there = true
	}
	if store.values["login"] != "second" {
		t.Error("the login is not in the store")
	}
}

func TestSignIn(t *testing.T) {
	t.Parallel()
	needs := []need{{Kind: needLogin, Account: "login"}, {Kind: needTool, Account: "tool"}, {Kind: needProjectToken, Account: "project"}, {Kind: needAccountToken, Account: "account"}, {Kind: needAppSecret, Account: "API_KEY"}}
	for _, c := range []struct{ chosen, has, want string }{
		{"", "", ""},
		{"", "API_KEY", ""},
		{"", "login tool", "login"},
		{"", "login tool account project", "project"},
		{"tool", "login tool project", "tool"},
		{"gone", "login account", "account"},
		{"login", "tool", "tool"},
	} {
		has := map[string]bool{}
		for _, a := range strings.Fields(c.has) {
			has[a] = true
		}
		if got := signIn(needs, c.chosen, has); got != c.want {
			t.Errorf("chosen %q of %v: got %q, want %q", c.chosen, slices.Sorted(maps.Keys(has)), got, c.want)
		}
	}
}
