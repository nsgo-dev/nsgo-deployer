package dockerhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
)

// run is one Apply.
type run struct {
	t       *Target
	h       *host
	l       *live
	say     func(string)      // names what is being done now
	tell    func(string)      // passes on what is only read
	ids     map[string]string // container name to ID
	created []string          // IDs
	revived []string          // IDs of containers that were stopped on purpose before
	pulled  string            // ID of an image this run brought to the server
	oneOff  string            // ID of the container of the release command, as long as it is there
	left    error             // why that container could not be removed after a failure
	alive   func()            // tells the watchdog that something happened
}

func (b *builder) apply(parent context.Context, emit func(deployer.Event)) error {
	h, err := b.t.connect(parent)
	if err != nil {
		return err
	}
	defer h.close()
	h.hide(b.h.secrets...)

	// Nothing here may wait forever: not for a server that is gone, and not for one that answers but does nothing. The wait for health is silent for as long as its own timeout.
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	limit := b.t.stall + b.t.timeout
	watchdog := time.AfterFunc(limit, func() { cancel(fmt.Errorf("nothing happened for %s", limit)) })
	defer watchdog.Stop()
	defer context.AfterFunc(h.lost, func() { cancel(context.Cause(h.lost)) })()

	var r *run
	doing := "reading the state of " + b.l.app
	explain := func(err error) error {
		if ctx.Err() != nil && parent.Err() == nil {
			err = context.Cause(ctx)
		}
		if r != nil {
			err = oneoff.Left(err, "container "+commandName(b.l.app), r.left)
		}
		if !failed(err) {
			err = fmt.Errorf("while %s: %w", doing, err)
		}
		return h.red.Error(err)
	}
	l, err := h.read(ctx, b.l.app)
	if err != nil {
		return explain(err)
	}
	if l.fingerprint() != b.l.fingerprint() {
		return fmt.Errorf("%w: the containers or the route of %s are not the same any more", deployer.ErrStale, b.l.app)
	}
	r = &run{t: b.t, h: h, l: l, ids: map[string]string{}, alive: func() { watchdog.Reset(limit) }}
	for _, c := range l.replicas {
		r.ids[c.name] = c.id
	}
	defer func() { _ = r.dropCommand(parent) }() // the next deploy tries again
	done := map[string]int{}                     // container ID to the finished change that created or started it
	for _, s := range b.steps {
		doing = s.doing
		r.alive()
		r.tell = func(msg string) {
			r.alive()
			emit(deployer.Event{Change: s.change, Message: h.red.String(msg)})
		}
		r.say = func(msg string) {
			doing = msg
			r.tell(msg)
		}
		if err := s.do(ctx, r); err != nil {
			// Only a release that failed is taken down. After a cancelled wait or a lost connection it may still succeed by itself, and planning again cleans up.
			if failed(err) {
				r.alive()
				err = errors.Join(err, r.undo(ctx, func(id string) {
					if i, ok := done[id]; ok {
						c := b.changes[i]
						emit(deployer.Event{Change: i, Undone: true, Message: "undone: " + string(c.Action) + " " + c.Resource})
					}
				}))
			}
			return explain(err)
		}
		if s.change >= 0 {
			c := b.changes[s.change]
			emit(deployer.Event{Change: s.change, Done: true, Message: string(c.Action) + " " + c.Resource})
			for _, id := range slices.Concat(r.created, r.revived) {
				if _, earlier := done[id]; !earlier {
					done[id] = s.change
				}
			}
		}
	}
	return nil
}

// failed reports whether err is a verdict on the release and not on the connection or on us.
func failed(err error) bool {
	return errors.Is(err, deployer.ErrUnhealthy) || errors.Is(err, deployer.ErrReleaseCommand) || errors.Is(err, deployer.ErrStale)
}

// undo removes what this run started, and calls undone with the ID of each container it is finished with. The old release was never touched.
func (r *run) undo(ctx context.Context, undone func(id string)) error {
	var errs []error
	back := func(ids []string, how func(context.Context, string) error) {
		for _, id := range ids {
			if err := how(ctx, id); err != nil {
				errs = append(errs, err)
			} else {
				undone(id)
			}
		}
	}
	back(r.created, r.h.remove)
	back(r.revived, r.h.park)
	if r.pulled != "" {
		errs = append(errs, r.h.removeImage(ctx, r.pulled))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("cleaning up: %w", err)
	}
	return nil
}

// pull brings an image to the server. alive is called for every sign of progress.
func (t *Target) pull(ctx context.Context, h *host, ref string, alive func()) error {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		return err
	}
	auth, err := t.registryAuth(named)
	if err != nil {
		return err
	}
	res, err := h.docker.ImagePull(ctx, ref, client.ImagePullOptions{RegistryAuth: auth})
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	for msg, err := range res.JSONMessages(ctx) {
		if err == nil && msg.Error != nil {
			err = msg.Error
		}
		if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		alive()
	}
	return ctx.Err()
}

