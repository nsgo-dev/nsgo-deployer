package fly

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/macaroon"

	"github.com/nsgo-dev/nsgo-deployer"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestALoginIsRenewed has Fly take only the newest proof of the login.
func TestALoginIsRenewed(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var sent []string
	accept := "new"
	target, err := New(Config{Token: deployer.NewSecret("fm2_org,fm2_old,user-token"), Org: "acme", Region: "nrt", Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		auth := r.Header.Get("Authorization")
		sent = append(sent, auth)
		code := http.StatusForbidden
		if strings.HasSuffix(auth, "fm2_"+accept) {
			code = http.StatusOK
		}
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error": "saw fm2_new"}`)), Request: r}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	proof, fail := "fm2_new", error(nil)
	target.c.renew.update = func(_ context.Context, tk *tokens.Tokens) error {
		tk.ReplaceMacaroonTokens([]string{"fm2_org"})
		if fail != nil {
			return fail
		}
		tk.ReplaceMacaroonTokens([]string{"fm2_org", proof})
		return nil
	}
	get := func() error {
		return target.c.call(t.Context(), http.MethodGet, "/apps/web", nil, nil, "")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := get(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if i := slices.IndexFunc(sent, func(s string) bool { return s != "FlyV1 fm2_org,fm2_new" }); i >= 0 {
		t.Errorf("a request carried %q", sent[i])
	}
	if out := target.redactor().String("saw fm2_new"); strings.Contains(out, "fm2_new") {
		t.Errorf("a renewed token is shown: %s", out)
	}

	// One that cannot be renewed is used for as long as Fly takes it.
	fail = errors.New("auth is down")
	if err := get(); err != nil {
		t.Errorf("a login that is still good: %v", err)
	}
	mu.Lock()
	accept = "newer"
	mu.Unlock()
	if err := get(); !errors.Is(err, fail) {
		t.Errorf("got %v, want why the login was not renewed", err)
	}
}

// TestOneOrganizationCannotBeRenewed has a login for three organizations, and Fly gives a new proof for only one of them.
func TestOneOrganizationCannotBeRenewed(t *testing.T) {
	t.Parallel()
	token := func(id, location string, left time.Duration) string {
		m, err := macaroon.New([]byte(id), location, macaroon.NewSigningKey())
		if err == nil {
			err = m.Add(&macaroon.ValidityWindow{NotAfter: time.Now().Add(left).Unix()})
		}
		if err != nil {
			t.Fatal(err)
		}
		s, err := m.String()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	proof := func(ticket string, left time.Duration) string { return token(ticket, "https://auth.fly.io", left) }
	acme, other, third := token("acme", "https://api.fly.io/v1", time.Hour), token("other", "https://api.fly.io/v1", time.Hour), token("third", "https://api.fly.io/v1", time.Hour)
	renewed, ending := proof("ticket-acme", 10*time.Minute), proof("ticket-other", time.Minute)
	code := http.StatusOK
	sent := ""
	target, err := New(Config{Token: deployer.NewSecret(strings.Join([]string{acme, other, third, proof("ticket-acme", time.Minute), ending, proof("ticket-third", -time.Minute), "user-token"}, ",")), Org: "acme", Region: "nrt", Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		sent = r.Header.Get("Authorization")
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("missing user-url callback")
	target.c.renew.update = func(_ context.Context, tk *tokens.Tokens) error {
		tk.ReplaceMacaroonTokens([]string{acme, other, third, renewed})
		return fail
	}
	get := func() error {
		return target.c.call(t.Context(), http.MethodGet, "/apps/web", nil, nil, "")
	}
	for range 2 {
		if err := get(); err != nil {
			t.Fatal(err)
		}
		// The proof that is still good stays, and the one that ran out goes.
		if want := "FlyV1 " + strings.Join([]string{acme, other, third, renewed, ending}, ","); sent != want {
			t.Fatalf("sent %q\nwant %q", sent, want)
		}
	}
	if out := target.redactor().String("saw " + renewed); strings.Contains(out, renewed) {
		t.Errorf("a renewed token is shown: %s", out)
	}
	code = http.StatusForbidden
	if err := get(); !errors.Is(err, fail) {
		t.Errorf("got %v, want why the login was not renewed", err)
	}
}

func TestADeployTokenIsNotRenewed(t *testing.T) {
	t.Parallel()
	target, err := New(Config{Token: deployer.NewSecret("FlyV1 fm2_a,fm2_b"), Org: "acme", Region: "nrt"})
	if err != nil {
		t.Fatal(err)
	}
	target.c.renew.update = func(context.Context, *tokens.Tokens) error { t.Error("renewed"); return nil }
	if err := target.c.renew.do(t.Context()); err != nil {
		t.Error(err)
	}
}
