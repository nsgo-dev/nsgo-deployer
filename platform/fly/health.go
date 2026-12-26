package fly

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/superfly/fly-go"
)

const (
	pollInterval = 2 * time.Second
	// healthTimeout bounds the wait for one Machine when the caller's context has no earlier deadline.
	healthTimeout = 5 * time.Minute
	// steady is how long a Machine without a health check has to stay up, the same ten seconds flyctl watches for.
	steady = 10 * time.Second
	// eventMetadata is an event that has the status "started" without being a start.
	eventMetadata = "metadata_update"
	// maxStart covers a check's grace period, interval and timeout when the config does not name them.
	maxStart = 30 * time.Second
)

// passing counts the checks Fly reports as passing and lists the others in Fly's words.
func passing(m *machine) (n int, problems []string) {
	for _, c := range m.Checks {
		switch {
		case strings.HasPrefix(c.Name, "bg_deployments_compat"): // flyctl's own marker, not a check
		case c.Status == fly.Passing:
			n++
		default:
			problems = append(problems, strings.TrimSpace(fmt.Sprintf("%s: check %s is %s: %s", m.resource(), c.Name, c.Status, strings.TrimSpace(c.Output))))
		}
	}
	return n, problems
}

// ready reports whether the Machine runs and passes its checks right now. Fly lists no status for a check that has not run yet, so the config says how many there should be.
func ready(m *machine) bool {
	n, problems := passing(m)
	return m.State == "started" && len(problems) == 0 && n >= len(checks(m.Config))
}

// justMarked reports whether a started Machine only lacks check results because its metadata was edited, as markHealthy does after a rollout. Fly then shows every check as a warning for about 25 seconds, with the very time of the edit, and brings the old results back. The release must be known to have worked, so this never makes a new one healthy.
func justMarked(m *machine) bool {
	release := m.meta(metaRelease)
	if m.State != "started" || release == "" || len(m.Checks) == 0 || !contains(recorded[[]string](m.Config, metaHealthy), release) {
		return false
	}
	edited := map[int64]bool{}
	for _, e := range m.Events {
		if e != nil && e.Type == eventMetadata {
			edited[e.Timestamp] = true
		}
	}
	for _, c := range m.Checks {
		if c.Status != fly.Passing && (c.Status != fly.Warning || c.UpdatedAt == nil || !edited[c.UpdatedAt.UnixMilli()]) {
			return false
		}
	}
	return true
}

// crash returns the last exit the Machine was not asked for, among the few recent events Fly sends along.
func crash(m *machine) (event *fly.MachineEvent, exit *fly.MachineExitEvent) {
	for _, e := range m.Events {
		if x := exitOf(e); x != nil && !x.RequestedStop && (event == nil || e.Timestamp > event.Timestamp) {
			event, exit = e, x
		}
	}
	return event, exit
}

// exitOf returns what an event says about the end of a container, or nil.
func exitOf(e *fly.MachineEvent) *fly.MachineExitEvent {
	if e == nil || e.Type != "exit" || e.Request == nil {
		return nil
	}
	if e.Request.ExitEvent == nil && e.Request.MonitorEvent != nil {
		return e.Request.MonitorEvent.ExitEvent
	}
	return e.Request.ExitEvent
}

// looping returns the last exit of a Machine that keeps ending and being started again, or nil. Between two exits such a Machine is starting, or started like any other, so without a health check it has to stay up for a while before it counts as over it.
func looping(m *machine) *fly.MachineExitEvent {
	event, exit := crash(m)
	// flyctl's rule for a crash loop.
	if event == nil || !exit.Restarting || event.Request.RestartCount < 2 {
		return nil
	}
	if at, _ := lastStart(m); ready(m) && (len(checks(m.Config)) > 0 || time.Since(at) >= steady) {
		return nil
	}
	return exit
}

