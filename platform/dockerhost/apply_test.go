package dockerhost

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"golang.org/x/crypto/ssh"

	"github.com/nsgo-dev/nsgo-deployer"
)

// crashes is a Docker daemon in memory, on which every container ends at once after it printed its environment. It has every image already and never runs anything.
type crashes struct {
	mu         sync.Mutex
	network    bool
	containers map[string]*container.InspectResponse // by ID
	stuck      string                                // the name of a container that cannot be removed
}

var apiVersion = regexp.MustCompile(`^/v[0-9.]+/`)

func (d *crashes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	answer := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	missing := func() { answer(http.StatusNotFound, map[string]string{"message": "not found"}) }
	path := apiVersion.ReplaceAllString(r.URL.Path, "/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/_ping":
		w.Header().Set("Api-Version", minAPI)
	case path == "/containers/json":
		list := []container.Summary{}
		for id, c := range d.containers {
			list = append(list, container.Summary{ID: id, Names: []string{c.Name}, Labels: c.Config.Labels, ImageID: c.Image, State: c.State.Status})
		}
		answer(http.StatusOK, list)
	case path == "/containers/create":
		var in container.CreateRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			answer(http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		name := r.URL.Query().Get("name")
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
		d.containers[id] = &container.InspectResponse{ID: id, Name: "/" + name, Image: in.Image, Config: in.Config, HostConfig: in.HostConfig, State: &container.State{Status: container.StateCreated}}
		answer(http.StatusCreated, container.CreateResponse{ID: id})
	case parts[0] == "containers":
		c := d.containers[parts[1]]
		switch {
		case c == nil:
			missing()
		case r.Method == http.MethodDelete && c.Name == "/"+d.stuck:
			answer(http.StatusInternalServerError, map[string]string{"message": "the disk is read-only"})
		case r.Method == http.MethodDelete:
			delete(d.containers, parts[1])
			answer(http.StatusNoContent, nil)
		case parts[2] == "json":
			answer(http.StatusOK, c)
		case parts[2] == "start":
			c.State = &container.State{Status: container.StateExited, ExitCode: 3, StartedAt: "2026-01-01T00:00:00Z"}
			answer(http.StatusNoContent, nil)
		case parts[2] == "stop":
			answer(http.StatusNoContent, nil)
		case parts[2] == "update":
			var in container.UpdateConfig
			_ = json.NewDecoder(r.Body).Decode(&in)
			c.HostConfig.RestartPolicy = in.RestartPolicy
			answer(http.StatusOK, struct{}{})
		case parts[2] == "logs":
			line := fmt.Sprintln("cannot start with", c.Config.Env)
			w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
			_, _ = w.Write(binary.BigEndian.AppendUint32([]byte{1, 0, 0, 0}, uint32(len(line)))) // standard output
			_, _ = io.WriteString(w, line)
		default:
			missing()
		}
	case path == "/networks/create":
		d.network = true
		answer(http.StatusCreated, map[string]string{"Id": "n"})
	case parts[0] == "networks" && d.network:
		answer(http.StatusOK, network.Inspect{Network: network.Network{Name: networkName, Labels: map[string]string{labelManaged: "true"}}})
	case parts[0] == "images":
		answer(http.StatusOK, map[string]string{"Id": "sha256:" + strings.Repeat("b", 64)})
	default: // a registry too, so the image on the server is used
		missing()
	}
}

// server gives any password an SSH connection on which every channel leads to d.
func (d *crashes) server(t *testing.T) *Target {
	t.Helper()
	daemon := httptest.NewServer(d)
	t.Cleanup(daemon.Close)
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	conf.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	forward := func(ch ssh.NewChannel) {
		to, err := net.Dial("tcp", daemon.Listener.Addr().String())
		if err != nil {
			_ = ch.Reject(ssh.ConnectionFailed, err.Error())
			return
		}
		defer to.Close()
		from, reqs, err := ch.Accept()
		if err != nil {
			return
		}
		defer from.Close()
		go ssh.DiscardRequests(reqs)
		go func() { _, _ = io.Copy(to, from); to.Close() }()
		_, _ = io.Copy(from, to)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, conf)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					go forward(ch)
				}
			}()
		}
	}()
	target, err := New(Config{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: "root", Password: deployer.NewSecret(marker + "-password"), HostKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey()))})
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// chain returns the text of err and of every error that unwrapping leads to, which is what an error reporter sends.
func chain(err error) string {
	if err == nil {
		return ""
	}
	text := fmt.Sprintf("%v\n%+v\n", err, err)
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		text += chain(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, next := range e.Unwrap() {
			text += chain(next)
		}
	}
	return text
}

// TestFailedReleaseIsNotDone deploys a release that crashes. What Apply lists as done must still be there after it has cleaned up, and nothing in the error may show the secret the app printed.
func TestFailedReleaseIsNotDone(t *testing.T) {
	t.Parallel()
	d := &crashes{containers: map[string]*container.InspectResponse{}}
	target := d.server(t)
	app := deployer.App{Name: "job", Image: "job:v1", Secrets: map[string]deployer.Secret{"TOKEN": deployer.NewSecret(marker + "-token")}}
	apply := func(replicas int) (done, undone []string, err error) {
		t.Helper()
		app.Replicas = with(replicas)
		p, err := target.Plan(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		err = p.Apply(t.Context(), func(e deployer.Event) {
			if e.Undone {
				undone = append(undone, e.Message)
			}
		})
		if failed, ok := errors.AsType[*deployer.ApplyError](err); ok {
			for _, c := range failed.Done {
				done = append(done, string(c.Action)+" "+c.Resource)
			}
		}
		return done, undone, err
	}
	check := func(what string, replicas int, wantDone, wantUndone []string) {
		t.Helper()
		done, undone, err := apply(replicas)
		if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "TOKEN=[secret]") || strings.Contains(chain(err), marker) {
			t.Errorf("%s: %s", what, chain(err))
		}
		if !slices.Equal(done, wantDone) || !slices.Equal(undone, wantUndone) {
			t.Errorf("%s: done %q, undone %q", what, done, undone)
		}
	}
	check("the first deploy", 2, []string{"create Network/nsgo-deployer"}, []string{"undone: create Container/job.1.1", "undone: create Container/job.1.2"})
	d.mu.Lock()
	if len(d.containers) != 0 {
		t.Errorf("%d containers are left", len(d.containers))
	}
	d.stuck = "job.1.1"
	d.mu.Unlock()
	check("a container that stays", 2, []string{"create Container/job.1.1"}, []string{"undone: create Container/job.1.2"})

	// Stopped on purpose and then started again.
	d.mu.Lock()
	clear(d.containers)
	d.mu.Unlock()
	if _, _, err := apply(0); err != nil {
		t.Fatal(err)
	}
	check("a container that is started", 1, nil, []string{"undone: update Container/job.1.1"})
}
