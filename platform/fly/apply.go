package fly

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"

	"github.com/nsgo-dev/nsgo-deployer"
)

func (j *job) done(change int, format string, args ...any) {
	j.emit(deployer.Event{Change: change, Done: true, Message: fmt.Sprintf(format, args...)})
}

func (j *job) say(change int, format string, args ...any) {
	j.emit(deployer.Event{Change: change, Message: fmt.Sprintf(format, args...)})
}

func (j *job) run(ctx context.Context) error {
	if len(j.changes) == 0 {
		return j.awaitAll(ctx, j.settled)
	}
	if err := j.begin(ctx); err != nil {
		return err
	}
	defer j.leases.release(ctx, j.t.c, j.app)
	if err := j.lockAll(ctx); err != nil {
		return err
	}
	for _, a := range j.addresses {
		resp, err := j.t.c.flaps.AssignIP(write(ctx), j.app, flaps.AssignIPRequest{Type: a.kind})
		if err != nil {
			return err
		}
		ip := ""
		if resp.IP != nil {
			ip = *resp.IP
		}
		j.done(a.change, "assigned %s", cmp.Or(ip, string(a.kind)))
	}
	if err := j.dropLeft(ctx); err != nil {
		return err
	}
	if err := j.writeSecrets(ctx); err != nil {
		return err
	}
	defer j.commandOver(ctx)
	if err := j.roll(ctx); err != nil {
		return err
	}
	if len(j.drop) > 0 {
		values := map[string]*string{}
		for k := range j.drop {
			values[k] = nil
		}
		if _, err := j.t.c.setSecrets(ctx, j.app, values); err != nil {
			return err
		}
		j.done(j.dropped, "deleted secrets %s", strings.Join(sortedKeys(j.drop), ", "))
	}
	return nil
}

// begin creates the app, or checks that nothing moved since the plan.
func (j *job) begin(ctx context.Context) error {
	if !j.snap.exists {
		// The key is new for each apply. A fixed one would make two people's first deploys look like one retried request, and both would go on.
		_, err := j.t.c.flaps.CreateApp(ctx, flaps.CreateAppRequest{Name: j.app, Org: j.t.cfg.Org, IdempotencyKey: uuid.NewV4().String()})
		if flaps.IsNameTakenError(err) {
			return fmt.Errorf("%w: %w", deployer.ErrStale, err)
		}
		if err != nil {
			return fmt.Errorf("create app %s: %w", j.app, err)
		}
		if err := j.t.c.flaps.WaitForApp(ctx, j.app); err != nil {
			return err
		}
		j.done(0, "created app %s", j.app)
	}
	all, err := j.t.c.machines(ctx, j.app)
	if status(err) == http.StatusNotFound && j.snap.exists {
		return fmt.Errorf("%w: %w", deployer.ErrStale, err)
	}
	if err != nil {
		return err
	}
	planned := map[string]string{}
	for _, m := range j.snap.ours {
		planned[m.ID] = m.version()
	}
	live := map[string]string{}
	for _, m := range all {
		if m.meta(metaOneOff) == j.app && !j.destroys {
			if !slices.ContainsFunc(j.left, func(l leftover) bool { return l.machine.ID == m.ID }) || !over(m) {
				return fmt.Errorf("%w: %s runs the release command of another deploy, or of one that was interrupted; wait until it has ended, or destroy that Machine if that deploy is gone", deployer.ErrStale, m.resource())
			}
			continue
		}
		// A Machine of someone else is no concern of ours, unless the plan rested on there being none.
		if _, known := planned[m.ID]; known || j.destroys || m.meta(metaApp) == j.app || len(j.snap.ours) == 0 && len(j.snap.foreign) == 0 {
			live[m.ID] = m.version()
		}
	}
	if !maps.Equal(planned, live) {
		return fmt.Errorf("%w: the Machines of %s are not the ones the plan was made for", deployer.ErrStale, j.app)
	}
	digests, err := j.t.c.secrets(ctx, j.app, 0)
	if err != nil {
		return err
	}
	for _, k := range append(slices.Clone(j.declared), sortedKeys(j.drop)...) {
		if digests[k] != j.snap.secrets[k] {
			return fmt.Errorf("%w: secret %s was changed", deployer.ErrStale, k)
		}
	}
	j.digests = digests
	return nil
}

