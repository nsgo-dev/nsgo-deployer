package dockerhost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	labelManaged  = "nsgo-deployer.managed"  // on the shared proxy, its network and its volume
	labelApp      = "nsgo-deployer.app"      // on every container of an app
	labelRevision = "nsgo-deployer.revision" // counts up with every release; also in the name
	labelRelease  = "nsgo-deployer.release"  // a release as JSON
	labelHistory  = "nsgo-deployer.history"  // the releases before it as JSON, newest first
)

// release is one running configuration, as written into labels. It never holds a secret value.
//
// The history lives on the running containers rather than on a stopped container per release, because docker system prune, which many servers run from cron, deletes stopped containers. An old image that was pruned is pulled again by digest.
type release struct {
	ID         string            `json:"id"`
	Time       time.Time         `json:"time"`
	Image      string            `json:"image"`             // as declared
	Digest     string            `json:"digest,omitempty"`  // in the registry; empty for an image that exists only on the server
	ImageID    string            `json:"imageID"`           // on the server
	Env        map[string]string `json:"env,omitempty"`     // declared variables
	Secrets    []string          `json:"secrets,omitempty"` // names of declared secrets
	Kept       []string          `json:"kept,omitempty"`    // names found on the server that nobody declared
	Command    []string          `json:"command,omitempty"` // empty: the image's own CMD
	Port       int               `json:"port,omitempty"`
	HealthPath string            `json:"healthPath,omitempty"`
	MemoryMB   int               `json:"memoryMB,omitempty"`
	CPUs       float64           `json:"cpus,omitempty"`
	RanCommand bool              `json:"ranCommand,omitempty"` // it began with a release command
	NeverRan   bool              `json:"neverRan,omitempty"`   // only in a history: it had 0 replicas until the next release came
}

// The restart policy says what we want from a container. It can be changed in place, unlike a label.
const (
	policyTrial   = container.RestartPolicyOnFailure     // not healthy yet: gives up after a few crashes and does not come back after a reboot
	policyRunning = container.RestartPolicyUnlessStopped // part of the current release
	policyStopped = container.RestartPolicyDisabled      // stopped on purpose, with 0 replicas
	trialRestarts = 3
)

// replica is one container of an app.
type replica struct {
	id, name   string
	rev, index int
	policy     container.RestartPolicyMode
	info       container.InspectResponse
	rel        release
	history    []release
}

func (r replica) wanted() bool { return r.policy != policyStopped }

func (r replica) up() bool {
	return r.info.State != nil && (r.info.State.Running || r.info.State.Restarting)
}

// ran reports whether the container was ever started. Docker writes year 1 for one that was not.
func (r replica) ran() bool {
	if r.info.State == nil {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, r.info.State.StartedAt)
	return err == nil && !at.IsZero()
}

// target is how the proxy reaches a container. Docker resolves the short ID on the network, and unlike a name it is never used again, so a late switch can never hit a newer container.
func target(id string, port int) string { return id[:12] + ":" + strconv.Itoa(port) }

type proxyState string

const (
	proxyAbsent  proxyState = "absent"
	proxyStopped proxyState = "stopped"
	proxyRunning proxyState = "running"
)

// live is everything on the server that matters to one app.
type live struct {
	app        string
	replicas   []replica // by revision, then index
	commands   []oneOff  // what is left of release commands
	cur        int       // revision of the current release; 0 is none
	foreign    *container.InspectResponse
	others     bool // another app is on this server
	network    bool
	proxy      proxyState
	proxyImage string
	routes     map[string]route // by app
	fence      int              // highest revision the proxy was switched to
	portUsers  map[uint16]string
	// imagesInUse has the IDs of images that other containers use, or that other apps can roll back to.
	imagesInUse map[string]bool
}

func (l *live) current() []replica {
	var out []replica
	for _, r := range l.replicas {
		if r.rev == l.cur {
			out = append(out, r)
		}
	}
	return out
}

func (l *live) wanted() int {
	n := 0
	for _, r := range l.current() {
		if r.wanted() {
			n++
		}
	}
	return n
}

// releases returns the current release and its history, newest first.
func (l *live) releases() []release {
	cur := l.current()
	if len(cur) == 0 {
		return nil
	}
	rel := cur[0].rel
	rel.NeverRan = !slices.ContainsFunc(cur, replica.ran)
	return append([]release{rel}, cur[0].history...)
}

// leftovers returns the releases of containers that a deploy left behind when it broke off. No history mentions them.
func (l *live) leftovers() []release {
	var out []release
	for _, o := range l.commands {
		out = append(out, o.rel)
	}
	for _, r := range l.replicas {
		if r.rev != l.cur {
			out = append(out, r.rel)
		}
	}
	return out
}

func (l *live) nextRevision() int {
	n := l.fence
	for _, r := range l.replicas {
		n = max(n, r.rev)
	}
	return n + 1
}

