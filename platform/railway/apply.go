package railway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

// Limits on waiting, in client.unit.
const (
	applyWait    = 600 // for Railway to apply a change set
	ownerWait    = 10  // for Railway to show the owner of a new service
	startWait    = 60  // for a deployment to appear
	replicaWait  = 300 // for all replicas to run
	overtaken    = 10  // for another deploy that got in first to show
	steady       = 75  // how long an app without a health check has to stay up. Railway starts a program that keeps ending ten times over, and calls it up and running for the 50 to 55 seconds that takes
	longUp       = 90  // after this long an app needs no more watching, even if this machine's clock is off
	quietRequery = 60  // how long a silent subscription is believed
)

func (t *Target) apply(ctx context.Context, w *work, emit func(deployer.Event)) error {
	if len(w.changes) > 0 {
		if err := t.guard(ctx, w); err != nil {
			return err
		}
	}
	if w.set != nil {
		if err := t.send(ctx, w, emit); err != nil {
			return err
		}
	}
	if w.domainIndex != notPlanned {
		if err := t.setDomain(ctx, w, emit); err != nil {
			return err
		}
	}
	if w.redeployIndex != notPlanned {
		if err := w.c.do(ctx, opDeploy, map[string]any{"environment": w.env, "service": w.id}, new(any)); err != nil {
			return unanswered(err)
		}
		w.expect = true
		emit(deployer.Event{Change: w.redeployIndex, Done: true, Message: "deployment started"})
	}
	return t.wait(ctx, w, emit)
}

// guard checks, as late as possible, that the environment is the one the plan was made from and that nothing waits in the dashboard.
func (t *Target) guard(ctx context.Context, w *work) error {
	g, err := t.look(ctx, w)
	if err != nil {
		return err
	}
	if g.Staged.applying() || g.Environment.ConfigEtag != w.etag || g.Environment.IacPartials[address(w.app)] != w.owner {
		return fmt.Errorf("railway: %w", deployer.ErrStale)
	}
	if g.Staged.waiting() {
		return fmt.Errorf("railway: %w: changes made in the dashboard are waiting to be deployed there", deployer.ErrStale)
	}
	return nil
}

func (t *Target) look(ctx context.Context, w *work) (snapshot, error) {
	var g snapshot
	err := w.c.do(ctx, opGuard, map[string]any{"environment": w.env}, &g)
	return g, err
}

// unanswered explains a write whose answer was lost.
func unanswered(err error) error {
	if _, lost := errors.AsType[*lostError](err); lost {
		return fmt.Errorf("%w; Railway may have made the change all the same, and a new plan shows whether it did", err)
	}
	return err
}

// send applies the change set and waits until Railway is done with it.
func (t *Target) send(ctx context.Context, w *work, emit func(deployer.Event)) error {
	if w.id != "" && w.rec.deploys {
		s, err := t.service(ctx, w.c, w.env, w.id, 10)
		if err != nil {
			return err
		}
		w.previous = s.latest().ID
	}
	if w.releaseIndex != notPlanned {
		w.rec.ran, w.rec.before = true, w.previous
	}
	// A change set that starts nothing passes on that a deployment is still on its way.
	w.rec.deploys = w.rec.deploys || w.expect
	w.rec.previous = w.previous
	var out struct {
		Result applyResult `json:"environmentApplyChangeSet"`
	}
	err := w.c.do(ctx, opApply, map[string]any{"environment": w.env, "input": w.set, "message": w.rec.message(w.app, w.title), "etag": w.etag}, &out)
	if refused, ok := errors.AsType[*apiError](err); ok {
		// Railway documents that it rejects a stale configEtag, but not with which error, so the etag itself is what counts. Of two change sets at the same moment it answers one with "Problem processing request", which it says about anything, before the etag shows the other.
		for n := 0; ; n++ {
			g, lookErr := t.look(ctx, w)
			if lookErr == nil && g.Environment.ConfigEtag != w.etag {
				return fmt.Errorf("railway: %w: %w", deployer.ErrStale, refused)
			}
			if lookErr != nil || n == overtaken || !strings.Contains(refused.msg, "Problem processing request") || sleep(ctx, w.c.unit) != nil {
				return err
			}
		}
	}
	if err != nil {
		return unanswered(err)
	}
	r := out.Result
	emit(deployer.Event{Change: w.setIndex, Message: "Railway accepted the change set"})
	if r, err = t.settle(ctx, w, r); err != nil {
		return err
	}
	created := w.id == ""
	emit(deployer.Event{Change: w.setIndex, Done: true, Message: "Railway applied the change set"})
	if err := t.verify(ctx, w, r, emit); err != nil || !created {
		return err
	}
	return t.scaleNew(ctx, w)
}

