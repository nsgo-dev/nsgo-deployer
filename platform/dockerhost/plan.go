package dockerhost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// Plan implements deployer.Target. It asks the registry what a tag points to, so a tag that has moved is a change. The health path cannot have a query, because kamal-proxy does not send one.
func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if _, err := reference.ParseDockerRef(app.Image); err != nil {
		return nil, fmt.Errorf("image %q: %w", app.Image, err)
	}
	if strings.ContainsAny(app.HealthPath, "?#") {
		// The proxy takes all of it as the path and asks for /health%3Fready=1.
		return nil, fmt.Errorf("health path %q: kamal-proxy cannot send a query, so use a path without one", app.HealthPath)
	}
	return t.withLive(ctx, app, func(ctx context.Context, h *host, l *live) (*deployer.Plan, error) {
		return t.plan(ctx, h, l, app, nil)
	})
}

// PlanRollback implements deployer.Target. The image, command, variables, port and health path come from the release; domains and limits come from today's Config, and secrets keep today's values. It makes a new release with a new ID.
func (t *Target) PlanRollback(ctx context.Context, name, id string) (*deployer.Plan, error) {
	if err := deployer.ValidateName(name); err != nil {
		return nil, err
	}
	return t.withLive(ctx, deployer.App{Name: name}, func(ctx context.Context, h *host, l *live) (*deployer.Plan, error) {
		return t.planRollback(ctx, h, l, name, id)
	})
}

// PlanDestroy implements deployer.Target. Destroying the last app also removes the proxy with its certificates.
func (t *Target) PlanDestroy(ctx context.Context, name string) (*deployer.Plan, error) {
	if err := deployer.ValidateName(name); err != nil {
		return nil, err
	}
	return t.withLive(ctx, deployer.App{Name: name}, func(ctx context.Context, h *host, l *live) (*deployer.Plan, error) { return t.planDestroy(ctx, h, l) })
}

// builder collects changes together with the steps that make them, in the order they run.
type builder struct {
	t        *Target
	h        *host // open only while planning
	l        *live
	changes  []deployer.Change
	warnings []string
	steps    []step
	lost     []deployer.FieldChange // settings of the foreign container that its replacement will not have
}

type step struct {
	change int    // index into changes, or -1
	doing  string // for an error message, after "while"
	do     func(context.Context, *run) error
}

func (b *builder) change(c deployer.Change, do func(context.Context, *run) error) {
	for i := range c.Fields {
		c.Fields[i].Old, c.Fields[i].New = b.h.red.String(c.Fields[i].Old), b.h.red.String(c.Fields[i].New)
	}
	b.changes = append(b.changes, c)
	doing := map[deployer.Action]string{deployer.Create: "creating ", deployer.Update: "updating ", deployer.Delete: "deleting "}[c.Action] + c.Resource
	b.steps = append(b.steps, step{len(b.changes) - 1, doing, do})
}

// step adds work that needs no mention of its own. The plan is still empty if there is nothing else, so it must not be needed then.
func (b *builder) step(doing string, do func(context.Context, *run) error) {
	b.steps = append(b.steps, step{-1, doing, do})
}

func (b *builder) warn(format string, args ...any) {
	b.warnings = append(b.warnings, b.h.red.String(fmt.Sprintf(format, args...)))
}

func (b *builder) plan() *deployer.Plan { return deployer.NewPlan(b.changes, b.warnings, b.apply) }

func newID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return now.UTC().Format("20060102-150405-") + hex.EncodeToString(b[:])
}

