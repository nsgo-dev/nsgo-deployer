package fly

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

// job is one deploy or rollback: what the plan found, and what applying it does.
type job struct {
	t        *Target
	app      string
	snap     *snapshot
	rollback bool
	destroys bool // the whole app goes, so any Machine that appeared since the plan matters
	changes  []deployer.Change
	warnings []string

	want     func(m *machine) (map[string]any, error) // the config a Machine should have; nil for a new one
	declared []string                                 // secrets the app needs
	supplied map[string]string                        // the ones we were given a value for
	env      []string                                 // names whose new values may be shown
	patched  []string
	sample   map[string]any // one rendered config, for warnings

	addresses []address
	secrets   int // index of the change that writes secrets, or -1
	drop      map[string]string
	dropped   int // index of the change that deletes secrets, or -1
	steps     []*step
	settled   []*step // Machines that already match
	paused    bool

	leases  leases
	version uint64 // secrets version of our own write
	digests map[string]string
	release string
	emit    func(deployer.Event)
}

type address struct {
	kind   flaps.IPAssignmentType
	change int
}

// step is what happens to one Machine.
type step struct {
	action  deployer.Action
	change  int
	machine *machine // nil when creating
	name    string
	config  map[string]any
	power   bool // only start or stop it; the config already matches
	same    bool // it runs this release already; at most it starts or stops, which is not a new release
	mustRun bool // start it if it is stopped after the change
	touched bool // this apply changed it
	ifNew   bool // update only if a supplied secret turns out to have a new digest
}

func (j *job) change(c deployer.Change) int {
	j.changes = append(j.changes, c)
	return len(j.changes) - 1
}

func (j *job) address(kind flaps.IPAssignmentType, label string) {
	if !slices.ContainsFunc(j.snap.ips, func(ip flaps.IPAssignment) bool {
		return ip.Type() == kind || kind == flaps.IPAssignmentTypeSharedV4 && ip.Type() == flaps.IPAssignmentTypeV4
	}) {
		j.addresses = append(j.addresses, address{kind, j.change(deployer.Change{Action: deployer.Create, Resource: "IPAddress/" + string(kind), Fields: []deployer.FieldChange{{Path: "type", New: label}}})})
	}
}

func contains(list []string, s string) bool { return slices.Contains(list, s) }

// build works out the changes to secrets and Machines.
func (j *job) build(ctx context.Context, replicas *int) error {
	s := j.snap
	keep, extra, err := j.choose(replicas)
	if err != nil {
		return err
	}
	missing := max(1, len(keep)) - len(keep)
	if !j.paused && replicas != nil {
		missing = *replicas - len(keep)
	} else if replicas == nil {
		// While moving to another region, the Machines still in the old one say how many there should be.
		moving := map[string]bool{}
		for _, m := range extra {
			if m.Region != j.t.cfg.Region {
				moving[m.Name] = true
			}
		}
		missing = max(missing, len(moving)-len(keep))
	}

	j.planSecrets()

	// New Machines come first: if the release is broken, that shows while the old Machines still serve.
	var from *machine
	if all := append(slices.Clone(keep), extra...); len(all) > 0 {
		from = all[0]
	}
	taken := map[string]bool{}
	for _, m := range append(slices.Clone(s.ours), s.foreign...) {
		taken[m.Name] = true
	}
	for n := 1; missing > 0; n++ {
		name := j.app + "-" + strconv.Itoa(n)
		if taken[name] {
			continue
		}
		missing--
		if err := j.planCreate(name, from); err != nil {
			return err
		}
	}
	for _, m := range keep {
		if err := j.planUpdate(ctx, m); err != nil {
			return err
		}
	}
	for _, m := range extra {
		if m.Config != nil && m.Config["mounts"] != nil && comparable(m.Config)["mounts"] != nil {
			j.warnings = append(j.warnings, fmt.Sprintf("the volume of %s stays when the Machine goes", m.resource()))
		}
		st := &step{action: deployer.Delete, machine: m, name: m.Name}
		st.change = j.change(deployer.Change{Action: deployer.Delete, Resource: m.resource()})
		j.steps = append(j.steps, st)
	}
	j.planDrop()
	j.warnUndeclared()
	running := 0
	for _, m := range keep {
		if m.State == "started" {
			running++
		}
	}
	updates := slices.ContainsFunc(j.steps, func(st *step) bool { return st.action == deployer.Update && !st.power })
	if len(keep) == 1 && running == 1 && updates && !j.paused && !slices.ContainsFunc(j.steps, func(st *step) bool { return st.action == deployer.Create }) {
		j.warnings = append(j.warnings, "one Machine: the app is down for a few seconds while it is updated")
	}
	return nil
}

