package fly

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/superfly/fly-go/flaps"

	"github.com/nsgo-dev/nsgo-deployer"
)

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
			return nil, fmt.Errorf("%w: app %s runs %s", deployer.ErrNotOwned, app, names(others))
		}
		s.ours = others
	}
	return s, nil
}