// plan compares app with the live state. pin is the earlier release a rollback brings back, or nil.
func (t *Target) plan(ctx context.Context, h *host, l *live, app deployer.App, pin *release) (*deployer.Plan, error) {
	b := &builder{t: t, h: h, l: l}
	cur := l.current()
	if l.foreign != nil {
		if err := t.adoptable(l.foreign, app.Name); err != nil {
			return nil, err
		}
		if err := b.adopt(ctx); err != nil {
			return nil, err
		}
	}

	// What runs now: old is what we wrote down, env is what the container really has.
	var (
		old  release
		info *container.InspectResponse
		env  = map[string]string{}
	)
	if len(cur) > 0 {
		old, info = cur[0].rel, &cur[0].info
	} else if l.foreign != nil {
		info = l.foreign
	}
	if info != nil {
		var err error
		if env, err = h.environment(ctx, *info, old.names()); err != nil {
			return nil, err
		}
	}
	for k, v := range env {
		if ours, declared := old.Env[k]; !declared || ours != v {
			h.hide(v) // nobody told us it is harmless
		}
	}

	want := release{Image: app.Image, Env: app.RuntimeEnv(), Command: slices.Clone(app.Command), Port: app.Port, HealthPath: app.HealthPath, Secrets: slices.Sorted(maps.Keys(app.Secrets)), MemoryMB: t.cfg.MemoryMB, CPUs: cpus(nanoCPUs(t.cfg.CPUs))}
	values := maps.Clone(want.Env)
	for _, k := range want.Secrets {
		v, given := app.Secrets[k].Reveal()
		if !given {
			var found bool
			if v, found = env[k]; !found {
				return nil, fmt.Errorf("secret %s has no value, and the server has none to keep", k)
			}
			h.hide(v)
		}
		values[k] = v
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		_, isSet := values[k]
		_, wasEnv := old.Env[k]
		if !isSet && !wasEnv && !slices.Contains(old.Secrets, k) {
			want.Kept = append(want.Kept, k)
			values[k] = env[k]
			b.warn("%s is set on the container but was never declared; it is kept", k)
		}
	}
	if pin != nil {
		want.Digest, want.ImageID = pin.Digest, pin.ImageID
		if ok, err := h.hasImage(ctx, pin.ImageID); err != nil {
			return nil, err
		} else if !ok {
			if pin.Digest == "" {
				return nil, fmt.Errorf("%w: its image is no longer on the server and did not come from a registry", deployer.ErrNoRelease)
			}
			b.warn("the image of this release is no longer on the server and will be pulled again")
		}
	} else if err := b.resolve(ctx, old, &want); err != nil {
		return nil, err
	}

	fields, err := compare(old, info, env, want, values)
	if err != nil {
		return nil, err
	}
	count := 1
	if len(cur) > 0 {
		count = l.wanted()
	}
	if app.Replicas != nil {
		count = *app.Replicas
	}
	if want.Port != 0 {
		if app.HealthPath == "" {
			b.warn("no health path is set, so GET / must answer 200 to 299")
		}
		if len(t.cfg.Domains) == 0 {
			b.warn("no domain is set, so the app answers every host name no other app has, over plain HTTP")
		}
	}
	b.clearCommands(false)
	if !l.network {
		b.change(deployer.Change{Action: deployer.Create, Resource: "Network/" + networkName}, func(ctx context.Context, r *run) error { return r.h.ensureNetwork(ctx) })
	}
	if want.Port != 0 && count > 0 {
		if err := t.routeFree(l); err != nil {
			return nil, err
		}
		if l.proxy != proxyRunning {
			if err := h.portConflict(ctx, l); err != nil {
				return nil, err
			}
			b.proxy()
		}
	}
	if l.proxy != proxyAbsent && l.proxyImage != proxyImage {
		b.warn("the proxy runs %s and this library was made for %s; it is left alone, because replacing it interrupts every app on the server", l.proxyImage, proxyImage)
	}
	if len(cur) == 0 || len(fields) > 0 {
		if err := b.newRelease(ctx, want, values, count, fields, app.ReleaseCommand); err != nil {
			return nil, err
		}
	} else if err := b.sameRelease(ctx, count); err != nil {
		return nil, err
	}
	return b.plan(), nil
}

