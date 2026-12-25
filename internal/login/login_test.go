package login

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/superfly/fly-go"

	"github.com/nsgo-dev/nsgo-deployer"
)

func reveal(s deployer.Secret) string { v, _ := s.Reveal(); return v }

// visit is a browser that goes to a callback, and returns what the page says.
func visit(t *testing.T, port string, q url.Values) (int, string) {
	t.Helper()
	resp, err := http.Get("http://127.0.0.1:" + port + "/callback?" + q.Encode())
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func answerJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// flyWeb is the part of Fly's web API a login uses.
func flyWeb(t *testing.T) (started func() map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var in map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/cli_sessions", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		in = nil
		_ = json.NewDecoder(r.Body).Decode(&in)
		answerJSON(w, http.StatusCreated, map[string]any{"id": "s1", "auth_url": "https://fly.test/app/auth/cli/s1", "pkce": true})
	})
	mux.HandleFunc("POST /api/v1/cli_sessions/s1/redeem", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var got struct {
			Code     string
			Verifier string `json:"code_verifier"`
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got.Code != "good" || challenge(got.Verifier) != in["code_challenge"] {
			answerJSON(w, http.StatusBadRequest, map[string]any{"error": "wrong code"})
			return
		}
		answerJSON(w, http.StatusOK, map[string]any{"id": "s1", "access_token": "fly-token"})
	})
	srv := httptest.NewServer(mux)
	fly.SetBaseURL(srv.URL)
	t.Cleanup(func() { srv.Close(); fly.SetBaseURL("https://api.fly.io") })
	return func() map[string]any { mu.Lock(); defer mu.Unlock(); return in }
}

func TestFlySignsInThroughTheBrowser(t *testing.T) {
	started := flyWeb(t)
	token, err := Fly(t.Context(), func(page string) {
		if page != "https://fly.test/app/auth/cli/s1?auto_redirect=1" {
			t.Errorf("the page is %s", page)
		}
		in := started()
		port, state := fmt.Sprint(in["redirect_port"]), in["state"].(string)
		// Another page on this machine can find the port, but not the state.
		if code, _ := visit(t, port, url.Values{"code": {"evil"}, "state": {"guess"}}); code != http.StatusBadRequest {
			t.Errorf("a code without the state got %d", code)
		}
		if code, body := visit(t, port, url.Values{"code": {"good"}, "state": {state}}); code != http.StatusOK || !strings.Contains(body, "close this tab") {
			t.Errorf("the browser got %d %q", code, body)
		}
	})
	if err != nil || reveal(token) != "fly-token" {
		t.Errorf("got %v, %v", token, err)
	}
}

func TestFlyLoginThatDoesNotHappen(t *testing.T) {
	started := flyWeb(t)
	finish := func(q url.Values) error {
		_, err := Fly(t.Context(), func(string) {
			in := started()
			q.Set("state", in["state"].(string))
			visit(t, fmt.Sprint(in["redirect_port"]), q)
		})
		return err
	}
	if err := finish(url.Values{"error": {"access_denied"}}); err == nil || err.Error() != "the login was refused in the browser" {
		t.Errorf("refused: got %v", err)
	}
	if err := finish(url.Values{"code": {"stale"}}); err == nil || !strings.Contains(err.Error(), "wrong code") {
		t.Errorf("a wrong code: got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := Fly(ctx, func(string) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: got %v", err)
	}
}

func TestNobodyApproves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), Timeout)
		defer cancel()
		_, err := (&callback{codes: make(chan answer)}).wait(ctx)
		if err == nil || !strings.Contains(err.Error(), "nobody approved") {
			t.Errorf("got %v", err)
		}
	})
}

func home(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	if name != "" {
		write(t, filepath.Join(dir, name), content, 0o600)
	}
	return dir
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(content), mode)); err != nil {
		t.Fatal(err)
	}
}