// fetch makes sure the image of rel is on the server and fills in its ID.
func (r *run) fetch(ctx context.Context, rel *release) error {
	here := false
	var err error
	if rel.ImageID != "" {
		if here, err = r.h.hasImage(ctx, rel.ImageID); err != nil {
			return err
		}
	}
	if !here {
		named, err := reference.ParseDockerRef(rel.Image)
		if err != nil {
			return err
		}
		if rel.Digest == "" {
			return fmt.Errorf("%w: image %s was removed from the server", deployer.ErrStale, rel.Image)
		}
		// By digest, so what was planned is what runs even if the tag moves now.
		ref := reference.TrimNamed(named).String() + "@" + rel.Digest
		if here, err = r.h.hasImage(ctx, ref); err != nil {
			return err
		}
		if !here {
			r.say("pulling " + rel.Image)
			if err := r.t.pull(ctx, r.h, ref, r.alive); err != nil {
				return err
			}
		}
		img, err := r.h.docker.ImageInspect(ctx, ref)
		if err != nil {
			return err
		}
		rel.ImageID = img.ID
		if !here {
			r.pulled = img.ID
		}
	}
	return nil
}

// create makes a container and starts it, unless it is meant to stay stopped. Docker refuses a name that is taken, so of two deploys that start from the same state only one gets past here.
func (r *run) create(ctx context.Context, spec client.ContainerCreateOptions) error {
	res, err := r.h.docker.ContainerCreate(ctx, spec)
	if errdefs.IsConflict(err) {
		return fmt.Errorf("%w: container %s already exists, so somebody else is deploying", deployer.ErrStale, spec.Name)
	} else if err != nil {
		return err
	}
	r.ids[spec.Name] = res.ID
	r.created = append(r.created, res.ID)
	if len(r.created) == 1 {
		// Somebody may have finished a whole deploy between our look at the server and now, and then the name was free again.
		if err := r.alone(ctx); err != nil {
			return err
		}
		// From here on this container says that the release is under way.
		if err := r.dropCommand(ctx); err != nil {
			r.tell("the container of the release command could not be removed; the next deploy does it: " + err.Error())
		}
	}
	if spec.HostConfig.RestartPolicy.Name == policyStopped {
		return nil
	}
	r.say("starting " + spec.Name)
	return r.launch(ctx, res.ID, spec.Name)
}

// alone checks that the app has the containers we found and those we created, and no others.
func (r *run) alone(ctx context.Context) error {
	res, err := r.h.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", labelApp+"="+r.l.app)})
	if err != nil {
		return err
	}
	want, got := slices.Clone(r.created), []string{}
	for _, c := range r.l.replicas {
		want = append(want, c.id)
	}
	for _, c := range res.Items {
		got = append(got, c.ID)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		return fmt.Errorf("%w: somebody else deployed %s", deployer.ErrStale, r.l.app)
	}
	return nil
}

func (r *run) launch(ctx context.Context, id, name string) error {
	_, err := r.h.docker.ContainerStart(ctx, id, client.ContainerStartOptions{})
	if err == nil {
		return nil
	}
	if errdefs.IsNotFound(err) && r.gone(ctx, id) {
		return fmt.Errorf("%w: somebody removed container %s", deployer.ErrStale, name)
	}
	if _, pingErr := r.h.docker.Ping(ctx, client.PingOptions{}); pingErr != nil {
		return err // the connection is the problem, not the container
	}
	return fmt.Errorf("%w: %s does not start: %w", deployer.ErrUnhealthy, name, err)
}

// gone reports whether a container was removed. Docker also answers "not found" when the program inside the image does not exist.
func (r *run) gone(ctx context.Context, id string) bool {
	_, err := r.h.docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	return errdefs.IsNotFound(err)
}

// start brings back a container of the current release.
func (r *run) start(ctx context.Context, c replica) error {
	if !c.wanted() {
		r.revived = append(r.revived, c.id)
	}
	if err := r.h.setPolicy(ctx, c.id, policyRunning); err != nil {
		return err
	}
	return r.launch(ctx, c.id, c.name)
}

