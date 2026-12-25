package argocd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	marker      = "marker-Secret-value-1"
	bearer      = "marker-bearer-token-2"
	kustomizing = "apps/web/kustomization.yaml"
)

// world is a cluster with Argo CD and a Git server. Its time passes only while the target sleeps, one step of everything per sleep, so a wait of ten minutes takes no time and always goes the same way.
type world struct {
	*host
	mu  sync.Mutex
	now time.Time

	app         application
	others      []application
	project     map[string]any // the spec
	updaters    []map[string]any
	noUpdaters  bool // the resource type does not exist
	deployments map[string]*appsv1.Deployment
	sets        []appsv1.ReplicaSet
	pods        []corev1.Pod
	logs        map[string]string // by pod
	forbidden   []string          // resources, or a verb and a resource
	asked       int               // for a refresh

	health     string         // of a resource that is not ours; empty is Healthy
	bad        []string       // images that crash, or "Deployment image" for only one of them
	slow       int            // steps in which Argo CD compares nothing
	due        bool           // a sync has ended and was not compared yet
	stale      string         // a commit that the next comparison still takes for the newest
	cannotRead int            // comparisons that fail
	closed     bool           // the sync window
	syncFails  map[string]int // by image: how often a sync of it fails
	retries    bool           // Argo CD tries a failed sync again by itself
	pause      int            // steps between two of those attempts
	stuck      []string       // images whose sync never ends
	blocked    bool           // a sync window has closed while a sync runs
	hookFails  bool           // a hook that runs after the rollout fails
	ignored    bool           // Argo CD does not see a difference in the image
	differs    bool           // something changes the Deployment after each sync
	heal       int            // steps between two syncs that repair that
	starting   int            // steps in which the pods of a rollout are neither ready nor crash
	step       func()         // happens at the start of each step
	steps      int
	versions   map[string]string // by commit
	compared   string            // the image Git named in the last comparison
}

const hang = 1 << 30

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{
		host: newHost(t, true), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		project: map[string]any{}, deployments: map[string]*appsv1.Deployment{}, logs: map[string]string{}, syncFails: map[string]int{}, versions: map[string]string{}, pause: 1, heal: 8,
	}
	first := w.host.push("main", map[string]string{
		kustomizing:                "resources: [web.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: 2.8.1\n",
		"apps/web/web.yaml":        deployment("web", "web", web),
		"apps/api/deployment.yaml": deployment("api", "api", "ghcr.io/acme/api:1"),
	})
	a := &w.app
	a.Metadata = metav1.ObjectMeta{Name: "web", Namespace: "argocd", UID: "uid-app"}
	a.Spec.Project = "default"
	a.Spec.Source = appSource{RepoURL: "https://git.example.com/acme/deploy", Path: "apps/web", TargetRevision: "main"}
	a.Spec.Destination.Server = "https://kubernetes.default.svc"
	w.automate(true)
	a.Status.SourceType = "Kustomize"
	a.Status.Summary.ExternalURLs = []string{"https://web.example.com"}
	a.Status.OperationState.Phase = "Succeeded"
	a.Status.OperationState.StartedAt = "2025-12-01T00:00:00Z"
	a.Status.OperationState.SyncResult.Revision = first
	w.applied(first)
	w.deploy("web", web+":2.8.1")
	w.compare(first, true)
	return w
}

// applied adds a commit to the history.
func (w *world) applied(commit string) {
	w.app.Status.History = append(w.app.Status.History, struct {
		Revision string `json:"revision"`
	}{commit})
}

func (w *world) automate(on bool) {
	w.app.Spec.SyncPolicy.Automated = &struct {
		Enabled *bool `json:"enabled"`
	}{Enabled: &on}
}

func (w *world) target(change func(*Config)) *Target {
	w.t.Helper()
	srv := httptest.NewServer(w)
	w.t.Cleanup(srv.Close)
	cfg := Config{Repository: deployAddress, REST: &rest.Config{Host: srv.URL, BearerToken: bearer, QPS: -1}}
	if change != nil {
		change(&cfg)
	}
	t, err := New(cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	t.clock = clock{func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now }, w.sleep}
	return t
}

