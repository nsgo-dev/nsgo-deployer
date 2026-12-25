package dockerhost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"

	"github.com/nsgo-dev/nsgo-deployer"
)

// The integration tests need Docker and run with NSD_DOCKERHOST_TEST=1. With NSD_DOCKERHOST_TEST=graphdriver the server uses Docker's older image store, where image IDs mean something else.
const (
	testVar   = "NSD_DOCKERHOST_TEST"
	testHost  = "nsd-dockerhost-test"
	testImage = "nsd-dockerhost-app"
	regServer = "localhost:5000"
	marker    = "MARKER" // starts every secret value; see (*tester).record
)

// server is the shared Docker-in-Docker host.
var server struct {
	ssh, strictSSH, closedSSH, web string // local addresses
	key, hostKey                   string
	password                       string
}

func TestMain(m *testing.M) {
	if os.Getenv(testVar) == "" {
		os.Exit(m.Run())
	}
	code := 1
	func() {
		defer stopServer()
		if err := startServer(); err != nil {
			fmt.Fprintln(os.Stderr, "test host:", err)
			return
		}
		code = m.Run()
	}()
	os.Exit(code)
}

func docker(stdin io.Reader, args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = stdin, &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("docker %s: %w: %s", args[0], err, stderr.String())
	}
	return strings.TrimSpace(string(out)), err
}

func stopServer() {
	_, _ = docker(nil, "rm", "-fv", testHost)
	images, _ := docker(nil, "images", "-q", testImage)
	if ids := strings.Fields(images); len(ids) > 0 {
		_, _ = docker(nil, append([]string{"rmi", "-f"}, ids...)...)
	}
	_, _ = docker(nil, "rmi", "-f", testHost)
}

func startServer() error {
	stopServer() // left behind by a run that was killed
	pub, priv, _ := ed25519.GenerateKey(nil)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return err
	}
	server.key, server.password = string(pem.EncodeToMemory(block)), marker+"-root-password"
	sshPub, _ := ssh.NewPublicKey(pub)

	file, err := os.Open("testdata/host.Dockerfile")
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := docker(file, "build", "-q", "-t", testHost, "-"); err != nil {
		return err
	}
	dockerd := ""
	if os.Getenv(testVar) == "graphdriver" {
		dockerd = "--feature=containerd-snapshotter=false"
	}
	if _, err := docker(nil, "run", "-d", "--privileged", "--name", testHost, "-e", "DOCKER_TLS_CERTDIR=", "-e", "DOCKERD_ARGS="+dockerd, "-e", "ROOT_PASSWORD="+server.password, "-e", "AUTHORIZED_KEY="+string(ssh.MarshalAuthorizedKey(sshPub)),
		"-p", "127.0.0.1::22", "-p", "127.0.0.1::2222", "-p", "127.0.0.1::2223", "-p", "127.0.0.1::80", testHost); err != nil {
		return err
	}
	for port, addr := range map[string]*string{"22": &server.ssh, "2222": &server.strictSSH, "2223": &server.closedSSH, "80": &server.web} {
		if *addr, err = docker(nil, "port", testHost, port); err != nil {
			return err
		}
	}
	return loadImages()
}

// images are built here, pushed to a private registry on the server, and then removed from it, so that every deploy really pulls.
var images = map[string]string{
	"v1":     "ENV BUILD=v1",
	"v2":     "ENV BUILD=v2",
	"crash":  "ENV BUILD=crash CRASH=1",
	"broken": "ENTRYPOINT [\"/missing\"]",
	"old1":   "ENV BUILD=old1",
	"old2":   "ENV BUILD=old2",
}