// newRelease starts containers for want next to the old ones.
func (b *builder) newRelease(ctx context.Context, want release, values map[string]string, count int, fields []deployer.FieldChange, command []string) error {
	want.RanCommand = len(command) > 0
	want.Time = time.Now().UTC().Truncate(time.Second)
	want.ID = newID(want.Time)
	history := b.l.releases()
	for i := range history {
		// A name that became a secret since must not live on in plain text.
		history[i].Env = maps.Clone(history[i].Env)
		for _, k := range want.Secrets {
			delete(history[i].Env, k)
		}
	}
	past := history
	history = history[:min(maxHistory, len(history))]

	b.step("looking for the image", func(ctx context.Context, r *run) error { return r.fetch(ctx, &want) })
	if len(command) > 0 {
		b.command(command, &want, values)
	}
	rev, policy := b.l.nextRevision(), policyTrial
	if count == 0 {
		policy = policyStopped // it still has to exist, because it holds the secrets
	}
	var final []string
	for i := 1; i <= max(count, 1); i++ {
		name := containerName(b.l.app, rev, i)
		b.create(name, rev, &want, history, values, policy, fields)
		fields = nil // once is enough
		if count > 0 {
			final = append(final, name)
		}
	}
	b.finish(final, &want, rev, b.l.replicas, nil)
	return b.images(ctx, append(past[len(history):], b.l.leftovers()...), append(slices.Clone(history), want))
}

// sameRelease brings the number of containers, their state and the route in order.
func (b *builder) sameRelease(ctx context.Context, count int) error {
	var (
		cur      = b.l.current()
		rel      = cur[0].rel
		used     = map[int]bool{}
		final    []string
		obsolete []replica
		park     *replica
	)
	for _, r := range b.l.replicas {
		if r.rev != b.l.cur {
			obsolete = append(obsolete, r) // left behind by a deploy that failed or broke off
		}
	}
	for i, r := range cur {
		used[r.index] = true
		switch {
		case i >= max(count, 1):
			obsolete = append(obsolete, r)
		case count == 0:
			if r.wanted() || r.up() {
				park = &r
			}
		default:
			final = append(final, r.name)
			if !r.wanted() || !r.up() {
				b.start(r)
			} else if r.policy == policyTrial {
				b.change(deployer.Change{Action: deployer.Update, Resource: "Container/" + r.name, Fields: []deployer.FieldChange{{Path: "restartPolicy", Old: string(r.policy), New: string(policyRunning)}}}, func(ctx context.Context, run *run) error {
					return run.h.setPolicy(ctx, r.id, policyRunning)
				})
			}
		}
	}
	for i := 1; len(final) < count; i++ {
		if !used[i] {
			name := containerName(b.l.app, b.l.cur, i)
			b.create(name, b.l.cur, &rel, cur[0].history, cur[0].values(), policyTrial, nil)
			final = append(final, name)
		}
	}
	// The proxy may have been switched to a later release whose containers are gone. The route has to keep up with that revision, or the proxy would refuse this one as too old for ever.
	b.finish(final, &rel, max(b.l.cur, b.l.fence), obsolete, park)
	return b.images(ctx, b.l.leftovers(), b.l.releases())
}

// finish adds what follows once the containers exist: wait until they are healthy, move the traffic, and only then stop and remove what is no longer needed.
//
// rev is the revision the proxy is switched to.
func (b *builder) finish(final []string, rel *release, rev int, obsolete []replica, park *replica) {
	touched := len(b.steps) > 0
	if len(final) > 0 {
		b.step("waiting for the containers", func(ctx context.Context, r *run) error { return r.wait(ctx, final, *rel, touched) })
	}
	b.route(final, rel, rev)
	if touched && len(final) > 0 {
		b.step("marking the release as current", func(ctx context.Context, r *run) error { return r.promote(ctx) })
	}
	if park != nil {
		b.change(deployer.Change{Action: deployer.Update, Resource: "Container/" + park.name, Fields: []deployer.FieldChange{{Path: "state", Old: string(park.info.State.Status), New: "stopped"}}}, func(ctx context.Context, r *run) error { return r.h.park(ctx, park.id) })
	}
	b.remove(obsolete)
	if f := b.l.foreign; f != nil {
		b.change(deployer.Change{Action: deployer.Delete, Resource: "Container/" + b.l.app, Fields: b.lost}, func(ctx context.Context, r *run) error { return r.h.remove(ctx, f.ID) })
	}
}