// TestExtendPath starts with the PATH of an app that was opened from Finder.
func TestExtendPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the program here is a shell script")
	}
	const bare = "/usr/bin:/bin:/usr/sbin:/sbin"
	dir := home(t, "", "")
	t.Setenv("PATH", bare)
	var programs []string
	for _, folder := range []string{".local/bin", ".krew/bin", "google-cloud-sdk/bin"} {
		name := "nsd-test-" + strings.ReplaceAll(strings.Trim(folder, "."), "/", "-")
		write(t, filepath.Join(dir, folder, name), "#!/bin/sh\n", 0o700)
		if _, err := exec.LookPath(name); err == nil {
			t.Fatalf("%s is found already", name)
		}
		programs = append(programs, name)
	}
	if err := ExtendPath(); err != nil {
		t.Fatal(err)
	}
	for _, name := range programs {
		if err := exec.Command(name).Run(); err != nil {
			t.Error(err)
		}
	}
	path := os.Getenv("PATH")
	have := filepath.SplitList(path)
	if !strings.HasPrefix(path, bare+":") || !slices.Contains(have, "/opt/homebrew/bin") || !slices.Contains(have, "/usr/local/bin") {
		t.Errorf("the PATH is %s", path)
	}
	if err := ExtendPath(); err != nil || os.Getenv("PATH") != path {
		t.Errorf("a second time: %v, %s", err, os.Getenv("PATH"))
	}
}

func TestFlyTool(t *testing.T) {
	home(t, ".fly/config.yml", "access_token: FlyV1 fm2_a,fo1_b\nlast_login: 2020-01-01T00:00:00Z\n")
	if token, ok, err := FlyTool(); err != nil || !ok || reveal(token) != "FlyV1 fm2_a,fo1_b" {
		t.Errorf("got %v, %v, %v", token, ok, err)
	}
	other := t.TempDir()
	write(t, filepath.Join(other, "config.yml"), "access_token: elsewhere\n", 0o600)
	t.Setenv("FLY_CONFIG_DIR", other)
	if token, ok, err := FlyTool(); err != nil || !ok || reveal(token) != "elsewhere" {
		t.Errorf("FLY_CONFIG_DIR: got %v, %v, %v", token, ok, err)
	}
	write(t, filepath.Join(other, "config.yml"), "access_token: [MARKER", 0o600)
	if _, _, err := FlyTool(); err == nil || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("a broken file: got %v", err)
	}
	for _, content := range []string{"", "access_token: \"\"\n"} {
		write(t, filepath.Join(other, "config.yml"), content, 0o600)
		if _, ok, err := FlyTool(); ok || err != nil {
			t.Errorf("signed out: got %v, %v", ok, err)
		}
	}
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	if _, ok, err := FlyTool(); ok || err != nil {
		t.Errorf("no file: got %v, %v", ok, err)
	}
}

// railwayWeb is Railway's OAuth server. A refresh token works once.
type railwayWeb struct {
	t *testing.T

	mu        sync.Mutex
	refresh   string // the only one that still works
	clients   int
	renewals  int
	challenge string
}

func newRailwayWeb(t *testing.T) *railwayWeb {
	t.Helper()
	f := &railwayWeb{t: t, refresh: "r0"}
	srv := httptest.NewServer(f)
	oauth, api := railwayOAuth, railwayAPI
	railwayOAuth, railwayAPI = srv.URL+"/oauth", srv.URL+"/graphql"
	t.Cleanup(func() { srv.Close(); railwayOAuth, railwayAPI = oauth, api })
	return f
}

