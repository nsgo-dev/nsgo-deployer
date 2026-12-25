package dockerhost

import (
	"context"
	"net/url"
	"slices"

	"github.com/nsgo-dev/nsgo-deployer"
)

// Status implements deployer.Target.
func (t *Target) Status(ctx context.Context, name string) (deployer.Status, error) {
	if err := deployer.ValidateName(name); err != nil {
		return deployer.Status{}, err
	}
	ctx, cancel := reading(ctx)
	defer cancel()
	h, err := t.connect(ctx)
	if err != nil {
		return deployer.Status{}, err
	}
	defer h.close()
	l, err := h.read(ctx, name)
	if err != nil {
		return deployer.Status{}, h.red.Error(err)
	}
	return t.status(ctx, h, l), nil
}

func (t *Target) status(ctx context.Context, h *host, l *live) deployer.Status {
	updating := slices.ContainsFunc(l.replicas, func(r replica) bool { return r.rev > l.cur })
	cur := l.current()
	if len(cur) == 0 {
		if !updating {
			return deployer.Status{State: deployer.Absent}
		}
		newest := l.replicas[len(l.replicas)-1]
		return deployer.Status{State: deployer.Updating, Release: newest.rel.ID, Image: newest.rel.Image, Problems: h.problems(ctx, t, l.replicas)}
	}
	s := deployer.Status{Release: cur[0].rel.ID, Image: cur[0].rel.Image, Wanted: l.wanted()}
	var wanted []replica
	for _, r := range cur {
		if r.wanted() {
			wanted = append(wanted, r)
		}
	}
	s.Problems = h.problems(ctx, t, wanted)
	s.Ready = s.Wanted - len(s.Problems)
	if cur[0].rel.Port != 0 && s.Wanted > 0 {
		s.URLs = t.urls()
		if l.proxy != proxyRunning {
			s.Problems = append(s.Problems, "the proxy container "+proxyName+" is not running")
		} else if route, ok := l.routes[l.app]; !ok {
			s.Problems = append(s.Problems, "the proxy has no route for this app")
		} else if slices.ContainsFunc(route.Targets, func(to string) bool {
			return !slices.ContainsFunc(l.replicas, func(r replica) bool { return to == target(r.id, r.rel.Port) })
		}) {
			s.Problems = append(s.Problems, "the proxy sends requests to a container that is gone")
		}
	}
	switch {
	case updating:
		s.State = deployer.Updating
	case s.Wanted == 0:
		s.State = deployer.Idle
	case len(s.Problems) > 0:
		s.State = deployer.Failing
	default:
		s.State = deployer.Running
	}
	return s
}

func (t *Target) urls() []string {
	if len(t.cfg.Domains) == 0 {
		return []string{(&url.URL{Scheme: "http", Host: t.cfg.Host}).String()}
	}
	scheme := "http://"
	if t.tls() {
		scheme = "https://"
	}
	var out []string
	for _, d := range t.cfg.Domains {
		out = append(out, scheme+d)
	}
	return out
}

// Releases implements deployer.Target. The history is the current release and up to five before it, and holds only releases that became healthy.
func (t *Target) Releases(ctx context.Context, name string) ([]deployer.Release, error) {
	if err := deployer.ValidateName(name); err != nil {
		return nil, err
	}
	ctx, cancel := reading(ctx)
	defer cancel()
	h, err := t.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer h.close()
	l, err := h.read(ctx, name)
	if err != nil {
		return nil, h.red.Error(err)
	}
	var out []deployer.Release
	for i, rel := range l.releases() {
		r := deployer.Release{ID: rel.ID, Image: rel.Image, Time: rel.Time, Current: i == 0, Healthy: true}
		if rel.Digest == "" {
			if ok, err := h.hasImage(ctx, rel.ImageID); err != nil {
				return nil, h.red.Error(err)
			} else if !ok {
				r.NoRollback = "its image is no longer on the server and did not come from a registry"
			}
		}
		out = append(out, r)
	}
	return out, nil
}