func (b *builder) remove(replicas []replica) {
	if len(replicas) > 1 {
		// Removing stops too, but one by one, and a program that ignores SIGTERM takes ten seconds each.
		b.step("stopping old containers", func(ctx context.Context, r *run) error { return r.h.stopAll(ctx, replicas) })
	}
	for _, o := range replicas {
		b.change(deployer.Change{Action: deployer.Delete, Resource: "Container/" + o.name}, func(ctx context.Context, r *run) error { return r.h.remove(ctx, o.id) })
	}
}

// images removes the images of old releases that can no longer be rolled back to, or that never became current. Without this every deploy would leave one on the disk for good. We pull by digest, so an image with a tag came to the server in another way and stays, and so does one that somebody else uses. When the last two apps that use an image go at the same moment, each still sees the other and the image stays; docker image prune removes it.
func (b *builder) images(ctx context.Context, old, inUse []release) error {
	seen := maps.Clone(b.l.imagesInUse)
	for _, rel := range inUse {
		seen[rel.ImageID] = true
	}
	for _, rel := range old {
		// An image that is still to be pulled has no ID yet, only a digest.
		if seen[rel.ImageID] || slices.ContainsFunc(inUse, func(u release) bool { return u.imageKey() == rel.imageKey() }) {
			continue
		}
		seen[rel.ImageID] = true
		if ok, err := b.h.disposable(ctx, rel.ImageID); err != nil {
			return err
		} else if ok {
			b.change(deployer.Change{Action: deployer.Delete, Resource: "Image/" + rel.Image}, func(ctx context.Context, r *run) error { return r.h.removeImage(ctx, rel.ImageID) })
		}
	}
	return nil
}

// route adds the change that sends traffic to final, or removes the route when there is nothing to send it to.
func (b *builder) route(final []string, rel *release, rev int) {
	l := b.l
	have, exists := l.routes[l.app]
	if rel.Port == 0 || len(final) == 0 {
		if exists {
			b.change(deployer.Change{Action: deployer.Delete, Resource: "Route/" + l.app}, func(ctx context.Context, r *run) error {
				return r.h.switchTo(ctx, l.app, rev, []string{"remove", l.app})
			})
		}
		return
	}
	c := deployer.Change{Action: deployer.Create, Resource: "Route/" + l.app}
	var before any
	if exists {
		c.Action = deployer.Update
		// Show names, because the proxy only knows short IDs.
		names := make([]string, len(have.Targets))
		for i, to := range have.Targets {
			names[i] = to
			for _, r := range l.replicas {
				if to == target(r.id, rel.Port) {
					names[i] = r.name
				}
			}
		}
		before = route{Hosts: slices.Sorted(slices.Values(have.Hosts)), TLS: have.TLS, Targets: slices.Sorted(slices.Values(names))}
	}
	c.Fields, _ = diff.Fields(before, b.t.wantRoute(final), func(string) bool { return true })
	if len(c.Fields) > 0 {
		b.change(c, func(ctx context.Context, r *run) error { return r.switchTo(ctx, rev, final, *rel) })
	}
}

// masked returns the variables of a release as they may be shown.
func (b *builder) masked(rel release, values map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range values {
		out[k] = redact.Mask
		if _, plain := rel.Env[k]; plain {
			out[k] = b.h.red.String(v)
		}
	}
	return out
}

// create adds a new container. rel is completed by the step that fetches the image, so it is read again when this step runs.
func (b *builder) create(name string, rev int, rel *release, history []release, values map[string]string, policy container.RestartPolicyMode, fields []deployer.FieldChange) {
	spec := containerSpec(b.l.app, name, rev, *rel, history, b.masked(*rel, values), policy)
	spec.Config.Image = rel.Image
	delete(spec.Config.Labels, labelRelease) // these repeat the variables
	delete(spec.Config.Labels, labelHistory)
	spec.Config.Cmd = slices.Clone(spec.Config.Cmd)
	for i, arg := range spec.Config.Cmd {
		spec.Config.Cmd[i] = b.h.red.String(arg)
	}
	b.change(deployer.Change{Action: deployer.Create, Resource: "Container/" + name, Fields: fields, Native: native(spec)}, func(ctx context.Context, r *run) error {
		return r.create(ctx, containerSpec(b.l.app, name, rev, *rel, history, values, policy))
	})
}