func describeExit(x *fly.MachineExitEvent) string {
	s := fmt.Sprintf("the container exited with code %d", x.ExitCode)
	if x.OOMKilled {
		s += " after running out of memory"
	}
	return s
}

func lastStart(m *machine) (at time.Time, id string) {
	for _, e := range m.Events {
		if e != nil && e.Type != eventMetadata && e.Status == "started" && e.Time().After(at) {
			at, id = e.Time(), e.ID
		}
	}
	return at, id
}

func (j *job) awaitAll(ctx context.Context, steps []*step) error {
	for _, st := range steps {
		if err := j.await(ctx, st); err != nil {
			return err
		}
	}
	return nil
}

// watch follows one Machine until it is healthy or has clearly failed.
type watch struct {
	j        *job
	st       *step
	asked    time.Time // when the Machine was in the state being judged; its answer may have taken long to arrive
	started  time.Time
	startID  string
	resting  time.Time // since when it has not been running
	starts   int
	exits    map[string]bool
	problems []string
}

// await waits until the Machine is healthy, or stopped if the app is paused. It polls instead of using Fly's wait endpoint, because only the Machine itself tells about checks and exits.
func (j *job) await(ctx context.Context, st *step) error {
	w := &watch{j: j, st: st, exits: map[string]bool{}}
	id, name := st.machine.ID, st.machine.resource()
	said := ""
	for deadline := time.Now().Add(healthTimeout); ; {
		w.asked = time.Now()
		m, err := j.t.c.machine(ctx, j.app, id)
		switch s := status(err); {
		case ctx.Err() != nil:
			return fmt.Errorf("stopped waiting for %s: %w", name, ctx.Err())
		case err == nil:
			done, err := w.judge(ctx, m)
			if done || err != nil {
				return err
			}
		case s == http.StatusUnauthorized || s == http.StatusForbidden:
			return err
		default:
			// Any other failure can pass: a replica of the API may not know a new Machine yet, and Fly answers 408 when the host is slow.
			w.problems = []string{name + ": " + err.Error()}
		}
		if now := strings.Join(w.problems, "; "); now != "" && now != said {
			said = now
			j.say(-1, "waiting: %s", now)
		}
		if time.Now().After(deadline) {
			return w.unhealthy(ctx, fmt.Sprintf("%s was not healthy after %s: %s", name, healthTimeout, cmp.Or(said, "no reason given")))
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return fmt.Errorf("stopped waiting for %s: %w", name, err)
		}
	}
}

