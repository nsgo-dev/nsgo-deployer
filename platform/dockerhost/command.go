package dockerhost

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

// labelCommand holds the app's name on the container of a release command. It has no labelApp, because every container with that one is a replica.
const labelCommand = "nsgo-deployer.release-command"

// cleanupLimit is more than Docker gives a program to end before it kills it.
const cleanupLimit = 30 * time.Second

// commandName is the same for every release, so that Docker lets only one release command of an app exist. No other container of ours has such a name.
func commandName(app string) string { return app + ".release-command" }

// oneOff is a container that an earlier release command left behind.
type oneOff struct {
	id, name string
	running  bool
	rel      release
}

// commandSpec is the container of a new release, made to run args once instead of the app.
func commandSpec(app string, rel release, args []string, env map[string]string) client.ContainerCreateOptions {
	spec := containerSpec(app, commandName(app), 0, rel, nil, env, container.RestartPolicyDisabled)
	spec.Config.Cmd = args
	spec.Config.Healthcheck = &container.HealthConfig{Test: []string{"NONE"}} // the image's own is about the app
	spec.Config.Labels = map[string]string{labelCommand: app, labelRelease: spec.Config.Labels[labelRelease]}
	return spec
}

// command adds the change that runs the release command. rel is completed by the step before it.
func (b *builder) command(args []string, rel *release, values map[string]string) {
	shown := make([]string, len(args))
	c := deployer.Change{Action: deployer.Create, Resource: "Container/" + commandName(b.l.app)}
	for i, arg := range args {
		shown[i] = b.h.red.String(arg)
		c.Fields = append(c.Fields, deployer.FieldChange{Path: fmt.Sprintf("command[%d]", i), New: diff.Shown(arg)})
	}
	spec := commandSpec(b.l.app, *rel, shown, b.masked(*rel, values))
	spec.Config.Image = rel.Image
	delete(spec.Config.Labels, labelRelease) // it repeats the variables
	c.Native = native(spec)
	b.change(c, func(ctx context.Context, r *run) error {
		return r.command(ctx, commandSpec(b.l.app, *rel, args, values))
	})
}

// clearCommands removes what earlier release commands left behind.
func (b *builder) clearCommands(destroy bool) {
	for _, o := range b.l.commands {
		if o.running && !destroy {
			b.warn("container %s still runs the release command of another deploy, or of one that was interrupted; this plan can be applied when it has ended", o.name)
		}
		b.change(deployer.Change{Action: deployer.Delete, Resource: "Container/" + o.name}, func(ctx context.Context, r *run) error {
			res, err := r.h.docker.ContainerInspect(ctx, o.id, client.ContainerInspectOptions{})
			if errdefs.IsNotFound(err) {
				return nil
			} else if err != nil {
				return err
			}
			if res.Container.State.Running && !destroy {
				return fmt.Errorf("%w: container %s runs the release command of another deploy, or of one that was interrupted; wait until it has ended, or remove it if that deploy is gone", deployer.ErrStale, o.name)
			}
			return r.h.remove(ctx, o.id)
		})
	}
}

// command runs the release command and leaves its container for dropCommand once it has succeeded.
//
// Two deploys that planned from the same state must not both run it. The container of the first has the name until the first container of its release exists, so the second gets the name only when it can see that one. That is why we look around between creating the container and starting it.
func (r *run) command(ctx context.Context, spec client.ContainerCreateOptions) error {
	res, err := r.h.docker.ContainerCreate(ctx, spec)
	if errdefs.IsConflict(err) {
		return fmt.Errorf("%w: container %s already exists, so another deploy has started its release command", deployer.ErrStale, spec.Name)
	} else if err != nil {
		return err
	}
	r.oneOff = res.ID
	if err = r.alone(ctx); err == nil {
		err = r.follow(ctx, res.ID, spec.Name)
	}
	if err == nil {
		return nil
	}
	if r.left = r.dropCommand(ctx); r.left == nil && r.pulled != "" && !failed(err) { // undo does it for a verdict
		// No container mentions the image any more, so no later deploy would find it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
		defer cancel()
		_ = r.h.removeImage(ctx, r.pulled)
	}
	return err
}

// dropCommand removes the container of the release command, if there is one, even when ctx has ended.
func (r *run) dropCommand(ctx context.Context) error {
	if r.oneOff == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	err := r.h.remove(ctx, r.oneOff)
	r.oneOff = ""
	return err
}

// follow starts the container of the release command, passes on what it writes and returns nil once it has ended with code 0. It has no limit but ctx, because nobody knows how long a migration takes.
func (r *run) follow(ctx context.Context, id, name string) error {
	var out oneoff.Output
	removed := fmt.Errorf("%w: somebody removed container %s", deployer.ErrStale, name)
	r.tell("starting " + name)
	if _, err := r.h.docker.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		if errdefs.IsNotFound(err) && r.gone(ctx, id) {
			return removed
		}
		if _, pingErr := r.h.docker.Ping(ctx, client.PingOptions{}); pingErr != nil {
			return err // the connection is the problem, not the container
		}
		return out.Failed(": it does not start: " + err.Error())
	}
	var next time.Time
	for {
		// The state is older than the output, so an end that it tells of has all of the output before it.
		res, err := r.h.docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			return removed
		} else if err != nil {
			return err
		}
		for line, err := range r.h.lines(ctx, replica{id: id, name: name}, next) {
			if err != nil {
				return err
			}
			next = line.Time.Add(1) // since includes the moment itself
			r.tell(out.Add(printable.LogLine(r.h.red.String(line.Text))))
		}
		r.alive() // even if it writes nothing
		if s := res.Container.State; s.Status == container.StateExited || s.Status == container.StateDead {
			if s.ExitCode == 0 && !s.OOMKilled && s.Error == "" {
				return nil
			}
			return out.Failed(" with " + ending(s))
		}
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
	}
}

// oneOff reads what an earlier release command left behind.
func (h *host) oneOff(id, name string, state container.ContainerState, labels map[string]string) oneOff {
	o := oneOff{id: id, name: name, running: state == container.StateRunning}
	_ = json.Unmarshal([]byte(labels[labelRelease]), &o.rel) // if we cannot read it, its image stays
	return o
}
