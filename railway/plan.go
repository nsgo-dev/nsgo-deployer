package railway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// work is what Apply does. The parts that are left empty are skipped.
type work struct {
	c    client
	env  string
	app  string
	id   string // service ID; empty until the service exists
	etag string // of the environment the plan was made from

	owner      string   // who owned the service then
	references []string // variables Railway fills in from others

	changes  []deployer.Change
	warnings []string

	// The change set.
	set        *changeSet
	setIndex   int
	title      string
	rec        record
	newProject bool // the service is new to the whole project

	// The generated domain.
	port        int
	domain      *serviceDomain // the one to update; nil creates one
	domainIndex int

	redeployIndex int

	// Which deployment to wait for: any newer than previous if expect is set, otherwise the newest.
	expect   bool
	previous string

	// When it counts as healthy.
	replicas  int
	regions   []string // of the service's configuration
	unchecked bool     // no health check, so staying up is the only sign
	limit     int      // for the deployment to come up, in client.unit
}

// notPlanned is the index of a step the plan does not have.
const notPlanned = -1

func (t *Target) newWork(l *live, c client) *work {
	limit := defaultHealthcheck
	var regions []string
	if l.svc != nil {
		_, regions = l.svc.Deploy.replicas()
		limit = cmp.Or(l.svc.Deploy.HealthcheckTimeout, limit)
		if v := l.svc.Variables["RAILWAY_HEALTHCHECK_TIMEOUT_SEC"]; v != nil {
			seconds, _ := strconv.Atoi(v.Value) // not a number: not in use
			limit = max(limit, seconds)
		}
	}
	return &work{regions: regions, limit: limit + beforeHealthcheck, c: c, env: l.env, app: l.app, id: l.id, etag: l.Environment.ConfigEtag, owner: l.Environment.IacPartials[address(l.app)], references: l.references(), setIndex: notPlanned, domainIndex: notPlanned, redeployIndex: notPlanned}
}

func (w *work) add(c deployer.Change) int {
	w.changes = append(w.changes, c)
	return len(w.changes) - 1
}

func (w *work) warn(format string, args ...any) {
	w.warnings = append(w.warnings, fmt.Sprintf(format, args...))
}

// edits collects what a service needs, once as Railway changes and once for people.
type edits struct {
	image  string
	deploy map[string]any
	set    map[string]string
	unset  []string
	fields []deployer.FieldChange

	// Values Railway does not give back, so only its preview can say whether they differ.
	unsureVars  []string
	unsureCreds bool
	dropsUnseen bool // a login is removed that Railway may not have
}

func (e *edits) field(path, old, new string) {
	e.fields = append(e.fields, deployer.FieldChange{Path: path, Old: old, New: new})
}

// Plan compares app with the service in this environment. Preview requests aside, which change nothing, it only reads.
func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	if err := app.Validate(); err != nil {
		return nil, fmt.Errorf("railway: %w", err)
	}
	if app.Replicas != nil && *app.Replicas == 0 {
		// Source: "A service runs at least one" in the CLI's src/iac/compiler.rs, and minimum 1 in environment.schema.json.
		return nil, errors.New("railway: unsupported: a Railway service runs at least one replica; use PlanDestroy to remove the app")
	}
	if t.cfg.Public && app.Port == 0 {
		return nil, errors.New("railway: a public app needs a port")
	}
	l, err := t.load(ctx, app.Name, 10)
	if err != nil {
		return nil, err
	}
	claimed, err := l.owner(t.cfg.Adopt)
	if err != nil {
		return nil, err
	}
	env := app.RuntimeEnv()
	if err := missingSecrets(app, l); err != nil {
		return nil, err
	}

	// Only what App.Env itself declares, and what we recorded as plain, may be shown.
	show := func(name string) bool { _, ok := env[name]; return ok }
	secrets := l.hidden(func(name string) bool { return show(name) && l.readable(name) })
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			secrets = append(secrets, v)
		}
	}
	if pass, ok := t.cfg.RegistryPass.Reveal(); ok {
		secrets = append(secrets, pass)
	}
	w := t.newWork(l, t.api.withSecrets(secrets))
	w.port = app.Port

	e, err := t.compare(app, env, l)
	if err != nil {
		return nil, err
	}
	for name, value := range e.set {
		if isReference(value) {
			w.references = append(w.references, name)
		}
	}
	w.title = "Deploy " + app.Name + ": " + app.Image
	w.rec = newRecord(app, env, l, e.unset)
	w.replicas, w.unchecked = wantedReplicas(app, l), app.HealthPath == ""
	if v, err := strconv.Atoi(env["RAILWAY_HEALTHCHECK_TIMEOUT_SEC"]); err == nil {
		w.limit = max(w.limit, v+beforeHealthcheck)
	}
	t.warnings(w, app, env, l)
	if err := t.planSet(ctx, w, l, e, claimed, show); err != nil {
		return nil, err
	}
	if err := t.planDomain(w, l); err != nil {
		return nil, err
	}
	return t.finish(w, l)
}