// start brings back a container that is not running. If nobody stopped it through us, that is drift.
func (b *builder) start(r replica) {
	b.change(deployer.Change{Action: deployer.Update, Resource: "Container/" + r.name, Fields: []deployer.FieldChange{{Path: "state", Old: string(r.info.State.Status), New: "running", Drift: r.wanted()}}}, func(ctx context.Context, run *run) error {
		return run.start(ctx, r)
	})
}

func (b *builder) proxy() {
	action := deployer.Create
	if b.l.proxy == proxyStopped {
		action = deployer.Update
	}
	b.change(deployer.Change{Action: action, Resource: "Proxy/" + proxyName, Native: native(proxySpec())}, func(ctx context.Context, r *run) error {
		return b.t.ensureProxy(ctx, r.h, r.say, r.alive)
	})
}

// native is the request body Docker gets.
func native(spec client.ContainerCreateOptions) json.RawMessage {
	out, _ := json.Marshal(struct {
		Name       string
		Config     *container.Config
		HostConfig *container.HostConfig
	}{spec.Name, spec.Config, spec.HostConfig})
	return out
}

// routeFree reports an error if another app already serves one of our domains.
func (t *Target) routeFree(l *live) error {
	for _, d := range t.wantRoute(nil).Hosts {
		for _, app := range slices.Sorted(maps.Keys(l.routes)) {
			if app != l.app && slices.Contains(l.routes[app].Hosts, d) {
				if d == "*" {
					return fmt.Errorf("app %q on this server already answers every host name; set a domain for %q", app, l.app)
				}
				return fmt.Errorf("app %q on this server already serves %s", app, d)
			}
		}
	}
	return nil
}

// document returns the JSON-native map of the fields that distinguish one release from another, avoiding a JSON marshal/unmarshal round trip in diff.Fields.
func (r release) document(env map[string]string) map[string]any {
	doc := make(map[string]any, 8)
	doc["image"] = r.Image
	if k := r.imageKey(); k != "" {
		doc["digest"] = k
	}
	if len(r.Command) > 0 {
		cmd := make([]any, len(r.Command))
		for i, c := range r.Command {
			cmd[i] = c
		}
		doc["command"] = cmd
	}
	if r.Port != 0 {
		doc["port"] = r.Port
	}
	if r.HealthPath != "" {
		doc["healthPath"] = r.HealthPath
	}
	if r.MemoryMB != 0 {
		doc["memoryMB"] = r.MemoryMB
	}
	if r.CPUs != 0 {
		doc["cpus"] = r.CPUs
	}
	if len(env) > 0 {
		m := make(map[string]any, len(env))
		for k, v := range env {
			m[k] = v
		}
		doc["env"] = m
	}
	return doc
}