// wait returns once every container is healthy. fresh means some were just started.
func (r *run) wait(ctx context.Context, names []string, rel release, fresh bool) error {
	r.say("waiting until " + strings.Join(names, ", ") + " is healthy")
	deadline := time.Now().Add(r.t.timeout)
	// One good answer to GET /, or a worker that runs, says little: many programs fail a moment later. So unless there is a real health check, all of them must go on for a while without a restart. A container that has crashed before, or that did not work a moment ago, is watched in the same way, because one look may fall between two crashes. This is measured by our own clock, because the server's may differ.
	settling := fresh
	var steady time.Time
	var starts string
	restarts := map[string]int{} // by name, when we first looked; the count goes back to the start of the container's life
	for {
		var waiting error
		asked := time.Now() // an answer may take long, and says nothing about the time after this
		name, now := "", ""
		for _, name = range names {
			res, err := r.h.docker.ContainerInspect(ctx, r.ids[name], client.ContainerInspectOptions{})
			if errdefs.IsNotFound(err) {
				return fmt.Errorf("%w: somebody removed container %s", deployer.ErrStale, name)
			} else if err != nil {
				return err
			}
			now += res.Container.State.StartedAt + " "
			settling = settling || res.Container.RestartCount > 0
			if _, seen := restarts[name]; !seen {
				restarts[name] = res.Container.RestartCount
			}
			if res.Container.RestartCount-restarts[name] >= trialRestarts {
				waiting = crashed(res.Container.State)
				break
			}
			if waiting = r.h.check(ctx, r.t, res.Container, rel); waiting != nil {
				break
			}
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		switch {
		case waiting != nil:
			starts, settling = "", true
		case !settling || rel.HealthPath != "":
			return nil
		case now != starts:
			starts, steady = now, time.Now()
		case asked.Sub(steady) >= r.t.settle:
			return nil
		}
		// A container that already runs well gets its time to settle even if the deadline passes meanwhile.
		if errors.Is(waiting, errCrashed) || time.Now().After(deadline) && (waiting != nil || steady.After(deadline)) {
			if err := r.alone(ctx); err != nil {
				return err // a newer deploy stops our containers, which is no crash
			}
			if waiting == nil {
				waiting = errors.New("keeps restarting")
			}
			return fmt.Errorf("%w: %s: %w%s", deployer.ErrUnhealthy, name, waiting, r.h.lastLines(ctx, r.ids[name]))
		}
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
	}
}

// switchTo sends the traffic to the named containers.
func (r *run) switchTo(ctx context.Context, rev int, names []string, rel release) error {
	targets := make([]string, len(names))
	for i, name := range names {
		targets[i] = target(r.ids[name], rel.Port)
	}
	r.say("switching traffic to " + strings.Join(names, ", "))
	err := r.h.switchTo(ctx, r.l.app, rev, r.t.deployArgs(r.l.app, targets, rel))
	if errors.Is(err, deployer.ErrUnhealthy) {
		err = fmt.Errorf("%w%s", err, r.h.lastLines(ctx, r.ids[names[0]]))
	}
	return err
}

// promote marks the new containers as the current release.
func (r *run) promote(ctx context.Context) error {
	for _, id := range r.created {
		if err := r.h.setPolicy(ctx, id, policyRunning); errdefs.IsNotFound(err) {
			return fmt.Errorf("%w: a newer deploy removed our containers", deployer.ErrStale)
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (h *host) setPolicy(ctx context.Context, id string, policy container.RestartPolicyMode) error {
	_, err := h.docker.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{RestartPolicy: &container.RestartPolicy{Name: policy}})
	return err
}

// park stops a container but keeps it, because it holds the secrets.
func (h *host) park(ctx context.Context, id string) error {
	if err := h.setPolicy(ctx, id, policyStopped); err != nil {
		return err
	}
	_, err := h.docker.ContainerStop(ctx, id, client.ContainerStopOptions{})
	return err
}

func (h *host) stopAll(ctx context.Context, replicas []replica) error {
	errs := make([]error, len(replicas))
	var wg sync.WaitGroup
	for i, r := range replicas {
		wg.Go(func() {
			if _, err := h.docker.ContainerStop(ctx, r.id, client.ContainerStopOptions{}); err != nil && !errdefs.IsNotFound(err) {
				errs[i] = err
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// remove stops a container the normal way, so it can finish what it is doing, and removes it with its anonymous volumes. It is fine if somebody else was quicker.
func (h *host) remove(ctx context.Context, id string) error {
	if _, err := h.docker.ContainerStop(ctx, id, client.ContainerStopOptions{}); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	_, err := h.docker.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if errdefs.IsNotFound(err) || errdefs.IsConflict(err) && strings.Contains(err.Error(), "already in progress") {
		return nil
	}
	return err
}

// disposable reports whether an image is on the server and has no tag.
func (h *host) disposable(ctx context.Context, id string) (bool, error) {
	img, err := h.docker.ImageInspect(ctx, id)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	// The newer image store lists a digest among the tags.
	return err == nil && !slices.ContainsFunc(img.RepoTags, func(s string) bool { return !strings.Contains(s, "@") }), err
}

// removeImage removes an image unless it has a tag or something still uses it.
func (h *host) removeImage(ctx context.Context, id string) error {
	if ok, err := h.disposable(ctx, id); err != nil || !ok {
		return err
	}
	_, err := h.docker.ImageRemove(ctx, id, client.ImageRemoveOptions{PruneChildren: true})
	if errdefs.IsNotFound(err) || errdefs.IsConflict(err) {
		return nil
	}
	return err
}

// lastLines returns the end of a container's output, to explain why it failed.
func (h *host) lastLines(ctx context.Context, id string) string {
	res, err := h.docker.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "10"})
	if err != nil {
		return ""
	}
	defer res.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, res)
	if text := strings.TrimSpace(out.String()); text != "" {
		return "; its last output:\n" + text
	}
	return ""
}
