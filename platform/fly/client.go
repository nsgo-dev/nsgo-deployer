package fly

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/macaroon"
)

const userAgent = "nsgo-deployer"

// client reaches the Machines API. fly-go does everything it can do correctly here. The remaining calls go through call, because fly-go cannot send current_version, reads secrets with a query parameter the API does not document, deletes without the documented force flag, and drops Machine config fields it does not know, which would erase them on the next update.
type client struct {
	flaps    *flaps.Client
	http     *http.Client
	base     http.RoundTripper
	tokens   *tokens.Tokens
	affinity *affinity
	renew    renewal
}

func newClient(token string, base http.RoundTripper, hide func(...string)) (*client, error) {
	if base == nil {
		base = http.DefaultTransport
	}
	c := &client{base: base, tokens: tokens.Parse(token), affinity: &affinity{}}
	c.renew = renewal{tokens: c.tokens, hide: hide, update: func(ctx context.Context, t *tokens.Tokens) error {
		_, err := t.Update(ctx, tokens.WithAdvancePrune(2*time.Minute), tokens.WithDischargeTimeout(30*time.Second))
		return err
	}}
	signed := throttled{signer{&c.renew, base}}
	var err error
	if c.flaps, err = flaps.NewWithOptions(context.Background(), flaps.NewClientOpts{
		UserAgent: userAgent, Tokens: c.tokens, Transport: signed, AffinityStore: c.affinity,
	}); err != nil {
		return nil, err
	}
	c.http, err = fly.NewHTTPClient(nil, signed)
	return c, err
}

// renewal keeps the token of a person's login usable. Such a login is a user token with one macaroon for each organization, and Fly takes a macaroon only together with a proof of the login that lasts minutes. A token made for deploying carries no user token and needs none of this.
//
// Source: MonitorTokens in flyctl's internal/config/tokens.go.
type renewal struct {
	tokens *tokens.Tokens
	hide   func(...string)
	update func(context.Context, *tokens.Tokens) error // asks Fly for new proofs, if the ones there are about to run out

	mu sync.Mutex
}

// do works on a copy, so that other requests never see the login between two proofs.
func (r *renewal) do(ctx context.Context) error {
	if len(r.tokens.GetUserTokens()) == 0 || len(r.tokens.GetMacaroonTokens()) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.tokens.Copy()
	err := r.update(ctx, next)
	if err != nil {
		err = fmt.Errorf("renew the Fly login: %w", err)
		// The proofs are renewed one by one, so the one that failed may be of an organization this target has nothing to do with. What did arrive is used.
		old, got := r.tokens.GetMacaroonTokens(), next.GetMacaroonTokens()
		if !slices.ContainsFunc(got, func(t string) bool { return !contains(old, t) }) {
			return err
		}
		next.AddTokens(unreplaced(old, got)...)
	}
	if !next.Equal(r.tokens) {
		r.hide(append(next.GetMacaroonTokens(), next.All())...)
		r.tokens.Replace(next)
	}
	return err
}

// unreplaced returns the tokens of old that are still good and have no successor in next. Update removes a proof shortly before it runs out, whether or not it then gets a new one.
func unreplaced(old, next []string) (out []string) {
	decode := func(token string) *macaroon.Macaroon {
		raw, err := macaroon.Parse(token)
		if err != nil {
			return nil
		}
		m, err := macaroon.Decode(raw[0])
		if err != nil {
			return nil
		}
		return m
	}
	// A proof has the ticket it answers as its key ID.
	there := map[string]bool{}
	for _, t := range next {
		if m := decode(t); m != nil {
			there[string(m.Nonce.KID)] = true
		}
	}
	for _, t := range old {
		if m := decode(t); m != nil && !there[string(m.Nonce.KID)] && time.Now().Before(m.Expiration()) {
			out = append(out, t)
		}
	}
	return out
}

// signer renews the login before a request and puts it in the place of the one the request was made with.
type signer struct {
	renew *renewal
	base  http.RoundTripper
}

func (s signer) RoundTrip(req *http.Request) (*http.Response, error) {
	failed := s.renew.do(req.Context())
	req = req.Clone(req.Context())
	// Machines and logs take the same header.
	req.Header.Set("Authorization", s.renew.tokens.FlapsHeader())
	resp, err := s.base.RoundTrip(req)
	// A login is renewed before it has run out, so one that could not be is often still good. If not, the reason is worth more than the refusal.
	if failed != nil && err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		_ = resp.Body.Close()
		return nil, failed
	}
	return resp, err
}

// write marks a request that changes something. fly-go would otherwise send it again after a 502 or 503, although the first one may have worked.
func write(ctx context.Context) context.Context { return fly.WithoutHTTPRetries(ctx) }

func appPath(app string, parts ...string) string {
	p := "/apps/" + url.PathEscape(app)
	for _, s := range parts {
		p += "/" + url.PathEscape(s)
	}
	return p
}

