package dockerhost

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"golang.org/x/crypto/ssh"

	"github.com/nsgo-dev/nsgo-deployer"
)

// fakeServer is an SSH server in front of as much of Docker as an app without a port needs. Its containers run until told otherwise, except those of a release command, whose first argument says how they end.
type fakeServer struct {
	mu         sync.Mutex
	registry   map[string]string // digest by name
	images     map[string]string // ID by name
	containers []*container.InspectResponse
	config     map[string]any    // what every image sets by itself
	commands   []string          // for each release command that was started, its image and the names of the containers beside it
	created    func(name string) // called without the lock before a container is made
	frozen     bool              // it answers no question about a container and stops none
}

const sha = "sha256:"

// digest and imageID name the image that is made of one letter. They differ, as with Docker's older image store.
func digest(letter string) string  { return sha + strings.Repeat(letter, 64) }
func imageID(letter string) string { return sha + "1" + strings.Repeat(letter, 63) }

// fullName is what Docker is asked for when an app says name.
func fullName(name string) string { return "docker.io/library/" + name }

func newFake(t *testing.T) (*fakeServer, *Target) {
	t.Helper()
	f := &fakeServer{registry: map[string]string{}, images: map[string]string{}}
	api := httptest.NewServer(f)
	t.Cleanup(api.Close)
	_, key, _ := ed25519.GenerateKey(nil)
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	conf.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSH(conn, conf, api.Listener.Addr().String())
		}
	}()
	target, err := New(Config{Host: "127.0.0.1", Port: port(ln.Addr().String()), User: "root", Password: deployer.NewSecret("fake-password"), HostKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey()))})
	if err != nil {
		t.Fatal(err)
	}
	target.settle = time.Millisecond
	return f, target
}

// serveSSH connects every channel to addr.
func serveSSH(conn net.Conn, conf *ssh.ServerConfig, addr string) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, conf)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for c := range channels {
		out, err := net.Dial("tcp", addr)
		if err != nil {
			_ = c.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		in, reqs, err := c.Accept()
		if err != nil {
			_ = out.Close()
			continue
		}
		go ssh.DiscardRequests(reqs)
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
	}
}

// command is what becomes of a release command that was just started.
func (f *fakeServer) command(c *container.InspectResponse) {
	beside := c.Image
	for _, other := range f.containers {
		if other != c {
			beside += " " + other.Name
		}
	}
	f.commands = append(f.commands, beside)
	switch c.Config.Cmd[0] {
	case "hang":
	case "fail":
		stop(c, 3)
	case "missing":
		stop(c, 127)
		c.State.Error = "exec: \"missing\": executable file not found in $PATH"
	default:
		stop(c, 0)
	}
}

func stop(c *container.InspectResponse, code int) {
	c.State.Status, c.State.Running, c.State.ExitCode = container.StateExited, false, code
}

// crash ends the container with this name for good.
func (f *fakeServer) crash(t *testing.T, name string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	i := slices.IndexFunc(f.containers, func(c *container.InspectResponse) bool { return c.Name == "/"+name })
	if i < 0 {
		t.Fatalf("there is no container %s", name)
	}
	stop(f.containers[i], 1)
}

// has reports whether an image is on the server.
func (f *fakeServer) has(letter string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.images {
		if id == imageID(letter) {
			return true
		}
	}
	return false
}

// change does something to the server behind our back.
func (f *fakeServer) change(do func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	do()
}

// push makes tags in the registry, each of the image of the same letter.
func (f *fakeServer) push(letters ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range letters {
		f.registry[fullName("app:"+l)] = digest(l)
	}
}

// worker is an app without a port, from the image that push made of letter.
func worker(letter string, replicas int) deployer.App {
	return deployer.App{Name: "app", Image: "app:" + letter, Replicas: &replicas}
}

