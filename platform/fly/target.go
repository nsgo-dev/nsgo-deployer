// Package fly deploys to Fly.io through the Machines API.
//
// One App is one Fly app, and each replica is one Machine in one region. Fly has no deploy, scale or rollback call, so this package makes them from Machine creates, updates and deletes. Everything it needs to know later is kept in the metadata of the Machines themselves; a Machine without that metadata is not ours.
//
// An update names the Machine version the plan was made from, so Fly refuses it if anyone changed the Machine since, and leases keep other tools away while a rollout waits for health. Fly's secrets belong to the whole app and have neither protection.
package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/superfly/fly-go/flaps"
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

	mu     sync.Mutex
	hidden []string // the token, patch values and every secret a Plan was given, none of which may appear in any output
	redact *redact.Redactor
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
		if json.Unmarshal(cfg.MachinePatch, &patch) != nil || patch == nil {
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
	r := t.redactor()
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
	_ = json.Unmarshal(doc, &v)
	out, _ := json.Marshal(walk(v))
	return out
}

// Plan compares app with its Machines on Fly.
func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			t.hide(v)
		}
	}
	p, err := t.plan(ctx, app)
	return p, t.redactor().Error(err)
}

func (t *Target) plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if t.cfg.Public && app.Port == 0 {
		return nil, errors.New("a public app needs a port")
	}
	ref, err := name.ParseReference(app.Image)
	if err != nil {
		return nil, fmt.Errorf("image: %w", err)
	}
	s, err := t.look(ctx, app.Name)
	if err != nil {
		return nil, err
	}
	declared := sortedKeys(app.Secrets)
	warnings, err := t.claim(ctx, s, declared)
	if err != nil {
		return nil, err
	}
	if _, pinned := ref.(name.Digest); !pinned {
		warnings = append(warnings, fmt.Sprintf("image %s is a tag, which can move: Machines created later may run something else, and a moved tag is not seen as a change", app.Image))
	}
	j := &job{
		t: t, app: app.Name, snap: s, warnings: warnings,
		declared: declared, supplied: map[string]string{}, env: sortedKeys(app.RuntimeEnv()), patched: patchPaths(t.cfg.MachinePatch),
		want: func(m *machine) (map[string]any, error) {
			if m == nil {
				return t.render(app, nil)
			}
			return t.render(app, m.Config)
		},
	}
	var missing []string
	for _, k := range declared {
		if v, ok := app.Secrets[k].Reveal(); ok {
			j.supplied[k] = v
		} else if s.secrets[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no value was given for %s and Fly has none", strings.Join(missing, ", "))
	}
	if !s.exists {
		j.change(deployer.Change{Action: deployer.Create, Resource: "App/" + app.Name, Fields: []deployer.FieldChange{{Path: "org", New: t.cfg.Org}}})
	}
	if t.cfg.Public {
		j.address(flaps.IPAssignmentTypeSharedV4, "shared IPv4 address")
		j.address(flaps.IPAssignmentTypeV6, "IPv6 address")
	} else if len(publicIPs(s.ips)) > 0 {
		j.warnings = append(j.warnings, "the app has public addresses, which stay; nothing answers on them while Public is off")
	}
	if err := j.build(ctx, app.Replicas); err != nil {
		return nil, err
	}
	if cfg := j.sample; cfg != nil {
		j.warnings = append(j.warnings, t.patchWarnings(app, cfg)...)
	}
	return j.plan(), nil
}

func publicIPs(ips []flaps.IPAssignment) (out []flaps.IPAssignment) {
	for _, ip := range ips {
		if !ip.Egress && !ip.IsFlycast() {
			out = append(out, ip)
		}
	}
	return out
}

// snapshot is an app as one plan saw it.
type snapshot struct {
	name    string
	exists  bool
	ours    []*machine
	foreign []*machine
	secrets map[string]string // digest by name
	ips     []flaps.IPAssignment
}