// writeSecrets sets the supplied values and reads back the digests Fly gives them.
func (j *job) writeSecrets(ctx context.Context) error {
	values := map[string]*string{}
	for k, v := range j.supplied {
		values[k] = &v
	}
	early := map[string]bool{}
	for k := range j.drop {
		// A name that moves from Secrets to Env has to stop being a secret before a Machine starts with both.
		if contains(j.env, k) {
			values[k] = nil
			early[k] = true
		}
	}
	if len(values) == 0 {
		return nil
	}
	var err error
	if j.version, err = j.t.c.setSecrets(ctx, j.app, values); err != nil {
		return err
	}
	if j.digests, err = j.t.c.secrets(ctx, j.app, j.version); err != nil {
		return err
	}
	if j.secrets >= 0 {
		j.done(j.secrets, "wrote secrets %s", strings.Join(sortedKeys(j.supplied), ", "))
	}
	for k := range early {
		delete(j.drop, k)
	}
	if len(early) > 0 && len(j.drop) == 0 {
		j.done(j.dropped, "deleted secrets %s", strings.Join(sortedKeys(early), ", "))
	}
	return nil
}

// current reports whether the Machine started with today's value of every declared secret.
func (j *job) current(m *machine) bool {
	had := recorded[map[string]string](m.Config, metaSecrets)
	for _, k := range j.declared {
		if j.digests[k] == "" || had[k] != j.digests[k] {
			return false
		}
	}
	return true
}

// roll brings the Machines to the new release, one at a time, and removes the extra ones at the end.
func (j *job) roll(ctx context.Context) error {
	settled := j.settled
	var steps []*step
	for _, st := range j.steps {
		if st.ifNew && j.current(st.machine) {
			j.done(st.change, "%s already runs with these secrets", st.machine.resource())
			settled = append(settled, st)
			continue
		}
		steps = append(steps, st)
	}
	// Machines that already match are the release we are completing, for example after a crash halfway. Starting, stopping and adding replicas do not make a new one.
	for _, st := range append(slices.Clone(settled), steps...) {
		if (st.same || slices.Contains(settled, st)) && j.current(st.machine) {
			if r := st.machine.meta(metaRelease); r > j.release {
				j.release, j.ran = r, st.machine.meta(metaRan)
			}
		}
	}
	started := j.release != ""
	if !started {
		j.release = uuid.NewV7().String()
	}
	if j.oneOff != nil {
		if started {
			j.done(j.once, "the release command is not needed, because no secret value is new")
		} else if err := j.runCommand(ctx); err != nil {
			return err
		}
	}
	var made []*step
	for _, st := range steps {
		if st.action != deployer.Create {
			continue
		}
		if err := j.apply(ctx, st); err != nil {
			return err
		}
		j.commandOver(ctx)
		made = append(made, st)
		if len(made) == 1 {
			if err := j.yield(ctx, st); err != nil {
				return err
			}
			// The first one shows whether the release works before the others are made.
			if err := j.await(ctx, st); err != nil {
				return err
			}
			// Again, now that every API server has heard of the other one's Machine.
			if err := j.yield(ctx, st); err != nil {
				return err
			}
		}
	}
	if len(made) > 1 {
		if err := j.awaitAll(ctx, made[1:]); err != nil {
			return err
		}
	}
	gated := false
	for _, st := range steps {
		if st.action != deployer.Update {
			continue
		}
		if !st.power && !gated {
			// Do not take another Machine down while the ones already on this release are failing.
			if err := j.awaitAll(ctx, settled); err != nil {
				return err
			}
			gated = true
		}
		if err := j.apply(ctx, st); err != nil {
			return err
		}
		j.commandOver(ctx)
		if err := j.await(ctx, st); err != nil {
			return err
		}
	}
	if !gated {
		if err := j.awaitAll(ctx, settled); err != nil {
			return err
		}
	}
	ready := slices.DeleteFunc(append(slices.Clone(settled), steps...), func(st *step) bool { return st.action == deployer.Delete })
	for _, st := range steps {
		if st.action == deployer.Delete {
			if err := j.destroy(ctx, st); err != nil {
				return err
			}
		}
	}
	if len(made) > 0 {
		if err := j.alone(ctx, ready); err != nil {
			return err
		}
	}
	if !j.paused {
		j.markHealthy(ctx, ready)
	}
	return nil
}

