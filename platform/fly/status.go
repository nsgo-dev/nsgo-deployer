package fly

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/nsgo-dev/nsgo-deployer"
)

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
