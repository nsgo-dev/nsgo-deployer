package argocd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
)

func TestNew(t *testing.T) {
	conn := &rest.Config{Host: "https://user:" + marker + "@k8s.example.com", BearerToken: bearer, Password: marker}
	for _, bad := range []Config{
		{Repository: "http://git.example.com/acme/deploy"}, {Repository: "https://bot:" + marker + "@git.example.com/acme/deploy"},
		{Application: "Web"}, {ApplicationNamespace: "a.b"}, {Deployment: "UPPER"},
	} {
		bad.REST = conn
		if _, err := New(bad); err == nil || strings.Contains(err.Error(), marker) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	for want, cfg := range map[string]Config{
		"Argo CD application of the app in namespace argocd, Kubernetes at https://k8s.example.com, repository git.example.com/acme/deploy": {Repository: deployAddress},
		"Argo CD application gitops/shop, Kubernetes at https://k8s.example.com":                                                            {Application: "shop", ApplicationNamespace: "gitops"},
		"Argo CD application argocd/shop, Deployment worker, Kubernetes at https://k8s.example.com":                                         {Application: "shop", Deployment: "worker"},
	} {
		cfg.REST = conn
		target, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := target.Destination(); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		var b bytes.Buffer
		slog.New(slog.NewTextHandler(&b, nil)).Info("x", "target", target)
		if text := fmt.Sprintf("%v %+v %#v %s %d", target, target, target, target, target) + b.String(); strings.Contains(text, marker) || strings.Contains(text, bearer) || !strings.Contains(text, want) {
			t.Error(text)
		}
	}
}

func TestPlanDestroy(t *testing.T) {
	w := newWorld(t)
	if _, err := w.target(nil).PlanDestroy(t.Context(), "web"); !errors.Is(err, errors.ErrUnsupported) {
		t.Error(err)
	}
}

func TestStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*world)
		state   deployer.State
		problem string
	}{
		"running":        {func(w *world) {}, deployer.Running, ""},
		"syncing":        {func(w *world) { w.app.Operation = &operation{} }, deployer.Updating, ""},
		"not synced":     {func(w *world) { w.app.Status.Resources[0].Status = "OutOfSync" }, deployer.Updating, ""},
		"other degraded": {func(w *world) { w.app.Status.Health.Status = "Degraded" }, deployer.Running, "Argo CD: Application argocd/web is Degraded, but Deployment/web runs"},
		"sync failed": {func(w *world) {
			w.app.Status.OperationState.Phase, w.app.Status.OperationState.Message = "Failed", "bad "+marker+"\x1b[2K"
		}, deployer.Running, "Argo CD: the last sync failed: bad [secret]"},
		"condition": {func(w *world) {
			w.app.Status.OperationState.Phase = "Failed"
			w.app.Status.Conditions = []condition{{"SyncError", "bad " + marker}, {"OrphanedResourceWarning", "never mind"}}
		}, deployer.Running, "Argo CD: SyncError: bad [secret]"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.change(w)
			s, err := w.target(nil).Status(t.Context(), "web")
			if err != nil || s.State != tc.state || s.Image != image("2.8.1") || s.Ready != 1 || !slices.Equal(s.URLs, []string{"https://web.example.com"}) {
				t.Fatalf("%+v: %v", s, err)
			}
			if text := strings.Join(s.Problems, "\n"); !strings.HasPrefix(text, tc.problem) || (tc.problem == "") != (text == "") || strings.ContainsAny(text, "\x1b\n") || strings.Contains(text, marker) {
				t.Errorf("problems %q", s.Problems)
			}
		})
	}
	w := newWorld(t)
	target := w.target(nil)
	if s, err := target.Status(t.Context(), "gone"); err != nil || s.State != deployer.Absent {
		t.Errorf("%+v: %v", s, err)
	}
	if _, err := target.Status(t.Context(), "Not A Name"); err == nil {
		t.Error("a name that is none")
	}
	w.forbidden = []string{"applications"}
	if s, err := target.Status(t.Context(), "web"); err == nil || strings.Contains(err.Error(), "\x1b") || strings.Contains(err.Error(), bearer) {
		t.Errorf("%+v: %v", s, err)
	}
}