// scaleNew gives a new service its replicas. Railway puts one into its default region when it creates a service, whatever number it was told, and which region that is shows only afterwards. The change starts a second deployment, which takes the place of the first.
func (t *Target) scaleNew(ctx context.Context, w *work) error {
	if w.count == w.replicas || len(w.regions) != 1 {
		return nil
	}
	size := map[string]any{"multiRegionConfig": map[string]any{w.regions[0]: map[string]int{"numReplicas": w.replicas}}}
	set := newChangeSet(w.app, []change{updateField(w.app, "deploy", nil, size)})
	var out struct {
		Result applyResult `json:"environmentApplyChangeSet"`
	}
	err := w.c.do(ctx, opApply, map[string]any{"environment": w.env, "input": set, "message": w.rec.message(w.app, "Scale "+w.app), "etag": w.etag}, &out)
	if err == nil {
		_, err = t.settle(ctx, w, out.Result)
	}
	if err != nil {
		return fmt.Errorf("railway: the service was created with %d instead of %d replicas; plan again to scale it: %w", w.count, w.replicas, unanswered(err))
	}
	g, err := t.look(ctx, w)
	if err != nil {
		return err
	}
	w.etag = g.Environment.ConfigEtag
	return nil
}

// settle polls until the change set has a final status. Source: the status names and is_terminal in the CLI's src/iac/engine.rs, which also takes any failed change for a failure, whatever the overall status says.
func (t *Target) settle(ctx context.Context, w *work, r applyResult) (applyResult, error) {
	var waited time.Duration
	for n := 0; ; n++ {
		status := strings.ToLower(r.Status)
		failed := slices.ContainsFunc(r.Changes, func(c appliedChange) bool { return strings.EqualFold(c.Status, "failed") })
		switch {
		case status == "failed", status == "partially_applied", status == "applied" && failed:
			return r, fmt.Errorf("railway: Railway did not apply every change (%s): %s; plan again to see what is left", status, t.quote(ctx, w, r.explain()))
		case status == "applied":
			return r, nil
		case status == "staged":
			return r, errors.New("railway: Railway staged the change set instead of deploying it; look at it in the dashboard and deploy or discard it there")
		case r.ID == "":
			return r, fmt.Errorf("railway: Railway answered with status %q and nothing to follow it by; plan again to see what it did", r.Status)
		case waited > applyWait*w.c.unit:
			return r, errors.New("railway: Railway is still applying the change set; plan again later to see the result")
		}
		pause := w.c.backoff(n, 10)
		if err := sleep(ctx, pause); err != nil {
			return r, err
		}
		waited += pause
		var out struct {
			Result applyResult `json:"environmentChangeSetApply"`
		}
		if err := w.c.do(ctx, opApplyStatus, map[string]any{"environment": w.env, "id": r.ID}, &out); err != nil {
			return r, fmt.Errorf("%w; the change set was sent, and a new plan shows what it did", err)
		}
		r = out.Result
	}
}