// missingSecrets names every secret that has no value here and none on Railway.
func missingSecrets(app deployer.App, l *live) error {
	var missing []string
	for _, name := range sortedKeys(app.Secrets) {
		if _, ok := app.Secrets[name].Reveal(); ok {
			continue
		}
		if l.svc == nil || l.svc.Variables[name] == nil {
			missing = append(missing, name)
		}
	}
	if missing != nil {
		return fmt.Errorf("railway: no value given for %s, and Railway has none to keep", strings.Join(missing, ", "))
	}
	return nil
}

func wantedReplicas(app deployer.App, l *live) int {
	if app.Replicas != nil {
		return *app.Replicas
	}
	if l.svc == nil {
		return 1
	}
	n, _ := l.svc.Deploy.replicas()
	return n
}

// newRecord lists the names this package gave a value, now or in an earlier deploy. A name being deleted stays in it, so that a deploy Railway only half applied can still be finished.
func newRecord(app deployer.App, env map[string]string, l *live, unset []string) record {
	r := record{created: l.svc == nil, env: sortedKeys(env)}
	for _, name := range sortedKeys(app.Secrets) {
		if _, given := app.Secrets[name].Reveal(); given || l.recorded(name) {
			r.secrets = append(r.secrets, name)
		}
	}
	r.secrets = append(r.secrets, unset...)
	if app.Port != 0 {
		r.ports = []int{app.Port}
		for _, d := range l.state.Domains.Service {
			if d.TargetPort != nil && *d.TargetPort != app.Port && slices.Contains(l.past.last.ports, *d.TargetPort) {
				r.ports = append(r.ports, *d.TargetPort)
			}
		}
	}
	return r
}

// recorded reports whether this package gave name its value.
func (l *live) recorded(name string) bool {
	return slices.Contains(l.past.last.env, name) || slices.Contains(l.past.last.secrets, name)
}