// fingerprint covers what a plan is based on. Whether a container is running is left out, so a crash loop never blocks its own fix.
func (l *live) fingerprint() string {
	var b strings.Builder
	for _, r := range l.replicas {
		fmt.Fprintln(&b, r.id, r.policy, r.info.HostConfig.Memory, r.info.HostConfig.NanoCPUs)
	}
	for _, o := range l.commands {
		fmt.Fprintln(&b, o.id)
	}
	if l.foreign != nil {
		fmt.Fprintln(&b, "foreign", l.foreign.ID)
	}
	r := l.routes[l.app]
	fmt.Fprintln(&b, l.fence, r.Hosts, r.TLS, r.Targets)
	return b.String()
}

var ourNames = regexp.MustCompile(`^(.+)\.([1-9][0-9]*)\.([1-9][0-9]*)$`)

func containerName(app string, rev, index int) string {
	return fmt.Sprintf("%s.%d.%d", app, rev, index)
}

// read collects the live state. It writes nothing, and remembers every secret value it sees so that no message can repeat one.
func (h *host) read(ctx context.Context, app string) (*live, error) {
	l := &live{app: app, proxy: proxyAbsent, routes: map[string]route{}, portUsers: map[uint16]string{}, imagesInUse: map[string]bool{}}
	all, err := h.docker.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	for _, c := range all.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		owner, ours := c.Labels[labelApp]
		if of, ok := c.Labels[labelCommand]; ok {
			if of == app {
				l.commands = append(l.commands, h.oneOff(c.ID, name, c.State, c.Labels))
			} else {
				l.others = true
				l.imagesInUse[c.ImageID] = true
			}
			continue
		}
		if name == proxyName {
			if c.Labels[labelManaged] == "" {
				return nil, fmt.Errorf("%w: container %s; remove or rename it, because this library needs the name", deployer.ErrNotOwned, name)
			}
			l.proxy, l.proxyImage = proxyStopped, c.Labels[labelManaged]
			if c.State == container.StateRunning {
				l.proxy = proxyRunning
			}
			continue
		}
		for _, p := range c.Ports {
			if p.Type == "tcp" && p.PublicPort != 0 {
				l.portUsers[p.PublicPort] = name
			}
		}
		switch m := ourNames.FindStringSubmatch(name); {
		case ours && owner != app:
			l.others = true
			l.imagesInUse[c.ImageID] = true
			var history []release
			_ = json.Unmarshal([]byte(c.Labels[labelHistory]), &history) // if we cannot read it, its images are only pulled again
			for _, rel := range history {
				l.imagesInUse[rel.ImageID] = true
			}
			continue
		case ours:
		case name == app:
		case m != nil && m[1] == app:
			return nil, fmt.Errorf("%w: container %s; remove or rename it, because this library needs the name", deployer.ErrNotOwned, name)
		default:
			l.imagesInUse[c.ImageID] = true
			continue
		}
		res, err := h.docker.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			continue // removed since the list was made
		} else if err != nil {
			return nil, err
		}
		if !ours {
			l.foreign = &res.Container
			continue
		}
		r, err := h.replica(name, res.Container)
		if err != nil {
			return nil, err
		}
		l.replicas = append(l.replicas, r)
	}
	slices.SortFunc(l.replicas, func(a, b replica) int { return cmp.Or(cmp.Compare(a.rev, b.rev), cmp.Compare(a.index, b.index)) })

	nw, err := h.docker.NetworkInspect(ctx, networkName, client.NetworkInspectOptions{})
	switch {
	case errdefs.IsNotFound(err):
	case err != nil:
		return nil, err
	case nw.Network.Labels[labelManaged] == "":
		return nil, fmt.Errorf("%w: network %s; remove it, because this library needs the name", deployer.ErrNotOwned, networkName)
	default:
		l.network = true
	}
	if l.proxy == proxyRunning {
		if l.routes, l.fence, err = h.routes(ctx, app); err != nil {
			return nil, err
		}
	}
	for _, r := range l.replicas {
		// Traffic decides what is current. The policy tells for a worker, and for a switch whose client went away before it could promote the containers.
		if r.policy != policyTrial || slices.Contains(l.routes[app].Targets, target(r.id, r.rel.Port)) {
			l.cur = max(l.cur, r.rev)
		}
	}
	return l, nil
}

// replica reads our labels on a container, and remembers its secret values.
func (h *host) replica(name string, info container.InspectResponse) (replica, error) {
	r := replica{id: info.ID, name: name, info: info, policy: info.HostConfig.RestartPolicy.Name}
	bad := func(what string, err error) (replica, error) {
		return r, fmt.Errorf("container %s has an unreadable %s label: %w", name, what, err)
	}
	labels := info.Config.Labels
	var err error
	if r.rev, err = strconv.Atoi(labels[labelRevision]); err != nil {
		return bad(labelRevision, err)
	}
	if err := json.Unmarshal([]byte(labels[labelRelease]), &r.rel); err != nil {
		return bad(labelRelease, err)
	}
	if err := json.Unmarshal([]byte(labels[labelHistory]), &r.history); err != nil {
		return bad(labelHistory, err)
	}
	if m := ourNames.FindStringSubmatch(name); m != nil {
		r.index, _ = strconv.Atoi(m[3])
	}
	env := envMap(info.Config.Env)
	for _, k := range slices.Concat(r.rel.Secrets, r.rel.Kept) {
		h.hide(env[k])
	}
	return r, nil
}

