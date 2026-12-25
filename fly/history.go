package fly

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/nsgo-dev/nsgo-deployer"
)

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

// Status combines the states of the app's Machines.
func (t *Target) Status(ctx context.Context, app string) (deployer.Status, error) {
	st, err := t.status(ctx, app)
	for i := range st.Problems {
		st.Problems[i] = t.redactor().String(st.Problems[i])
	}
	return st, t.redactor().Error(err)
}

func (t *Target) status(ctx context.Context, app string) (st deployer.Status, err error) {
	s, err := t.owned(ctx, app)
	if err != nil {
		return st, err
	}
	st.State = deployer.Absent
	if len(s.ours) == 0 {
		return st, nil
	}
	newest := s.ours[0]
	for _, m := range s.ours {
		if m.meta(metaRelease) > newest.meta(metaRelease) {
			newest = m
		}
	}
	st.Release = newest.meta(metaRelease)
	st.Image, _ = newest.known()["image"].(string)
	var busy, broken, paused int
	served := false
	for _, m := range s.ours {
		problem := func(format string, args ...any) {
			st.Problems = append(st.Problems, m.resource()+" "+fmt.Sprintf(format, args...))
		}
		stopped := m.meta(metaPaused) != ""
		if stopped {
			paused++
		}
		served = served || m.known()["services"] != nil
		if m.Config == nil {
			broken++
			problem("is on a host Fly cannot reach (%s)", m.HostStatus)
			continue
		}
		if r := m.meta(metaRelease); r != st.Release {
			busy++
			problem("still runs release %s", cmp.Or(r, "unknown"))
		}
		if exit := looping(m); exit != nil && !stopped && !justMarked(m) {
			broken++
			problem("keeps crashing: %s", describeExit(exit))
			continue
		}
		_, exit := crash(m)
		switch m.State {
		case "started":
			_, failing := passing(m)
			at, _ := lastStart(m)
			switch {
			case stopped:
				busy++
				problem("is still running")
			case ready(m), justMarked(m):
				st.Ready++
				failing = nil
			case len(failing) > 0 && time.Since(at) > maxStart:
				broken++
			default:
				busy++
			}
			st.Problems = append(st.Problems, failing...)
		case "stopped", "suspended", "archived":
			switch {
			case stopped:
			case exit != nil && exit.ExitCode != 0:
				broken++
				problem("is %s: %s", m.State, describeExit(exit))
			case !mayStop(m.Config):
				problem("is %s", m.State)
			}
		case "failed", "launch_failed":
			broken++
			problem("is %s", m.State)
		default:
			busy++
			problem("is %s", m.State)
		}
	}
	st.Wanted = len(s.ours) - paused
	switch {
	case broken > 0:
		st.State = deployer.Failing
	case busy > 0:
		st.State = deployer.Updating
	case st.Ready > 0:
		st.State = deployer.Running
	default:
		st.State = deployer.Idle
	}
	if served && len(publicIPs(s.ips)) > 0 {
		st.URLs = []string{"https://" + app + ".fly.dev"}
	}
	return st, nil
}

// release is one entry of the history, with what is needed to bring it back.
type release struct {
	deployer.Release
	config  map[string]any
	machine string // where the config was found
	version string
}

// history collects our releases from the versions Fly keeps of each Machine, newest first. A Machine that was removed takes its history with it.
func (t *Target) history(ctx context.Context, s *snapshot) ([]*release, error) {
	byID := map[string]*release{}
	healthy := map[string]bool{}
	current := ""
	for _, m := range s.ours {
		current = max(current, m.meta(metaRelease))
		if ready(m) {
			healthy[m.meta(metaRelease)] = true
		}
		for _, id := range recorded[[]string](m.Config, metaHealthy) {
			healthy[id] = true
		}
		versions, err := t.c.versions(ctx, s.name, m.ID)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			id := metaOf(v.Config, metaRelease)
			if id == "" || metaOf(v.Config, metaApp) != s.name {
				continue
			}
			// The oldest version of a release is the one we wrote; a later one can hold somebody's edit. One that was stopped by Replicas 0 is used only if there is no other.
			old := byID[id]
			if old != nil && (metaOf(old.config, metaPaused) == "" || metaOf(v.Config, metaPaused) != "") {
				continue
			}
			r := &release{config: v.Config, machine: m.ID, version: v.Version}
			r.ID = id
			r.Image, _ = v.Config["image"].(string)
			if u, err := uuid.Parse(id); err == nil {
				// A version 7 UUID starts with the time in milliseconds.
				ms := int64(0)
				for _, b := range u[:6] {
					ms = ms<<8 | int64(b)
				}
				r.Time = time.UnixMilli(ms)
			}
			byID[id] = r
		}
	}
	var out []*release
	for _, id := range slices.Backward(sortedKeys(byID)) {
		r := byID[id]
		r.Current, r.Healthy = id == current, healthy[id]
		out = append(out, r)
	}
	return out, nil
}

// Releases lists the releases found in the version history of the Machines that still exist. How long Fly keeps that history is not documented.
func (t *Target) Releases(ctx context.Context, app string) ([]deployer.Release, error) {
	out, err := t.releases(ctx, app)
	return out, t.redactor().Error(err)
}