// quote returns Railway's words without any value of the app in them, or says why they are missing.
func (t *Target) quote(ctx context.Context, w *work, text string) string {
	c, err := t.discreet(ctx, w)
	if err != nil {
		return "(Railway's reason is left out, because the values to hide in it could not be read)"
	}
	return c.red.String(text)
}

// discreet returns a client that also hides what references stand for now. A service that was only just created is looked up first.
func (t *Target) discreet(ctx context.Context, w *work) (client, error) {
	id := w.id
	if id == "" && len(w.references) > 0 {
		l, err := t.read(ctx, w.app)
		if err != nil {
			return client{}, err
		}
		id = l.id
	}
	if id == "" {
		return w.c, nil
	}
	return t.resolved(ctx, w.c, w.env, id, w.references)
}

// explain lists what went wrong, in Railway's words, which may contain secrets.
func (r applyResult) explain() string {
	problems, notes := parseDiagnostics(r.Diagnostics)
	parts := append(problems, notes...)
	for _, c := range r.Changes {
		if !strings.EqualFold(c.Status, "applied") {
			parts = append(parts, c.Path+" "+strings.ToLower(c.Status))
		}
	}
	if len(parts) == 0 {
		return "no reason given"
	}
	return strings.Join(parts, "; ")
}

// verify finds the service after the change set and checks that nothing else went along.
func (t *Target) verify(ctx context.Context, w *work, r applyResult, emit func(deployer.Event)) error {
	l, err := t.read(ctx, w.app)
	if err != nil {
		return err
	}
	if l.svc == nil {
		return fmt.Errorf("railway: Railway applied the change set, but the environment has no service %s", w.app)
	}
	w.id, w.etag, w.expect = l.id, l.Environment.ConfigEtag, w.rec.deploys
	w.count, w.regions = l.svc.Deploy.replicas()
	if owned, err := t.owned(ctx, w, l.snapshot); err != nil {
		return err
	} else if !owned {
		emit(deployer.Event{Change: w.setIndex, Message: "Railway did not record who owns the service; the next deploy tries again"})
	}
	if r.StagedPatchID != "" {
		var out struct {
			Patch struct {
				Patch environmentTouched `json:"patch"`
			} `json:"environmentPatch"`
		}
		err := w.c.do(ctx, opPatch, map[string]any{"environment": w.env, "id": r.StagedPatchID}, &out)
		if refused, ok := errors.AsType[*apiError](err); ok {
			// The deploy itself went well, and a token that may not read patches must still be able to deploy.
			emit(deployer.Event{Change: w.setIndex, Message: "could not check that nothing staged in the dashboard went along: " + refused.Error()})
		} else if err != nil {
			return err
		}
		if others := out.Patch.Patch.besides(w.id, w.app); others != nil {
			return fmt.Errorf("railway: changes staged in the dashboard at the last moment were deployed together with %s; check %s", w.app, strings.Join(others, ", "))
		}
	}
	if w.newProject {
		return t.checkOtherEnvironments(ctx, w)
	}
	return nil
}

// owned reports whether Railway shows the app as ours. After the first deploy it can take a moment to.
func (t *Target) owned(ctx context.Context, w *work, g snapshot) (bool, error) {
	for range ownerWait {
		if g.Environment.IacPartials[address(w.app)] == partial(w.app) {
			return true, nil
		}
		if err := sleep(ctx, w.c.unit); err != nil {
			return false, err
		}
		var err error
		if g, err = t.look(ctx, w); err != nil {
			return false, err
		}
		w.etag = g.Environment.ConfigEtag
	}
	return g.Environment.IacPartials[address(w.app)] == partial(w.app), nil
}

// besides names what a patch touches other than one service. A new service may be listed under its name.
func (t environmentTouched) besides(id, name string) []string {
	var out []string
	for _, key := range sortedKeys(t.services()) {
		if key != id && key != name {
			out = append(out, "service "+key)
		}
	}
	// The other parts of an environment that hold somebody's work. Source: environment.schema.json.
	for _, part := range []string{"sharedVariables", "volumes", "buckets"} {
		var entries map[string]json.RawMessage
		if json.Unmarshal(t[part], &entries) == nil && len(entries) > 0 {
			out = append(out, part)
		}
	}
	return out
}

