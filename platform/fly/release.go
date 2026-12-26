package fly

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/superfly/fly-go"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

const (
	// lastReads is how often the output is read again after the command has ended. Log lines arrive a little after they were written.
	lastReads = 5
	// cleanupLimit bounds the removal of the release command's Machine, which also happens when ctx has ended.
	cleanupLimit = 30 * time.Second
)

// releaseMachine is the name of the Machine that runs the release command.
func releaseMachine(app string) string { return app + "-release-command" }

// over reports whether a Machine has ended, or has never started.
func over(m *machine) bool {
	return slices.Contains([]string{"stopped", "suspended", "archived", "failed", "launch_failed", "destroying", "destroyed"}, m.State)
}

// oneOffConfig turns the config of a new release into the one of a Machine that runs args once. It keeps what the command may need, such as env, size and files, and loses all that would bring it traffic, a schedule or the volume of another Machine.
func oneOffConfig(app string, release map[string]any, args []string) (map[string]any, error) {
	cfg, err := clone(release)
	if err != nil {
		return nil, err
	}
	// auto_destroy would take the exit code away before it is read, and Fly may stop a spot Machine at any time.
	for _, k := range []string{"services", "checks", "mounts", "standbys", "schedule", "metrics", "statics", "auto_destroy", "spot"} {
		delete(cfg, k)
	}
	init, _ := clone(cfg["init"])
	delete(init, "exec") // it would run in place of the command
	init["cmd"] = anySlice(args)
	dns, _ := clone(cfg["dns"])
	dns["skip_registration"] = true
	cfg["init"], cfg["dns"], cfg["restart"] = init, dns, map[string]any{"policy": "no"}
	// It has no metaApp, because every Machine with that is a replica. The process group is what flyctl gives its own release commands.
	cfg["metadata"] = map[string]any{metaOneOff: app, "fly_process_group": "fly_app_release_command"}
	return cfg, nil
}

// clearCommands plans the removal of what earlier release commands left behind.
func (j *job) clearCommands() {
	for _, m := range j.snap.commands {
		if !over(m) {
			j.warnings = append(j.warnings, m.resource()+" still runs the release command of another deploy, or of one that was interrupted; this plan can be applied when it has ended")
		}
		j.left = append(j.left, leftover{m, j.change(deployer.Change{Action: deployer.Delete, Resource: m.resource()})})
	}
}

type leftover struct {
	machine *machine
	change  int
}

// dropLeft removes the Machines of earlier release commands. Without force Fly refuses to delete one that runs, so a deploy that starts its command at this very moment keeps it.
func (j *job) dropLeft(ctx context.Context) error {
	for _, l := range j.left {
		err := j.t.c.call(ctx, http.MethodDelete, appPath(j.app, "machines", l.machine.ID), nil, nil, "")
		if err != nil && status(err) != http.StatusNotFound {
			return j.refused(fmt.Errorf("delete %s: %w", l.machine.resource(), err))
		}
		j.done(l.change, "deleted %s", l.machine.resource())
	}
	return nil
}

// completes reports whether applying the plan only completes a release that a Machine already runs. unsure is true if that depends on the secrets that were given, because Fly tells only after writing them whether they are new.
func (j *job) completes(keep []*machine) (yes, unsure bool, err error) {
	for _, m := range keep {
		cfg, err := j.want(m)
		if err != nil {
			return false, false, err
		}
		unpause(cfg)
		if j.paused {
			pause(cfg)
		}
		same, err := j.sameRelease(m, cfg)
		if err != nil {
			return false, false, err
		}
		if !same || m.meta(metaRelease) == "" {
			continue
		}
		had, known := recorded[map[string]string](m.Config, metaSecrets), true
		for _, k := range j.declared {
			if had[k] == "" || had[k] != j.snap.secrets[k] {
				known = false
			}
		}
		if known && len(j.supplied) == 0 {
			return true, false, nil
		}
		unsure = unsure || known
	}
	return false, unsure, nil
}