// compare finds what differs between app and the live service.
func (t *Target) compare(app deployer.App, env map[string]string, l *live) (*edits, error) {
	e := &edits{deploy: map[string]any{}, set: map[string]string{}}
	svc := l.svc
	if svc == nil {
		svc = &serviceConfig{}
	}
	if svc.ConfigFile != "" {
		// The file in the image's repository would win over whatever is sent here. The CLI refuses this too.
		return nil, fmt.Errorf("railway: service %s takes its settings from %s; remove that setting on Railway first", app.Name, svc.ConfigFile)
	}
	if svc.Source.Image != app.Image || svc.Source.Repo != "" {
		e.image = app.Image
		e.field("source.image", imageOf(svc), app.Image)
	}
	if svc.Deploy.HealthcheckPath != app.HealthPath {
		e.deploy["healthcheckPath"] = nilIfEmpty(app.HealthPath)
		e.field("deploy.healthcheckPath", svc.Deploy.HealthcheckPath, app.HealthPath)
	}
	if kind := svc.Deploy.HealthcheckType; app.HealthPath != "" && kind != "" && kind != "HTTP" {
		e.deploy["healthcheckType"] = "HTTP"
		e.field("deploy.healthcheckType", kind, "HTTP")
	}
	if err := t.compareReplicas(e, app, svc.Deploy, l.svc == nil); err != nil {
		return nil, err
	}
	if err := t.compareCredentials(e, svc, app.Image, l.svc == nil); err != nil {
		return nil, err
	}

	for _, name := range sortedKeys(env) {
		v := svc.Variables[name]
		if v != nil && v.equal(env[name]) {
			continue
		}
		old := ""
		if v != nil {
			old = redact.Mask
			if v.known() && l.readable(name) {
				old = v.Value
			}
			if !v.known() {
				e.unsureVars = append(e.unsureVars, name)
			}
		}
		e.set[name] = env[name]
		e.field("variables."+name, old, env[name])
	}
	for _, name := range sortedKeys(app.Secrets) {
		value, ok := app.Secrets[name].Reveal()
		v := svc.Variables[name]
		if !ok || v != nil && v.equal(value) {
			continue
		}
		old := ""
		if v != nil {
			old = redact.Mask
			if !v.known() {
				e.unsureVars = append(e.unsureVars, name)
			}
		}
		e.set[name] = value
		e.field("variables."+name, old, redact.Mask)
	}
	for _, name := range sortedKeys(svc.Variables) {
		_, inEnv := env[name]
		_, inSecrets := app.Secrets[name]
		if svc.Variables[name] != nil && !inEnv && !inSecrets && l.recorded(name) {
			e.unset = append(e.unset, name)
			e.field("variables."+name, redact.Mask, "")
		}
	}
	return e, nil
}