var trailingNumber = regexp.MustCompile(`-(\d+)$`)

// choose splits our Machines into the ones to keep and the ones to remove.
func (j *job) choose(replicas *int) (keep, extra []*machine, err error) {
	ours := slices.Clone(j.snap.ours)
	number := func(m *machine) int {
		if g := trailingNumber.FindStringSubmatch(m.Name); g != nil {
			n, _ := strconv.Atoi(g[1])
			return n
		}
		return 0
	}
	slices.SortStableFunc(ours, func(a, b *machine) int {
		return cmp.Or(cmp.Compare(number(a), number(b)), cmp.Compare(a.Name, b.Name), a.created().Compare(b.created()), cmp.Compare(a.ID, b.ID))
	})
	j.paused = len(ours) > 0 && !slices.ContainsFunc(ours, func(m *machine) bool { return m.meta(metaPaused) == "" })
	if replicas != nil {
		j.paused = *replicas == 0
	}
	seen := map[string]bool{}
	for _, m := range ours {
		switch {
		case m.Config == nil:
			// Building an update from the incomplete copy Fly still has would drop settings.
			return nil, nil, fmt.Errorf("fly cannot reach the host of %s (%s), so its config is unknown; try again when it is back, or destroy that Machine", m.resource(), m.HostStatus)
		case seen[m.Name] && m.Name != "":
			// Two Machines with one name are left from two first deploys at once, or from a create whose answer was lost.
			extra = append(extra, m)
		case m.Region != j.t.cfg.Region:
			if comparable(m.Config)["mounts"] != nil {
				return nil, nil, fmt.Errorf("%s is in %s and has a volume, so it cannot move to %s", m.resource(), m.Region, j.t.cfg.Region)
			}
			extra = append(extra, m)
		default:
			keep = append(keep, m)
		}
		seen[m.Name] = true
	}
	if replicas != nil && !j.paused && len(keep) > *replicas {
		keep, extra = keep[:*replicas], append(keep[*replicas:], extra...)
	}
	return keep, extra, nil
}

// show says which new values may be shown. markDrift decides about the old ones.
func (j *job) show() func(string) bool { return visible(j.env, j.patched) }

// planSecrets adds the change that writes the supplied values. Fly never reveals a value, so whether one is new is known only after writing it.
func (j *job) planSecrets() {
	j.secrets, j.dropped = -1, -1
	live := j.snap.secrets
	j.drop = map[string]string{}
	owned := map[string][]string{}
	for _, m := range j.snap.ours {
		for k, digest := range recorded[map[string]string](m.Config, metaSet) {
			owned[k] = append(owned[k], digest)
		}
	}
	for k, digests := range owned {
		// Only a value we wrote ourselves is deleted. If someone replaced it since, it is theirs.
		if !contains(j.declared, k) && !j.rollback && live[k] != "" && contains(digests, live[k]) {
			j.drop[k] = live[k]
		}
	}
	if len(j.supplied) == 0 {
		return
	}
	c := deployer.Change{Action: deployer.Create, Resource: "Secrets/" + j.app}
	native := map[string]any{}
	for _, k := range sortedKeys(j.supplied) {
		f := deployer.FieldChange{Path: k, New: redact.Mask}
		if live[k] != "" {
			f.Old, c.Action = redact.Mask, deployer.Update
		}
		c.Fields = append(c.Fields, f)
		native[k] = redact.Mask
	}
	c.Native, _ = json.Marshal(map[string]any{"values": native})
	j.secrets = j.change(c)
	if len(j.snap.ours) > 0 {
		j.warnings = append(j.warnings, "Fly does not reveal secret values, so the ones given are always written; a Machine restarts only if Fly reports that a value is new")
	}
}

