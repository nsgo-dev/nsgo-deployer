package dockerhost

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
)

// waitOn runs wait for one worker on a server that answers each question about its container with what look returns.
func waitOn(t *testing.T, settle time.Duration, fresh bool, look func(asked int) container.InspectResponse) (err error, asked int) {
	t.Helper()
	id := strings.Repeat("a", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(req.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{ID: id}})
		case strings.HasSuffix(req.URL.Path, "/containers/"+id+"/json"):
			asked++
			_ = json.NewEncoder(w).Encode(look(asked))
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
	err = r.wait(t.Context(), []string{"app.1.1"}, release{}, fresh)
	return err, asked
}

func looks(state container.ContainerState, started string, restarts int) container.InspectResponse {
	return container.InspectResponse{RestartCount: restarts, State: &container.State{Status: state, Running: state == container.StateRunning, Restarting: state == container.StateRestarting, StartedAt: started}}
}

// TestWaitSlowServer has a worker that ends at once on a server that is slow to say so. An answer that took long describes the moment it was asked for, so it must not count as time the worker kept running.
func TestWaitSlowServer(t *testing.T) {
	const settle = time.Second // longer than the pause between two questions
	err, asked := waitOn(t, settle, true, func(asked int) container.InspectResponse {
		if asked == 2 {
			time.Sleep(2 * settle)
		} else if asked > 2 {
			return looks(container.StateExited, "then", 0)
		}
		return looks(container.StateRunning, "then", 0)
	})
	if !errors.Is(err, deployer.ErrUnhealthy) || !errors.Is(err, errCrashed) {
		t.Errorf("got %v after %d questions", err, asked)
	}
}

// TestWaitUntouched waits for a worker that the plan did not start.
func TestWaitUntouched(t *testing.T) {
	for name, c := range map[string]struct {
		look    func(asked int) container.InspectResponse
		healthy bool
		most    int // questions; 0 is any number
	}{
		"never restarted": {func(int) container.InspectResponse { return looks(container.StateRunning, "then", 0) }, true, 1},
		"recovered":       {func(int) container.InspectResponse { return looks(container.StateRunning, "then", 40) }, true, 0},
		"crash loop, up on the first look": {func(asked int) container.InspectResponse {
			if asked%4 == 1 {
				return looks(container.StateRunning, strconv.Itoa(asked), 40+asked/4)
			}
			return looks(container.StateRestarting, "", 40+asked/4)
		}, false, 0},
		"crash loop, up on the fourth look": {func(asked int) container.InspectResponse {
			if asked%4 == 0 {
				return looks(container.StateRunning, strconv.Itoa(asked), 40+asked/4)
			}
			return looks(container.StateRestarting, "", 40+asked/4)
		}, false, 0},
		"up only for a moment": {func(asked int) container.InspectResponse {
			switch asked {
			case 1:
				return looks(container.StateCreated, "", 0)
			case 2:
				return looks(container.StateRunning, "then", 0)
			}
			return looks(container.StateExited, "then", 0)
		}, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err, asked := waitOn(t, time.Second, false, c.look)
			if c.healthy != (err == nil) || !c.healthy && !errors.Is(err, deployer.ErrUnhealthy) || c.most > 0 && asked > c.most {
				t.Errorf("got %v after %d questions", err, asked)
			}
		})
	}
}

// On a slow server the time to become healthy can end between two crashes, and then this is all the user gets to see.
func TestCheckRestarting(t *testing.T) {
	state := &container.State{Status: container.StateRestarting, Running: true, Restarting: true, ExitCode: 3, OOMKilled: true}
	err := (&host{}).check(t.Context(), nil, container.InspectResponse{State: state}, release{})
	if err == nil || !strings.Contains(err.Error(), "is restarting (exit code 3, out of memory)") {
		t.Errorf("got %v", err)
	}
}
