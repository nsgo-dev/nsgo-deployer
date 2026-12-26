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
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// stepRelease is Railway's name for the step of a deployment that runs the pre-deploy command.
const stepRelease = "PRE_DEPLOY_COMMAND"

// releaseWait is what a deployment gets for its pre-deploy command if nobody set a timeout, in client.unit. It only counts if Railway does not say when that command starts and ends; see wait. The number is PRE_DEPLOY_SECONDS in the CLI's src/commands/stack_engine/up.rs.
const releaseWait = 900

// commandLines is a pre-deploy command, which is one line in a string or in a list: DeployConfig in the CLI's src/controllers/config/environment.rs. Railway runs only one: refused_deploy_value_diagnostics in src/iac/compiler.rs.
type commandLines []string

func (c *commandLines) UnmarshalJSON(raw []byte) error {
	var one string
	var list []string
	switch {
	case json.Unmarshal(raw, &one) == nil: // null too
		list = []string{one}
	case json.Unmarshal(raw, &list) != nil:
		list = []string{string(raw)} // somebody's, in a form this version does not know
	}
	*c = slices.DeleteFunc(list, func(line string) bool { return line == "" })
	return nil
}

func (c commandLines) String() string { return strings.Join(c, " && ") }

// ourRelease reports whether the pre-deploy command is the one this package set.
func (l *live) ourRelease() bool { return l.past.last.release && !l.past.theirRelease }

// liveRelease returns the pre-deploy command the service has now.
func (l *live) liveRelease() commandLines {
	if l.svc == nil {
		return nil
	}
	return l.svc.Deploy.PreDeployCommand
}

// compareRelease makes the release command the service's pre-deploy command. Like the start command, one that somebody else set is left alone unless the app has one.
func compareRelease(e *edits, app deployer.App, l *live) error {
	want, err := startCommand("release command", app.ReleaseCommand)
	if err != nil {
		return err
	}
	now := l.liveRelease()
	if want != "" {
		e.note("the release command on Railway replaces the image's ENTRYPOINT too, unlike on other platforms; if it needs the entrypoint, begin the command with it")
		if l.svc != nil && len(l.svc.VolumeMounts) > 0 {
			e.note("the release command runs without the volume of the service")
		}
		if l.svc == nil && app.Replicas != nil && *app.Replicas > 1 {
			e.note("Railway starts a new service with one replica and needs a second deployment for the others, which runs the release command again")
		}
	}
	if want == now.String() {
		return nil
	}
	old := now.String()
	if len(now) > 0 && !l.ourRelease() {
		if old = redact.Mask; want == "" {
			e.note("the pre-deploy command set on Railway is left alone and runs before every new deployment, because there is no record of this library setting it; remove it there if it should not run")
			return nil
		}
	}
	e.deploy["preDeployCommand"] = nil
	if want != "" {
		e.deploy["preDeployCommand"] = []string{want}
	}
	e.field("deploy.preDeployCommand", old, want)
	return nil
}

// undoRelease keeps a rollback from running the release command with the old image: a deployment always runs the pre-deploy command that is set. The next deploy sets it again.
func undoRelease(w *work, e *edits, l *live, to deployment) {
	switch now := l.liveRelease(); {
	case len(now) == 0:
	case l.ourRelease():
		e.deploy["preDeployCommand"] = nil
		e.field("deploy.preDeployCommand", w.c.red.String(now.String()), "") // it may repeat a secret
	default:
		w.warn("the pre-deploy command set on Railway runs again, now with the old image, because there is no record of this library setting it; remove it there first if it changes a database")
	}
	past := l.past.last
	if !past.ran {
		return
	}
	// past.before is the deployment right before the last one that this package started with a release command.
	i := slices.IndexFunc(l.state.deployments(), func(d deployment) bool { return d.ID == past.before })
	if past.before != "" && (i < 0 || !to.CreatedAt.After(l.state.deployments()[i].CreatedAt)) {
		w.warn("%s", oneoff.Stays)
	}
}

// planRelease adds the change that runs the release command, if the plan starts a deployment.
func (w *work) planRelease() {
	if len(w.args) == 0 {
		return
	}
	if w.redeployIndex == notPlanned && (w.set == nil || !w.rec.deploys) {
		if w.set != nil {
			w.warn("Railway may start a new deployment to change the number of replicas, and every new deployment runs the release command")
		}
		return
	}
	c := deployer.Change{Action: deployer.Create, Resource: "ReleaseCommand/" + w.app}
	shown := make([]string, len(w.args))
	for i, arg := range w.args {
		shown[i] = w.values.String(arg)
		c.Fields = append(c.Fields, deployer.FieldChange{Path: fmt.Sprintf("command[%d]", i), New: diff.Shown(shown[i])})
	}
	line, _ := startCommand("release command", w.args) // compareRelease has checked it
	c.Native = nativeJSON(map[string]any{"preDeployCommand": []string{w.values.String(line)}})
	w.releaseIndex = w.add(c)
}