// sleep lets the time pass and everybody do something.
func (w *world) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.steps++; w.steps > 2000 {
		return errors.New("the wait does not end")
	}
	w.now = w.now.Add(d)
	if w.step != nil {
		w.step()
	}
	w.kubernetes()
	w.argo()
	return ctx.Err()
}

// deploy puts a Deployment with this image in place, healthy.
func (w *world) deploy(name, image string) *appsv1.Deployment {
	d := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID("uid-" + name), Generation: 1, Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "web:apps/Deployment:shop/" + name}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: name, Image: image, Env: []corev1.EnvVar{{Name: "KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "keys"}, Key: "k"}}}},
			}}}},
		},
	}
	w.deployments[name] = d
	w.app.Status.Resources = append(w.app.Status.Resources, resource{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: name, Status: "Synced"})
	w.kubernetes()
	w.kubernetes()
	return d
}

// kubernetes moves each rollout by one step: the change is seen, then the pods are there, then they are ready or crash.
func (w *world) kubernetes() {
	for _, name := range slices.Sorted(maps.Keys(w.deployments)) {
		d := w.deployments[name]
		image := d.Spec.Template.Spec.Containers[0].Image
		if d.Status.ObservedGeneration < d.Generation {
			i := slices.IndexFunc(w.sets, func(rs appsv1.ReplicaSet) bool {
				return rs.Labels["app"] == name && rs.Spec.Template.Spec.Containers[0].Image == image
			})
			if i < 0 {
				id := fmt.Sprintf("%s-%d", name, len(w.sets)+1)
				w.sets = append(w.sets, appsv1.ReplicaSet{
					ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: "shop", UID: types.UID("uid-" + id), Labels: map[string]string{"app": name}, CreationTimestamp: metav1.NewTime(w.now.Add(time.Duration(len(w.sets)) * time.Second)), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: name, UID: d.UID, Controller: new(true)}}},
					Spec:       appsv1.ReplicaSetSpec{Template: *d.Spec.Template.DeepCopy()},
				})
				i = len(w.sets) - 1
			}
			rs := w.sets[i]
			w.pods = append(w.pods, corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: rs.Name + "-a", Namespace: "shop", UID: types.UID(fmt.Sprintf("uid-%s-%d", rs.Name, d.Generation)), Labels: map[string]string{"app": name}, CreationTimestamp: metav1.NewTime(w.now), OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true)}}},
				Spec:       d.Spec.Template.Spec,
			})
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: d.Status.Replicas + 1, UpdatedReplicas: 1, AvailableReplicas: d.Status.AvailableReplicas}
			continue
		}
		if w.starting > 0 && d.Status.Replicas > 1 {
			w.starting--
			continue
		}
		ready := !slices.Contains(w.bad, image) && !slices.Contains(w.bad, name+" "+image)
		w.pods = slices.DeleteFunc(w.pods, func(p corev1.Pod) bool {
			return ready && p.Labels["app"] == name && p.Spec.Containers[0].Image != image
		})
		for i := range w.pods {
			p := &w.pods[i]
			if p.Labels["app"] != name || p.Spec.Containers[0].Image != image {
				continue
			}
			p.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: name, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}
			if !ready {
				p.Status = crashing(name)
			}
		}
		if ready {
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		}
	}
}

func crashing(container string) corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: container, RestartCount: 3,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error\x1b[2K" + marker}},
	}}}
}

var tagLine = regexp.MustCompile(`(?m)newTag: "?([^"\s]+)`)

// named is the image that a commit names, read without the code under test.
func (w *world) named(commit string) string {
	if w.versions[commit] == "" {
		m := tagLine.FindStringSubmatch(w.server("grep", "-h", "newTag:", commit, "--", "apps/web/*kustomization.yaml"))
		if m == nil {
			w.t.Fatalf("commit %s names no tag", commit)
		}
		w.versions[commit] = web + ":" + m[1]
	}
	return w.versions[commit]
}