// compare returns the fields in which want differs from what runs now. info is nil if nothing does. Values are shown only for variables that are declared in Env now, and only if the old value is one we wrote from Env ourselves: somebody else may have put a password there.
func compare(old release, info *container.InspectResponse, env map[string]string, want release, values map[string]string) ([]deployer.FieldChange, error) {
	show := func(path string) bool {
		k, isEnv := strings.CutPrefix(path, "env.")
		_, plain := want.Env[k]
		ours, wasPlain := old.Env[k]
		v, had := env[k]
		return !isEnv || plain && (!had || wasPlain && ours == v)
	}
	if info == nil {
		return diff.Fields(nil, want.document(values), show)
	}
	live := old
	if old.ID == "" {
		live.Image = info.Config.Image // a container of someone else
	}
	live.MemoryMB, live.CPUs = int(info.HostConfig.Memory>>20), cpus(info.HostConfig.NanoCPUs)
	liveDoc := live.document(env)
	fields, err := diff.Fields(liveDoc, want.document(values), show)
	if err != nil {
		return nil, err
	}
	// A variable that becomes a secret or the other way round is a change even with the same value: the record has to say so, and a secret must leave it.
	var kindChanged []string
	for k, wv := range values {
		if v, had := env[k]; had && v == wv && old.kind(k) != want.kind(k) {
			kindChanged = append(kindChanged, k)
		}
	}
	if len(kindChanged) > 0 {
		slices.Sort(kindChanged)
		for _, k := range kindChanged {
			v := env[k]
			f := deployer.FieldChange{Path: "env." + k, Old: redact.Mask, New: redact.Mask}
			if show(f.Path) {
				f.Old, f.New = v, v
			}
			fields = append(fields, f)
		}
	}
	if old.ID == "" {
		return fields, nil
	}
	// Fast check: drift can only exist if memory/CPU changed on the container or a recorded env var differs from live env.
	hasDrift := live.MemoryMB != old.MemoryMB || live.CPUs != old.CPUs
	if !hasDrift {
		for k, ov := range old.Env {
			if lv, ok := env[k]; !ok || lv != ov {
				hasDrift = true
				break
			}
		}
	}
	if !hasDrift {
		return fields, nil
	}
	recorded := maps.Clone(env)
	maps.Copy(recorded, old.Env)
	drift, err := diff.Fields(old.document(recorded), liveDoc, show)
	if len(drift) > 0 {
		driftPaths := make(map[string]struct{}, len(drift))
		for _, d := range drift {
			driftPaths[d.Path] = struct{}{}
		}
		for i, f := range fields {
			_, fields[i].Drift = driftPaths[f.Path]
		}
	}
	return fields, err
}

// resolve finds out which image want.Image is. The daemon asks the registry, so nothing is pulled.
func (b *builder) resolve(ctx context.Context, old release, want *release) error {
	named, err := reference.ParseDockerRef(want.Image)
	if err != nil {
		return err
	}
	same := old.Image == want.Image
	if d, ok := named.(reference.Digested); ok {
		want.Digest = d.Digest().String()
		if same {
			return nil
		}
	} else {
		b.warn("%s is a tag, and a tag can move; use a digest to always get the same image", want.Image)
	}
	auth, err := b.t.registryAuth(named)
	if err != nil {
		return err
	}
	res, err := b.h.docker.DistributionInspect(ctx, named.String(), client.DistributionInspectOptions{EncodedRegistryAuth: auth})
	if err == nil {
		want.Digest = res.Descriptor.Digest.String()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !same || old.Digest == "" {
		// An image without a digest did not come from a registry, so it was built or loaded on the server, and may have been again since.
		img, localErr := b.h.docker.ImageInspect(ctx, named.String())
		switch {
		case localErr == nil:
			want.ImageID = img.ID
			b.warn("%s cannot be pulled, so the copy already on the server is used: %v", want.Image, err)
			return nil
		case !same:
			return fmt.Errorf("the server cannot pull %s: %w", want.Image, err)
		case !errdefs.IsNotFound(localErr):
			return localErr
		}
	}
	b.warn("the registry could not say whether %s has moved, so the running image is kept: %v", want.Image, err)
	want.Digest, want.ImageID = old.Digest, old.ImageID
	return nil
}

const dockerHub = "docker.io"

// registryName gives every spelling of a registry the same name. Docker Hub has several, and the project package accepts them all.
func registryName(server string) string {
	switch server = strings.ToLower(server); server {
	case "", "index.docker.io", "registry-1.docker.io":
		return dockerHub
	}
	return server
}

// registryAuth returns the login for the registry of an image, and nothing for any other registry.
func (t *Target) registryAuth(named reference.Named) (string, error) {
	r, server := t.cfg.Registry, reference.Domain(named)
	if r == nil || registryName(server) != registryName(r.Server) {
		return "", nil
	}
	password, ok := r.Password.Reveal()
	if !ok {
		return "", nil
	}
	auth := registry.AuthConfig{Username: r.Username, Password: password}
	if registryName(server) != dockerHub {
		auth.ServerAddress = server
	}
	return authconfig.Encode(auth)
}

// logConfig limits what logs may take. Docker's default never deletes a line and fills the disk, and other drivers may not be readable.
func logConfig() container.LogConfig {
	return container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}
}