func loadImages() error {
	dir, err := os.MkdirTemp("", "nsd-dockerhost")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	build := exec.Command("go", "build", "-ldflags=-s -w", "-o", filepath.Join(dir, "app"), "./testdata/app")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	tags := []string{}
	for tag, line := range images {
		tags = append(tags, testImage+":"+tag)
		file := filepath.Join(dir, tag)
		if err := os.WriteFile(file, []byte("FROM scratch\nCOPY app /app\nENV FROM_IMAGE=yes\nENTRYPOINT [\"/app\"]\n"+line+"\n"), 0o600); err != nil {
			return err
		}
		if _, err := docker(nil, "build", "-q", "-t", testImage+":"+tag, "-f", file, dir); err != nil {
			return err
		}
	}
	saved := filepath.Join(dir, "images.tar")
	if _, err := docker(nil, append([]string{"save", "-o", saved}, tags...)...); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var h *host
	for {
		target, err := New(Config{Host: "127.0.0.1", Port: port(server.ssh), User: "root", PrivateKey: deployer.NewSecret(server.key), HostKey: server.hostKey})
		if err != nil {
			return err
		}
		h, err = target.connect(ctx)
		var unknown *HostKeyError
		if errors.As(err, &unknown) {
			server.hostKey = unknown.Key // what a user does after checking the fingerprint
			continue
		}
		if err == nil {
			break
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return fmt.Errorf("the server did not come up: %w", err)
		}
	}
	defer h.close()
	hash, _ := bcrypt.GenerateFromPassword([]byte(regPassword), bcrypt.MinCost)
	if err := h.run(ctx, "registry:2", client.ContainerCreateOptions{Name: "registry", Config: &container.Config{
		Image: "registry:2", Entrypoint: []string{"sh", "-c", `echo "$USERS" >/users && exec registry serve /etc/docker/registry/config.yml`},
		Env: []string{"USERS=tester:" + string(hash), "REGISTRY_AUTH=htpasswd", "REGISTRY_AUTH_HTPASSWD_REALM=test", "REGISTRY_AUTH_HTPASSWD_PATH=/users"},
	}, HostConfig: &container.HostConfig{NetworkMode: "host"}}); err != nil {
		return err
	}
	tar, err := os.Open(saved)
	if err != nil {
		return err
	}
	defer tar.Close()
	loaded, err := h.docker.ImageLoad(ctx, tar)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, loaded)
	auth, _ := authconfig.Encode(registry.AuthConfig{Username: "tester", Password: regPassword, ServerAddress: regServer})
	for tag := range images {
		local, remote := testImage+":"+tag, image(tag)
		if _, err := h.docker.ImageTag(ctx, client.ImageTagOptions{Source: local, Target: remote}); err != nil {
			return err
		}
		for deadline := time.Now().Add(20 * time.Second); ; {
			push, err := h.docker.ImagePush(ctx, remote, client.ImagePushOptions{RegistryAuth: auth})
			if err == nil {
				err = push.Wait(ctx)
			}
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("push: %w", err)
			}
			if err := sleep(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
		for _, ref := range []string{local, remote} {
			if _, err := h.docker.ImageRemove(ctx, ref, client.ImageRemoveOptions{Force: true}); err != nil {
				return err
			}
		}
	}
	return nil
}

const regPassword = marker + "-registry-password"

func image(tag string) string { return regServer + "/app:" + tag }

// run starts a container that is not ours.
func (h *host) run(ctx context.Context, image string, spec client.ContainerCreateOptions) error {
	if ok, err := h.hasImage(ctx, image); err != nil {
		return err
	} else if !ok {
		pull, err := h.docker.ImagePull(ctx, image, client.ImagePullOptions{})
		if err == nil {
			err = pull.Wait(ctx)
		}
		if err != nil {
			return err
		}
	}
	c, err := h.docker.ContainerCreate(ctx, spec)
	if err != nil {
		return err
	}
	_, err = h.docker.ContainerStart(ctx, c.ID, client.ContainerStartOptions{})
	return err
}

func port(addr string) int {
	_, p, _ := net.SplitHostPort(addr)
	var n int
	_, _ = fmt.Sscan(p, &n)
	return n
}

// tester deploys one app. It records everything that comes out of the library and fails if a secret is in it.
type tester struct {
	*testing.T
	name, domain string
	*Target
	h   *host // for looking and meddling directly
	mu  sync.Mutex
	out strings.Builder
}

func newTester(t *testing.T, name string, edit ...func(*Config)) *tester {
	t.Helper()
	if os.Getenv(testVar) == "" {
		t.Skip("set " + testVar + "=1 to run against a Docker-in-Docker server")
	}
	x := &tester{T: t, name: name, domain: name + ".test"}
	x.Target = x.target(edit...)
	h, err := x.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	x.h = h
	t.Cleanup(func() {
		h.close()
		if out := x.out.String(); strings.Contains(out, marker) || strings.Contains(out, "PRIVATE KEY") {
			t.Errorf("a secret leaked:\n%s", out)
		}
	})
	return x
}

func (x *tester) target(edit ...func(*Config)) *Target {
	x.Helper()
	cfg := Config{Host: "127.0.0.1", Port: port(server.ssh), User: "root", PrivateKey: deployer.NewSecret(server.key), HostKey: server.hostKey, Domains: []string{x.domain}, DisableTLS: true, TimeoutSeconds: 20,
		Registry: &Registry{Server: regServer, Username: "tester", Password: deployer.NewSecret(regPassword)}}
	for _, e := range edit {
		e(&cfg)
	}
	t, err := New(cfg)
	if err != nil {
		x.Fatal(err)
	}
	return t
}