func planned(t *testing.T, target *Target, app deployer.App) *deployer.Plan {
	t.Helper()
	p, err := target.Plan(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func deployed(t *testing.T, target *Target, app deployer.App) {
	t.Helper()
	if err := planned(t, target, app).Apply(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
}

// interrupted cancels a deploy as soon as its containers run.
func interrupted(t *testing.T, target *Target, app deployer.App) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := planned(t, target, app).Apply(ctx, func(e deployer.Event) {
		if strings.HasPrefix(e.Message, "waiting") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	created, frozen := f.created, f.frozen
	f.mu.Unlock()
	if frozen && strings.Contains(req.URL.Path, "/containers/") {
		switch {
		case strings.HasSuffix(req.URL.Path, "/json"):
			<-req.Context().Done()
			return
		case strings.HasSuffix(req.URL.Path, "/stop"):
			http.Error(w, `{"message":"cannot stop it"}`, http.StatusInternalServerError)
			return
		}
	}
	if created != nil && strings.HasSuffix(req.URL.Path, "/containers/create") {
		created(req.URL.Query().Get("name"))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(code int, msg string) { answer(code, map[string]string{"message": msg}) }
	path := strings.TrimPrefix(req.URL.Path, "/v"+minAPI)
	kind, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	name, verb := rest, ""
	if i := strings.LastIndex(rest, "/"); i >= 0 && req.Method != http.MethodDelete {
		name, verb = rest[:i], rest[i+1:]
	}
	find := func() *container.InspectResponse {
		for _, c := range f.containers {
			if c.ID == name {
				return c
			}
		}
		fail(http.StatusNotFound, "no such container")
		return nil
	}
	switch {
	case path == "/_ping":
		w.Header().Set("Api-Version", minAPI)
	case kind == "networks":
		answer(http.StatusOK, map[string]any{"Name": networkName, "Labels": map[string]string{labelManaged: "true"}})
	case kind == "distribution":
		if d, ok := f.registry[name]; ok {
			answer(http.StatusOK, map[string]any{"Descriptor": map[string]string{"digest": d}})
		} else {
			fail(http.StatusForbidden, "denied")
		}
	case path == "/images/create":
		d := req.URL.Query().Get("tag")
		f.images[req.URL.Query().Get("fromImage")+"@"+d] = imageID(d[len(d)-1:])
	case kind == "images" && req.Method == http.MethodDelete:
		if slices.ContainsFunc(f.containers, func(c *container.InspectResponse) bool { return c.Image == name }) {
			fail(http.StatusConflict, "image is in use")
			return
		}
		for k, id := range f.images {
			if id == name {
				delete(f.images, k)
			}
		}
		answer(http.StatusOK, []any{})
	case kind == "images":
		var tags []string
		id := f.images[name]
		for k, v := range f.images {
			if v == name || v == id {
				id = v
				if !strings.Contains(k, "@") {
					tags = append(tags, k)
				}
			}
		}
		if id == "" {
			fail(http.StatusNotFound, "no such image")
			return
		}
		answer(http.StatusOK, map[string]any{"Id": id, "RepoTags": tags, "Config": f.config})
	case path == "/containers/json":
		list := []container.Summary{}
		var filters struct{ Label map[string]bool }
		_ = json.Unmarshal([]byte(req.URL.Query().Get("filters")), &filters)
		for _, c := range f.containers {
			if slices.ContainsFunc(slices.Collect(maps.Keys(filters.Label)), func(want string) bool {
				k, v, valued := strings.Cut(want, "=")
				have, ok := c.Config.Labels[k]
				return !ok || valued && have != v
			}) {
				continue
			}
			list = append(list, container.Summary{ID: c.ID, Names: []string{c.Name}, ImageID: c.Image, Labels: c.Config.Labels, State: c.State.Status})
		}
		answer(http.StatusOK, list)
	case path == "/containers/create":
		var spec container.CreateRequest
		if err := json.NewDecoder(req.Body).Decode(&spec); err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		if slices.ContainsFunc(f.containers, func(c *container.InspectResponse) bool { return c.Name == "/"+req.URL.Query().Get("name") }) {
			fail(http.StatusConflict, "the name is in use")
			return
		}
		c := &container.InspectResponse{ID: fmt.Sprintf("%064x", time.Now().UnixNano()), Name: "/" + req.URL.Query().Get("name"), Image: spec.Image, Config: spec.Config, HostConfig: spec.HostConfig, State: &container.State{Status: container.StateCreated, StartedAt: "0001-01-01T00:00:00Z"}}
		f.containers = append(f.containers, c)
		answer(http.StatusCreated, container.CreateResponse{ID: c.ID})
	case kind == "containers" && req.Method == http.MethodDelete:
		f.containers = slices.DeleteFunc(f.containers, func(c *container.InspectResponse) bool { return c.ID == name })
		w.WriteHeader(http.StatusNoContent)
	case kind == "containers" && verb == "json":
		if c := find(); c != nil {
			answer(http.StatusOK, c)
		}
	case kind == "containers" && verb == "update":
		if c := find(); c != nil {
			var u container.UpdateConfig
			_ = json.NewDecoder(req.Body).Decode(&u)
			c.HostConfig.RestartPolicy = u.RestartPolicy
			answer(http.StatusOK, container.UpdateResponse{})
		}
	case kind == "containers" && verb == "start":
		if c := find(); c != nil {
			*c.State = container.State{Status: container.StateRunning, Running: true, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}
			if _, ok := c.Config.Labels[labelCommand]; ok {
				f.command(c)
			}
			if c.State.Error != "" {
				fail(http.StatusInternalServerError, c.State.Error)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	case kind == "containers" && verb == "logs":
		if c := find(); c != nil && req.URL.Query().Get("since") == "" {
			for i, text := range []string{"\x1b[32mconnecting\x1b[0m with " + strings.Join(c.Config.Env, " "), "one table changed"} {
				line := fmt.Sprintf("2026-01-01T00:00:0%dZ %s\n", i, text)
				_, _ = w.Write(binary.BigEndian.AppendUint32([]byte{1, 0, 0, 0}, uint32(len(line)))) // standard output
				_, _ = io.WriteString(w, line)
			}
		}
	case kind == "containers" && verb == "stop":
		if c := find(); c != nil {
			stop(c, 0)
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		fail(http.StatusNotFound, "not faked: "+req.Method+" "+path)
	}
}
