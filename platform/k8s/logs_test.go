package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
)

// fakeLogs serves one Deployment with two pods, which envtest cannot run. Pod a crashed once. Logs that are followed stay open.
func fakeLogs(t *testing.T, secretsAllowed bool, more ...corev1.Pod) *Target {
	t.Helper()
	secret := &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "theirs"}, Key: "k"}}
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "proxy"}, {Name: "web", Image: "web:1", Env: []corev1.EnvVar{{Name: "K", ValueFrom: secret}}}}}
	pod := func(name string, restarts int32, state corev1.ContainerState) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: spec, Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "proxy", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				{Name: "web", RestartCount: restarts, State: state},
			},
		}}
	}
	list := corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{
		pod("a", 1, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "saw " + marker}}),
		pod("b", 0, corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}),
	}}
	list.Items = append(list.Items, more...)
	answers := map[string]any{
		"/apis/apps/v1/namespaces/default/deployments/web": appsv1.Deployment{
			TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{Name: "web"},
			Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}, Template: corev1.PodTemplateSpec{Spec: spec}},
		},
		"/apis/apps/v1/namespaces/default/replicasets": appsv1.ReplicaSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSetList"}},
		"/api/v1/namespaces/default/pods":              list,
		"/api/v1/namespaces/default/secrets":           corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}},
		"/api/v1/namespaces/default/secrets/theirs":    corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: "theirs"}, Data: map[string][]byte{"k": []byte(marker)}},
		"/api/v1/namespaces/default/secrets/before":    corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: "before"}, Data: map[string][]byte{"k": []byte("value-before")}},
	}
	var looks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/default/pods" && len(more) > 0 && looks.Add(1) == 1 {
			// The additional pods come into view with the second look.
			first := list
			first.Items = list.Items[:len(list.Items)-len(more)]
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(first)
			return
		}
		if name, ok := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/default/pods/"); ok {
			q := r.URL.Query()
			if q.Get("container") != "web" {
				t.Errorf("reads container %q", q.Get("container"))
			}
			switch strings.TrimSuffix(name, "/log") + q.Get("previous") {
			case "atrue":
				fmt.Fprintf(w, "2026-01-01T00:00:01Z a1 %s\n2026-01-01T00:00:03.5Z a2\n", marker)
			case "b":
				fmt.Fprint(w, "2026-01-01T00:00:02Z b1\n2026-01-01T00:00:03.6Z b2 no newline")
			case "a":
				fmt.Fprint(w, "2026-01-01T00:00:03.5Z a2\n")
			case "old", "gone":
				fmt.Fprintf(w, "2026-01-01T00:00:04Z %s has value-before\n", name)
			}
			if q.Get("follow") == "true" {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/namespaces/default/secrets/"+secretPrefix("web")+"gone" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 404, Reason: metav1.StatusReasonNotFound})
			return
		}
		answer := answers[r.URL.Path]
		if answer == nil || strings.Contains(r.URL.Path, "/secrets") && !secretsAllowed {
			w.WriteHeader(http.StatusForbidden)
			answer = metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 403, Reason: metav1.StatusReasonForbidden, Message: "not allowed"}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	target, err := New(Config{REST: &rest.Config{Host: srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestLogs(t *testing.T) {
	t.Parallel()
	target := fakeLogs(t, true)
	var got []string
	for l, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, l.Instance+": "+l.Text)
	}
	if want := []string{"a: a1 [secret]", "b: b1", "a: a2", "b: b2 no newline"}; !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}

	// The cluster takes whole seconds, so it also returns the line from earlier in the same one.
	got = nil
	for l, err := range target.Logs(t.Context(), "web", deployer.LogOptions{Since: time.Date(2026, 1, 1, 0, 0, 3, 550_000_000, time.UTC)}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, l.Instance+": "+l.Text)
	}
	if !slices.Equal(got, []string{"b: b2 no newline"}) {
		t.Errorf("since the middle of a second there are %q", got)
	}

	// Following ends when the caller stops reading, although the logs stay open.
	seen := map[string]bool{}
	for l, err := range target.Logs(t.Context(), "web", deployer.LogOptions{Follow: true}) {
		if err != nil {
			t.Fatal(err)
		}
		if seen[l.Instance] = true; len(seen) == 2 {
			break
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var last error
	for _, err := range target.Logs(ctx, "web", deployer.LogOptions{Follow: true}) {
		last = err
	}
	if !errors.Is(last, context.DeadlineExceeded) {
		t.Errorf("a cancelled follow ends with %v", last)
	}
}

// TestLogsNotDeployed destroys the app while its logs are followed, and then asks for them again.
func TestLogsNotDeployed(t *testing.T) {
	t.Parallel()
	var gone atomic.Bool
	cfg := rest.CopyConfig(fakeLogs(t, true).cfg.REST)
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return tripper(func(req *http.Request) (*http.Response, error) {
			if !gone.Load() || !strings.HasSuffix(req.URL.Path, "/deployments/web") {
				return next.RoundTrip(req)
			}
			body, err := json.Marshal(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 404, Reason: metav1.StatusReasonNotFound})
			return &http.Response{StatusCode: 404, Header: http.Header{"Content-Type": {"application/json"}}, Request: req, Body: io.NopCloser(bytes.NewReader(body))}, err
		})
	})
	target, err := New(Config{REST: cfg})
	if err != nil {
		t.Fatal(err)
	}
	target.poll = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, err := range target.Logs(ctx, "web", deployer.LogOptions{Follow: true}) {
		if err != nil {
			t.Errorf("following an app that is destroyed ended with %v", err)
		}
		gone.Store(true)
	}
	if !gone.Load() {
		t.Error("there were no lines to begin with")
	}
	for _, follow := range []bool{false, true} {
		for line, err := range target.Logs(ctx, "web", deployer.LogOptions{Follow: follow}) {
			t.Errorf("an app that is not deployed has %+v, %v", line, err)
		}
	}
}