func (f *railwayWeb) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/oauth/register":
		f.clients++
		answerJSON(w, http.StatusCreated, map[string]any{"client_id": fmt.Sprint("client", f.clients)})
	case "/oauth/token":
		if err := r.ParseForm(); err != nil {
			f.t.Error(err)
		}
		ok := r.Form.Get("code") == "good" && challenge(r.Form.Get("code_verifier")) == f.challenge && strings.HasPrefix(r.Form.Get("redirect_uri"), "http://127.0.0.1:")
		if r.Form.Get("grant_type") == "refresh_token" {
			ok = r.Form.Get("refresh_token") == f.refresh
			f.renewals++
		}
		if !ok || r.Form.Get("client_id") != "client1" {
			answerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "MARKER"})
			return
		}
		f.refresh = fmt.Sprint("r", f.renewals+1)
		answerJSON(w, http.StatusOK, map[string]any{"access_token": fmt.Sprint("a", f.renewals+1), "refresh_token": f.refresh, "token_type": "Bearer", "expires_in": 3600})
	case "/graphql":
		switch r.Header.Get("Authorization") {
		case "Bearer good":
			answerJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"me": map[string]any{"email": "dev@acme.test"}}})
		case "Bearer broken":
			answerJSON(w, http.StatusBadGateway, nil)
		default:
			answerJSON(w, http.StatusOK, map[string]any{"errors": []any{map[string]any{"message": "Not Authorized"}}, "data": nil})
		}
	}
}

func TestRailwaySignsInThroughTheBrowser(t *testing.T) {
	f := newRailwayWeb(t)
	approve := func(page string) {
		u, err := url.Parse(page)
		if err != nil {
			t.Error(err)
			return
		}
		q := u.Query()
		back, _ := url.Parse(q.Get("redirect_uri"))
		if q.Get("prompt") != "consent" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "client1" || !strings.Contains(q.Get("scope"), "offline_access") || back.Path != "/callback" {
			t.Errorf("the page is %s", page)
		}
		f.mu.Lock()
		f.challenge = q.Get("code_challenge")
		f.mu.Unlock()
		visit(t, back.Port(), url.Values{"code": {"good"}, "state": {q.Get("state")}})
	}
	kept, err := Railway(t.Context(), "", approve)
	if err != nil {
		t.Fatal(err)
	}
	tokens := RailwayTokens(func() (string, error) { return kept, nil }, func(string) error { t.Error("a new login was renewed"); return nil })
	if token, err := tokens(t.Context()); err != nil || reveal(token) != "a1" {
		t.Errorf("got %v, %v", token, err)
	}
	// Signing in again is not a new installation.
	if _, err := Railway(t.Context(), kept, approve); err != nil || f.clients != 1 {
		t.Errorf("got %v with %d clients", err, f.clients)
	}
}

// store is where the app keeps a login.
type store struct {
	mu    sync.Mutex
	value string
	fail  error
}

func (s *store) load() (string, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.value, nil }
func (s *store) save(v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail == nil {
		s.value = v
	}
	return s.fail
}

func oldLogin(refresh string) *store {
	return &store{value: railwayLogin{Client: "client1", Access: "old", Refresh: refresh, Expiry: time.Now().Add(-time.Hour)}.String()}
}

// TestRailwayLoginIsRenewedOnce has two targets with one login ask at the same time. If each renewed it, the second would use a refresh token that is spent.
func TestRailwayLoginIsRenewedOnce(t *testing.T) {
	f, s := newRailwayWeb(t), oldLogin("r0")
	var wg sync.WaitGroup
	for range 2 {
		tokens := RailwayTokens(s.load, s.save)
		for range 5 {
			wg.Go(func() {
				if token, err := tokens(t.Context()); err != nil || reveal(token) != "a2" {
					t.Errorf("got %v, %v", token, err)
				}
			})
		}
	}
	wg.Wait()
	if v, _ := s.load(); f.renewals != 1 || !strings.Contains(v, `"refresh":"r2"`) {
		t.Errorf("%d renewals, kept %s", f.renewals, v)
	}
}