// planCommand adds the change that runs the release command, if the plan makes a new release. from is a Machine that a new one would copy, or nil.
func (j *job) planCommand(keep []*machine, from *machine) error {
	j.once = -1
	if len(j.args) == 0 {
		return nil
	}
	yes, unsure, err := j.completes(keep)
	if err != nil || yes {
		return err
	}
	cfg, err := j.want(from)
	if err != nil {
		return err
	}
	if comparable(cfg)["mounts"] != nil {
		j.warnings = append(j.warnings, "the release command runs on a Machine of its own, without the volume of "+from.resource())
	}
	if !empty(object(cfg["init"])["entrypoint"]) {
		j.warnings = append(j.warnings, "the Machines have an init.entrypoint, and Fly runs that one with the release command as its arguments")
	}
	if unsure {
		j.warnings = append(j.warnings, "the release command runs only if Fly reports that one of the secret values given is new")
	}
	if j.oneOff, err = oneOffConfig(j.app, cfg, j.args); err != nil {
		return err
	}
	c := deployer.Change{Action: deployer.Create, Resource: "Machine/" + releaseMachine(j.app)}
	shown, _ := clone(j.oneOff)
	delete(shown, "metadata")
	args := make([]string, len(j.args))
	for i, arg := range j.args {
		args[i] = j.t.redactor().String(arg)
		c.Fields = append(c.Fields, deployer.FieldChange{Path: fmt.Sprintf("command[%d]", i), New: diff.Shown(args[i])})
	}
	object(shown["init"])["cmd"] = anySlice(args)
	c.Native = masked(shown, visible(j.env, j.patched, true))
	j.once = j.change(c)
	return nil
}

// runCommand runs the release command. Its Machine stays until dropCommand, which comes after the first Machine of the new release exists: until then it is the only sign for another deploy that this one is under way.
func (j *job) runCommand(ctx context.Context) error {
	m, err := j.createCommand(ctx)
	if err != nil {
		return err
	}
	j.running = m
	if err = j.startCommand(ctx, m); err == nil {
		err = j.follow(ctx, m)
	}
	if err != nil {
		return oneoff.Left(err, m.resource(), j.dropCommand(ctx))
	}
	j.ran = "true"
	j.done(j.once, "the release command has ended with exit code 0")
	return nil
}

// createCommand makes the Machine without starting it, see startCommand.
func (j *job) createCommand(ctx context.Context) (*machine, error) {
	name, writeID := releaseMachine(j.app), uuid.NewV4().String()
	setMeta(j.oneOff, metaWrite, writeID)
	in := map[string]any{"name": name, "region": j.t.cfg.Region, "config": j.oneOff, "skip_launch": true}
	if j.version > 0 {
		in["min_secrets_version"] = j.version
	}
	j.say(j.once, "creating Machine/%s", name)
	got := new(machine)
	err := j.t.c.call(ctx, http.MethodPost, appPath(j.app, "machines"), in, got, "")
	if err != nil && uncertain(err) && ctx.Err() == nil {
		if found := j.find(ctx, writeID); found != nil {
			got, err = found, nil
		}
	}
	if err != nil {
		return nil, j.createRefused(ctx, &step{name: name}, err)
	}
	return got, nil
}

// startCommand starts the Machine of the release command once it is sure that no other deploy runs one.
//
// Two first deploys have no Machine to lease, and Fly enforces unique names only as far as it can, so both may get here. Each looks for the other's Machine after making its own and after a pause that lets every API server hear of it. The older one wins, as in yield.
func (j *job) startCommand(ctx context.Context, mine *machine) error {
	var out oneoff.Output
	last := "Fly has not answered"
	for deadline := time.Now().Add(healthTimeout); time.Now().Before(deadline); {
		if err := sleep(ctx, pollInterval); err != nil {
			return fmt.Errorf("stopped waiting for %s: %w", mine.resource(), err)
		}
		all, err := j.t.c.machines(ctx, j.app)
		if err != nil {
			if !uncertain(err) {
				return err
			}
			last = err.Error()
			continue
		}
		var now *machine
		for _, m := range all {
			switch {
			case m.ID == mine.ID:
				now = m
			case m.meta(metaOneOff) == j.app && !slices.ContainsFunc(j.left, func(l leftover) bool { return l.machine.ID == m.ID }) && older(m, mine):
				return fmt.Errorf("%w: another deploy created %s first", deployer.ErrStale, m.resource())
			case m.meta(metaApp) == j.app && !slices.ContainsFunc(j.snap.ours, func(o *machine) bool { return o.ID == m.ID }):
				// That one has run its command already, and its Machine for that may be gone.
				return fmt.Errorf("%w: another deploy created %s first", deployer.ErrStale, m.resource())
			}
		}
		if now == nil {
			last = "Fly does not list it"
			continue
		}
		if last = "it is " + now.State; now.State != "stopped" && now.State != "created" {
			if over(now) {
				return out.Failed(": " + mine.resource() + " is " + now.State)
			}
			if now.State == "started" || now.State == "starting" {
				return nil // the answer to an earlier start was lost
			}
			continue
		}
		if _, exit := lastExit(now); exit != nil {
			return nil // and it has ended already
		}
		_, err = j.t.c.flaps.Start(write(ctx), j.app, mine.ID, "")
		switch {
		case err == nil:
			return nil
		case status(err) == http.StatusNotFound:
			return fmt.Errorf("%w: somebody removed %s", deployer.ErrStale, mine.resource())
		case uncertain(err), status(err) == http.StatusPreconditionFailed: // it is still being made
			last = err.Error()
		default:
			return out.Failed(": it does not start: " + err.Error())
		}
	}
	return out.Failed(fmt.Sprintf(": it has not started in %s: %s", healthTimeout, last))
}

