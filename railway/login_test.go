package railway

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
)

func TestATokenSource(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	var asked atomic.Int32
	token, fail := accountToken, error(nil)
	target := f.target(func(c *Config) {
		c.Token = deployer.Secret{}
		c.TokenSource = func(context.Context) (deployer.Secret, error) {
			asked.Add(1)
			return deployer.NewSecret(token), fail
		}
	})
	app := webApp()
	deploy(t, target, app) // follows the build over a stream too
	if n := int(asked.Load()); n < len(f.requests) {
		t.Errorf("%d requests with %d tokens", len(f.requests), n)
	}
	f.echo = true
	f.refuse[opEnvironments.name] = "no"
	f.refuse[opSnapshot.name] = "no"
	if _, err := target.Plan(t.Context(), app); err == nil || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("got %v, want an error without the token", err)
	}

	sent := len(f.requests)
	fail = errors.New("signed out")
	if _, err := target.Plan(t.Context(), app); !errors.Is(err, fail) {
		t.Errorf("got %v, want the source's error", err)
	}
	token, fail = "", nil
	if _, err := target.Plan(t.Context(), app); err == nil {
		t.Error("an empty token was used")
	}
	if len(f.requests) != sent {
		t.Error("something was sent without a token")
	}
	for _, c := range []Config{{Token: secret("x")}, {ProjectToken: true}} {
		c.TokenSource, c.Project, c.Environment = func(context.Context) (deployer.Secret, error) { return deployer.Secret{}, nil }, "p", "e"
		if _, err := New(c); err == nil || !strings.Contains(err.Error(), "takes the place of a token") {
			t.Errorf("got %v for two kinds of token", err)
		}
	}
}