func TestRailwayLoginThatCannotBeRenewed(t *testing.T) {
	f := newRailwayWeb(t)
	s := oldLogin("spent")
	if _, err := RailwayTokens(s.load, s.save)(t.Context()); !errors.Is(err, ErrExpired) || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("got %v, want that it has expired", err)
	}
	s = oldLogin("r0")
	s.fail = errors.New("locked")
	if _, err := RailwayTokens(s.load, s.save)(t.Context()); !errors.Is(err, s.fail) {
		t.Errorf("got %v, want the store's failure", err)
	}
	// Someone who cancels while it is renewed must not lose the login.
	s = oldLogin(f.refresh)
	before, _ := s.load()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RailwayTokens(s.load, s.save)(ctx); err != nil {
		t.Errorf("got %v", err)
	}
	if v, _ := s.load(); v == before {
		t.Error("the new refresh token was not kept")
	}
	s.value = "not a login"
	if _, err := RailwayTokens(s.load, s.save)(t.Context()); err == nil {
		t.Error("nonsense was taken as a login")
	}
}

func railwayConfig(access string, expires time.Time) string {
	return fmt.Sprintf(`{"user":{"accessToken":%q,"refreshToken":"not-ours","tokenExpiresAt":%d}}`, access, expires.Unix())
}

func TestRailwayTool(t *testing.T) {
	dir := home(t, "", "")
	if _, ok, err := RailwayTool(); ok || err != nil {
		t.Errorf("no file: got %v, %v", ok, err)
	}
	config := filepath.Join(dir, ".railway", "config.json")
	get := func() (string, error) {
		t.Helper()
		tokens, ok, err := RailwayTool()
		if err != nil || !ok {
			t.Fatalf("got %v, %v", ok, err)
		}
		token, err := tokens(t.Context())
		return reveal(token), err
	}
	write(t, config, `{"user":{"token":"legacy"}}`, 0o600)
	if v, err := get(); err != nil || v != "legacy" {
		t.Errorf("legacy: got %q, %v", v, err)
	}
	write(t, config, railwayConfig("fresh", time.Now().Add(time.Hour)), 0o600)
	if v, err := get(); err != nil || v != "fresh" {
		t.Errorf("fresh: got %q, %v", v, err)
	}
	write(t, config, `{"user": "MARKER`, 0o600)
	if _, _, err := RailwayTool(); err == nil || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("a broken file: got %v", err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("the tool here is a shell script")
	}
	// The tool renews its own login when it runs.
	bin := t.TempDir()
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	write(t, filepath.Join(bin, "new.json"), railwayConfig("renewed", time.Now().Add(time.Hour)), 0o600)
	write(t, filepath.Join(bin, "railway"), "#!/bin/sh\n[ \"$1\" = whoami ] && cp '"+bin+"/new.json' '"+config+"'\n", 0o700)
	write(t, config, railwayConfig("old", time.Now().Add(-time.Hour)), 0o600)
	if v, err := get(); err != nil || v != "renewed" {
		t.Errorf("old: got %q, %v", v, err)
	}
	write(t, filepath.Join(bin, "railway"), "#!/bin/sh\nexit 1\n", 0o700)
	write(t, config, railwayConfig("old", time.Now().Add(-time.Hour)), 0o600)
	if _, err := get(); !errors.Is(err, ErrExpired) {
		t.Errorf("a tool that cannot renew: got %v", err)
	}
}

func TestRailwayUser(t *testing.T) {
	newRailwayWeb(t)
	if who, err := RailwayUser(t.Context(), deployer.NewSecret("good")); err != nil || who != "dev@acme.test" {
		t.Errorf("got %q, %v", who, err)
	}
	if _, err := RailwayUser(t.Context(), deployer.NewSecret("old")); !errors.Is(err, ErrExpired) {
		t.Errorf("an old token: got %v", err)
	}
	if _, err := RailwayUser(t.Context(), deployer.NewSecret("broken")); err == nil || errors.Is(err, ErrExpired) {
		t.Errorf("Railway is down: got %v, which must not read as expired", err)
	}
}