// argo does what the controller of Argo CD v3.4.4 does: it runs the sync, and compares when it is asked, when a sync has ended, or every three minutes.
func (w *world) argo() {
	a := &w.app
	state := &a.Status.OperationState
	if a.Operation != nil {
		revision := a.Operation.Sync.Revision
		image := w.named(revision)
		switch {
		case state.StartedAt == "":
			*state = operationState{Phase: "Running", Message: "applying", StartedAt: w.now.Format(time.RFC3339), Operation: *a.Operation}
		case w.blocked:
			state.SyncResult.Revision, state.Message = revision, "Sync operation blocked by sync window"
		case w.retries && state.RetryCount > 0 && w.steps%w.pause != 0: // the next attempt is not due
		case slices.Contains(w.stuck, image):
			w.apply(image)
			state.SyncResult.Revision, state.Message = revision, "waiting for completion of hook batch/Job/migrate "+marker
		case w.hookFails:
			w.apply(image)
			state.SyncResult.Revision, state.Message = revision, "waiting for completion of hook batch/Job/smoke"
			if s := w.deployments["web"].Status; s.ObservedGeneration == w.deployments["web"].Generation && s.Replicas == 1 && s.AvailableReplicas == 1 {
				state.Phase, state.Message, a.Operation, w.due = "Failed", "one or more synchronization tasks completed unsuccessfully", nil, true
			}
		case w.syncFails[image] > 0:
			w.syncFails[image]--
			state.SyncResult.Revision = revision
			state.Message = "one or more objects failed to apply, reason: " + marker + "\x1b[2K"
			if w.retries {
				state.RetryCount++
				state.Message += ". Retrying attempt #1 at 12:00AM."
			} else {
				state.Phase, a.Operation, w.due = "Failed", nil, true
				if err := json.Unmarshal([]byte(`[{"kind":"Service","name":"web","status":"Synced","message":"service/web unchanged"},{"kind":"Job","name":"migrate","status":"SyncFailed","message":"field is immutable: `+marker+`"}]`), &state.SyncResult.Resources); err != nil {
					w.t.Fatal(err)
				}
			}
		default:
			w.apply(image)
			state.SyncResult.Revision = revision
			state.Phase, state.Message, a.Operation = "Succeeded", "successfully synced (all tasks run)", nil
			w.applied(revision)
			w.due = true
		}
	}
	if w.slow > 0 {
		w.slow--
		return
	}
	at, _ := time.Parse(time.RFC3339, a.Status.ReconciledAt)
	_, asked := a.Metadata.Annotations[refreshAnnotation]
	if !w.due && !asked && w.now.Sub(at) < 3*time.Minute {
		w.compare(a.Status.Sync.Revision, false)
		return
	}
	w.due = false
	commit := w.tip("main")
	if w.stale != "" {
		commit, w.stale = w.stale, ""
	}
	w.compare(commit, true)
}

func (w *world) apply(image string) {
	if w.ignored {
		return
	}
	for _, r := range w.app.Status.Resources {
		d := w.deployments[r.Name]
		if r.Kind != "Deployment" || d == nil || d.Spec.Template.Spec.Containers[0].Image == image {
			continue
		}
		d.Spec.Template.Spec.Containers[0].Image = image
		d.Generation++
	}
}

// compare writes the status and takes the annotation away, in one go. Before that it starts a sync.
func (w *world) compare(commit string, latest bool) {
	a := &w.app
	image := w.named(commit)
	w.compared = image
	if latest {
		delete(a.Metadata.Annotations, refreshAnnotation)
		a.Status.ReconciledAt = w.now.Format(time.RFC3339)
		if w.cannotRead > 0 {
			w.cannotRead--
			a.Status.Sync.Status = "Unknown"
			for i := range a.Status.Resources {
				a.Status.Resources[i].Status = "Unknown"
			}
			a.Status.Conditions = []condition{{"ComparisonError", "Failed to load target state: https://bot:" + marker + "@git.example.com/acme/deploy: not found"}}
			return
		}
	} else if a.Status.Sync.Status == "Unknown" {
		return
	}
	a.Status.Conditions = slices.DeleteFunc(a.Status.Conditions, func(c condition) bool { return c.Type == "ComparisonError" })
	a.Status.Sync.Status, a.Status.Sync.Revision = "Synced", commit
	health := "Healthy"
	for i, r := range a.Status.Resources {
		d := w.deployments[r.Name]
		if d == nil || r.Kind != "Deployment" {
			continue
		}
		s := "Synced"
		if d.Spec.Template.Spec.Containers[0].Image != image && !w.ignored || w.differs && r.Name == "web" {
			s, a.Status.Sync.Status = "OutOfSync", "OutOfSync"
		}
		a.Status.Resources[i].Status = s
		if d.Status.ObservedGeneration < d.Generation || d.Status.AvailableReplicas < 1 || d.Status.Replicas > 1 {
			health = "Progressing"
		}
	}
	if w.health != "" {
		health = w.health
	}
	a.Status.Health.Status = health
	if !latest || w.closed {
		return
	}
	a.Status.Conditions = nil
	if a.Status.Sync.Status != "OutOfSync" || a.Operation != nil || !a.automated() {
		return
	}
	if last := a.Status.OperationState; last.SyncResult.Revision == commit {
		if last.failed() {
			a.Status.Conditions = []condition{{"SyncError", "Failed last sync attempt to [" + commit + "]: " + last.Message}}
			return
		}
		if w.steps%w.heal != 0 { // self-heal waits a while
			return
		}
	}
	a.Operation = &operation{}
	a.Operation.Sync.Revision = commit
	a.Status.OperationState = operationState{}
}