func (l *live) stagedError() error {
	return fmt.Errorf("railway: changes made in the dashboard are waiting to be deployed in environment %s, and Railway could ship them together with ours; deploy or discard them there first", l.Environment.Name)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (t *Target) compareReplicas(e *edits, app deployer.App, d deployConfig, create bool) error {
	count, regions := d.replicas()
	want := count
	if app.Replicas != nil {
		want = *app.Replicas
	}
	if create {
		count = 0 // so that the plan shows what the new service gets
	}
	region := ""
	if len(regions) == 1 {
		region = regions[0]
	}
	size := map[string]int{"numReplicas": want}
	switch {
	case t.cfg.Region != "" && (region == "" || !sameRegion(region, t.cfg.Region)):
		// Null takes the service out of a region it is in now. Source: the "{ region: { numReplicas: n } | null }" format in the CLI's src/controllers/regions.rs.
		blocks, target := map[string]any{}, t.cfg.Region
		for _, r := range regions {
			blocks[r] = nil
			if sameRegion(r, t.cfg.Region) {
				target = r
			}
		}
		blocks[target] = size
		e.deploy["multiRegionConfig"] = blocks
		slices.Sort(regions)
		e.field("deploy.region", strings.Join(regions, ", "), t.cfg.Region)
	case count == want || create && app.Replicas == nil:
		return nil
	case region != "":
		e.deploy["multiRegionConfig"] = map[string]any{region: size}
	case len(regions) > 1:
		return fmt.Errorf("railway: unsupported: %s runs in %d regions, and Replicas does not say where the replicas go; set Region, or leave Replicas out", app.Name, len(regions))
	default:
		e.deploy["numReplicas"] = want
	}
	if count != want {
		old := ""
		if count > 0 {
			old = strconv.Itoa(count)
		}
		e.field("deploy.replicas", old, strconv.Itoa(want))
	}
	return nil
}

func (t *Target) compareCredentials(e *edits, svc *serviceConfig, image string, create bool) error {
	pass, given := t.cfg.RegistryPass.Reveal()
	live := svc.Deploy.RegistryCredentials
	if !given {
		if from, to := registry(svc.Source.Image), registry(image); !create && from != to {
			if t.cfg.RegistryUser != "" {
				return fmt.Errorf("railway: the image moves to registry %s, so registry user %s needs a password for it; the one on Railway belongs to %s", to, t.cfg.RegistryUser, cmp.Or(from, "another source"))
			}
			e.dropCredentials(live != nil)
			return nil
		}
		if t.cfg.RegistryUser != "" && (create || live != nil && !masked(live.Username) && live.Username != t.cfg.RegistryUser) {
			return fmt.Errorf("railway: registry user %s needs its password, because Railway has none for it", t.cfg.RegistryUser)
		}
		return nil
	}
	old := ""
	if live != nil {
		if live.Username == t.cfg.RegistryUser && live.Password == pass && !masked(pass) {
			return nil
		}
		old = redact.Mask
	}
	// Railway leaves credentials out or masks them when it does not want to show them, so their absence proves nothing.
	e.unsureCreds = !create && (live == nil || masked(live.Password))
	e.deploy["registryCredentials"] = map[string]any{"username": t.cfg.RegistryUser, "password": pass}
	e.field("deploy.registryCredentials", old, redact.Mask)
	return nil
}

// dropCredentials takes the registry login away from a service whose image moves to another registry, which would otherwise be sent the password of the old one.
//
// Null clears it: registryCredentials in environment.schema.json may be null, and the CLI sends exactly this when an image service becomes a repository service (diff_service_deploy in src/iac/change_set.rs, image_to_github_clears_credentials in tests.rs). It is sent even if Railway shows no login, because Railway may be hiding one.
func (e *edits) dropCredentials(shown bool) {
	e.deploy["registryCredentials"] = nil
	if shown {
		e.field("deploy.registryCredentials", redact.Mask, "")
	} else {
		e.dropsUnseen = true
	}
}

// registry returns the normalized registry of an image, so that docker.io, index.docker.io and no registry at all are the same. An image that cannot be read has a registry of its own.
func registry(image string) string {
	ref, err := name.ParseReference(image)
	if err != nil {
		return image
	}
	return strings.ToLower(ref.Context().RegistryStr())
}

// strandedLogin says why an image cannot be brought back from another registry, or returns "". The password at hand is for today's registry, and there is none for the other.
func (t *Target) strandedLogin(svc *serviceConfig, image string) string {
	from, to := registry(svc.Source.Image), registry(image)
	if from == to || svc.Deploy.RegistryCredentials == nil && t.cfg.RegistryUser == "" {
		return ""
	}
	return fmt.Sprintf("its image is on %s, and the registry password is for %s; deploy that image with a password for %s, or without a registry user", to, cmp.Or(from, "another source"), to)
}

func (t *Target) warnings(w *work, app deployer.App, env map[string]string, l *live) {
	if !strings.Contains(app.Image, "@sha256:") {
		w.warn("image %s is a tag, which can move without this library noticing; a digest cannot", app.Image)
	}
	for _, name := range sortedKeys(app.Secrets) {
		if v, _ := app.Secrets[name].Reveal(); isReference(v) {
			w.warn("secret %s contains ${{, which Railway replaces with another variable's value", name)
		}
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(l.Environment.IacPartials)), func(owner string) bool { return owner != "*" }) {
		// Source: whole_project_blocked_by_partials in the CLI's src/iac/partial.rs.
		w.warn("the environment records %s as owner of %s; from then on Railway's CLI refuses a railway.ts without a partial name there", partial(app.Name), address(app.Name))
	}
	if l.elsewhere {
		w.warn("the project already has a service %s in another environment; Railway shows both as one service", app.Name)
	}
	if l.svc == nil {
		return
	}
	var others []string
	for _, name := range sortedKeys(l.svc.Variables) {
		_, inEnv := env[name]
		_, inSecrets := app.Secrets[name]
		if l.svc.Variables[name] != nil && !inEnv && !inSecrets && !l.recorded(name) {
			others = append(others, name)
		}
	}
	if others != nil {
		w.warn("left alone, because there is no record of this library setting them: %s", strings.Join(others, ", "))
	}
	if l.past.unread {
		w.warn("the environment's history could not be read back to this library's last deploy, so variables removed from the app are not deleted")
	}
	if l.past.others > 0 {
		w.warn("service %s was changed outside this library since its last deploy", app.Name)
	}
	if !t.cfg.Public && len(l.state.Domains.Service) > 0 {
		w.warn("%s stays public at %s; remove the domain on Railway to change that", app.Name, l.state.Domains.Service[0].Domain)
	}
}

