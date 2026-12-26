package dockerhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	proxyName   = "nsgo-deployer-proxy" // container and volume
	networkName = "nsgo-deployer"
	// proxyImage is pinned by digest because every app on the server depends on it. The scripts below use its command line, its sh and its flock.
	proxyImage = "docker.io/basecamp/kamal-proxy:v0.10.5@sha256:c148dadc4ff3dd24059421f0daa437c0aa2c963a3c532d205f989714cc4ee881"
	proxyData  = "/home/kamal-proxy/.config/kamal-proxy"

	// switchTimeout is short because we have already seen the containers answer.
	switchTimeout = 15 * time.Second
	drainTimeout  = 30 * time.Second
	// proxyTimeout is how long the proxy may take to come up.
	proxyTimeout = 15 * time.Second
)

// route is what kamal-proxy list --json reports for one app.
type route struct {
	Hosts   []string `json:"hosts"` // "*" is any host
	TLS     bool     `json:"tls"`
	Targets []string `json:"targets"`
}

const (
	// listScript prints the highest revision the app was switched to, then all routes.
	listScript = `cat "$1/revisions/$2" 2>/dev/null || echo 0; exec kamal-proxy list --json`

	// saveRoutes makes the proxy write all its routes to disk once more, by resuming an app that cannot exist. Up to version 0.10.5 the proxy lets two commands write them at the same moment, and the older list can win: an app is then gone after the next restart. The last script to get here has the disk to itself, because every other command has ended.
	saveRoutes = `(flock -w 90 8 && kamal-proxy resume _) 8>"$d/.lock" >/dev/null 2>&1`

	// switchScript changes the route of one app, unless a newer release already did. The proxy cannot refuse an older deploy that finishes late, so the revision is checked here, under a lock on the server. The lock does not outlive the script, and the script ends by itself when our connection breaks.
	switchScript = `d=$1/revisions app=$2 rev=$3; shift 3
mkdir -p "$d" && exec 9>"$d/$app.lock" && flock -w 90 9 || exit 1
[ "$rev" -ge "$(cat "$d/$app" 2>/dev/null || echo 0)" ] || exit 75
kamal-proxy "$@"; code=$?
[ $code -ne 0 ] || echo "$rev" >"$d/$app" || code=1
` + saveRoutes + `
exit $code`
	exitSuperseded = 75

	// forgetScript removes every trace of an app from the proxy.
	forgetScript = `d=$1/revisions app=$2; mkdir -p "$d" && exec 9>"$d/$app.lock" && flock -w 90 9 || exit 1
out=$(kamal-proxy remove "$app" 2>&1) || case $out in *"service not found"*) ;; *) echo "$out"; exit 1;; esac
rm -f "$d/$app" "$d/$app.lock"
` + saveRoutes + `
exit 0`
)

// exec runs a script in the proxy container and returns its output and exit code. If ctx ends, the script keeps running.
func (h *host) exec(ctx context.Context, script string, args ...string) (string, int, error) {
	cmd := append([]string{"sh", "-c", script, "sh", proxyData}, args...)
	e, err := h.docker.ExecCreate(ctx, proxyName, client.ExecCreateOptions{AttachStdout: true, AttachStderr: true, Cmd: cmd})
	if err != nil {
		return "", 0, err
	}
	a, err := h.docker.ExecAttach(ctx, e.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", 0, err
	}
	stop := context.AfterFunc(ctx, a.Close)
	defer a.Close()
	var out bytes.Buffer
	_, err = stdcopy.StdCopy(&out, &out, a.Reader)
	if !stop() {
		return "", 0, context.Cause(ctx)
	}
	if err != nil {
		return "", 0, err
	}
	res, err := h.docker.ExecInspect(ctx, e.ID, client.ExecInspectOptions{})
	if err == nil && res.Running {
		err = errors.New("lost the connection to a command in the proxy container")
	}
	return strings.TrimSpace(out.String()), res.ExitCode, err
}