// checkOtherEnvironments makes sure a new service exists in this environment only. serviceCreate, which this package does not use, would have put it into every one.
func (t *Target) checkOtherEnvironments(ctx context.Context, w *work) error {
	var out struct {
		Service struct {
			Instances connection[struct {
				EnvironmentID string `json:"environmentId"`
			}] `json:"serviceInstances"`
		} `json:"service"`
	}
	if err := w.c.do(ctx, opInstances, map[string]any{"service": w.id}, &out); err != nil {
		if isDenied(err) {
			return nil // a project token may not see beyond its environment
		}
		return err
	}
	for _, i := range out.Service.Instances.nodes() {
		if i.EnvironmentID != w.env {
			return fmt.Errorf("railway: Railway also created service %s in environment %s, which was not asked for; remove it there", w.app, i.EnvironmentID)
		}
	}
	return nil
}

func (t *Target) setDomain(ctx context.Context, w *work, emit func(deployer.Event)) error {
	message := "domain points to the new port"
	vars := map[string]any{"environment": w.env, "service": w.id, "port": w.port}
	if w.domain != nil {
		vars["id"], vars["domain"] = w.domain.ID, w.domain.Domain
		if err := w.c.do(ctx, opDomainUpdate, vars, new(any)); err != nil {
			return unanswered(err)
		}
	} else {
		var out struct {
			Domain serviceDomain `json:"serviceDomainCreate"`
		}
		if err := w.c.do(ctx, opDomainCreate, vars, &out); err != nil {
			return unanswered(err)
		}
		message = "public at https://" + out.Domain.Domain
	}
	// Domains are part of the environment's configuration, so this may move the etag that wait compares with.
	g, err := t.look(ctx, w)
	if err != nil {
		return err
	}
	w.etag = g.Environment.ConfigEtag
	emit(deployer.Event{Change: w.domainIndex, Done: true, Message: message})
	return nil
}