// planDrop adds the change that deletes secrets no longer declared. It comes last, so that a release that fails can still be rolled back.
func (j *job) planDrop() {
	if len(j.drop) == 0 {
		return
	}
	c := deployer.Change{Action: deployer.Delete, Resource: "Secrets/" + j.app}
	for _, k := range sortedKeys(j.drop) {
		c.Fields = append(c.Fields, deployer.FieldChange{Path: k, Old: redact.Mask})
	}
	j.dropped = j.change(c)
	j.warnings = append(j.warnings, "running Machines keep a deleted secret in their environment until they next restart: "+strings.Join(sortedKeys(j.drop), ", "))
}

func (j *job) warnUndeclared() {
	for _, k := range sortedKeys(j.snap.secrets) {
		if contains(j.declared, k) || j.drop[k] != "" {
			continue
		}
		if contains(j.env, k) {
			j.warnings = append(j.warnings, k+" is set in Env and is also a secret on Fly that this library does not manage; Fly decides which of the two the container sees")
		} else {
			j.warnings = append(j.warnings, "secret "+k+" is on Fly but not declared; it is left alone")
		}
	}
	extra := map[string]bool{}
	for _, m := range j.snap.ours {
		env, _ := m.Config["env"].(map[string]any)
		ours := recorded[[]string](m.Config, metaEnv)
		for k := range env {
			if !contains(ours, k) && !contains(j.env, k) && !contains(j.declared, k) && !contains(j.patched, "env/"+k) && !contains(recorded[[]string](m.Config, metaPatch), "env/"+k) {
				extra[k] = true
			}
		}
	}
	if len(extra) > 0 && !j.rollback {
		j.warnings = append(j.warnings, "env set outside this library is left alone: "+strings.Join(sortedKeys(extra), ", "))
	}
}

// finish turns the config of a deployed release into what this plan wants, running or stopped.
func (j *job) finish(cfg map[string]any) map[string]any {
	unpause(cfg)
	if j.paused {
		pause(cfg)
	}
	if j.sample == nil {
		j.sample = cfg
	}
	return cfg
}

func (j *job) planCreate(name string, from *machine) error {
	var template *machine
	if from != nil {
		// A new replica starts as a copy of an existing one, so settings made elsewhere are the same on all of them.
		if comparable(from.Config)["mounts"] != nil {
			return fmt.Errorf("%s has a volume, and this library does not create volumes for more replicas", from.resource())
		}
		cfg, err := clone(from.Config)
		if err != nil {
			return err
		}
		delete(cfg, "standbys")
		copied := *from
		copied.Config = cfg
		template = &copied
	}
	cfg, err := j.want(template)
	if err != nil {
		return err
	}
	st := &step{action: deployer.Create, name: name, config: j.finish(cfg), mustRun: true}
	fields, err := compare(nil, st.config, j.show())
	if err != nil {
		return err
	}
	fields = append([]deployer.FieldChange{{Path: "region", New: j.t.cfg.Region}, {Path: "state", New: j.state()}}, fields...)
	st.change = j.change(deployer.Change{Action: deployer.Create, Resource: "Machine/" + name, Fields: append(fields, j.secretFields(nil)...), Native: masked(st.config, j.show())})
	j.steps = append(j.steps, st)
	return nil
}

func (j *job) state() string {
	if j.paused {
		return "stopped"
	}
	return "started"
}