// routes asks the proxy for its routes. It waits a little, because the proxy may have just been started.
func (h *host) routes(ctx context.Context, app string) (map[string]route, int, error) {
	deadline := time.Now().Add(proxyTimeout)
	for {
		out, code, err := h.exec(ctx, listScript, app)
		if err != nil {
			return nil, 0, fmt.Errorf("proxy: %w", err)
		}
		if code == 0 {
			first, list, _ := strings.Cut(out, "\n")
			fence, err := strconv.Atoi(first)
			routes := map[string]route{}
			if err == nil {
				err = json.Unmarshal([]byte(list), &routes)
			}
			if err != nil {
				return nil, 0, fmt.Errorf("proxy: unexpected answer to list: %w", err)
			}
			return routes, fence, nil
		}
		if time.Now().After(deadline) {
			return nil, 0, fmt.Errorf("proxy does not answer: %s", out)
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return nil, 0, err
		}
	}
}

// deployArgs is the kamal-proxy command that sends the app's traffic to targets. The proxy waits until every one of them is healthy, switches, and then lets the requests on the old ones finish.
func (t *Target) deployArgs(app string, targets []string, rel release) []string {
	args := []string{"deploy", app, "--health-check-path", healthPath(rel), "--deploy-timeout", switchTimeout.String(), "--drain-timeout", drainTimeout.String()}
	for _, to := range targets {
		args = append(args, "--target", to)
	}
	for _, d := range t.cfg.Domains {
		args = append(args, "--host", d)
	}
	if t.tls() {
		args = append(args, "--tls")
	}
	if d := t.healthHost(); d != "" {
		args = append(args, "--health-check-host", d)
	}
	return args
}

// wantRoute is the route the app should have. Hosts and targets are sorted.
func (t *Target) wantRoute(targets []string) route {
	hosts := slices.Sorted(slices.Values(t.cfg.Domains))
	if len(hosts) == 0 {
		hosts = []string{"*"}
	}
	return route{Hosts: hosts, TLS: t.tls(), Targets: slices.Sorted(slices.Values(targets))}
}

// switchTo runs a kamal-proxy command for the app as revision rev.
func (h *host) switchTo(ctx context.Context, app string, rev int, args []string) error {
	out, code, err := h.exec(ctx, switchScript, append([]string{app, strconv.Itoa(rev)}, args...)...)
	switch {
	case err != nil:
		return fmt.Errorf("proxy: %w", err)
	case code == exitSuperseded:
		return fmt.Errorf("%w: a newer release is already serving", deployer.ErrStale)
	case strings.Contains(out, "failed to become healthy"):
		return fmt.Errorf("%w: proxy: %s", deployer.ErrUnhealthy, out)
	case strings.Contains(out, "host settings conflict"):
		return fmt.Errorf("proxy: another app on this server already serves one of the domains: %s", out)
	case code != 0:
		return fmt.Errorf("proxy: %s (exit code %d)", out, code)
	}
	return nil
}