// wait follows the deployment this plan is about until it is healthy.
func (t *Target) wait(ctx context.Context, w *work, emit func(deployer.Event)) error {
	d, err := t.awaited(ctx, w)
	if err != nil {
		return err
	}
	// The listener of the release command reports from a goroutine of its own.
	var mu sync.Mutex
	tell := emit
	emit = func(e deployer.Event) {
		mu.Lock()
		defer mu.Unlock()
		tell(e)
	}
	last := ""
	say := func(d deployment) {
		if d.Status != last {
			last = d.Status
			emit(deployer.Event{Change: -1, Message: "deployment " + strings.ToLower(last)})
		}
	}
	// Without a limit of its own, a deployment stuck in Railway's queue would keep a caller without a deadline forever.
	limited, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := time.Duration(w.limit) * w.c.unit
	clock := time.AfterFunc(limit, cancel)
	defer clock.Stop()
	released := false
	for {
		id := d.ID
		heard := &overheard{seen: newSeen(), during: func(running bool) {
			// Nobody knows how long a migration takes, so its time does not count.
			if clock.Stop(); !running {
				clock.Reset(limit)
			}
		}}
		stop := func() {}
		if w.releases {
			if c, err := t.discreet(ctx, w); err == nil {
				heard.line = func(text string) { emit(deployer.Event{Change: w.releaseIndex, Message: said(c, text)}) }
				stop = t.overhear(limited, c, id, heard)
			}
		}
		// The first state that ends the wait, one way or the other.
		d, err = t.follow(limited, w.c, w.env, id, func(d deployment) bool {
			say(d)
			return d.up() || d.ended() || d.Status == "NEEDS_APPROVAL"
		})
		stop()
		if err != nil && ctx.Err() != nil && w.releaseIndex != notPlanned && heard.running() {
			return t.cancelRelease(ctx, w, id, ctx.Err())
		}
		if heard.running() { // Railway did not say that it has ended
			clock.Reset(limit)
		}
		if err != nil {
			if limited.Err() != nil && ctx.Err() == nil {
				return fmt.Errorf("railway: %w: deployment %s was still %s after %d seconds; Railway may finish it yet, and a new plan waits for it again", deployer.ErrUnhealthy, id, strings.ToLower(last), w.limit)
			}
			return err
		}
		if d.up() {
			if w.releaseIndex != notPlanned && !released {
				released = true
				emit(deployer.Event{Change: w.releaseIndex, Done: true, Message: "the release command has succeeded"})
			}
			if d, err = t.settleIn(ctx, w, d, emit); err != nil || d.up() {
				return err
			}
			say(d)
		}
		switch {
		case d.failed():
			return t.failure(ctx, w, d, strings.ToLower(d.Status))
		case d.Status == "NEEDS_APPROVAL":
			return fmt.Errorf("railway: %w: deployment %s needs approval; approve it in the Railway dashboard, and a new plan waits for it", deployer.ErrUnhealthy, id)
		case !d.ended():
			continue // it was up and is being started again
		}
		// Removed or skipped. If nobody changed the environment since, the newer deployment runs our configuration too.
		s, err := t.service(ctx, w.c, w.env, w.id, 10)
		if err != nil {
			return err
		}
		newer := s.latest()
		if newer.ID == "" || newer.ID == id || !newer.CreatedAt.After(d.CreatedAt) {
			return fmt.Errorf("railway: %w: deployment %s was %s", deployer.ErrUnhealthy, id, strings.ToLower(d.Status))
		}
		g, err := t.look(ctx, w)
		if err != nil {
			return err
		}
		if g.Environment.ConfigEtag != w.etag {
			return fmt.Errorf("railway: %w: deployment %s was replaced by %s", deployer.ErrStale, id, newer.ID)
		}
		d = newer
	}
}

// awaited returns the deployment to wait for. Railway may create it a moment after it has applied the change set.
func (t *Target) awaited(ctx context.Context, w *work) (deployment, error) {
	if w.id == "" {
		return deployment{}, errors.New("railway: there is no service to wait for")
	}
	var waited time.Duration
	for n := 0; ; n++ {
		s, err := t.service(ctx, w.c, w.env, w.id, 10)
		if err != nil {
			return deployment{}, err
		}
		if d := s.latest(); d.ID != "" && (!w.expect || d.ID != w.previous) {
			return d, nil
		}
		if waited > startWait*w.c.unit {
			return deployment{}, fmt.Errorf("railway: %w: Railway started no deployment; a plan made %s after the deploy offers to start one", deployer.ErrUnhealthy, startWindow)
		}
		pause := w.c.backoff(n, 10)
		if err := sleep(ctx, pause); err != nil {
			return deployment{}, err
		}
		waited += pause
	}
}

// follow reports the states of a deployment until each returns true, and returns that last state. It listens to a subscription, and asks again when the subscription ends or stays quiet for long: whether Railway sends the current state first is not documented.
func (t *Target) follow(ctx context.Context, c client, env, id string, each func(deployment) bool) (deployment, error) {
	for failures := 0; ; {
		d, err := t.deployment(ctx, c, env, id)
		if err != nil || each(d) {
			return d, err
		}
		heard := false
		quiet, cancel := context.WithTimeout(ctx, quietRequery*c.unit)
		err = c.subscribe(quiet, []subscription{{op: opWatchDeployment, vars: map[string]any{"id": id}, next: func(decode func(any) error) (bool, error) {
			var out struct {
				Deployment deployment `json:"deployment"`
			}
			if err := decode(&out); err != nil {
				return false, err
			}
			heard, d = true, out.Deployment
			return !each(d), nil
		}}}, nil)
		silent := quiet.Err() != nil
		cancel()
		if err == nil {
			return d, nil
		}
		if ctx.Err() != nil {
			return d, ctx.Err()
		}
		if silent {
			failures = 0
			continue
		}
		if heard {
			failures = 0
		}
		// Subscriptions may be out of reach, for example behind a proxy. Asking still works, only slower.
		if err := sleep(ctx, c.backoff(failures, quietRequery)); err != nil {
			return d, err
		}
		failures++
	}
}

