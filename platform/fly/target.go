// Package fly deploys to Fly.io through the Machines API.
//
// One App is one Fly app, and each replica is one Machine in one region. Fly has no deploy, scale or rollback call, so this package makes them from Machine creates, updates and deletes. Everything it needs to know later is kept in the metadata of the Machines themselves; a Machine without that metadata is not ours.
//
// An update names the Machine version the plan was made from, so Fly refuses it if anyone changed the Machine since, and leases keep other tools away while a rollout waits for health. Fly's secrets belong to the whole app and have neither protection.
package fly

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"

	segjson "github.com/segmentio/encoding/json"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// Config says where on Fly to deploy and how.
type Config struct {
	Token    deployer.Secret `json:"-"`                  // a deploy token, or what a login gave; a login's short-lived part is renewed as it is used
	Org      string          `json:"org"`                // organization slug; "personal" is your own
	Region   string          `json:"region"`             // one region code, such as "nrt"
	CPUs     int             `json:"cpus,omitempty"`     // 0 keeps the current number, or 1 on the first deploy
	MemoryMB int             `json:"memoryMB,omitempty"` // 0 keeps the current size, or the least Fly allows for the CPUs
	Public   bool            `json:"public,omitempty"`   // serve App.Port at https://<app>.fly.dev
	// MachinePatch is a JSON merge patch on the Machine config, in Fly's own field names. A merge patch replaces whole arrays: to add a setting to the generated service, give the complete "services" list. Diffs never show the values it sets.
	MachinePatch json.RawMessage `json:"machinePatch,omitempty"`
	// Adopt takes over an app whose Machines this library did not create. Volumes and certificates still stop a destroy.
	Adopt bool `json:"-"`
	// Transport replaces http.DefaultTransport for every request, including the registry lookups a rollback makes, but not the ones that renew a login.
	Transport http.RoundTripper `json:"-"`
}

// Target is one Fly organization and region.
type Target struct {
	cfg Config
	c   *client

	mu          sync.Mutex
	hidden      []string // the token, patch values and every secret a Plan was given, none of which may appear in any output
	redact      *redact.Redactor
	patchOnce   sync.Once
	cachedPatch string
	parsedOnce  sync.Once
	parsedPatch map[string]any
	parsedOK    bool
}

func (t *Target) patchMeta() string {
	t.patchOnce.Do(func() {
		t.cachedPatch = record(patchPaths(t.cfg.MachinePatch))
	})
	return t.cachedPatch
}

func (t *Target) parsedMachinePatch() (map[string]any, bool) {
	t.parsedOnce.Do(func() {
		var m map[string]any
		if segjson.Unmarshal(t.cfg.MachinePatch, &m) == nil && m != nil {
			t.parsedPatch = m
			t.parsedOK = true
		}
	})
	return t.parsedPatch, t.parsedOK
}

// hide adds values that must not appear in output from now on. They are kept for as long as the Target is, because a container can print its secrets long after the deploy.
func (t *Target) hide(values ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, v := range values {
		if !contains(t.hidden, v) {
			t.hidden, t.redact = append(t.hidden, v), nil
		}
	}
}

func (t *Target) redactor() *redact.Redactor {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.redact == nil {
		t.redact = redact.New(t.hidden...)
	}
	return t.redact
}

var _ deployer.Target = (*Target)(nil)

func (t *Target) destination() string {
	return "Fly.io organization " + t.cfg.Org + ", region " + t.cfg.Region
}

// Format implements fmt.Formatter for every verb, because the fields hold the token and secret values.
func (t *Target) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.destination()) }

// LogValue implements slog.LogValuer.
func (t *Target) LogValue() slog.Value { return slog.StringValue(t.destination()) }

var regionCode = regexp.MustCompile(`^[a-z]{3}$`)

// New checks cfg and returns a Target. It does not contact Fly.
func New(cfg Config) (*Target, error) {
	token, _ := cfg.Token.Reveal()
	var errs []error
	if strings.TrimSpace(token) == "" {
		errs = append(errs, errors.New("a Fly token is required"))
	}
	if cfg.Org == "" {
		errs = append(errs, errors.New("org is required"))
	}
	// Fly also takes groups such as "any" or "eu", but then the region a Machine ends up in would never equal the setting.
	if !regionCode.MatchString(cfg.Region) || cfg.Region == "any" {
		errs = append(errs, fmt.Errorf("region %q must be one three-letter Fly region code, such as nrt", cfg.Region))
	}
	if cfg.CPUs < 0 {
		errs = append(errs, fmt.Errorf("cpus %d is negative", cfg.CPUs))
	}
	if cfg.MemoryMB < 0 || cfg.MemoryMB%256 != 0 {
		errs = append(errs, fmt.Errorf("memoryMB %d must be a multiple of 256", cfg.MemoryMB))
	}
	if len(cfg.MachinePatch) > 0 {
		var patch map[string]any
		// The parse error is left out because it can quote the patch.
		if segjson.Unmarshal(cfg.MachinePatch, &patch) != nil || patch == nil {
			errs = append(errs, errors.New("machinePatch must be a JSON object"))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	t := &Target{cfg: cfg}
	c, err := newClient(token, cfg.Transport, t.hide)
	if err != nil {
		return nil, err
	}
	t.c = c
	t.hide(append(patchSecrets(cfg.MachinePatch), token, c.tokens.All())...)
	t.hide(strings.Split(c.tokens.All(), ",")...)
	return t, nil
}

// redactJSON hides values inside the strings of a JSON document. Replacing in its text could break it, because a hidden value can be a number such as 8080.
func (t *Target) redactJSON(doc json.RawMessage) json.RawMessage {
	if len(doc) == 0 {
		return doc
	}
	r := t.redactor()
	// Fast path: when there are no backslash escapes and no secret matches the raw JSON text, no string value can match.
	if bytes.IndexByte(doc, '\\') < 0 && !r.HasMatchBytes(doc) {
		return doc
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case string:
			return r.String(v)
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		case map[string]any:
			for k := range v {
				v[k] = walk(v[k])
			}
		}
		return v
	}
	var v any
	_ = segjson.Unmarshal(doc, &v)
	out, _ := segjson.Marshal(walk(v))
	return out
}