// portConflict explains what else uses the ports the proxy needs, or returns nil.
func (h *host) portConflict(ctx context.Context, l *live) error {
	for _, port := range []uint16{80, 443} {
		what := l.portUsers[port]
		if what != "" {
			what = "container " + what
		} else {
			dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			c, err := h.ssh.DialContext(dialCtx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
			cancel()
			if err != nil {
				continue // nothing answers, or we may not look; starting the proxy will tell
			}
			_ = c.Close()
			what = "another program on the server, such as nginx or Apache,"
		}
		return fmt.Errorf("the proxy needs ports 80 and 443, but %s already uses port %d; stop it or move it to another port", what, port)
	}
	return nil
}

func (h *host) ensureNetwork(ctx context.Context) error {
	_, err := h.docker.NetworkCreate(ctx, networkName, client.NetworkCreateOptions{Labels: map[string]string{labelManaged: "true"}})
	if errdefs.IsConflict(err) {
		return nil // another app was quicker
	}
	return err
}

// proxySpec is the shared proxy container. Its volume keeps certificates and routes over a restart.
func proxySpec() client.ContainerCreateOptions {
	ports := network.PortMap{}
	exposed := network.PortSet{}
	for _, p := range []string{"80", "443"} {
		port := network.MustParsePort(p + "/tcp")
		exposed[port] = struct{}{}
		ports[port] = []network.PortBinding{{HostPort: p}}
	}
	return client.ContainerCreateOptions{
		Name:   proxyName,
		Config: &container.Config{Image: proxyImage, ExposedPorts: exposed, Labels: map[string]string{labelManaged: proxyImage}},
		HostConfig: &container.HostConfig{
			NetworkMode:   networkName,
			PortBindings:  ports,
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig:     logConfig(),
			Mounts:        []mount.Mount{{Type: mount.TypeVolume, Source: proxyName, Target: proxyData, VolumeOptions: &mount.VolumeOptions{Labels: map[string]string{labelManaged: "true"}}}},
		},
	}
}

// ensureProxy creates the proxy if needed, starts it and waits until it answers. Two apps may do this at once.
func (t *Target) ensureProxy(ctx context.Context, h *host, say func(string), alive func()) error {
	if ok, err := h.hasImage(ctx, proxyImage); err != nil {
		return err
	} else if !ok {
		say("pulling " + proxyImage)
		if err := t.pull(ctx, h, proxyImage, alive); err != nil {
			return err
		}
	}
	for deadline := time.Now().Add(proxyTimeout); ; {
		if _, err := h.docker.ContainerCreate(ctx, proxySpec()); err != nil && !errdefs.IsConflict(err) {
			return fmt.Errorf("proxy: %w", err)
		}
		_, err := h.docker.ContainerStart(ctx, proxyName, client.ContainerStartOptions{})
		if err == nil {
			break
		}
		if msg := err.Error(); strings.Contains(msg, "already allocated") || strings.Contains(msg, "address already in use") {
			// Left behind, it would try to take the ports again after a reboot.
			_, _ = h.docker.ContainerRemove(ctx, proxyName, client.ContainerRemoveOptions{Force: true})
			return fmt.Errorf("the proxy needs ports 80 and 443, but something else on the server uses one of them; stop it or move it to another port: %w", err)
		}
		// Docker reserves the name before the container exists, so while another app creates the proxy it is neither free nor there.
		if !errdefs.IsNotFound(err) || time.Now().After(deadline) {
			return fmt.Errorf("proxy: %w", err)
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	_, _, err := h.routes(ctx, "")
	return err
}

// forget removes the route of an app and what the proxy volume knows about it.
func (h *host) forget(ctx context.Context, app string) error {
	out, code, err := h.exec(ctx, forgetScript, app)
	if err == nil && code != 0 {
		err = fmt.Errorf("%s (exit code %d)", out, code)
	}
	if err != nil {
		return fmt.Errorf("proxy: %w", err)
	}
	return nil
}

func (h *host) hasVolume(ctx context.Context) (bool, error) {
	v, err := h.docker.VolumeInspect(ctx, proxyName, client.VolumeInspectOptions{})
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil && v.Volume.Labels[labelManaged] != "", err
}

// removeProxy removes the proxy with its routes and certificates, unless another app has appeared.
func (h *host) removeProxy(ctx context.Context) error {
	apps, err := h.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", labelApp)})
	if err != nil {
		return err
	}
	if len(apps.Items) > 0 {
		return fmt.Errorf("%w: another app now uses the proxy", deployer.ErrStale)
	}
	c, err := h.docker.ContainerInspect(ctx, proxyName, client.ContainerInspectOptions{})
	if err == nil {
		if _, err := h.docker.ContainerRemove(ctx, proxyName, client.ContainerRemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
			return err
		}
		if err := h.removeImage(ctx, c.Container.Image); err != nil {
			return err
		}
	} else if !errdefs.IsNotFound(err) {
		return err
	}
	if _, err := h.docker.VolumeRemove(ctx, proxyName, client.VolumeRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

func (h *host) removeNetwork(ctx context.Context, say func(string)) error {
	_, err := h.docker.NetworkRemove(ctx, networkName, client.NetworkRemoveOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil && strings.Contains(err.Error(), "active endpoints") {
		say("the network stays, because a container that is not ours is still connected to it")
		return nil
	}
	return err
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(d):
		return nil
	}
}