func envMap(list []string) map[string]string {
	out := make(map[string]string, len(list))
	for _, kv := range list {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

// environment returns the variables somebody set on a container: all of them except those that come from its image. declared names are included even if the image sets the same value.
func (h *host) environment(ctx context.Context, info container.InspectResponse, declared []string) (map[string]string, error) {
	env := envMap(info.Config.Env)
	img, err := h.docker.ImageInspect(ctx, info.Image)
	if errdefs.IsNotFound(err) && len(declared) > 0 {
		maps.DeleteFunc(env, func(k, _ string) bool { return !slices.Contains(declared, k) })
		return env, nil
	} else if err != nil {
		return nil, fmt.Errorf("image of container %s: %w", strings.TrimPrefix(info.Name, "/"), err)
	}
	if img.Config != nil {
		for k, v := range envMap(img.Config.Env) {
			if env[k] == v && !slices.Contains(declared, k) {
				delete(env, k)
			}
		}
	}
	return env, nil
}

func (h *host) hasImage(ctx context.Context, ref string) (bool, error) {
	_, err := h.docker.ImageInspect(ctx, ref)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

var (
	errCrashed  = errors.New("crashed")
	errStarting = errors.New("is still starting")
)

// check returns why a container cannot do its work right now, or nil. It ignores the restart count, which Docker keeps for as long as the container lives: an app that crashed three times in a year is not failing. An app with a port must answer its health request. A worker must be running, and healthy if its image defines a HEALTHCHECK.
func (h *host) check(ctx context.Context, t *Target, info container.InspectResponse, rel release) error {
	s := info.State
	switch {
	case s.Status == container.StateExited || s.Status == container.StateDead:
		return crashed(s)
	case s.Restarting:
		return fmt.Errorf("is restarting (%s)", ending(s))
	case !s.Running || s.Paused:
		return fmt.Errorf("is %s", s.Status)
	case rel.Port == 0:
		if s.Health != nil && s.Health.Status != container.Healthy && s.Health.Status != container.NoHealthcheck {
			return fmt.Errorf("the HEALTHCHECK of its image says %s", s.Health.Status)
		}
		return nil
	}
	ip := address(info)
	if !ip.IsValid() {
		return errStarting
	}
	return h.probe(ctx, ip, rel.Port, healthPath(rel), t.healthHost())
}

func crashed(s *container.State) error { return fmt.Errorf("%w (%s)", errCrashed, ending(s)) }

// ending says how a container's program ended the last time. Docker keeps this until the program runs again.
func ending(s *container.State) string {
	why := fmt.Sprintf("exit code %d", s.ExitCode)
	if s.OOMKilled {
		why += ", out of memory"
	}
	if s.Error != "" {
		why += ", " + s.Error
	}
	return why
}

func address(info container.InspectResponse) netip.Addr {
	if info.NetworkSettings == nil || info.NetworkSettings.Networks[networkName] == nil {
		return netip.Addr{}
	}
	return info.NetworkSettings.Networks[networkName].IPAddress
}

// healthPath is what the proxy asks. It has no check that only opens the port, so without a path the app must answer /. Its own default, /up, exists only in Rails apps.
func healthPath(rel release) string {
	if rel.HealthPath == "" {
		return "/"
	}
	return rel.HealthPath
}

// problems returns one line for each of replicas that is not healthy.
func (h *host) problems(ctx context.Context, t *Target, replicas []replica) []string {
	var out []string
	for _, r := range replicas {
		if err := h.check(ctx, t, r.info, r.rel); err != nil {
			out = append(out, h.red.String(r.name+": "+err.Error()))
		}
	}
	return out
}

// names returns every variable the release sets.
func (r release) names() []string {
	return slices.Concat(slices.Sorted(maps.Keys(r.Env)), r.Secrets, r.Kept)
}

// kind says how the release declares a variable.
func (r release) kind(name string) string {
	if _, ok := r.Env[name]; ok {
		return "env"
	} else if slices.Contains(r.Secrets, name) {
		return "secret"
	}
	return "undeclared"
}

// imageKey tells images apart. Digest and ID of the same image may differ, so only like is compared with like.
func (r release) imageKey() string { return cmp.Or(r.Digest, r.ImageID) }

// values returns the variables the release sets, with the values this container has, to make another one like it.
func (r replica) values() map[string]string {
	env := envMap(r.info.Config.Env)
	out := map[string]string{}
	for _, k := range r.rel.names() {
		out[k] = env[k]
	}
	return out
}