// During a rollout there are pods that see other Secrets than those the Deployment names.
func TestLogsOfAnotherRelease(t *testing.T) {
	t.Parallel()
	pod := func(name, secret string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secret}}}}}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	}
	// The Secret of the second is cleaned up already, so nobody can tell what to hide in its log.
	target := fakeLogs(t, true, pod("gone", secretPrefix("web")+"gone"), pod("old", "before"))
	target.poll = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for l, err := range target.Logs(ctx, "web", deployer.LogOptions{Follow: true}) {
		if err != nil {
			t.Fatal(err)
		}
		if l.Instance == "gone" {
			t.Errorf("following shows %q", l.Text)
		}
		if l.Instance == "old" {
			if l.Text != "old/log has [secret]" {
				t.Errorf("following shows %q", l.Text)
			}
			break
		}
	}
	var got []string
	for l, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if l.Instance == "old" || l.Instance == "gone" {
			got = append(got, l.Text)
		}
	}
	if !slices.Equal(got, []string{"old/log has [secret]"}) {
		t.Errorf("got %q", got)
	}
}

// A container reads its Secret when it starts, which may be long after its pod was first seen, and again after a restart.
func TestSecretThatComesLate(t *testing.T) {
	t.Parallel()
	const waiting, running, changed = 0, 1, 2
	// The pod waits for a Secret that does not exist yet. Once it runs, the Secret changes in the instant its log or its events are read.
	fake := func(t *testing.T, secret string, step int32) *Target {
		var at, looks atomic.Int32
		at.Store(step)
		cfg := rest.CopyConfig(fakeLogs(t, true).cfg.REST)
		cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return tripper(func(req *http.Request) (*http.Response, error) {
				code, answer := http.StatusOK, any(nil)
				switch strings.TrimPrefix(req.URL.Path, "/api/v1/namespaces/default/") {
				case "pods":
					state := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}}
					if looks.Add(1) == 2 {
						at.CompareAndSwap(waiting, running)
					}
					if at.Load() != waiting {
						state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
					}
					answer = corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{{
						ObjectMeta: metav1.ObjectMeta{Name: "late", UID: "uid-late"},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secret}}}}}}},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: state}}},
					}}}
				case "secrets/" + secret:
					switch at.Load() {
					case waiting:
						code, answer = 404, metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 404, Reason: metav1.StatusReasonNotFound}
					case running:
						answer = corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: secret}, Data: map[string][]byte{"k": []byte("value-one")}}
					default:
						answer = corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: secret}, Data: map[string][]byte{"k": []byte("value-two")}}
					}
				case "pods/late/log":
					at.Store(changed)
					return &http.Response{StatusCode: 200, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader("2026-01-01T00:00:01Z from value-one to value-two\n"))}, nil
				case "events":
					at.Store(changed)
					answer = corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}, Items: []corev1.Event{{Reason: "Unhealthy", Message: "the probe saw value-one and value-two"}}}
				default:
					return next.RoundTrip(req)
				}
				body, err := json.Marshal(answer)
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Request: req, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
		})
		target, err := New(Config{REST: cfg})
		if err != nil {
			t.Fatal(err)
		}
		target.poll = 20 * time.Millisecond
		return target
	}
	for _, c := range []struct {
		name, secret string
		follow       bool
		step         int32
	}{
		{"followed log", "theirs", true, waiting},
		{"followed log with a Secret of ours", secretPrefix("web") + "late", true, waiting},
		{"recorded log", "theirs", false, running},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			n := 0
			for l, err := range fake(t, c.secret, c.step).Logs(ctx, "web", deployer.LogOptions{Follow: c.follow}) {
				if n++; err != nil || l.Text != "from [secret] to [secret]" {
					t.Errorf("got %q, %v", l.Text, err)
				}
				break
			}
			if n == 0 {
				t.Error("no line")
			}
		})
	}
	t.Run("status", func(t *testing.T) {
		s, err := fake(t, "theirs", running).Status(t.Context(), "web")
		if err != nil || !slices.Equal(s.Problems, []string{"pod late: Unhealthy: the probe saw [secret] and [secret]"}) {
			t.Errorf("%q %v", s.Problems, err)
		}
	})
}

