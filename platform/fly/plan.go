package fly

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/superfly/fly-go/flaps"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// Plan compares app with its Machines on Fly.
func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			t.hide(v)
		}
	}
	p, err := t.plan(ctx, app)
	return p, t.redactor().Error(err)
}

func (t *Target) plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if t.cfg.Public && app.Port == 0 {
		return nil, errors.New("a public app needs a port")
	}
	ref, err := name.ParseReference(app.Image)
	if err != nil {
		return nil, fmt.Errorf("image: %w", err)
	}
	s, err := t.look(ctx, app.Name)
	if err != nil {
		return nil, err
	}
	declared := sortedKeys(app.Secrets)
	warnings, err := t.claim(ctx, s, declared)
	if err != nil {
		return nil, err
	}
	if _, pinned := ref.(name.Digest); !pinned {
		warnings = append(warnings, fmt.Sprintf("image %s is a tag, which can move: Machines created later may run something else, and a moved tag is not seen as a change", app.Image))
	}
	j := &job{
		t: t, app: app.Name, snap: s, warnings: warnings,
		declared: declared, supplied: map[string]string{}, env: sortedKeys(app.RuntimeEnv()), patched: patchPaths(t.cfg.MachinePatch),
		// Without a command, render takes ours away. If every Machine has ours, there is none of somebody else's to hide, and the plan can show what goes.
		command: len(app.Command) > 0 || !slices.ContainsFunc(s.ours, func(m *machine) bool { return m.meta(metaCommand) == "" }),
		args:    app.ReleaseCommand,
		want: func(m *machine) (map[string]any, error) {
			if m == nil {
				return t.render(app, nil)
			}
			return t.render(app, m.Config)
		},
	}
	var missing []string
	for _, k := range declared {
		if v, ok := app.Secrets[k].Reveal(); ok {
			j.supplied[k] = v
		} else if s.secrets[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no value was given for %s and Fly has none", strings.Join(missing, ", "))
	}
	if !s.exists {
		j.change(deployer.Change{Action: deployer.Create, Resource: "App/" + app.Name, Fields: []deployer.FieldChange{{Path: "org", New: t.cfg.Org}}})
	}
	if t.cfg.Public {
		j.address(flaps.IPAssignmentTypeSharedV4, "shared IPv4 address")
		j.address(flaps.IPAssignmentTypeV6, "IPv6 address")
	} else if len(publicIPs(s.ips)) > 0 {
		j.warnings = append(j.warnings, "the app has public addresses, which stay; nothing answers on them while Public is off")
	}
	if err := j.build(ctx, app.Replicas); err != nil {
		return nil, err
	}
	if cfg := j.sample; cfg != nil {
		j.warnings = append(j.warnings, t.patchWarnings(app, cfg)...)
	}
	return j.plan(), nil
}

func publicIPs(ips []flaps.IPAssignment) (out []flaps.IPAssignment) {
	for _, ip := range ips {
		if !ip.Egress && !ip.IsFlycast() {
			out = append(out, ip)
		}
	}
	return out
}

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
	command  bool           // no wanted config has an init.cmd that is not from the app
	sample   map[string]any // one rendered config, for warnings

	args   []string       // the release command
	oneOff map[string]any // the config of the Machine that runs it
	once   int            // index of the change that runs it, or -1
	left   []leftover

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
	ran     string   // for metaRan: whether a release command ran for the release
	running *machine // the one of the release command, until dropCommand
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
	ran     bool // this version was seen to work: it became healthy, or ended its job without an error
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

	j.clearCommands()
	j.planSecrets()

	var from *machine
	if all := append(slices.Clone(keep), extra...); len(all) > 0 {
		from = all[0]
	}
	if err := j.planCommand(keep, from); err != nil {
		return err
	}
	// New Machines come first: if the release is broken, that shows while the old Machines still serve.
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
		lost, err := j.lost(ctx, m)
		if err != nil {
			return err
		}
		st.change = j.change(deployer.Change{Action: deployer.Delete, Resource: m.resource(), Fields: lost})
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

// lost lists the settings that go with a Machine that is deleted, unless this library made it: ours are all alike, but nobody has seen what someone else's had.
func (j *job) lost(ctx context.Context, m *machine) (out []deployer.FieldChange, err error) {
	if m.meta(metaApp) == j.app {
		return nil, nil
	}
	fields, err := compare(m.Config, j.sample, j.show())
	if err != nil {
		return nil, err
	}
	if err := j.markDrift(ctx, m, j.sample, fields); err != nil {
		return nil, err
	}
	out = append(out, deployer.FieldChange{Path: "region", Old: m.Region})
	for _, f := range fields {
		if f.Old != "" {
			f.New = ""
			out = append(out, f)
		}
	}
	return out, nil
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
func (j *job) show() func(string) bool { return visible(j.env, j.patched, j.command) }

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
	ours := visible(recorded[[]string](m.Config, metaEnv), recorded[[]string](m.Config, metaPatch), m.meta(metaCommand) != "")
	for i := range fields {
		f := &fields[i]
		f.Drift = slices.ContainsFunc(moved, func(o deployer.FieldChange) bool { return o.Path == f.Path })
		isEnv := strings.HasPrefix(f.Path, "env.")
		// These hold free text, so they are shown only if the live value is certainly the one we wrote.
		free := isEnv || strings.HasSuffix(f.Path, ".path") || strings.HasPrefix(f.Path, commandPath)
		if f.Old != "" && (!ours(f.Path) || free && (!known || f.Drift)) {
			f.Old = redact.Mask
		}
		// Numbers and booleans outside env are settings, and hiding them would garble every message with the same digits. So would the words of a command, such as start, and nothing repeats a command but the app itself.
		isCommand := strings.HasPrefix(f.Path, commandPath) || strings.HasPrefix(f.Path, "init.exec[")
		if f.Old == redact.Mask && !isCommand && (isEnv || !json.Valid([]byte(plain[i].Old))) {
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
		for k, f := range j.changes[i].Fields {
			if strings.HasPrefix(f.Path, commandPath) {
				// A value given as a secret may have been written into the command as well.
				j.changes[i].Fields[k].Old, j.changes[i].Fields[k].New = j.t.redactor().String(f.Old), j.t.redactor().String(f.New)
			}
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