func (t *Target) releases(ctx context.Context, app string) ([]deployer.Release, error) {
	s, err := t.owned(ctx, app)
	if err != nil {
		return nil, err
	}
	all, err := t.history(ctx, s)
	if err != nil {
		return nil, err
	}
	out := make([]deployer.Release, len(all))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for i, r := range all {
		out[i] = r.Release
		if r.Current {
			continue
		}
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			// A failed lookup says nothing about the image, so it is not reported here; PlanRollback warns about it.
			if image, _, err := t.pin(ctx, app, r); err == nil {
				if gone, _ := t.gone(ctx, image); gone {
					out[i].NoRollback = "the image " + image + " no longer exists"
				}
			}
		})
	}
	wg.Wait()
	return out, ctx.Err()
}

// pin returns the image of a release by digest, so a tag that moved does not bring back something else. Fly keeps the resolved digest with the version; exact is false if it did not.
func (t *Target) pin(ctx context.Context, app string, r *release) (image string, exact bool, err error) {
	ref, err := name.ParseReference(r.Image)
	if err != nil {
		return "", false, err
	}
	tag, tagged := ref.(name.Tag)
	if !tagged {
		return r.Image, true, nil
	}
	old := new(machine)
	if err := t.c.flaps.GetMachineVersion(ctx, app, r.machine, r.version, old); err != nil && status(err) != http.StatusNotFound {
		return "", false, err
	}
	if old.ImageRef.Digest == "" {
		return r.Image, false, nil
	}
	return strings.TrimSuffix(r.Image, ":"+tag.TagStr()) + "@" + old.ImageRef.Digest, true, nil
}

// gone asks the image's registry whether it still has the image. Fly may delete an image no Machine uses at any time.
func (t *Target) gone(ctx context.Context, image string) (bool, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	opts := []remote.Option{remote.WithContext(ctx), remote.WithTransport(t.c.base), remote.WithUserAgent(userAgent)}
	if ref.Context().RegistryStr() == "registry.fly.io" {
		if err := t.c.renew.do(ctx); err != nil {
			return false, err
		}
		// The same login flyctl uses: any name, with the token as the password.
		opts = append(opts, remote.WithAuth(&authn.Basic{Username: "x", Password: t.c.tokens.Docker()}))
	}
	_, err = remote.Head(ref, opts...)
	if te, ok := errors.AsType[*transport.Error](err); ok && te.StatusCode == http.StatusNotFound {
		return true, nil
	}
	return false, err
}

// PlanRollback brings back the Machine config of an earlier release, with today's secrets and the current number of replicas.
func (t *Target) PlanRollback(ctx context.Context, app, id string) (*deployer.Plan, error) {
	p, err := t.planRollback(ctx, app, id)
	return p, t.redactor().Error(err)
}

func (t *Target) planRollback(ctx context.Context, app, id string) (*deployer.Plan, error) {
	s, err := t.owned(ctx, app)
	if err != nil {
		return nil, err
	}
	all, err := t.history(ctx, s)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(all, func(r *release) bool { return r.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("%w: Fly has no release %q of %s", deployer.ErrNoRelease, id, app)
	}
	r := all[i]
	var warnings []string
	image, exact, err := t.pin(ctx, app, r)
	if err != nil {
		return nil, err
	}
	if !exact {
		warnings = append(warnings, fmt.Sprintf("Fly did not keep the digest of %s; if the tag was moved, this brings back something else", image))
	}
	gone, err := t.gone(ctx, image)
	if gone {
		return nil, fmt.Errorf("%w: the image %s no longer exists", deployer.ErrNoRelease, image)
	}
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("could not check that the image %s still exists: %v", image, err))
	}

	// Today's secrets: every one a Machine was started with, as far as Fly still has it.
	needed := map[string]bool{}
	for _, m := range s.ours {
		for k := range recorded[map[string]string](m.Config, metaSecrets) {
			needed[k] = true
		}
	}
	for k := range recorded[map[string]string](r.config, metaSecrets) {
		needed[k] = true
		if s.secrets[k] == "" {
			warnings = append(warnings, "the release used the secret "+k+", which is no longer on Fly")
		}
	}
	declared := slices.DeleteFunc(sortedKeys(needed), func(k string) bool { return s.secrets[k] == "" })
	env := recorded[[]string](r.config, metaEnv)
	for _, k := range declared {
		if _, plain := object(r.config["env"])[k]; plain {
			warnings = append(warnings, k+" was a plain env variable in that release and is a secret now; the secret is used")
		}
	}
	patched := recorded[[]string](r.config, metaPatch)
	for _, m := range s.ours {
		patched = append(patched, recorded[[]string](m.Config, metaPatch)...)
	}
	j := &job{
		t: t, app: app, snap: s, warnings: warnings, rollback: true, declared: declared, patched: patched,
		env: slices.DeleteFunc(env, func(k string) bool { return contains(declared, k) }),
		want: func(m *machine) (map[string]any, error) {
			cfg, err := clone(r.config)
			if err != nil {
				return nil, err
			}
			for _, k := range declared {
				remove(cfg, []string{"env", k})
			}
			cfg["image"] = image
			if same, _ := m.Config["image"].(string); same == r.Image && (m.ImageRef.Digest == "" || strings.HasSuffix(image, m.ImageRef.Digest)) {
				cfg["image"] = same
			}
			// A volume belongs to the Machine, not to the release, and an update cannot change it.
			for _, k := range []string{"mounts", "standbys"} {
				delete(cfg, k)
				if v := m.Config[k]; v != nil {
					cfg[k] = v
				}
			}
			return cfg, nil
		},
	}
	if err := j.build(ctx, nil); err != nil {
		return nil, err
	}
	return j.plan(), nil
}