// settleIn waits until as many replicas run as were asked for and, without a health check, until they have stayed up for a while: Railway calls a deployment successful as soon as its container has started, and only a crash seconds later shows that it was not. It returns the last state, which is no longer up if the deployment ended meanwhile.
func (t *Target) settleIn(ctx context.Context, w *work, d deployment, emit func(deployer.Event)) (deployment, error) {
	starts := w.set != nil || w.redeployIndex != notPlanned
	if !starts && d.StatusSince != nil && time.Since(*d.StatusSince) > longUp*w.c.unit {
		w.unchecked = false
	}
	// Railway lists no replicas for a sleeping app. A new number of replicas may change those of the running deployment, so there they have to be listed.
	mustList := w.set != nil && !w.rec.deploys && w.redeployIndex == notPlanned
	var upSince time.Time
	// d shows the deployment as it was at asked. Only that counts as time it stayed up, because an answer can take long to arrive.
	asked := time.Now()
	begin, said := asked, false
	for n := 0; ; {
		if !d.up() {
			return d, nil
		}
		if w.unchecked {
			for _, i := range d.Instances {
				if (i.Status == "CRASHED" || i.Status == "RESTARTING") && i.in(w.regions) {
					return d, t.failure(ctx, w, d, "started, and then a replica was "+strings.ToLower(i.Status))
				}
			}
		}
		running := t.running(d, w.regions)
		ready := running >= w.replicas || d.Status == "SLEEPING" || len(d.Instances) == 0 && !mustList || d.Stopped && len(d.Instances) > 0
		pause := steady * w.c.unit / 15
		switch {
		case !ready:
			upSince = time.Time{}
			if time.Since(begin) > replicaWait*w.c.unit {
				return d, fmt.Errorf("railway: %w: %s", deployer.ErrUnhealthy, t.missing(d, w, running))
			}
			pause = w.c.backoff(n, 10)
			n++
			if !said {
				said = true
				emit(deployer.Event{Change: -1, Message: "waiting for all replicas"})
			}
		case !w.unchecked:
			return d, nil
		case upSince.IsZero():
			upSince, n = time.Now(), 0
			emit(deployer.Event{Change: -1, Message: fmt.Sprintf("no health check; watching for %d seconds that it stays up", steady)})
		case asked.Sub(upSince) >= steady*w.c.unit:
			return d, nil
		}
		if err := sleep(ctx, pause); err != nil {
			return d, err
		}
		var err error
		asked = time.Now()
		if d, err = t.deployment(ctx, w.c, w.env, d.ID); err != nil {
			return d, err
		}
	}
}

func (t *Target) missing(d deployment, w *work, running int) string {
	text := fmt.Sprintf("%d of %d replicas run", running, w.replicas)
	if t.cfg.Region == "" {
		return text
	}
	text += " in " + t.cfg.Region
	if slices.ContainsFunc(d.Instances, func(i instance) bool { return i.Region == "" }) {
		text += "; Railway does not say where the others are"
	}
	return text
}