// apply sends one create, update, start or stop.
func (j *job) apply(ctx context.Context, st *step) error {
	st.touched = true
	c, id := j.t.c, ""
	if st.machine != nil {
		id = st.machine.ID
	}
	if st.power {
		var err error
		if j.paused {
			err = c.flaps.Stop(write(ctx), j.app, fly.StopMachineInput{ID: id}, j.leases.nonce(id))
		} else {
			_, err = c.flaps.Start(write(ctx), j.app, id, j.leases.nonce(id))
			if status(err) == http.StatusPreconditionFailed {
				err = nil // it is between two states, such as a crash and its restart; the wait for health starts it if it has to
			}
		}
		if err != nil && !uncertain(err) {
			return j.refused(err)
		}
		j.done(st.change, "%s is being %s", st.machine.resource(), map[bool]string{true: "stopped", false: "started"}[j.paused])
		return nil
	}

	writeID := uuid.NewV4().String()
	cfg := st.config
	setMeta(cfg, metaRelease, j.release)
	setMeta(cfg, metaWrite, writeID)
	setMeta(cfg, metaHealthy, record(j.healthy()))
	setMeta(cfg, metaRan, j.ran)
	started, set := map[string]string{}, map[string]string{}
	for _, k := range j.declared {
		started[k] = j.digests[k]
	}
	for _, m := range j.snap.ours {
		for k, digest := range recorded[map[string]string](m.Config, metaSet) {
			if j.digests[k] == digest {
				set[k] = digest
			}
		}
	}
	for k := range j.supplied {
		set[k] = j.digests[k]
	}
	setMeta(cfg, metaSecrets, record(started))
	setMeta(cfg, metaSet, record(set))

	in := map[string]any{"config": cfg}
	path := appPath(j.app, "machines")
	if st.action == deployer.Create {
		in["name"], in["region"], in["lease_ttl"] = st.name, j.t.cfg.Region, int(leaseTTL.Seconds())
	} else {
		path = appPath(j.app, "machines", id)
		in["current_version"] = st.machine.version()
		if !st.mustRun && !j.paused {
			// Fly starts a Machine that ran again by itself, so seeing it stopped is a moment of the update and not the end of it. One that was stopped stays so. The plan may be minutes old, and a job that ended since must not run again because of a deploy.
			state := st.machine.State
			if m, err := c.machine(ctx, j.app, id); err == nil {
				state = m.State
			}
			st.mustRun = slices.Contains([]string{"starting", "started"}, state)
		}
	}
	if j.version > 0 {
		in["min_secrets_version"] = j.version
	}
	if j.paused {
		in["skip_launch"] = true
	}
	j.say(st.change, "%s Machine/%s", map[deployer.Action]string{deployer.Create: "creating", deployer.Update: "updating"}[st.action], cmp.Or(st.name, id))
	got := new(machine)
	err := c.call(ctx, http.MethodPost, path, in, got, j.leases.nonce(id))
	if err != nil && uncertain(err) && ctx.Err() == nil {
		// The answer was lost, not necessarily the request. Sending a create again could make a second Machine.
		if found := j.find(ctx, writeID); found != nil {
			got, err = found, nil
		}
	}
	if err != nil {
		if st.action == deployer.Create {
			return j.createRefused(ctx, st, err)
		}
		return j.refused(fmt.Errorf("update %s: %w", st.machine.resource(), err))
	}
	if st.action == deployer.Create {
		if got.LeaseNonce == "" {
			if lease, err := c.flaps.FindLease(ctx, j.app, got.ID); err == nil && lease.Data != nil {
				got.LeaseNonce = lease.Data.Nonce
			}
		}
		if got.LeaseNonce != "" {
			j.leases.hold(ctx, c, j.app, got.ID, got.LeaseNonce)
		}
	}
	got.Config = cmpConfig(got.Config, cfg)
	st.machine = got
	j.done(st.change, "%s %s", map[deployer.Action]string{deployer.Create: "created", deployer.Update: "updated"}[st.action], got.resource())
	return nil
}