// Without the right to read Secrets nothing can be masked, so nothing that might need it is shown.
func TestSecretsForbidden(t *testing.T) {
	t.Parallel()
	target := fakeLogs(t, false)
	n := 0
	for l, err := range target.Logs(t.Context(), "web", deployer.LogOptions{}) {
		if n++; err == nil || l != (deployer.LogLine{}) || !strings.Contains(err.Error(), "masked") {
			t.Errorf("got %+v, %v", l, err)
		}
	}
	if n != 1 {
		t.Errorf("%d results", n)
	}
	s, err := target.Status(t.Context(), "web")
	if err != nil || !slices.Equal(s.Problems, []string{"pod a: CrashLoopBackOff"}) || s.Image != "" && s.Image != "web:1" {
		t.Errorf("%+v %v", s, err)
	}
	if _, err := target.Releases(t.Context(), "web"); err != nil {
		t.Error(err)
	}
}

func TestKubeconfigHelper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	ran := filepath.Join(t.TempDir(), "ran")
	config := `{"apiVersion": "v1", "kind": "Config", "current-context": "c",
		"clusters": [{"name": "c", "cluster": {"server": "https://127.0.0.1:1"}}],
		"contexts": [{"name": "c", "context": {"cluster": "c", "user": "u", "namespace": "shop"}}],
		"users": [{"name": "u", "user": {"exec": {"apiVersion": "client.authentication.k8s.io/v1", "interactiveMode": "Never", "command": "touch", "args": ["` + ran + `"]}}}]}`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "none"))
	if _, err := New(Config{Kubeconfig: path}); err == nil || !strings.Contains(err.Error(), "touch") || !strings.Contains(err.Error(), "AllowExec") {
		t.Errorf("a helper in another file: %v", err)
	}
	if target, err := New(Config{Kubeconfig: path, AllowExec: true}); err != nil || target.namespace != "shop" {
		t.Errorf("AllowExec: %v", err)
	}
	t.Setenv("KUBECONFIG", path)
	for _, cfg := range []Config{{}, {Kubeconfig: path}} {
		if _, err := New(cfg); err != nil {
			t.Errorf("the standard kubeconfig: %v", err)
		}
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("New ran the helper")
	}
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