// failure explains why a deployment failed, in Railway's words and the app's last lines.
func (t *Target) failure(ctx context.Context, w *work, d deployment, what string) error {
	c, err := t.discreet(ctx, w)
	var reasons []string
	atRelease := false
	if err == nil {
		reasons, atRelease, err = t.reasons(ctx, c, d)
	}
	switch {
	case err != nil:
		reasons = []string{"no reason available: " + err.Error()}
	case len(reasons) == 0 && t.cfg.Region != "":
		// All that happens with a region that does not exist.
		reasons = []string{"Railway gives no reason; check that it has a region " + t.cfg.Region}
	case len(reasons) == 0:
		reasons = []string{"Railway gives no reason"}
	}
	text := fmt.Sprintf("deployment %s %s", d.ID, strings.Join(append([]string{what}, reasons...), ": "))
	if atRelease {
		return fmt.Errorf("railway: %w; nothing of the new release was started: %s", deployer.ErrReleaseCommand, text)
	}
	return fmt.Errorf("railway: %w: %s", deployer.ErrUnhealthy, text)
}

// reasons says why a deployment failed, and whether its pre-deploy command did.
func (t *Target) reasons(ctx context.Context, c client, d deployment) (reasons []string, atRelease bool, err error) {
	var out struct {
		Deployment struct {
			Diagnosis any `json:"diagnosis"`
		} `json:"deployment"`
		Events connection[deploymentEvent] `json:"deploymentEvents"`
		Logs   []logEntry                  `json:"deploymentLogs"`
	}
	if err := c.do(ctx, opFailure, map[string]any{"id": d.ID}, &out); err != nil {
		return nil, false, err
	}
	switch diagnosis := out.Deployment.Diagnosis.(type) {
	case nil:
	case string:
		reasons = append(reasons, diagnosis)
	default: // the schema calls it a scalar of its own and does not describe it
		text, _ := json.Marshal(diagnosis) // it came from JSON
		reasons = append(reasons, string(text))
	}
	for _, e := range out.Events.nodes() {
		if text := e.err(); text != "" {
			reasons = append(reasons, strings.ToLower(strings.ReplaceAll(e.Step, "_", " "))+": "+text)
		}
	}
	slices.SortStableFunc(out.Logs, func(a, b logEntry) int { return a.Timestamp.Compare(b.Timestamp) })
	if len(out.Logs) > 0 {
		var lines []string
		for _, l := range out.Logs[max(0, len(out.Logs)-10):] {
			lines = append(lines, strings.TrimSpace(l.Message))
		}
		reasons = append(reasons, "last log lines: "+strings.Join(lines, " | "))
	}
	for i, r := range reasons {
		reasons[i] = c.red.String(r)
	}
	return reasons, stoppedAtRelease(out.Events.nodes()), nil
}

// destroy removes the service from this environment and then gives up its name.
func (t *Target) destroy(ctx context.Context, w *work, emit func(deployer.Event)) error {
	if err := t.guard(ctx, w); err != nil {
		return err
	}
	if w.id != "" {
		if err := w.c.do(ctx, opDelete, map[string]any{"environment": w.env, "service": w.id}, new(any)); err != nil {
			return unanswered(err)
		}
	}
	var l *live
	var err error
	for n := 0; ; n++ {
		if l, err = t.read(ctx, w.app); err != nil {
			return err
		}
		if l.svc == nil {
			break
		}
		if n == settleTries {
			return fmt.Errorf("railway: Railway accepted the deletion, but service %s is still there; plan again later", w.app)
		}
		if err := sleep(ctx, w.c.backoff(n, 10)); err != nil {
			return err
		}
	}
	if w.id != "" {
		emit(deployer.Event{Change: 0, Done: true, Message: "service deleted from this environment"})
	}
	// Whether deleting a service also ends its ownership is not documented.
	if l.Environment.IacPartials[address(w.app)] == partial(w.app) {
		vars := map[string]any{"environment": w.env, "partial": partial(w.app), "resources": []string{address(w.app)}, "etag": l.Environment.ConfigEtag}
		if err := w.c.do(ctx, opRelease, vars, new(any)); err != nil {
			return fmt.Errorf("railway: the service is gone, but the environment still records %s as its owner, which only a project admin may change: %w", partial(w.app), unanswered(err))
		}
	}
	if w.id == "" {
		emit(deployer.Event{Change: 0, Done: true, Message: "ownership released"})
	}
	return nil
}