func containerSpec(app, name string, rev int, rel release, history []release, env map[string]string, policy container.RestartPolicyMode) client.ContainerCreateOptions {
	relJSON, _ := json.Marshal(rel) // plain data, cannot fail
	historyJSON, _ := json.Marshal(history)
	restart := container.RestartPolicy{Name: policy}
	if policy == policyTrial {
		restart.MaximumRetryCount = trialRestarts
	}
	return client.ContainerCreateOptions{
		Name: name,
		// Docker takes the ENTRYPOINT from the image as long as none is given here, and the CMD too if that is empty.
		Config: &container.Config{Image: rel.ImageID, Cmd: rel.Command, Env: envList(env), Labels: map[string]string{labelApp: app, labelRevision: strconv.Itoa(rev), labelRelease: string(relJSON), labelHistory: string(historyJSON)}},
		HostConfig: &container.HostConfig{
			NetworkMode:   networkName,
			RestartPolicy: restart,
			LogConfig:     logConfig(),
			Resources:     container.Resources{Memory: int64(rel.MemoryMB) << 20, NanoCPUs: nanoCPUs(rel.CPUs)},
		},
	}
}

// Docker counts CPUs in units of 1e-9. We round to thousandths, so a value survives the way there and back.
func nanoCPUs(n float64) int64 { return int64(n*1e3+0.5) * 1e6 }

func cpus(n int64) float64 { return float64(n/1e6) / 1e3 }

// planRollback plans the app as it was in release id, with today's secrets.
func (t *Target) planRollback(ctx context.Context, h *host, l *live, name, id string) (*deployer.Plan, error) {
	rels := l.releases()
	i := slices.IndexFunc(rels, func(r release) bool { return r.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("%w: %s is not among the last releases of %s on this server", deployer.ErrNoRelease, id, name)
	}
	rel, cur := rels[i], rels[0]
	app := deployer.App{Name: name, Image: rel.Image, Env: maps.Clone(rel.Env), Secrets: map[string]deployer.Secret{}, Command: rel.Command, Port: rel.Port, HealthPath: rel.HealthPath}
	for _, k := range cur.Secrets {
		app.Secrets[k] = deployer.Secret{}
		delete(app.Env, k)
	}
	p, err := t.plan(ctx, h, l, app, &rel)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(rels[:i], func(r release) bool { return r.RanCommand }) {
		p.Warnings = append(p.Warnings, oneoff.Stays)
	}
	for _, k := range rel.Secrets {
		if !slices.Contains(cur.Secrets, k) {
			p.Warnings = append(p.Warnings, fmt.Sprintf("the release used secret %s, which is no longer set; it starts without it", k))
		}
	}
	return p, nil
}

// planDestroy plans the removal of everything we created for the app, and of the shared proxy if no other app is left.
func (t *Target) planDestroy(ctx context.Context, h *host, l *live) (*deployer.Plan, error) {
	b := &builder{t: t, h: h, l: l}
	_, routed := l.routes[l.app]
	if l.others && (routed || l.fence > 0) {
		b.change(deployer.Change{Action: deployer.Delete, Resource: "Route/" + l.app}, func(ctx context.Context, r *run) error { return r.h.forget(ctx, l.app) })
	}
	b.remove(l.replicas)
	b.clearCommands(true)
	rels := l.leftovers()
	for _, r := range l.replicas {
		rels = append(append(rels, r.rel), r.history...)
	}
	if err := b.images(ctx, rels, nil); err != nil {
		return nil, err
	}
	if l.others {
		return b.plan(), nil
	}
	volume, err := h.hasVolume(ctx)
	if err != nil {
		return nil, err
	}
	if l.proxy != proxyAbsent || volume {
		b.change(deployer.Change{Action: deployer.Delete, Resource: "Proxy/" + proxyName}, func(ctx context.Context, r *run) error { return r.h.removeProxy(ctx) })
	}
	if l.network {
		b.change(deployer.Change{Action: deployer.Delete, Resource: "Network/" + networkName}, func(ctx context.Context, r *run) error { return r.h.removeNetwork(ctx, r.say) })
	}
	return b.plan(), nil
}