// TestPrintingATarget logs a target the ways a program may do it. The target knows credentials.
func TestPrintingATarget(t *testing.T) {
	t.Parallel()
	target, err := New(Config{REST: &rest.Config{Host: "https://me:" + marker + "@cluster.test", BearerToken: marker}, DeploymentPatch: json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","env":[{"name":"A","value":"` + marker + `"}]}]}}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Info("deploying", "target", target)
	fmt.Fprintf(&out, "%v|%+v|%#v|%s|%x", target, target, target, target, target)
	if got, want := out.String(), "Kubernetes at https://cluster.test, namespace default"; strings.Contains(got, marker) || strings.Count(got, want) != 6 {
		t.Errorf("got  %s\nwant %s 6 times and nothing else", got, want)
	}
}

func TestConfigErrors(t *testing.T) {
	t.Parallel()
	conn := &rest.Config{Host: "http://127.0.0.1:1", BearerToken: marker}
	for _, cfg := range []Config{{CPU: "a lot"}, {Memory: "1 gig"}, {DeploymentPatch: json.RawMessage(`{`)}, {DeploymentPatch: json.RawMessage(`[]`)}} {
		cfg.REST = conn
		if _, err := New(cfg); err == nil {
			t.Errorf("%+v was accepted", cfg)
		}
	}
	target, err := New(Config{REST: conn})
	if err != nil {
		t.Fatal(err)
	}
	if err := target.redactor(nil).Error(errors.New("token " + marker)); strings.Contains(err.Error(), marker) {
		t.Error("the connection's token is not masked")
	}
}

func TestPatch(t *testing.T) {
	t.Parallel()
	app := deployer.App{Name: "web", Image: "web:1", Port: 80, HealthPath: "/", Replicas: new(2)}
	for patch, path := range map[string]string{
		`{"metadata":{"name":"other"}}`:                                                                                "metadata.name",
		`{"metadata":{"labels":{"nsgo-deployer/app":null}}}`:                                                           "metadata.labels.nsgo-deployer/app",
		`{"spec":{"replicas":5}}`:                                                                                      "spec.replicas",
		`{"spec":{"selector":{"matchLabels":{"a":"b"}}}}`:                                                              "spec.selector",
		`{"spec":{"template":{"metadata":{"labels":{"nsgo-deployer/app":"x"}}}}}`:                                      "spec.template.metadata.labels",
		`{"spec":{"template":{"spec":{"containers":[{"name":"web","image":"evil"}]}}}}`:                                "containers[web].image",
		`{"spec":{"template":{"spec":{"containers":[{"name":"web","env":[{"name":"A","value":"` + marker + `"}]}]}}}}`: "containers[web].env[A]",
		`{"spec":{"template":{"spec":{"containers":[{"name":"web","$patch":"delete"}]}}}}`:                             "containers[web]",
		`{"spec":{"strategy":{"type":"Recreate"},"template":{"spec":{"containers":[{"name":"side","image":"s"}]}}}}`:   "",
	} {
		target := &Target{}
		l := &live{container: app.Name}
		template := target.template(app, l, []any{map[string]any{"name": "A", "value": "1"}})
		err := target.build(&want{app: app.Name, replicas: app.Replicas}, l, template, app.Port, []byte(patch))
		if path == "" && err != nil || path != "" && (err == nil || !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), marker)) {
			t.Errorf("%s: %v", patch, err)
		}
	}
}

func TestDiagnose(t *testing.T) {
	t.Parallel()
	exited := func(code, restarts int32) corev1.ContainerStatus {
		return corev1.ContainerStatus{RestartCount: restarts, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: "Why"}}}
	}
	waiting := func(reason string, restarts int32) corev1.ContainerStatus {
		return corev1.ContainerStatus{RestartCount: restarts, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
	}
	for name, tc := range map[string]struct {
		init, main     corev1.ContainerStatus
		text           string
		failing, final bool
	}{
		"starting":           {main: waiting("ContainerCreating", 0)},
		"init done":          {init: exited(0, 0), main: waiting("PodInitializing", 0)},
		"init failed twice":  {init: exited(1, 1), main: waiting("PodInitializing", 0), text: "code 1", failing: true},
		"one crash":          {main: exited(1, 0), text: "code 1"},
		"two crashes":        {main: exited(1, 1), text: "code 1", failing: true},
		"ends without error": {main: exited(0, 1), text: "code 0", failing: true},
		"crash loop":         {main: waiting("CrashLoopBackOff", 1), text: "CrashLoopBackOff", failing: true},
		"pull error":         {main: waiting("ErrImagePull", 0), text: "ErrImagePull", failing: true},
		"bad name":           {main: waiting("InvalidImageName", 0), text: "InvalidImageName", failing: true, final: true},
	} {
		p := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{tc.init}, ContainerStatuses: []corev1.ContainerStatus{tc.main}}}
		if got := diagnose(p); got.failing != tc.failing || got.final != tc.final || (got.text == "") != (tc.text == "") || !strings.Contains(got.text, tc.text) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
