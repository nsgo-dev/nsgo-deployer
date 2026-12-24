package dockerhost

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
)

// TestWaitSlowServer has a worker that ends at once on a server that is slow to say so. An answer that took long describes the moment it was asked for, so it must not count as time the worker kept running.
func TestWaitSlowServer(t *testing.T) {
	const settle = time.Second // longer than the pause between two questions
	id, asked := strings.Repeat("a", 64), 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(req.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{ID: id}})
		case strings.HasSuffix(req.URL.Path, "/containers/"+id+"/json"):
			state := &container.State{Status: container.StateRunning, Running: true, StartedAt: "then"}
			if asked++; asked == 2 {
				time.Sleep(2 * settle)
			} else if asked > 2 {
				state = &container.State{Status: container.StateExited, StartedAt: "then"}
			}
			_ = json.NewEncoder(w).Encode(container.InspectResponse{ID: id, State: state})
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	docker, err := client.New(client.WithHost(strings.Replace(server.URL, "http", "tcp", 1)), client.WithAPIVersion(minAPI))
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	r := &run{t: &Target{timeout: 10 * time.Second, settle: settle}, h: &host{docker: docker}, l: &live{app: "app"}, say: func(string) {}, ids: map[string]string{"app.1.1": id}, created: []string{id}}
	if err := r.wait(t.Context(), []string{"app.1.1"}, release{}, true); !errors.Is(err, deployer.ErrUnhealthy) || !errors.Is(err, errCrashed) {
		t.Errorf("got %v after %d questions", err, asked)
	}
}