// secretFields lists the secrets whose value on Fly is not the one the Machine started with.
func (j *job) secretFields(m *machine) (out []deployer.FieldChange) {
	var had map[string]string
	if m != nil {
		had = recorded[map[string]string](m.Config, metaSecrets)
	}
	for _, k := range j.declared {
		live := j.snap.secrets[k]
		_, given := j.supplied[k]
		if had[k] == "" || had[k] != live {
			f := deployer.FieldChange{Path: "secrets." + k, New: redact.Mask, Drift: had[k] != "" && !given}
			if had[k] != "" {
				f.Old = redact.Mask
			}
			out = append(out, f)
		}
	}
	return out
}

func (j *job) planUpdate(ctx context.Context, m *machine) error {
	cfg, err := j.want(m)
	if err != nil {
		return err
	}
	cfg = j.finish(cfg)
	st := &step{action: deployer.Update, machine: m, name: m.Name, config: cfg}
	fields, err := compare(m.Config, cfg, j.show())
	if err != nil {
		return err
	}
	if len(fields) > 0 {
		if err := j.markDrift(ctx, m, cfg, fields); err != nil {
			return err
		}
	}
	fields = append(fields, j.secretFields(m)...)
	if st.same, err = j.sameRelease(m, cfg); err != nil {
		return err
	}
	stopped := slices.Contains([]string{"stopped", "suspended", "archived", "failed"}, m.State)
	wasPaused := m.meta(metaPaused) != ""
	st.mustRun = wasPaused || !mayStop(cfg)
	if j.paused != stopped && (j.paused || st.mustRun) {
		fields = append(fields, deployer.FieldChange{Path: "state", Old: m.State, New: j.state()})
		st.power = len(fields) == 1 && j.paused == wasPaused
	}
	switch {
	case len(fields) > 0:
	case j.paused != wasPaused:
		// Nothing differs but the record of why it is stopped or running.
		fields = append(fields, deployer.FieldChange{Path: "paused", Old: strconv.FormatBool(wasPaused), New: strconv.FormatBool(j.paused)})
	case len(j.supplied) > 0:
		st.ifNew = true
		for _, k := range sortedKeys(j.supplied) {
			fields = append(fields, deployer.FieldChange{Path: "secrets." + k, Old: redact.Mask, New: redact.Mask})
		}
	default:
		j.settled = append(j.settled, st)
		return nil
	}
	c := deployer.Change{Action: deployer.Update, Resource: m.resource(), Fields: fields}
	if !st.power {
		c.Native = masked(cfg, j.show())
	}
	st.change = j.change(c)
	j.steps = append(j.steps, st)
	return nil
}

// sameRelease reports whether cfg is what m already has, apart from being stopped by Replicas 0.
func (j *job) sameRelease(m *machine, cfg map[string]any) (bool, error) {
	was, err := clone(m.Config)
	if err != nil {
		return false, err
	}
	fields, err := compare(j.finish(was), cfg, j.show())
	return len(fields) == 0 && m.meta(metaApp) == j.app, err
}

// markDrift marks the fields someone changed after our last write, and hides the old values that may not have come from App.Env. A name in App.Env says nothing about the value it had before: that can be somebody else's, or from a MachinePatch.
func (j *job) markDrift(ctx context.Context, m *machine, after map[string]any, fields []deployer.FieldChange) error {
	moved, known, err := j.moved(ctx, m)
	if err != nil {
		return err
	}
	plain, err := compare(m.Config, after, func(string) bool { return true })
	if err != nil {
		return err
	}
	ours := visible(recorded[[]string](m.Config, metaEnv), recorded[[]string](m.Config, metaPatch))
	for i := range fields {
		f := &fields[i]
		f.Drift = slices.ContainsFunc(moved, func(o deployer.FieldChange) bool { return o.Path == f.Path })
		isEnv := strings.HasPrefix(f.Path, "env.")
		// These two hold free text, so they are shown only if the live value is certainly the one we wrote.
		free := isEnv || strings.HasSuffix(f.Path, ".path")
		if f.Old != "" && (!ours(f.Path) || free && (!known || f.Drift)) {
			f.Old = redact.Mask
		}
		// Numbers and booleans outside env are settings, and hiding them would garble every message with the same digits.
		if f.Old == redact.Mask && (isEnv || !json.Valid([]byte(plain[i].Old))) {
			j.t.hide(plain[i].Old)
		}
	}
	return nil
}