// call sends one Machines API request that fly-go does not wrap correctly.
func (c *client) call(ctx context.Context, method, path string, in, out any, nonce string) error {
	if method != http.MethodGet {
		ctx = write(ctx)
	}
	req, err := c.flaps.NewRequest(ctx, method, path, in, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	if nonce != "" {
		req.Header.Set(flaps.NonceHeader, nonce)
	}
	if app, ok := strings.CutPrefix(req.URL.Path, "/v1/apps/"); ok {
		app, _, _ = strings.Cut(app, "/")
		if token := c.affinity.LoadAffinity("", app); token != "" {
			req.Header.Set(flaps.AffinityHeader, token)
		}
	}
	return c.do(req, out)
}

func (c *client) do(req *http.Request, out any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		// The HTTP client words a deadline in its own way, which errors.Is does not recognize.
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", ctxErr, err)
		}
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode > 299 {
		var msg struct{ Error, Message string }
		_ = json.Unmarshal(body, &msg)
		text := cmp.Or(msg.Message, msg.Error, strings.TrimSpace(string(body)), resp.Status)
		return &flaps.FlapsError{OriginalError: errors.New(text), ResponseStatusCode: resp.StatusCode, ResponseBody: body, FlyRequestId: resp.Header.Get("fly-request-id")}
	}
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// status returns the HTTP status Fly answered with, or 0 if no answer arrived.
func status(err error) int {
	if fe, ok := errors.AsType[*flaps.FlapsError](err); ok {
		return fe.ResponseStatusCode
	}
	return 0
}

// uncertain reports whether a failed request may still have taken effect.
func uncertain(err error) bool {
	s := status(err)
	return s == 0 || s == http.StatusRequestTimeout || s >= 500
}

// throttled waits and repeats a request that Fly turned away for its rate, which is one request per second per action with a burst of three. Fly has not acted on such a request, so repeating it is safe even for a create.
type throttled struct{ base http.RoundTripper }

func (t throttled) RoundTrip(req *http.Request) (*http.Response, error) {
	for delay := time.Second; ; delay *= 2 {
		resp, err := t.base.RoundTrip(req)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests || delay > 16*time.Second || (req.Body != nil && req.GetBody == nil) {
			return resp, err
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			delay = min(time.Duration(s)*time.Second, 30*time.Second)
		}
		_ = resp.Body.Close()
		if err := sleep(req.Context(), delay); err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		if req.GetBody != nil {
			if req.Body, err = req.GetBody(); err != nil {
				return nil, err
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// affinity shares fly-go's app affinity tokens with call. An app created a moment ago is known only to the API server that created it, and the token leads later requests there.
type affinity struct{ m sync.Map }

type affinityToken struct {
	token   string
	expires time.Time
}

func (a *affinity) LoadAffinity(_, app string) string {
	if v, ok := a.m.Load(app); ok && time.Now().Add(5*time.Second).Before(v.(affinityToken).expires) {
		return v.(affinityToken).token
	}
	return ""
}

func (a *affinity) StoreAffinity(_, app, token string, expires time.Time) {
	a.m.Store(app, affinityToken{token, expires})
}

// machine is fly-go's Machine with the config kept as plain JSON, so an update sends back fields fly-go has no name for.
type machine struct {
	fly.Machine
	Config           map[string]any `json:"config"`
	IncompleteConfig map[string]any `json:"incomplete_config"`
}

// known returns the config, or the part of it Fly still has while it cannot reach the host.
func (m *machine) known() map[string]any {
	if m.Config == nil {
		return m.IncompleteConfig
	}
	return m.Config
}

func (m *machine) version() string { return cmp.Or(m.Version, m.InstanceID) }

func (m *machine) meta(key string) string { return metaOf(m.known(), key) }

func (m *machine) created() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, m.CreatedAt)
	return t
}

func (m *machine) resource() string { return "Machine/" + cmp.Or(m.Name, m.ID) }

// machines lists the Machines that still exist.
func (c *client) machines(ctx context.Context, app string) ([]*machine, error) {
	var all []*machine
	if err := c.call(ctx, http.MethodGet, appPath(app, "machines"), nil, &all, ""); err != nil {
		return nil, fmt.Errorf("list Machines: %w", err)
	}
	return slices.DeleteFunc(all, func(m *machine) bool { return m.State == "destroyed" || m.State == "destroying" }), nil
}

func (c *client) machine(ctx context.Context, app, id string) (*machine, error) {
	m := new(machine)
	return m, c.call(ctx, http.MethodGet, appPath(app, "machines", id), nil, m, "")
}

type machineVersion struct {
	Version string         `json:"version"`
	Config  map[string]any `json:"user_config"`
}

// versions returns the configs a Machine has had, oldest first. Version IDs are ULIDs, so they sort by time.
func (c *client) versions(ctx context.Context, app, id string) ([]machineVersion, error) {
	var out []machineVersion
	if err := c.call(ctx, http.MethodGet, appPath(app, "machines", id, "versions"), nil, &out, ""); err != nil {
		return nil, fmt.Errorf("list versions of Machine %s: %w", id, err)
	}
	slices.SortFunc(out, func(a, b machineVersion) int { return cmp.Compare(a.Version, b.Version) })
	return out, nil
}

// secrets returns the digest of every app secret. since is the version of our own last write, or 0.
func (c *client) secrets(ctx context.Context, app string, since uint64) (map[string]string, error) {
	path := appPath(app, "secrets")
	if since > 0 {
		path += "?min_version=" + strconv.FormatUint(since, 10)
	}
	var list fly.ListAppSecretsResp
	if err := c.call(ctx, http.MethodGet, path, nil, &list, ""); err != nil {
		return nil, fmt.Errorf("list secrets: %w", err)
	}
	out := map[string]string{}
	for _, s := range list.Secrets {
		// Fly leaves the digest out for a deleted secret.
		if s.Digest != "" {
			out[s.Name] = s.Digest
		}
	}
	return out, nil
}

// setSecrets sets the given values and deletes the names mapped to nil. Secrets not named are left alone.
func (c *client) setSecrets(ctx context.Context, app string, values map[string]*string) (version uint64, err error) {
	resp, err := c.flaps.UpdateAppSecrets(write(ctx), app, values)
	if err != nil {
		return 0, err
	}
	return resp.Version, nil
}

func (c *client) ips(ctx context.Context, app string) ([]flaps.IPAssignment, error) {
	resp, err := c.flaps.GetIPAssignments(ctx, app)
	if err != nil {
		return nil, err
	}
	return resp.IPs, nil
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