// look reads everything a plan needs. It writes nothing.
func (t *Target) look(ctx context.Context, app string) (*snapshot, error) {
	s := &snapshot{name: app}
	info, err := t.c.flaps.GetApp(ctx, app)
	switch status(err) {
	case http.StatusNotFound:
		return s, nil
	case http.StatusForbidden:
		// App names are shared by all of Fly, so this is usually someone else's app.
		return nil, fmt.Errorf("%w: app %s: %w", deployer.ErrNotOwned, app, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read app %s: %w", app, err)
	}
	s.exists = true
	if slug := info.Organization.Slug; slug != "" && slug != t.cfg.Org {
		same, err := t.personal(ctx, app)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, fmt.Errorf("%w: app %s belongs to organization %s, not %s", deployer.ErrNotOwned, app, slug, t.cfg.Org)
		}
	}
	all, err := t.c.machines(ctx, app)
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if m.meta(metaApp) == app {
			s.ours = append(s.ours, m)
		} else {
			s.foreign = append(s.foreign, m)
		}
	}
	if s.secrets, err = t.c.secrets(ctx, app, 0); err != nil {
		return nil, err
	}
	s.ips, err = t.c.ips(ctx, app)
	return s, err
}

// personal reports whether app is in the organization "personal" stands for. The alias has a real slug of its own, which Fly may report instead.
func (t *Target) personal(ctx context.Context, app string) (bool, error) {
	if t.cfg.Org != "personal" {
		return false, nil
	}
	apps, err := t.c.flaps.ListApps(ctx, flaps.ListAppsRequest{OrgSlug: t.cfg.Org})
	if err != nil {
		return false, fmt.Errorf("list apps: %w", err)
	}
	for _, a := range apps {
		if a.Name == app {
			return true, nil
		}
	}
	return false, nil
}

// claim decides whether we may deploy into the app. A Fly app cannot carry a marker, so an app without Machines of ours is used only if it is empty, and the plan says so.
func (t *Target) claim(ctx context.Context, s *snapshot, declared []string) (warnings []string, err error) {
	if !s.exists {
		return nil, nil
	}
	lasting := lastingMachines(s.foreign)
	switch {
	case len(s.ours) > 0:
		if len(s.foreign) > 0 {
			warnings = append(warnings, "left alone, because this library did not create them: "+names(s.foreign))
		}
		return warnings, nil
	case len(lasting) > 0 && !t.cfg.Adopt:
		return nil, fmt.Errorf("%w: app %s runs %s", deployer.ErrNotOwned, s.name, names(lasting))
	case len(lasting) > 0:
		groups := map[string]bool{}
		for _, m := range lasting {
			groups[m.meta("fly_process_group")] = true
		}
		if len(groups) > 1 {
			return nil, fmt.Errorf("app %s has several process groups (%s) and cannot be adopted as one app", s.name, strings.Join(sortedKeys(groups), ", "))
		}
		s.ours = lasting
		return []string{"adopting " + names(lasting) + "; fly deploy still manages them too unless you remove their fly_process_group metadata"}, nil
	}
	held, err := t.holdings(ctx, s.name)
	if err != nil {
		return nil, err
	}
	for _, k := range sortedKeys(s.secrets) {
		if !contains(declared, k) {
			held = append(held, "secret "+k)
		}
	}
	if len(held) == 0 {
		return []string{"app " + s.name + " already exists and is empty; it will be used"}, nil
	}
	if !t.cfg.Adopt {
		return nil, fmt.Errorf("%w: app %s has no Machine of ours but has %s", deployer.ErrNotOwned, s.name, strings.Join(held, ", "))
	}
	return []string{"adopting app " + s.name + ", which has " + strings.Join(held, ", ")}, nil
}

// holdings lists the volumes and certificates of an app. This library never creates either.
func (t *Target) holdings(ctx context.Context, app string) (out []string, err error) {
	volumes, err := t.c.flaps.GetVolumes(ctx, app)
	if err != nil {
		return nil, err
	}
	for _, v := range volumes {
		out = append(out, "volume "+v.ID)
	}
	certs, err := t.c.flaps.ListCertificates(ctx, app, nil)
	if err != nil {
		return nil, err
	}
	for _, c := range certs.Certificates {
		out = append(out, "certificate "+c.Hostname)
	}
	return out, nil
}

// lastingMachines leaves out the short-lived Machines flyctl makes for a console or a release command.
func lastingMachines(all []*machine) (out []*machine) {
	for _, m := range all {
		switch m.meta("fly_process_group") {
		case "fly_app_console", "fly_app_release_command", "fly_app_test_machine_command":
		default:
			out = append(out, m)
		}
	}
	return out
}

func names(ms []*machine) string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.resource()
	}
	return strings.Join(out, ", ")
}