// moved returns what changed on the Machine since our last write. Fly keeps each version as it was submitted; known is false if it no longer has ours, or if we never wrote this Machine.
func (j *job) moved(ctx context.Context, m *machine) (fields []deployer.FieldChange, known bool, err error) {
	id := m.meta(metaWrite)
	if id == "" {
		return nil, false, nil
	}
	versions, err := j.t.c.versions(ctx, j.app, m.ID)
	if err != nil {
		return nil, false, err
	}
	// Others copy our metadata when they start from the live config, so the oldest version with this ID is the one we wrote.
	i := slices.IndexFunc(versions, func(v machineVersion) bool { return metaOf(v.Config, metaWrite) == id })
	if i < 0 {
		return nil, false, nil
	}
	fields, err = compare(versions[i].Config, m.Config, func(string) bool { return false })
	return fields, err == nil, err
}

func (j *job) plan() *deployer.Plan { return j.planWith(j.run) }

func (j *job) planWith(run func(context.Context) error) *deployer.Plan {
	for i := range j.changes {
		if n := j.changes[i].Native; n != nil {
			j.changes[i].Native = j.t.redactJSON(n)
		}
	}
	for i := range j.warnings {
		j.warnings[i] = j.t.redactor().String(j.warnings[i])
	}
	return deployer.NewPlan(j.changes, j.warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		j.emit = func(e deployer.Event) {
			e.Message = j.t.redactor().String(e.Message)
			emit(e)
		}
		return j.t.redactor().Error(run(ctx))
	})
}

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
	if err := j.writeSecrets(ctx); err != nil {
		return err
	}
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
			j.release = max(j.release, st.machine.meta(metaRelease))
		}
	}
	if j.release == "" {
		j.release = uuid.NewV7().String()
	}
	var made []*step
	for _, st := range steps {
		if st.action != deployer.Create {
			continue
		}
		if err := j.apply(ctx, st); err != nil {
			return err
		}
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

// yield settles two first deploys that both got as far as creating a Machine. There was no Machine to lease and Fly enforces unique names only as far as it can, so both may succeed. The older Machine wins, and the other deploy removes its own and stops.
func (j *job) yield(ctx context.Context, mine *step) error {
	others, err := j.strangers(ctx, []*step{mine})
	if err != nil {
		return err
	}
	for _, m := range others {
		if cmp.Or(m.created().Compare(mine.machine.created()), cmp.Compare(m.ID, mine.machine.ID)) < 0 {
			err := fmt.Errorf("%w: another deploy created %s first", deployer.ErrStale, m.resource())
			return errors.Join(err, j.remove(ctx, mine.machine))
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

// markHealthy records that the release worked. It uses the metadata endpoint, which edits the current version without restarting the Machine. Losing the mark only makes the release's health unknown later, so a failure does not fail the deploy.
func (j *job) markHealthy(ctx context.Context, ready []*step) {
	for _, st := range ready {
		m := st.machine
		release := m.meta(metaRelease)
		known := recorded[[]string](m.Config, metaHealthy)
		if release == "" || contains(known, release) {
			continue
		}
		in := map[string]any{"machine_version": m.version(), "metadata": map[string]any{metaHealthy: record(append(known, release))}}
		if err := j.t.c.call(ctx, http.MethodPatch, appPath(j.app, "machines", m.ID, "metadata"), in, nil, j.leases.nonce(m.ID)); err != nil {
			j.say(-1, "could not record that the release is healthy: %v", err)
		}
	}
}

const (
	// leaseTTL is how long a crashed deploy keeps others out.
	leaseTTL     = 30 * time.Second
	leaseRefresh = 10 * time.Second
	// maxLeaseWait covers Fly's default lease of 60 seconds.
	maxLeaseWait = 61 * time.Second
)

// leases holds the Machine leases of one apply and keeps them alive.
type leases struct {
	mu     sync.Mutex
	nonces map[string]string
	stop   context.CancelFunc
	idle   chan struct{}
}

func (l *leases) nonce(id string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nonces[id]
}

func (l *leases) forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.nonces, id)
}

func (l *leases) hold(ctx context.Context, c *client, app, id, nonce string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nonces == nil {
		l.nonces = map[string]string{}
		ctx, l.stop = context.WithCancel(ctx)
		l.idle = make(chan struct{})
		go l.refresh(ctx, c, app)
	}
	l.nonces[id] = nonce
}

func (l *leases) held() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.nonces)
}