// app is an app that works, with a secret.
func (x *tester) app(edit ...func(*deployer.App)) deployer.App {
	a := deployer.App{Name: x.name, Image: image("v1"), Env: map[string]string{"NOTE": "first"}, Secrets: map[string]deployer.Secret{"TOKEN": deployer.NewSecret(marker + "-token-1")}, Port: 8080, HealthPath: "/healthz"}
	for _, e := range edit {
		e(&a)
	}
	return a
}

func (x *tester) record(v any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	fmt.Fprintf(&x.out, "%+v\n", v)
}

func (x *tester) plan(app deployer.App) *deployer.Plan {
	x.Helper()
	p, err := x.Plan(x.Context(), app)
	if err != nil {
		x.Fatalf("plan: %v", err)
	}
	return x.seen(p)
}

func (x *tester) seen(p *deployer.Plan) *deployer.Plan {
	for _, c := range p.Changes {
		x.record(c)
		x.record(string(c.Native))
	}
	x.record(p.Warnings)
	return p
}

func (x *tester) apply(p *deployer.Plan) error {
	err := p.Apply(x.Context(), func(e deployer.Event) { x.record(e) })
	x.record(chain(err))
	return err
}

// deploy plans and applies, and checks that nothing is left to do.
func (x *tester) deploy(app deployer.App) *deployer.Plan {
	x.Helper()
	p := x.plan(app)
	if err := x.apply(p); err != nil {
		x.Fatalf("apply: %v", err)
	}
	x.settled(app)
	return p
}

// settled checks that planning again finds nothing to do, and that applying that works.
func (x *tester) settled(app deployer.App) {
	x.Helper()
	p := x.plan(app)
	if !p.Empty() {
		x.Fatalf("the plan is not empty afterwards: %s", resources(p))
	}
	if err := x.apply(p); err != nil {
		x.Fatalf("applying an empty plan: %v", err)
	}
}

func (x *tester) destroy() {
	x.Helper()
	p, err := x.PlanDestroy(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	if err := x.apply(x.seen(p)); err != nil {
		x.Fatalf("destroy: %v", err)
	}
	if s := x.status(); s.State != deployer.Absent {
		x.Fatalf("after destroy: %+v", s)
	}
	if names := x.containers(); len(names) > 0 {
		x.Fatalf("left behind: %v", names)
	}
}

func (x *tester) status() deployer.Status {
	x.Helper()
	s, err := x.Status(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	x.record(s)
	return s
}

func (x *tester) releases() []deployer.Release {
	x.Helper()
	r, err := x.Releases(x.Context(), x.name)
	if err != nil {
		x.Fatal(err)
	}
	x.record(r)
	return r
}

// containers returns the names of the app's containers.
func (x *tester) containers() []string {
	x.Helper()
	res, err := x.h.docker.ContainerList(context.WithoutCancel(x.Context()), client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", labelApp+"="+x.name)})
	if err != nil {
		x.Fatal(err)
	}
	var out []string
	for _, c := range res.Items {
		out = append(out, strings.TrimPrefix(c.Names[0], "/"))
	}
	slices.Sort(out)
	return out
}

// get asks the app through the proxy.
func (x *tester) get(path string) (int, string) {
	x.Helper()
	code, body, err := get(x.domain, path)
	if err != nil {
		x.Fatal(err)
	}
	return code, body
}

// web reuses its connections: a new one per request would use up the local ports.
var web = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func get(domain, path string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+server.web+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Host = domain
	resp, err := web.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

func (x *tester) serves(want string) {
	x.Helper()
	if code, body := x.get("/"); code != 200 || !strings.HasPrefix(body, want+" ") {
		x.Fatalf("got %d %q, want %q", code, body, want)
	}
}

func resources(p *deployer.Plan) string {
	var out []string
	for _, c := range p.Changes {
		out = append(out, fmt.Sprintf("%s %s %+v", c.Action, c.Resource, c.Fields))
	}
	return strings.Join(out, "\n")
}

// line is a connection to the server that can be cut, like a phone that loses its network or a program that is killed.
type line struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
	cut   bool
	// frozen swallows everything without closing, like a phone that left the network.
	frozen atomic.Bool
}

// pipe copies until either end closes.
func (l *line) pipe(to, from net.Conn) {
	defer to.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		if !l.frozen.Load() {
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func newLine(t *testing.T) *line {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &line{Listener: ln}
	t.Cleanup(l.Cut)
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", server.ssh)
			if err != nil {
				_ = in.Close()
				continue
			}
			l.mu.Lock()
			l.conns = append(l.conns, in, out)
			if l.cut {
				_, _ = in.Close(), out.Close()
			}
			l.mu.Unlock()
			go l.pipe(in, out)
			go l.pipe(out, in)
		}
	}()
	return l
}

func (l *line) Cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cut = true
	_ = l.Close()
	for _, c := range l.conns {
		_ = c.Close()
	}
}