// cmpConfig returns the config Fly answered with, or the one we sent if it answered without.
func cmpConfig(got, sent map[string]any) map[string]any {
	if got == nil {
		return sent
	}
	return got
}

// find looks for the Machine that carries writeID. It asks a few times, because a request can still be running when its connection breaks.
func (j *job) find(ctx context.Context, writeID string) *machine {
	for range 4 {
		all, err := j.t.c.machines(ctx, j.app)
		if err == nil {
			if i := slices.IndexFunc(all, func(m *machine) bool { return m.meta(metaWrite) == writeID }); i >= 0 {
				return all[i]
			}
		}
		if sleep(ctx, time.Second) != nil {
			return nil
		}
	}
	return nil
}

// refused explains an update, start or stop Fly turned down.
func (j *job) refused(err error) error {
	switch s := status(err); {
	case flaps.IsCapacityError(err):
		return err
	// 409 is a version that is not current or someone else's lease; 412 is a Machine that changed during the request; 404 is one that is gone.
	case s == http.StatusConflict || s == http.StatusPreconditionFailed || s == http.StatusNotFound:
		return fmt.Errorf("%w: %w", deployer.ErrStale, err)
	case j.rollback && (s == http.StatusBadRequest || s == http.StatusUnprocessableEntity):
		return fmt.Errorf("%w: %w", deployer.ErrNoRelease, err)
	}
	return err
}

// createRefused tells a name someone else just took from any other refusal. Fly documents no status for it, so the Machines decide.
func (j *job) createRefused(ctx context.Context, st *step, err error) error {
	err = fmt.Errorf("create Machine/%s: %w", st.name, err)
	if uncertain(err) || flaps.IsCapacityError(err) {
		return err
	}
	all, listErr := j.t.c.machines(ctx, j.app)
	if listErr == nil && slices.ContainsFunc(all, func(m *machine) bool { return m.Name == st.name }) {
		return fmt.Errorf("%w: %w", deployer.ErrStale, err)
	}
	if j.rollback {
		return j.refused(err)
	}
	return err
}

// strangers lists Machines with our mark that neither the plan nor this apply knows.
func (j *job) strangers(ctx context.Context, known []*step) ([]*machine, error) {
	all, err := j.t.c.machines(ctx, j.app)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(m *machine) bool {
		same := func(o *machine) bool { return o.ID == m.ID }
		return m.meta(metaApp) != j.app || slices.ContainsFunc(j.snap.ours, same) ||
			slices.ContainsFunc(known, func(st *step) bool { return st.machine != nil && same(st.machine) })
	}), nil
}

func older(a, b *machine) bool {
	return cmp.Or(a.created().Compare(b.created()), cmp.Compare(a.ID, b.ID)) < 0
}