func TestReleases(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	w.deployTag(target, "2.9.0").works(t)
	all, err := target.Releases(t.Context(), "web")
	if err != nil || len(all) != 2 || !all[0].Current || all[0].Image != image("2.9.0") || all[1].Healthy || all[1].NoRollback != "" {
		t.Fatalf("%+v: %v", all, err)
	}
	if _, err := target.PlanRollback(t.Context(), "web", "none"); !errors.Is(err, deployer.ErrNoRelease) {
		t.Error(err)
	}
	if all, err := target.Releases(t.Context(), "gone"); err != nil || len(all) != 0 {
		t.Errorf("%+v: %v", all, err)
	}

	// An updater would undo it.
	w.updaters = []map[string]any{updating("web", web)}
	all, err = target.Releases(t.Context(), "web")
	if err != nil || all[1].NoRollback != "ImageUpdater argocd/updater-0 chooses the version of this image" {
		t.Errorf("%+v: %v", all, err)
	}
	if _, err := target.PlanRollback(t.Context(), "web", all[1].ID); !errors.Is(err, deployer.ErrNoRelease) || !strings.Contains(err.Error(), "chooses the version") {
		t.Error(err)
	}
}

// A commit is in Git and never got into the cluster. The way back is a rollback to what runs.
func TestRollbackToTheRunningRelease(t *testing.T) {
	w := newWorld(t)
	w.syncFails[image("2.9.0")] = 1
	target := w.target(nil)
	if s, err := target.Status(t.Context(), "web"); err != nil || s.NewerFailed {
		t.Errorf("before the deploy: %+v: %v", s, err)
	}
	w.deployTag(target, "2.9.0").fails(t, deployer.ErrUnhealthy)
	all, err := target.Releases(t.Context(), "web")
	if err != nil || len(all) != 1 || !all[0].Healthy {
		t.Fatalf("%+v: %v", all, err)
	}
	if s, err := target.Status(t.Context(), "web"); err != nil || !s.NewerFailed || s.State != deployer.Failing || s.Release != all[0].ID || len(s.Problems) == 0 {
		t.Errorf("after the failed sync: %+v: %v", s, err)
	}
	p, err := target.PlanRollback(t.Context(), "web", all[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Empty() {
		t.Fatal("Git still names the bad image")
	}
	w.carry(t.Context(), p, "2.8.1").works(t, "only the image goes back")
	if s, err := target.Status(t.Context(), "web"); err != nil || s.NewerFailed || s.State != deployer.Running {
		t.Errorf("after the rollback: %+v: %v", s, err)
	}
}

// Another object of the sync failed after the Deployment got the new release. The one to go back to is then an earlier one.
func TestSyncFailsAfterTheDeployment(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	w.deployTag(target, "2.9.0").works(t)
	w.app.Status.OperationState.Phase = "Failed"
	if s, err := target.Status(t.Context(), "web"); err != nil || s.NewerFailed || s.State != deployer.Running {
		t.Errorf("%+v: %v", s, err)
	}
	// It is so too for a Deployment that differs from Git after every sync.
	state := &w.app.Status.OperationState
	if err := json.Unmarshal([]byte(`[{"kind":"Deployment","namespace":"shop","name":"web","status":"Synced"},{"kind":"Job","namespace":"shop","name":"smoke","hookPhase":"Failed"}]`), &state.SyncResult.Resources); err != nil {
		t.Fatal(err)
	}
	w.app.Status.Resources[0].Status = "OutOfSync"
	if s, err := target.Status(t.Context(), "web"); err != nil || s.NewerFailed || len(s.Problems) == 0 {
		t.Errorf("always OutOfSync: %+v: %v", s, err)
	}
	state.SyncResult.Resources[0].Status = "SyncFailed"
	if s, err := target.Status(t.Context(), "web"); err != nil || !s.NewerFailed {
		t.Errorf("the Deployment could not be applied: %+v: %v", s, err)
	}
}

func TestLogs(t *testing.T) {
	w := newWorld(t)
	w.logs["web-1-a"] = "hello"
	target := w.target(nil)
	for _, err := range target.Logs(t.Context(), "gone", deployer.LogOptions{}) {
		t.Error("a line of an app that does not exist: ", err)
	}
	n := 0
	for l, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
		if err != nil || l.Text != "hello" || l.Instance != "web-1-a" {
			t.Errorf("%+v: %v", l, err)
		}
		n++
	}
	if n != 1 {
		t.Errorf("%d lines", n)
	}
	w.forbidden = []string{"applications"}
	for _, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
		if err == nil {
			t.Error("no error")
		}
	}
}