func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	kind, name, namespace := "", "", ""
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if i := slices.Index(p, "namespaces"); i >= 0 && len(p) > i+2 {
		namespace, kind = p[i+1], p[i+2]
		if len(p) > i+3 {
			name = p[i+3]
		}
	}
	fail := func(code int, reason metav1.StatusReason, message string) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		_ = json.NewEncoder(rw).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: int32(code), Reason: reason, Message: message})
	}
	if slices.Contains(w.forbidden, kind) || slices.Contains(w.forbidden, r.Method+" "+kind) || slices.Contains(w.forbidden, "LIST "+kind) && name == "" {
		fail(403, metav1.StatusReasonForbidden, kind+" is forbidden: User \"ann\" cannot do that\x1b[2K with "+bearer)
		return
	}
	if r.Method != http.MethodGet && !(r.Method == http.MethodPatch && kind == "applications" && name == w.app.Metadata.Name) {
		w.t.Errorf("%s %s changes the cluster", r.Method, r.URL.Path)
	}
	in := namespace == "shop"
	var answer any
	list := []any{}
	switch kind {
	case "applications":
		in = namespace == "argocd"
		if r.Method == http.MethodPatch {
			var patch map[string]any
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || fmt.Sprint(patch) != "map[metadata:map[annotations:map["+refreshAnnotation+":normal]]]" || r.Header.Get("Content-Type") != string(types.MergePatchType) {
				w.t.Errorf("the patch is %v: %v", patch, err)
			}
			w.asked++
			if w.app.Metadata.Annotations == nil {
				w.app.Metadata.Annotations = map[string]string{}
			}
			w.app.Metadata.Annotations[refreshAnnotation] = "normal"
		}
		for _, a := range append([]application{w.app}, w.others...) {
			if a.Metadata.Name == name {
				answer = custom(applications.GroupVersion().String(), "Application", a)
			}
			list = append(list, custom(applications.GroupVersion().String(), "Application", a))
		}
	case "appprojects":
		in = namespace == "argocd"
		answer = map[string]any{"apiVersion": projects.GroupVersion().String(), "kind": "AppProject", "metadata": map[string]any{"name": name}, "spec": w.project}
	case "imageupdaters":
		in = namespace == "argocd"
		if w.noUpdaters {
			fail(404, metav1.StatusReasonNotFound, "the server could not find the requested resource")
			return
		}
		for i, u := range w.updaters {
			list = append(list, map[string]any{"apiVersion": updaters.GroupVersion().String(), "kind": "ImageUpdater", "metadata": map[string]any{"name": fmt.Sprintf("updater-%d", i), "namespace": namespace}, "spec": u})
		}
	case "deployments":
		if d := w.deployments[name]; d != nil {
			answer = d
		}
	case "replicasets":
		for _, rs := range w.sets {
			if r.URL.Query().Get("labelSelector") == "app="+rs.Labels["app"] {
				rs.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"}
				list = append(list, rs)
			}
		}
	case "pods":
		if len(p) > 6 && p[6] == "log" {
			i := slices.IndexFunc(w.pods, func(p corev1.Pod) bool { return p.Name == name })
			crashed := i >= 0 && w.pods[i].Status.ContainerStatuses[0].RestartCount > 0
			if crashed == (r.URL.Query().Get("previous") == "true") {
				fmt.Fprintf(rw, "2026-06-01T00:00:00Z %s\n", w.logs[name])
			}
			return
		}
		for _, pod := range w.pods {
			if r.URL.Query().Get("labelSelector") == "app="+pod.Labels["app"] {
				pod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
				list = append(list, pod)
			}
		}
	case "secrets":
		if name == "keys" {
			answer = corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string][]byte{"k": []byte(marker)}}
		}
	case "events":
	default:
		w.t.Errorf("asks for %s", r.URL.Path)
	}
	if name == "" {
		group, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/apis/"), "/namespaces/")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			group = "v1"
		}
		answer = map[string]any{"apiVersion": group, "kind": "List", "metadata": map[string]any{}, "items": list}
	}
	if answer == nil || !in {
		fail(404, metav1.StatusReasonNotFound, kind+" "+name+" not found")
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(answer)
}

