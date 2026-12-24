package railway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer"
)

// live is what Railway says about one app right now.
type live struct {
	snapshot
	app string
	env string // environment ID
	id  string // service ID; empty if the environment has no such service

	svc       *serviceConfig // nil if the environment has no such service
	elsewhere bool           // the project has a service of this name, but not in this environment

	state serviceState
	past  history
}

// load reads the service, its newest deployments, and what this package did to it before.
func (t *Target) load(ctx context.Context, app string, deployments int) (*live, error) {
	l, err := t.read(ctx, app)
	if err != nil || l.svc == nil {
		return l, err
	}
	if l.state, err = t.service(ctx, t.api, l.env, l.id, deployments); err != nil {
		return nil, err
	}
	return l, t.readPast(ctx, l)
}

const (
	patchPage     = 100
	maxPatchPages = 20 // a Free plan allows 100 requests an hour
)

// readPast reads the environment's history back to this package's last deploy of the app. The history covers every service, so that can be many changes ago.
func (t *Target) readPast(ctx context.Context, l *live) error {
	var all []patch
	newestFirst, complete := true, false
	vars := map[string]any{"environment": l.env, "first": patchPage}
	for range maxPatchPages {
		var out struct {
			Patches connection[patch] `json:"environmentPatches"`
		}
		err := t.api.do(ctx, opPatches, vars, &out)
		if isDenied(err) {
			break
		}
		if err != nil {
			return err
		}
		all = append(all, out.Patches.nodes()...)
		l.past = readHistory(all, l.app, l.id)
		if !out.Patches.PageInfo.HasNextPage {
			complete = true
			break
		}
		// Only if the newest come first is the record found so far sure to be the last one. In any other order everything has to be read.
		newestFirst = newestFirst && len(all) > 1 && slices.IsSortedFunc(all, func(a, b patch) int { return b.CreatedAt.Compare(a.CreatedAt) }) && all[0].CreatedAt.After(all[len(all)-1].CreatedAt)
		if newestFirst && l.past.known {
			return nil
		}
		vars["after"] = out.Patches.PageInfo.EndCursor
	}
	if !complete {
		l.past = history{} // what was found may not be the last record
	}
	// A service that nobody owns was never deployed by us, so nothing is missing there.
	l.past.unread = !complete || !l.past.known && l.Environment.IacPartials[address(l.app)] == partial(l.app)
	return nil
}

// settleTries is how often an environment that is applying a change set is looked at again, with pauses of up to 10 seconds.
const settleTries = 9

// read reads the environment and finds the service in it. A change set that is still being applied is waited for, because its result is what a plan has to be compared with.
func (t *Target) read(ctx context.Context, app string) (*live, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	env, err := t.environment(ctx)
	if err != nil {
		return nil, err
	}
	l := &live{app: app, env: env}
	for n := 0; ; n++ {
		l.snapshot = snapshot{}
		if err := t.api.do(ctx, opSnapshot, map[string]any{"project": t.cfg.Project, "environment": env}, &l.snapshot); err != nil {
			return nil, err
		}
		if !l.Staged.applying() {
			break
		}
		if n == settleTries {
			return nil, errors.New("railway: another change to this environment is still being applied; try again later")
		}
		if err := sleep(ctx, t.api.backoff(n, 10)); err != nil {
			return nil, err
		}
	}
	if l.Environment.ProjectID != t.cfg.Project {
		return nil, errors.New("railway: the environment belongs to another project")
	}
	if l.Environment.ConfigEtag == "" {
		return nil, errors.New("railway: Railway returned no configEtag, and without it a deploy could overwrite someone else's change")
	}
	for _, s := range l.Project.Services.nodes() {
		if s.Name != app {
			continue
		}
		switch svc := l.Environment.Config.Services[s.ID]; {
		case svc == nil || svc.IsDeleted:
			l.elsewhere = true
		case l.svc != nil:
			return nil, fmt.Errorf("railway: the environment has two services named %s", app)
		default:
			l.id, l.svc = s.ID, svc
		}
	}
	return l, nil
}

