package railway

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer"
)

// Status describes the deployment that serves now, even while a newer one starts or after it failed; State and Problems are about the newer one.
func (t *Target) Status(ctx context.Context, app string) (deployer.Status, error) {
	l, err := t.load(ctx, app, 20)
	if err != nil {
		return deployer.Status{}, err
	}
	if _, err := l.owner(t.cfg.Adopt); err != nil {
		return deployer.Status{}, err
	}
	if l.svc == nil {
		return deployer.Status{State: deployer.Absent}, nil
	}
	c, err := t.guarded(ctx, l)
	if err != nil {
		return deployer.Status{}, err
	}
	latest, serving := l.state.latest(), l.state.serving()
	shown := serving // while a new deployment starts or fails, the one before it still serves
	if shown.ID == "" {
		shown = latest
	}
	s := deployer.Status{Release: shown.ID, Image: cmp.Or(shown.image(), imageOf(l.svc)), NewerFailed: latest.failed() && serving.ID != ""}
	var regions []string
	s.Wanted, regions = l.svc.Deploy.replicas()
	s.Ready = t.running(serving, regions)
	for _, d := range l.state.Domains.Service {
		s.URLs = append(s.URLs, "https://"+d.Domain)
	}
	for _, d := range l.state.Domains.Custom {
		s.URLs = append(s.URLs, "https://"+d.Domain)
	}
	crashed := 0
	for _, i := range latest.Instances {
		if i.Status == "CRASHED" || i.Status == "UNRESPONSIVE" {
			crashed++
		}
	}
	switch {
	case latest.failed():
		s.State = deployer.Failing
		reasons, _, err := t.reasons(ctx, c, latest)
		if err != nil {
			return deployer.Status{}, err
		}
		s.Problems = append([]string{"deployment " + latest.ID + " " + strings.ToLower(latest.Status)}, reasons...)
	case latest.ID == "" || latest.removed() || latest.Status == "SLEEPING":
		s.State = deployer.Idle
	case !latest.up(): // Railway calls these stopped until they run
		s.State = deployer.Updating
		if latest.Status == "NEEDS_APPROVAL" {
			s.Problems = []string{"deployment " + latest.ID + " needs approval in the Railway dashboard"}
		}
	case crashed > 0:
		s.State = deployer.Failing
		s.Problems = []string{fmt.Sprintf("%d of %d replicas crashed or do not respond", crashed, s.Wanted)}
	case latest.Stopped:
		s.State = deployer.Idle
	case len(latest.Instances) > 0 && s.Ready < s.Wanted:
		s.State = deployer.Updating
	default:
		s.State = deployer.Running
	}
	return s, nil
}

// Releases lists up to 100 deployments. Railway does not say how a deployment it has removed did, so Healthy is false for one of those unless our own note says that it worked.
func (t *Target) Releases(ctx context.Context, app string) ([]deployer.Release, error) {
	l, err := t.load(ctx, app, 100)
	if err != nil {
		return nil, err
	}
	if _, err := l.owner(t.cfg.Adopt); err != nil {
		return nil, err
	}
	serving := l.state.serving().ID
	var out []deployer.Release
	for _, d := range l.state.deployments() {
		if d.Status == "SKIPPED" {
			continue
		}
		r := deployer.Release{ID: d.ID, Image: d.image(), Time: d.CreatedAt, Current: d.ID == serving, Healthy: d.up() || slices.Contains(l.past.last.worked, d.ID)}
		if r.Image == "" {
			r.NoRollback = "Railway does not say which image it ran"
		} else if r.NoRollback = t.strandedLogin(l.svc, r.Image); r.NoRollback == "" && !r.Current && l.svc != nil && r.Image == l.svc.Source.Image {
			// Railway makes a deployment for every new variable and number of replicas.
			r.NoRollback = "it has the image that is set now, and only the image goes back"
		}
		out = append(out, r)
	}
	return out, nil
}