// planSet turns the edits into a change set, if there are any, and lets Railway check it.
func (t *Target) planSet(ctx context.Context, w *work, l *live, e *edits, claimed bool, show func(string) bool) error {
	var asked []change
	if l.svc == nil {
		asked = []change{createService(w.app, e.image, e.deploy, e.set)}
	} else {
		// Settings go first: if Railway stops halfway, the new registry must not be left with the old password.
		if len(e.deploy) > 0 {
			asked = append(asked, updateField(w.app, "deploy", nil, e.deploy))
		}
		if e.image != "" {
			asked = append(asked, updateField(w.app, "source", map[string]string{"type": "image", "image": l.svc.Source.Image}, imageSource{"image", e.image}))
		}
		for _, name := range sortedKeys(e.set) {
			asked = append(asked, setVariable(w.app, name, e.set[name]))
		}
		for _, name := range e.unset {
			asked = append(asked, deleteVariable(w.app, name))
		}
	}
	if len(asked) == 0 && claimed {
		return nil
	}
	if l.Staged.waiting() {
		return l.stagedError()
	}

	set := newChangeSet(w.app, asked)
	var out struct {
		Preview struct {
			ChangeSet struct {
				Changes []target `json:"changes"`
			} `json:"changeSet"`
			Diagnostics json.RawMessage `json:"diagnostics"`
		} `json:"environmentPreviewChangeSet"`
	}
	if err := w.c.do(ctx, opPreview, map[string]any{"environment": l.env, "input": set}, &out); err != nil {
		return err
	}
	problems, notes := parseDiagnostics(out.Preview.Diagnostics)
	if problems != nil {
		return fmt.Errorf("railway: Railway refuses the change: %s", t.quote(ctx, w, strings.Join(problems, "; ")))
	}
	for _, n := range notes {
		w.warnings = append(w.warnings, "Railway: "+t.quote(ctx, w, n))
	}

	// Railway compares with the real values and leaves out what would change nothing: preview_change_set in the CLI's src/iac/engine.rs. It is asked only about values it does not show; the rest was compared above.
	remains := map[target]bool{}
	for _, c := range out.Preview.ChangeSet.Changes {
		remains[c] = true
	}
	drop := func(gone target, path string) {
		set.Changes = slices.DeleteFunc(set.Changes, func(c change) bool { return c.target() == gone })
		e.fields = slices.DeleteFunc(e.fields, func(f deployer.FieldChange) bool { return f.Path == path })
	}
	if e.dropsUnseen {
		w.warn("the image moves to another registry, so a registry password that Railway holds and does not show is removed")
	}
	if e.unsureCreds {
		if c := updateField(w.app, "deploy", nil, nil).target(); len(e.deploy) == 1 && !remains[c] {
			drop(c, "deploy.registryCredentials")
		} else {
			w.warn("Railway does not show the registry password; it will be written, whether or not it differs")
		}
	}
	for _, name := range e.unsureVars {
		if c := setVariable(w.app, name, "").target(); !remains[c] {
			drop(c, "variables."+name)
		} else {
			w.warn("Railway does not show the value of %s; it will be written, whether or not it differs", name)
		}
	}
	if len(set.Changes) == 0 && claimed {
		return nil
	}
	if !claimed {
		e.field("owner", "", partial(w.app))
	}
	action := deployer.Update
	if l.svc == nil {
		action = deployer.Create
	}
	w.set = &set
	w.newProject = l.svc == nil && !l.elsewhere
	w.rec.deploys = deploys(set.Changes)
	w.setIndex = w.add(deployer.Change{Action: action, Resource: "Service/" + w.app, Fields: e.fields, Native: native(set, show)})
	return nil
}