// lastExit returns the last end of the Machine's container, asked for or not.
func lastExit(m *machine) (event *fly.MachineEvent, exit *fly.MachineExitEvent) {
	for _, e := range m.Events {
		if x := exitOf(e); x != nil && (event == nil || e.Timestamp > event.Timestamp) {
			event, exit = e, x
		}
	}
	return event, exit
}

// follow passes on what the release command writes and returns nil once it has ended with code 0. A command that runs has no limit but ctx, because nobody knows how long a migration takes.
func (j *job) follow(ctx context.Context, mine *machine) error {
	var (
		out     oneoff.Output
		name    = mine.resource()
		begun   = time.Now()
		silent  time.Time // since when Fly does not say how it is doing
		resting time.Time // since when it is stopped without an exit
		missing int
		from    = begun.Add(-10 * time.Minute) // the Machine is new, so no line is from before it
		unread  error
		closed  bool // Fly's own last line about the container has come
	)
	read := func() {
		unread = nil
		for e, err := range j.t.c.entries(ctx, j.app, mine.ID, from, false) {
			if err != nil {
				unread = err
				return
			}
			if at, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil && !at.Before(from) {
				from = at.Add(1) // a page may begin with the line the one before ended with
			}
			closed = closed || strings.Contains(e.Message, "Main child exited")
			if p := e.Meta.Event.Provider; p != "" && p != "app" || vmLine.MatchString(e.Message) {
				continue
			}
			line := j.t.redactor().String(strings.TrimRight(e.Message, "\r\n"))
			j.say(j.once, "%s", out.Add(printable.LogLine(line)))
		}
	}
	failed := func(why string) error {
		if unread != nil {
			why += fmt.Sprintf(", and its log cannot be read (%v)", unread)
		}
		return out.Failed(why)
	}
	for {
		m, err := j.t.c.machine(ctx, j.app, mine.ID)
		s := status(err)
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("stopped waiting for the release command: %w", ctx.Err())
		case s == http.StatusNotFound:
			// One API server may not have heard of a new Machine yet, but not three times.
			if missing++; missing == 3 {
				return fmt.Errorf("%w: somebody removed %s", deployer.ErrStale, name)
			}
		case err != nil:
			// The command goes on without us, and to stop a migration because of a short interruption would do harm.
			if silent.IsZero() {
				silent = time.Now()
			}
			if s == http.StatusUnauthorized || s == http.StatusForbidden || time.Since(silent) >= healthTimeout {
				return fmt.Errorf("fly does not say how the release command is doing: %w", err)
			}
		default:
			silent, missing = time.Time{}, 0
			_, exit := lastExit(m)
			for n := 0; ; n++ {
				read()
				if exit == nil || closed || n == lastReads || ctx.Err() != nil {
					break
				}
				_ = sleep(ctx, pollInterval)
			}
			if exit != nil {
				switch {
				case exit.RequestedStop:
					return failed(": somebody stopped " + name)
				case exit.OOMKilled:
					return failed(oneoff.Exited(exit.ExitCode, "it ran out of memory"))
				case exit.ExitCode != 0:
					return failed(oneoff.Exited(exit.ExitCode, ""))
				}
				return nil
			}
			at, _ := lastStart(m)
			switch {
			case !over(m):
				resting = time.Time{}
				if at.IsZero() && m.State != "started" && time.Since(begun) >= healthTimeout {
					return failed(fmt.Sprintf(": it has not started in %s: %s is %s", healthTimeout, name, m.State))
				}
			case resting.IsZero():
				resting = time.Now()
			case time.Since(resting) >= maxStart:
				return failed(fmt.Sprintf(": %s is %s, and Fly does not say how it ended", name, m.State))
			}
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return fmt.Errorf("stopped waiting for the release command: %w", err)
		}
	}
}

// dropCommand removes the Machine of the release command, if there is one, even when ctx has ended.
func (j *job) dropCommand(ctx context.Context) error {
	m := j.running
	if m == nil {
		return nil
	}
	j.running = nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	return j.remove(ctx, m)
}

// commandOver removes the Machine of a release command that has done its work. The release does not fail if it stays, because the next deploy removes it.
func (j *job) commandOver(ctx context.Context) {
	if err := j.dropCommand(ctx); err != nil {
		j.say(-1, "the Machine of the release command could not be removed; the next deploy does it: %v", err)
	}
}