func (l *leases) refresh(ctx context.Context, c *client, app string) {
	defer close(l.idle)
	for sleep(ctx, leaseRefresh) == nil {
		for id, nonce := range l.held() {
			lease, err := lease(ctx, c, app, id, nonce)
			if err != nil || lease.Data == nil {
				continue // the next round tries again; current_version still guards every update
			}
			l.mu.Lock()
			// A lease that ran out is replaced by a new one with another nonce.
			if _, still := l.nonces[id]; still {
				l.nonces[id] = lease.Data.Nonce
			}
			l.mu.Unlock()
		}
	}
}

// release gives the leases back, also after ctx was cancelled.
func (l *leases) release(ctx context.Context, c *client, app string) {
	if l.stop == nil {
		return
	}
	l.stop()
	<-l.idle
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for id, nonce := range l.held() {
		_ = c.flaps.ReleaseLease(write(ctx), app, id, nonce) // it runs out by itself otherwise
	}
}

// lease takes a lease, or extends the one nonce belongs to. fly-go's AcquireLease is not used because it keeps trying for a minute while someone else holds the lease.
func lease(ctx context.Context, c *client, app, id, nonce string) (*fly.MachineLease, error) {
	out := new(fly.MachineLease)
	return out, c.call(ctx, http.MethodPost, appPath(app, "machines", id, "lease"), map[string]any{"ttl": int(leaseTTL.Seconds()), "description": "deploy by nsgo-deployer"}, out, nonce)
}

func (j *job) lockAll(ctx context.Context) error {
	for _, m := range j.snap.ours {
		if err := j.lock(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// lock leases one planned Machine and checks that it is still the version the plan saw. A deploy that crashed leaves a lease nobody refreshes, so a held lease is waited out once.
func (j *job) lock(ctx context.Context, m *machine) error {
	c := j.t.c
	got, err := lease(ctx, c, j.app, m.ID, "")
	if status(err) == http.StatusConflict {
		held, findErr := c.flaps.FindLease(ctx, j.app, m.ID)
		if findErr != nil && status(findErr) != http.StatusNotFound {
			return findErr
		}
		if findErr == nil && held.Data != nil {
			until := time.Unix(held.Data.ExpiresAt+1, 0)
			if time.Until(until) > maxLeaseWait {
				return j.refused(err)
			}
			j.say(-1, "%s is leased by another deploy until %s; waiting", m.resource(), until.Format(time.TimeOnly))
			if err := sleep(ctx, time.Until(until)); err != nil {
				return err
			}
		}
		got, err = lease(ctx, c, j.app, m.ID, "")
	}
	if err != nil {
		return j.refused(fmt.Errorf("lease %s: %w", m.resource(), err))
	}
	if got.Data == nil {
		return fmt.Errorf("lease %s: Fly sent no lease", m.resource())
	}
	j.leases.hold(ctx, c, j.app, m.ID, got.Data.Nonce)
	if v := got.Data.Version; v != "" && v != m.version() {
		return fmt.Errorf("%w: %s was changed", deployer.ErrStale, m.resource())
	}
	return nil
}
