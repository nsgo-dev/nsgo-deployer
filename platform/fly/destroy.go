package fly

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// PlanDestroy deletes the Fly app and everything in it.
func (t *Target) PlanDestroy(ctx context.Context, app string) (*deployer.Plan, error) {
	p, err := t.planDestroy(ctx, app)
	return p, t.redactor().Error(err)
}

func (t *Target) planDestroy(ctx context.Context, app string) (*deployer.Plan, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	s, err := t.look(ctx, app)
	if err != nil {
		return nil, err
	}
	if !s.exists {
		return deployer.NewPlan(nil, nil, func(context.Context, func(deployer.Event)) error { return nil }), nil
	}
	if len(s.foreign) > 0 && !t.cfg.Adopt {
		return nil, fmt.Errorf("%w: app %s also has %s; delete the app on Fly, or set Config.Adopt in Go", deployer.ErrNotOwned, app, names(s.foreign))
	}
	if len(s.ours)+len(s.commands) == 0 && !t.cfg.Adopt {
		return nil, fmt.Errorf("%w: app %s has no Machines, so nothing shows that this library made it; delete it on Fly, or set Config.Adopt in Go", deployer.ErrNotOwned, app)
	}
	if err := t.noHoldings(ctx, app); err != nil {
		return nil, err
	}
	s.ours = slices.Concat(s.ours, s.foreign, s.commands)
	j := &job{t: t, app: app, snap: s, destroys: true}
	for _, m := range s.ours {
		j.change(deployer.Change{Action: deployer.Delete, Resource: m.resource()})
	}
	for _, ip := range s.ips {
		j.change(deployer.Change{Action: deployer.Delete, Resource: "IPAddress/" + ip.IP})
	}
	if len(s.secrets) > 0 {
		c := deployer.Change{Action: deployer.Delete, Resource: "Secrets/" + app}
		for _, k := range sortedKeys(s.secrets) {
			c.Fields = append(c.Fields, deployer.FieldChange{Path: k, Old: redact.Mask})
		}
		j.change(c)
	}
	j.change(deployer.Change{Action: deployer.Delete, Resource: "App/" + app})
	return j.planWith(j.destroyApp), nil
}

// noHoldings refuses an app with volumes or certificates. This library creates neither, and a deleted volume cannot be brought back, so Adopt does not allow it either.
func (t *Target) noHoldings(ctx context.Context, app string) error {
	held, err := t.holdings(ctx, app)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return fmt.Errorf("%w: app %s has %s; delete them first if they are not needed", deployer.ErrNotOwned, app, strings.Join(held, ", "))
	}
	return nil
}

func (j *job) destroyApp(ctx context.Context) error {
	c := j.t.c
	if err := j.begin(ctx); err != nil {
		return err
	}
	err := j.lockAll(ctx)
	if err == nil {
		err = j.t.noHoldings(ctx, j.app)
	}
	// Fly does not say whether a lease stops an app from being deleted, not even our own, so give them back first.
	j.leases.release(ctx, c, j.app)
	if err != nil {
		return err
	}
	j.say(len(j.changes)-1, "deleting app %s", j.app)
	// One request deletes everything, so a crash cannot leave an app that no longer shows it is ours.
	err = c.call(ctx, http.MethodDelete, appPath(j.app)+"?force=true", nil, nil, "")
	if err != nil && status(err) != http.StatusNotFound && !uncertain(err) {
		return fmt.Errorf("delete app %s: %w", j.app, err)
	}
	// Fly answers 202 and deletes in the background.
	for deadline := time.Now().Add(2 * time.Minute); ; {
		_, getErr := c.flaps.GetApp(ctx, j.app)
		if status(getErr) == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("delete app %s: %w", j.app, err)
			}
			return fmt.Errorf("app %s still exists two minutes after Fly accepted its deletion; plan again", j.app)
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
	for i, change := range j.changes {
		j.done(i, "deleted %s", change.Resource)
	}
	return nil
}
