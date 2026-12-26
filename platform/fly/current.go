package fly

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/superfly/fly-go/flaps"

	"github.com/nsgo-dev/nsgo-deployer"
)

// snapshot is an app as one plan saw it.
type snapshot struct {
	name     string
	exists   bool
	ours     []*machine
	foreign  []*machine
	commands []*machine        // left behind by earlier release commands of ours
	secrets  map[string]string // digest by name
	ips      []flaps.IPAssignment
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
		return nil, fmt.Errorf("%w: app %s: %w; app names are shared by all of Fly.io, so choose another one unless this token should reach it", deployer.ErrNotOwned, app, err)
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
		switch {
		case m.meta(metaOneOff) == app:
			s.commands = append(s.commands, m)
		case m.meta(metaApp) == app:
			s.ours = append(s.ours, m)
		default:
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
	adopting := func(ms []*machine) string {
		return "adopting " + names(ms) + "; fly deploy still manages them too unless you remove their fly_process_group metadata"
	}
	switch {
	case len(s.ours) > 0:
		// Machines of a process group we already run in are the rest of an adoption that stopped halfway, or fly deploy made them since. Leaving them alone would keep an old release in service.
		rest, others := s.alike(lasting)
		if len(rest) > 0 {
			if err := adoptable(rest); err != nil {
				return nil, err
			}
			if !t.cfg.Adopt {
				return nil, fmt.Errorf("%w: app %s also runs %s in the same process group", deployer.ErrAdoptable, s.name, names(rest))
			}
			s.ours = append(s.ours, rest...)
			warnings = append(warnings, adopting(rest))
		}
		if len(others) > 0 {
			warnings = append(warnings, "left alone, because this library did not create them: "+names(others))
		}
		return warnings, nil
	case len(lasting) > 0:
		// What cannot be adopted comes first, so that nobody is told to try.
		groups := map[string]bool{}
		for _, m := range lasting {
			groups[m.meta("fly_process_group")] = true
		}
		if len(groups) > 1 {
			return nil, fmt.Errorf("%w: app %s has several process groups (%s) and cannot be adopted as one app", deployer.ErrNotOwned, s.name, strings.Join(sortedKeys(groups), ", "))
		}
		if err := adoptable(lasting); err != nil {
			return nil, err
		}
		if !t.cfg.Adopt {
			return nil, fmt.Errorf("%w: app %s runs %s", deployer.ErrAdoptable, s.name, names(lasting))
		}
		s.ours = lasting
		return []string{adopting(lasting)}, nil
	}
	if len(s.commands) > 0 {
		return nil, nil // a first deploy of ours got as far as its release command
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
		return nil, fmt.Errorf("%w: app %s has no Machine of ours but has %s", deployer.ErrAdoptable, s.name, strings.Join(held, ", "))
	}
	return []string{"adopting app " + s.name + ", which has " + strings.Join(held, ", ")}, nil
}

// alike splits the Machines of others into those in a process group of ours and the rest, which includes the short-lived ones.
func (s *snapshot) alike(lasting []*machine) (same, others []*machine) {
	const key = "fly_process_group"
	for _, m := range s.foreign {
		if m.meta(key) != "" && slices.Contains(lasting, m) && slices.ContainsFunc(s.ours, func(o *machine) bool { return o.meta(key) == m.meta(key) }) {
			same = append(same, m)
		} else {
			others = append(others, m)
		}
	}
	return same, others
}

// adoptable refuses Machines this library cannot deploy to: with containers in the config, Fly runs their images and not the one of the Machine.
func adoptable(ms []*machine) error {
	for _, m := range ms {
		if len(objects(m.Config["containers"])) > 0 {
			return fmt.Errorf("%w: %s runs several containers and cannot be adopted as one app", deployer.ErrNotOwned, m.resource())
		}
	}
	return nil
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

// owned reads the app and fails if someone else's Machines run in it. An app without Machines has never been deployed, as far as anyone can tell.
func (t *Target) owned(ctx context.Context, app string) (*snapshot, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	s, err := t.look(ctx, app)
	if err != nil {
		return nil, err
	}
	if others := lastingMachines(s.foreign); len(s.ours) == 0 && len(others) > 0 {
		if !t.cfg.Adopt {
			return nil, fmt.Errorf("%w: app %s runs %s", deployer.ErrAdoptable, app, names(others))
		}
		s.ours = others
	}
	return s, nil
}