// yield settles two first deploys that both got as far as creating a Machine. There was no Machine to lease and Fly enforces unique names only as far as it can, so both may succeed. The older Machine wins, and the other deploy removes its own and stops.
func (j *job) yield(ctx context.Context, mine *step) error {
	others, err := j.strangers(ctx, []*step{mine})
	if err != nil {
		return err
	}
	for _, m := range others {
		if older(m, mine.machine) {
			err := fmt.Errorf("%w: another deploy created %s first", deployer.ErrStale, m.resource())
			if removeErr := j.remove(ctx, mine.machine); removeErr != nil {
				return errors.Join(err, removeErr)
			}
			j.emit(deployer.Event{Change: mine.change, Undone: true, Message: "undone: create " + mine.machine.resource()})
			return err
		}
	}
	return nil
}

// alone checks at the end that no other first deploy got through. It waits a little, because the other one may still be removing its Machines.
func (j *job) alone(ctx context.Context, ready []*step) error {
	for try := 0; ; try++ {
		others, err := j.strangers(ctx, ready)
		if err != nil || len(others) == 0 {
			return err
		}
		if try == 5 {
			return fmt.Errorf("%w: another deploy also created %s; plan again to remove it", deployer.ErrStale, names(others))
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

// destroy stops a Machine, so it can finish its work, and then deletes it.
func (j *job) destroy(ctx context.Context, st *step) error {
	id := st.machine.ID
	j.say(st.change, "stopping %s", st.machine.resource())
	if err := j.t.c.flaps.Stop(write(ctx), j.app, fly.StopMachineInput{ID: id}, j.leases.nonce(id)); status(err) == http.StatusConflict {
		return j.refused(err)
	}
	for range 15 {
		m, err := j.t.c.machine(ctx, j.app, id)
		if status(err) == http.StatusNotFound || err == nil && !slices.Contains([]string{"started", "stopping"}, m.State) {
			break
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	if err := j.remove(ctx, st.machine); err != nil {
		return err
	}
	j.done(st.change, "deleted %s", st.machine.resource())
	return nil
}

func (j *job) remove(ctx context.Context, m *machine) error {
	// The API documents force; fly-go sends a parameter named kill instead.
	err := j.t.c.call(ctx, http.MethodDelete, appPath(j.app, "machines", m.ID)+"?force=true", nil, nil, j.leases.nonce(m.ID))
	j.leases.forget(m.ID)
	if status(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return j.refused(fmt.Errorf("delete %s: %w", m.resource(), err))
	}
	return nil
}

// healthy lists the releases known to have worked, for the next config. A release that is healthy right now counts too, because the mark after its rollout may have been lost.
func (j *job) healthy() []string {
	var out []string
	for _, m := range j.snap.ours {
		out = append(out, recorded[[]string](m.Config, metaHealthy)...)
	}
	if len(j.snap.ours) > 0 && !slices.ContainsFunc(j.snap.ours, func(m *machine) bool {
		return !ready(m) || m.meta(metaRelease) != j.snap.ours[0].meta(metaRelease) || m.meta(metaRelease) == ""
	}) {
		out = append(out, j.snap.ours[0].meta(metaRelease))
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out[max(0, len(out)-maxHealthy):]
}

// markHealthy records that the release worked, on the Machines where it was seen to. It uses the metadata endpoint, which edits the current version without restarting the Machine. Losing the mark only makes the release's health unknown later, so a failure does not fail the deploy.
func (j *job) markHealthy(ctx context.Context, ready []*step) {
	for _, st := range ready {
		m := st.machine
		release := m.meta(metaRelease)
		known := recorded[[]string](m.Config, metaHealthy)
		if !st.ran || release == "" || contains(known, release) {
			continue
		}
		in := map[string]any{"machine_version": m.version(), "metadata": map[string]any{metaHealthy: record(append(known, release))}}
		if err := j.t.c.call(ctx, http.MethodPatch, appPath(j.app, "machines", m.ID, "metadata"), in, nil, j.leases.nonce(m.ID)); err != nil {
			j.say(-1, "could not record that the release is healthy: %v", err)
		}
	}
}