func (w *watch) judge(ctx context.Context, m *machine) (done bool, err error) {
	j, st, name := w.j, w.st, m.resource()
	if m.HostStatus != "" && m.HostStatus != fly.HostStatusOk {
		w.problems = []string{fmt.Sprintf("Fly cannot reach the host of %s", name)}
		return false, nil
	}
	if m.meta(metaWrite) != metaOf(st.machine.Config, metaWrite) {
		// Replicas of the API can still show the version from before our update. Versions are ULIDs, so a later one is someone else's.
		w.problems = []string{name + ": Fly still shows another version"}
		if m.version() > st.machine.version() {
			return false, fmt.Errorf("%w: %s was changed during the wait", deployer.ErrStale, name)
		}
		return false, nil
	}
	w.problems = []string{fmt.Sprintf("%s is %s", name, m.State)}
	resting := slices.Contains([]string{"stopped", "suspended", "archived"}, m.State)
	if j.paused {
		return resting || m.State == "failed", nil
	}

	event, exit := crash(m)
	if event != nil && (st.touched || !ready(m)) {
		w.exits[event.ID] = true
		w.problems = append(w.problems, fmt.Sprintf("%s: %s", name, describeExit(exit)))
		// flyctl's rule for a crash loop, and our own count in case Fly sends no restart count.
		if exit.ExitCode != 0 && exit.Restarting && event.Request.RestartCount > 1 || len(w.exits) >= 3 {
			return false, w.unhealthy(ctx, fmt.Sprintf("%s keeps crashing: %s", name, describeExit(exit)))
		}
	}

	switch {
	case m.State == "started":
		w.resting = time.Time{}
		st.ran = w.running(m)
		return st.ran, nil
	case resting || m.State == "created":
		if w.resting.IsZero() {
			w.resting = time.Now()
		}
		if resting && mayStop(m.Config) && (!st.mustRun || w.starts > 0 || event != nil) {
			if exit != nil && exit.ExitCode != 0 {
				return false, w.unhealthy(ctx, fmt.Sprintf("%s stopped: %s", name, describeExit(exit)))
			}
			// Fly lists the events of the current version only, so an exit means that this one ran.
			if st.ran = exit != nil; !st.ran && st.touched {
				j.say(st.change, "%s has the new release but is stopped, so whether it works is not known yet", name)
			}
			return true, nil
		}
		// A Machine shows these states briefly during an update, and between a crash and its restart.
		if time.Since(w.resting) < 2*pollInterval {
			return false, nil
		}
		if !st.touched {
			return false, w.unhealthy(ctx, fmt.Sprintf("%s is %s", name, m.State))
		}
		if w.starts == 3 {
			return false, w.unhealthy(ctx, name+" does not stay started")
		}
		w.starts++
		w.resting = time.Time{}
		if _, err := j.t.c.flaps.Start(write(ctx), j.app, m.ID, j.leases.nonce(m.ID)); err != nil {
			w.problems = append(w.problems, err.Error())
		}
		return false, nil
	case slices.Contains([]string{"failed", "launch_failed", "destroying", "destroyed"}, m.State):
		return false, w.unhealthy(ctx, fmt.Sprintf("%s is %s", name, m.State))
	}
	return false, nil
}

// running decides whether a started Machine is healthy.
func (w *watch) running(m *machine) bool {
	at, id := lastStart(m)
	if w.started.IsZero() || id != w.startID {
		w.started, w.startID = time.Now(), id
	}
	up := w.asked.Sub(w.started)
	if !w.st.touched && !at.IsZero() {
		up = max(up, w.asked.Sub(at))
	}
	configured := checks(m.Config)
	if len(configured) == 0 {
		w.problems = []string{m.resource() + " is started; watching that it stays up"}
		return up >= steady
	}
	if !ready(m) {
		if _, w.problems = passing(m); len(w.problems) == 0 {
			w.problems = []string{m.resource() + ": its health check has not run yet"}
		}
		return false
	}
	if !w.st.touched {
		return true
	}
	// Fly does not say whether an update clears the results of the version before it. A result is believed if it is newer than the start, or if the Machine has been up long enough for the check to have failed again.
	recent := !at.IsZero()
	for _, c := range m.Checks {
		recent = recent && c.UpdatedAt != nil && !c.UpdatedAt.Before(at.Truncate(time.Second))
	}
	var longest time.Duration
	for _, c := range configured {
		var total time.Duration
		for _, k := range []string{"grace_period", "interval", "timeout"} {
			if d, err := fly.ParseDuration(c[k]); err == nil {
				total += d.Duration
			}
		}
		longest = max(longest, cmp.Or(total, maxStart))
	}
	w.problems = []string{m.resource() + ": waiting for a health check result from the new version"}
	return recent || up >= longest
}

// unhealthy builds the error for a release that failed, with Fly's reasons and the last log lines.
func (w *watch) unhealthy(ctx context.Context, reason string) error {
	text := reason
	for _, p := range w.problems {
		if !strings.Contains(text, p) {
			text += "; " + p
		}
	}
	if lines := w.j.t.tail(ctx, w.j.app, w.st.machine); len(lines) > 0 {
		text += "\nlast log lines:\n" + strings.Join(lines, "\n")
	}
	return fmt.Errorf("%w: %w", deployer.ErrUnhealthy, errors.New(text))
}