// planDomain gives a public app its generated domain. A change set cannot do this.
func (t *Target) planDomain(w *work, l *live) error {
	if !t.cfg.Public {
		return nil
	}
	port := strconv.Itoa(w.port)
	domains := l.state.Domains.Service
	if len(domains) == 0 {
		w.domainIndex = w.add(deployer.Change{
			Action:   deployer.Create,
			Resource: "Domain/" + w.app,
			Fields:   []deployer.FieldChange{{Path: "targetPort", New: port}},
			Native:   nativeJSON(map[string]any{"environmentId": w.env, "targetPort": w.port}),
		})
		return nil
	}
	// Without a target port Railway picks the port the app listens on.
	if slices.ContainsFunc(domains, func(d serviceDomain) bool { return d.TargetPort == nil || *d.TargetPort == w.port }) {
		return nil
	}
	// A domain for a port the app never had was made by someone, for something else.
	i := slices.IndexFunc(domains, func(d serviceDomain) bool { return slices.Contains(l.past.last.ports, *d.TargetPort) })
	if i < 0 {
		if !t.cfg.Adopt {
			return fmt.Errorf("railway: %w: domain %s points to port %d, which this library did not set up; remove it on Railway, or adopt it to point it to %d", deployer.ErrNotOwned, domains[0].Domain, *domains[0].TargetPort, w.port)
		}
		i = 0
	}
	w.domain = &domains[i]
	w.domainIndex = w.add(deployer.Change{
		Action:   deployer.Update,
		Resource: "Domain/" + w.domain.Domain,
		Fields:   []deployer.FieldChange{{Path: "targetPort", Old: strconv.Itoa(*w.domain.TargetPort), New: port}},
		Native:   nativeJSON(map[string]any{"environmentId": w.env, "serviceDomainId": w.domain.ID, "domain": w.domain.Domain, "targetPort": w.port}),
	})
	return nil
}

func nativeJSON(v any) json.RawMessage {
	out, _ := json.Marshal(v) // only strings and numbers go in
	return out
}

// startWindow is how long after a deploy a missing deployment is still taken to be on its way. After that a plan offers to start one.
const startWindow = 10 * time.Minute

// Seconds a deployment gets. Railway waits 300 of them for a health check unless told otherwise: docs.railway.com/deployments/healthchecks#healthcheck-timeout. The rest is for the queue, the image pull and the start.
const (
	defaultHealthcheck = 300
	beforeHealthcheck  = 600
)

// finish adds a new deployment if the last one does not run and the change set, if there is one, starts none, and builds the plan.
func (t *Target) finish(w *work, l *live) (*deployer.Plan, error) {
	latest := l.state.latest()
	past := l.past
	w.previous = latest.ID
	if l.svc != nil && (w.set == nil || !w.rec.deploys) {
		w.expect = past.known && past.last.deploys && past.last.previous == latest.ID && time.Since(past.at) < startWindow
		if !w.expect && (latest.ID == "" || latest.ended()) {
			status := cmp.Or(latest.Status, "none")
			w.redeployIndex = w.add(deployer.Change{
				Action:   deployer.Create,
				Resource: "Deployment/" + w.app,
				Fields:   []deployer.FieldChange{{Path: "status", Old: status, New: "SUCCESS"}},
				Native:   nativeJSON(map[string]string{"environmentId": w.env, "serviceId": w.id}),
			})
		}
	}
	if l.Staged.waiting() {
		if len(w.changes) > 0 {
			return nil, l.stagedError()
		}
		w.warn("changes made in the dashboard are waiting to be deployed in environment %s", l.Environment.Name)
	}
	return deployer.NewPlan(w.changes, w.warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		return t.apply(ctx, w, emit)
	}), nil
}