// owner checks that the app's name is ours to use, and reports whether it is already claimed. An unowned service passes only with adopt, or if our own last change set created it and stopped before Railway recorded that.
//
// Source: owner_of and changes_blocked_by_ownership in the CLI's src/iac/partial.rs, where "*" stands for the project's one unnamed configuration.
func (l *live) owner(adopt bool) (claimed bool, err error) {
	for addr, owner := range l.Environment.IacPartials {
		if owner == partial(l.app) && addr != address(l.app) {
			return false, fmt.Errorf("railway: %s was renamed to %s on Railway; rename it back, or release it from %s there", address(l.app), addr, owner)
		}
	}
	switch owner := l.Environment.IacPartials[address(l.app)]; {
	case owner == partial(l.app):
		return true, nil
	case owner != "":
		return false, fmt.Errorf("railway: %w: %s is owned by Railway configuration %q, which has to release it first", deployer.ErrNotOwned, address(l.app), owner)
	case l.svc == nil || adopt || l.past.began(l.app, l.id):
		return false, nil
	}
	return false, fmt.Errorf("railway: %w: service %s", deployer.ErrNotOwned, l.app)
}

// deployments returns the known deployments, newest first. The schema does not promise an order.
func (s serviceState) deployments() []deployment {
	all := s.Deployments.nodes()
	slices.SortStableFunc(all, func(a, b deployment) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return all
}

// latest is the newest deployment, or the zero one. A skipped deployment never ran and replaces nothing.
func (s serviceState) latest() deployment {
	for _, d := range s.deployments() {
		if d.Status != "SKIPPED" {
			return d
		}
	}
	return deployment{}
}

// serving is the newest deployment that is up, or the zero one.
func (s serviceState) serving() deployment {
	for _, d := range s.deployments() {
		if d.up() {
			return d
		}
	}
	return deployment{}
}

// running counts the replicas that run where the service belongs. While it moves, the ones it leaves behind still run too. regions are those of its configuration. If Config.Region asks for one, a replica that does not say where it is does not count.
func (t *Target) running(d deployment, regions []string) (n int) {
	for _, i := range d.Instances {
		if i.Status == "RUNNING" && i.in(regions) && (i.Region != "" || t.cfg.Region == "") {
			n++
		}
	}
	return n
}

// in reports whether an instance is in one of regions, or may be.
func (i instance) in(regions []string) bool {
	return i.Region == "" || len(regions) == 0 || slices.ContainsFunc(regions, func(r string) bool { return sameRegion(r, i.Region) })
}

// readable reports whether the live value of name may be shown: this package set it, as a plain variable.
func (l *live) readable(name string) bool { return slices.Contains(l.past.last.env, name) }

// hidden returns the live values that must not appear in any output.
func (l *live) hidden(show func(name string) bool) []string {
	if l.svc == nil {
		return nil
	}
	var out []string
	for name, v := range l.svc.Variables {
		if v != nil && !show(name) {
			out = append(out, v.Value)
		}
	}
	if c := l.svc.Deploy.RegistryCredentials; c != nil {
		out = append(out, c.Password)
	}
	return out
}

// guarded returns a client that hides this app's live values.
func (t *Target) guarded(ctx context.Context, l *live) (client, error) {
	return t.resolved(ctx, t.api.withSecrets(l.hidden(l.readable)), l.env, l.id, l.references())
}

// resolved returns a client that also hides what the named variables become in the container. That goes for plain variables too: showing the text ${{Postgres.DATABASE_URL}} is fine, showing the address it stands for is not.
func (t *Target) resolved(ctx context.Context, c client, env, service string, names []string) (client, error) {
	if len(names) == 0 {
		return c, nil
	}
	var out struct {
		Variables map[string]string `json:"variables"`
	}
	if err := c.do(ctx, opVariables, map[string]any{"project": t.cfg.Project, "environment": env, "service": service}, &out); err != nil {
		return c, err
	}
	var values []string
	for _, name := range names {
		values = append(values, out.Variables[name])
	}
	return c.withSecrets(values), nil
}

// references names the live variables that Railway fills in from others.
func (l *live) references() []string {
	var out []string
	if l.svc != nil {
		for name, v := range l.svc.Variables {
			if v != nil && isReference(v.Value) {
				out = append(out, name)
			}
		}
	}
	return out
}

func isReference(value string) bool { return strings.Contains(value, "${{") }

// sameRegion accepts the short form of a region: Railway reports "europe-west4" as "europe-west4-drams3a". Source: the pairs in the CLI's src/iac/tests.rs.
func sameRegion(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"-") || strings.HasPrefix(b, a+"-")
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func imageOf(s *serviceConfig) string {
	if s.Source.Image == "" && s.Source.Repo != "" {
		return "repository " + s.Source.Repo
	}
	return s.Source.Image
}