func custom(version, kind string, v any) map[string]any {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	m["apiVersion"], m["kind"] = version, kind
	return m
}

// outcome is what a person got to see of one deploy.
type outcome struct {
	plan *deployer.Plan
	err  error
	text string // everything together
	done []string
}

func image(tag string) string { return web + ":" + tag }

func (w *world) plan(t *Target, tag string) *deployer.Plan {
	w.t.Helper()
	p, err := t.Plan(w.t.Context(), deployer.App{Name: "web", Image: image(tag)})
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}

// carry applies a plan. It also checks what has to be true for every deploy: success only with the image running from a comparison with a commit that names it, no secret and no control character anywhere.
func (w *world) carry(ctx context.Context, p *deployer.Plan, tag string) outcome {
	w.t.Helper()
	o := outcome{plan: p}
	b, _ := json.Marshal(p.Changes)
	text := string(b) + "\n" + strings.Join(p.Warnings, "\n")
	o.err = p.Apply(ctx, func(e deployer.Event) {
		text += "\n" + e.Message
		if e.Done {
			o.done = append(o.done, p.Changes[e.Change].Resource)
		}
	})
	if o.err != nil {
		text += "\n" + o.err.Error()
	}
	o.text = text
	w.t.Log(text)
	for _, secret := range []string{marker, bearer, token, "\x1b", `\u001b`, "\u202e"} {
		if strings.Contains(text, secret) {
			w.t.Errorf("%q is in: %s", secret, text)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if d := w.deployments["web"]; o.err == nil && (d.Spec.Template.Spec.Containers[0].Image != image(tag) || d.Status.AvailableReplicas != 1 || d.Status.ObservedGeneration != d.Generation || w.compared != image(tag)) {
		w.t.Errorf("success, but %s runs with %+v, and Git was compared at %s", d.Spec.Template.Spec.Containers[0].Image, d.Status, w.compared)
	}
	return o
}

func (w *world) deployTag(t *Target, tag string) outcome {
	w.t.Helper()
	return w.carry(w.t.Context(), w.plan(t, tag), tag)
}

// commits counts what this library committed.
func (w *world) commits() int {
	return strings.Count("\n"+w.server("log", "--format=%an", "main"), "\nAnn")
}

// fails checks the kind of an error and what it says.
func (o outcome) fails(t *testing.T, target error, says ...string) {
	t.Helper()
	if !errors.Is(o.err, target) {
		t.Fatalf("got %v, want %v", o.err, target)
	}
	for _, other := range []error{deployer.ErrPending, deployer.ErrStale, deployer.ErrUnhealthy} {
		if other != target && errors.Is(o.err, other) {
			t.Errorf("%v is also %v", o.err, other)
		}
	}
	has(t, o.err.Error(), says...)
}

func has(t *testing.T, text string, says ...string) {
	t.Helper()
	for _, s := range says {
		if !strings.Contains(text, s) {
			t.Errorf("%q is not in: %s", s, text)
		}
	}
}

func (o outcome) works(t *testing.T, says ...string) {
	t.Helper()
	if o.err != nil {
		t.Fatal(o.err)
	}
	has(t, o.text, says...)
}