// deploymentEvent is one step of a deployment. Schema: DeploymentEvent.
type deploymentEvent struct {
	Step      string     `json:"step"`
	CreatedAt time.Time  `json:"createdAt"`
	Completed *time.Time `json:"completedAt"`
	Payload   *struct {
		Error   string `json:"error"`
		Skipped bool   `json:"skipped"`
	} `json:"payload"`
}

func (e deploymentEvent) err() string {
	if e.Payload == nil || e.Payload.Skipped {
		return ""
	}
	return e.Payload.Error
}

// stoppedAtRelease reports whether a failed deployment got no further than its pre-deploy command. One that has ended without an error has succeeded, and a crash of the app after it is no step.
func stoppedAtRelease(events []deploymentEvent) bool {
	if len(events) == 0 {
		return false
	}
	last := slices.MaxFunc(events, func(a, b deploymentEvent) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return last.Step == stepRelease && last.Completed == nil && (last.Payload == nil || !last.Payload.Skipped) || slices.ContainsFunc(events, func(e deploymentEvent) bool { return e.Step == stepRelease && e.err() != "" })
}

// overheard is what a listener has learned about the release command of one deployment.
type overheard struct {
	mu     sync.Mutex
	event  *deploymentEvent // nil until its step has begun
	lines  []logEntry       // printed, but not known to be from the release command yet
	seen   *seenLines
	line   func(string)
	during func(running bool) // told whenever the state of its step may have changed
}

func (o *overheard) running() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.event != nil && o.event.Completed == nil && o.event.err() == ""
}

func (o *overheard) learn(events []deploymentEvent, lines []logEntry) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, e := range events {
		if e.Step != stepRelease || o.event != nil && e.CreatedAt.Before(o.event.CreatedAt) {
			continue
		}
		o.event = &e
		o.during(e.Completed == nil && e.err() == "")
	}
	for _, l := range lines {
		if o.seen.add(l) {
			o.lines = append(o.lines, l)
		}
	}
	if o.event == nil {
		return // these may be from anything
	}
	for _, l := range o.lines {
		// What comes after the command is from the app.
		if o.event.Completed == nil || !l.Timestamp.After(*o.event.Completed) {
			o.line(l.Message)
		}
	}
	o.lines = nil
}

// overhear passes on what the release command of a deployment writes, until the returned function is called. It is only for progress and for the clock of wait, so it never fails a deploy: if Railway does not let us listen, the wait goes on without it.
//
// Whether Railway puts the output among the deployment's logs is not documented; the step it belongs to is in the schema.
func (t *Target) overhear(ctx context.Context, c client, id string, o *overheard) (stop func()) {
	listening, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	subs := []subscription{
		{op: opWatchEvents, vars: map[string]any{"id": id}, next: func(decode func(any) error) (bool, error) {
			var out struct {
				Event deploymentEvent `json:"deploymentEvents"`
			}
			if err := decode(&out); err != nil {
				return false, err
			}
			o.learn([]deploymentEvent{out.Event}, nil)
			return true, nil
		}},
		{op: opWatchLogs, vars: map[string]any{"id": id, "limit": streamedTail}, next: func(decode func(any) error) (bool, error) {
			var out struct {
				Lines []logEntry `json:"deploymentLogs"`
			}
			if err := decode(&out); err != nil {
				return false, err
			}
			o.learn(nil, out.Lines)
			return true, nil
		}},
	}
	look := func(ctx context.Context) {
		var out struct {
			Events connection[deploymentEvent] `json:"deploymentEvents"`
			Lines  []logEntry                  `json:"deploymentLogs"`
		}
		if c.do(ctx, opSteps, map[string]any{"id": id, "limit": streamedTail}, &out) == nil {
			o.learn(out.Events.nodes(), out.Lines)
		}
	}
	go func() {
		defer close(done)
		for failures := 0; failures < logTries; failures++ {
			// Whether a subscription starts with what was before is not documented, so ask once it listens.
			var asked sync.WaitGroup
			err := c.subscribe(listening, subs, func() { asked.Go(func() { look(listening) }) })
			asked.Wait()
			if e, refused := errors.AsType[*apiError](err); refused && e.denied() || sleep(listening, c.backoff(failures, 30)) != nil {
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
		look(ctx) // a short command may be over before anybody listens
	}
}

// cancelRelease stops a deployment whose release command runs, because the caller gave up.
func (t *Target) cancelRelease(ctx context.Context, w *work, id string, why error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	err := w.c.do(ctx, opCancel, map[string]any{"id": id}, new(any))
	return oneoff.Left(fmt.Errorf("railway: stopped waiting for the release command: %w", why), "deployment "+id, err)
}

// said returns a line of the release command as progress shows it.
func said(c client, text string) string {
	return "release command: " + printable.LogLine(c.red.String(strings.TrimRight(text, "\r\n")))
}