// PlanRollback brings back the image of an earlier deployment. Variables and settings stay as they are today, because Railway's own rollback would restore old secrets too.
func (t *Target) PlanRollback(ctx context.Context, app, release string) (*deployer.Plan, error) {
	l, err := t.load(ctx, app, 10)
	if err != nil {
		return nil, err
	}
	if l.svc == nil {
		return nil, fmt.Errorf("railway: %w: %s is not deployed", deployer.ErrNoRelease, app)
	}
	claimed, err := l.owner(t.cfg.Adopt)
	if err != nil {
		return nil, err
	}
	w := t.newWork(l, t.api.withSecrets(l.hidden(l.readable)))
	d, err := t.deployment(ctx, w.c, l.env, release)
	if _, refused := errors.AsType[*apiError](err); refused || errors.Is(err, errOtherEnvironment) {
		return nil, fmt.Errorf("railway: %w: %s: %w", deployer.ErrNoRelease, release, err)
	}
	if err != nil {
		return nil, err
	}
	if d.ServiceID != l.id {
		return nil, fmt.Errorf("railway: %w: %s belongs to another service", deployer.ErrNoRelease, release)
	}
	image := d.image()
	if image == "" {
		return nil, fmt.Errorf("railway: %w: Railway does not say which image %s ran", deployer.ErrNoRelease, release)
	}
	if l.svc.ConfigFile != "" {
		return nil, fmt.Errorf("railway: service %s takes its settings from %s; remove that setting on Railway first", app, l.svc.ConfigFile)
	}
	if reason := t.strandedLogin(l.svc, image); reason != "" {
		return nil, fmt.Errorf("railway: %w: %s: %s", deployer.ErrNoRelease, release, reason)
	}
	e := &edits{deploy: map[string]any{}}
	if l.svc.Source.Image != image || l.svc.Source.Repo != "" {
		e.image = image
		e.field("source.image", imageOf(l.svc), image)
	}
	if registry(l.svc.Source.Image) != registry(image) {
		e.dropCredentials(false)
	}
	w.title = "Roll back " + app + " to " + image
	w.rec = record{env: l.past.last.env, secrets: l.past.last.secrets, ports: l.past.last.ports}
	w.replicas, _ = l.svc.Deploy.replicas()
	w.unchecked = l.svc.Deploy.HealthcheckPath == ""
	w.warn("only the image goes back: variables and settings, secrets included, stay as they are today")
	if !strings.Contains(image, "@sha256:") {
		w.warn("image %s is a tag, which may have moved since %s ran", image, release)
	}
	if err := t.planSet(ctx, w, l, e, claimed, func(string) bool { return false }); err != nil {
		return nil, err
	}
	return t.finish(w, l)
}

// PlanDestroy removes the service from this environment. The project, its other environments and everything else in this one stay.
func (t *Target) PlanDestroy(ctx context.Context, app string) (*deployer.Plan, error) {
	l, err := t.load(ctx, app, 1)
	if err != nil {
		return nil, err
	}
	claimed, err := l.owner(false)
	if err != nil {
		return nil, err
	}
	if l.svc == nil && !claimed {
		return deployer.NewPlan(nil, nil, func(context.Context, func(deployer.Event)) error { return nil }), nil
	}
	w := t.newWork(l, t.api.withSecrets(l.hidden(l.readable)))
	if l.Staged.waiting() {
		return nil, l.stagedError()
	}
	if l.svc == nil {
		w.add(deployer.Change{
			Action:   deployer.Delete,
			Resource: "Ownership/" + app,
			Fields:   []deployer.FieldChange{{Path: "owner", Old: partial(app)}},
			Native:   nativeJSON(map[string]any{"environmentId": w.env, "partial": partial(app), "resources": []string{address(app)}}),
		})
	} else {
		if len(l.svc.VolumeMounts) > 0 {
			return nil, fmt.Errorf("railway: service %s has a volume, which this library did not create; detach it on Railway first", app)
		}
		w.add(deployer.Change{
			Action:   deployer.Delete,
			Resource: "Service/" + app,
			Fields:   []deployer.FieldChange{{Path: "source.image", Old: imageOf(l.svc)}},
			Native:   nativeJSON(map[string]string{"environmentId": w.env, "id": w.id}),
		})
		var names []string
		for _, d := range l.state.Domains.Custom {
			names = append(names, d.Domain)
		}
		if names != nil {
			w.warn("the service's own domains go with it: %s", strings.Join(names, ", "))
		}
		names = nil
		for _, name := range sortedKeys(l.svc.Variables) {
			if !l.recorded(name) {
				names = append(names, name)
			}
		}
		if names != nil && !l.past.unread {
			w.warn("variables this library did not set go with the service: %s", strings.Join(names, ", "))
		}
	}
	return deployer.NewPlan(w.changes, w.warnings, func(ctx context.Context, emit func(deployer.Event)) error {
		return t.destroy(ctx, w, emit)
	}), nil
}
