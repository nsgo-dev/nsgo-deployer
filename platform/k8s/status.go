package k8s

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
)

func (t *Target) pods(ctx context.Context, d *appsv1.Deployment) ([]corev1.Pod, error) {
	return list[corev1.Pod](ctx, t, pods, metav1.ListOptions{LabelSelector: metav1.FormatLabelSelector(d.Spec.Selector)})
}

func notReady(all []corev1.Pod, release string) *corev1.Pod {
	for i := range all {
		if all[i].Annotations[releaseAnnotation] == release && !kube.Ready(&all[i]) {
			return &all[i]
		}
	}
	return nil
}

// evidence collects what the cluster and the app itself said about a pod that failed. It is part of an error, so nothing here can fail.
func (t *Target) evidence(ctx context.Context, p *corev1.Pod) string {
	if p == nil {
		return ""
	}
	var out strings.Builder
	if w := t.lastWarning(ctx, p.UID); w != "" {
		out.WriteString("\nlast warning: " + w)
	}
	if lines := t.tail(ctx, p); lines != "" {
		out.WriteString("\nlast log lines:\n" + lines)
	}
	return out.String()
}

// lastWarning returns the newest warning event of the object with this uid, such as a failing health check of a pod.
func (t *Target) lastWarning(ctx context.Context, uid types.UID) string {
	all, err := list[corev1.Event](ctx, t, events, metav1.ListOptions{FieldSelector: "type=Warning,involvedObject.uid=" + string(uid)})
	if err != nil || len(all) == 0 {
		return ""
	}
	at := func(e corev1.Event) time.Time {
		return slices.MaxFunc([]time.Time{e.CreationTimestamp.Time, e.LastTimestamp.Time, e.EventTime.Time}, time.Time.Compare)
	}
	e := slices.MaxFunc(all, func(a, b corev1.Event) int { return at(a).Compare(at(b)) })
	return e.Reason + ": " + strings.TrimSpace(e.Message)
}

// Status implements deployer.Target. It also reads a Deployment that this library did not create.
func (t *Target) Status(ctx context.Context, app string) (deployer.Status, error) {
	s, err := t.status(ctx, app)
	return s, t.redactor(nil).Error(err)
}

func (t *Target) status(ctx context.Context, app string) (deployer.Status, error) {
	none := deployer.Status{State: deployer.Absent}
	if err := deployer.ValidateName(app); err != nil {
		return none, err
	}
	u, err := t.get(ctx, deployments, app)
	if err != nil || u == nil {
		return none, err
	}
	var d appsv1.Deployment
	if err := decode(u, &d); err != nil {
		return none, err
	}
	history, err := t.history(ctx, u, nil)
	if err != nil {
		return none, err
	}
	s := deployer.Status{
		Release: d.Spec.Template.Annotations[releaseAnnotation],
		Image:   shownContainer(d.Spec.Template, app).Image,
		Ready:   int(d.Status.ReadyReplicas),
		Wanted:  int(kube.WantedReplicas(&d)),
	}
	if i := slices.IndexFunc(history, func(e entry) bool { return e.Current }); i >= 0 {
		s.Release = history[i].ID
	}

	all, err := t.pods(ctx, &d)
	if err != nil {
		return none, err
	}
	// The cluster's messages may repeat a secret. The Secrets are read before and after them, because one may be created, changed or removed in between. Without the right to read Secrets only the reasons can be shown.
	before, err := t.visibleSecrets(ctx, app, &d, all)
	if err != nil && !isForbidden(err) {
		return none, err
	}
	failing := false
	for i := range all {
		p := &all[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		tr := kube.Diagnose(p)
		if tr.Text == "" && p.Status.Phase == corev1.PodRunning && !kube.Ready(p) {
			// Running but not ready is normal for a moment. An event says when a check actually failed.
			if w := t.lastWarning(ctx, p.UID); w != "" {
				tr.Text = "pod " + p.Name + ": " + w
			}
		}
		if tr.Text != "" {
			s.Problems = append(s.Problems, tr.Text)
			failing = failing || tr.Failing
		}
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue || c.Reason == "ProgressDeadlineExceeded" {
			s.Problems = append(s.Problems, "Deployment "+app+": "+c.Reason+": "+c.Message)
			failing = true
		}
	}
	after := before
	if err == nil {
		if after, err = t.visibleSecrets(ctx, app, &d, all); err != nil && !isForbidden(err) {
			return none, err
		}
	}
	red := t.redactor(after, values(before)...)
	for i, text := range s.Problems {
		if err != nil {
			text = strings.Join(strings.SplitN(text, ": ", 3)[:min(2, strings.Count(text, ": ")+1)], ": ")
		}
		s.Problems[i] = red.String(text)
	}
	done, _ := kube.Progress(&d)
	switch {
	case done && s.Wanted == 0:
		s.State = deployer.Idle
	case done:
		s.State = deployer.Running
	case failing:
		s.State = deployer.Failing
	default:
		s.State = deployer.Updating
	}
	return s, nil
}

// shownContainer is kube.MainContainer for reading only: like kubectl, it falls back to the first container.
func shownContainer(t corev1.PodTemplateSpec, app string) corev1.Container {
	i, _ := kube.MainContainer(t, app)
	return t.Spec.Containers[i]
}

// visibleSecrets returns our Secrets and all others that the pods of d can see. During a rollout, all holds pods of another release than d names.
func (t *Target) visibleSecrets(ctx context.Context, app string, d *appsv1.Deployment, all []corev1.Pod) ([]corev1.Secret, error) {
	own, err := t.ownSecrets(ctx, app)
	if err != nil {
		return nil, unmaskable(err)
	}
	return t.secretsOf(ctx, own, podSpecs(d, all)...)
}

func podSpecs(d *appsv1.Deployment, all []corev1.Pod) []corev1.PodSpec {
	specs := []corev1.PodSpec{d.Spec.Template.Spec}
	for i := range all {
		specs = append(specs, all[i].Spec)
	}
	return specs
}

func unmaskable(err error) error {
	return fmt.Errorf("reading the Secrets whose values must be masked: %w", err)
}

// secretsOf returns the Secrets in have and all others that pods with these specs can see.
func (t *Target) secretsOf(ctx context.Context, have []corev1.Secret, specs ...corev1.PodSpec) ([]corev1.Secret, error) {
	known := slices.Clone(have)
	seen := map[string]bool{}
	for _, s := range known {
		seen[s.Name] = true
	}
	for _, p := range specs {
		for _, name := range kube.SecretNames(p) {
			if seen[name] {
				continue
			}
			seen[name] = true
			u, err := t.get(ctx, secrets, name)
			if err != nil {
				return nil, unmaskable(err)
			}
			if u == nil {
				continue
			}
			var s corev1.Secret
			if err := decode(u, &s); err != nil {
				return nil, err
			}
			known = append(known, s)
		}
	}
	return known, nil
}

func (t *Target) replicaSets(ctx context.Context, d *appsv1.Deployment) ([]appsv1.ReplicaSet, error) {
	all, err := list[appsv1.ReplicaSet](ctx, t, replicaSets, metav1.ListOptions{LabelSelector: metav1.FormatLabelSelector(d.Spec.Selector)})
	return slices.DeleteFunc(all, func(rs appsv1.ReplicaSet) bool { return !metav1.IsControlledBy(&rs, d) }), err
}

// entry is one ReplicaSet seen as a release.
type entry struct {
	deployer.Release
	record map[string]any // the pod template as we sent it
}

// history lists the Deployment's ReplicaSets as releases, newest first. data is the content of the Secret in use; a release that needs a name missing there cannot be restored.
func (t *Target) history(ctx context.Context, deployment *unstructured.Unstructured, data map[string][]byte) ([]entry, error) {
	var d appsv1.Deployment
	if err := decode(deployment, &d); err != nil {
		return nil, err
	}
	sets, err := t.replicaSets(ctx, &d)
	if err != nil {
		return nil, err
	}
	revision := func(rs appsv1.ReplicaSet) int {
		n, _ := strconv.Atoi(rs.Annotations["deployment.kubernetes.io/revision"])
		return n
	}
	// Oldest first, because the first ReplicaSet with a release ID is the one we made. `kubectl set image` or `kubectl rollout restart` makes another with the same ID.
	slices.SortStableFunc(sets, func(a, b appsv1.ReplicaSet) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(revision(a), revision(b)))
	})
	complete, _ := kube.Progress(&d)
	running := complete && kube.WantedReplicas(&d) > 0
	by := controller(deployment)
	seen := map[string]bool{}
	out := make([]entry, 0, len(sets))
	for _, rs := range sets {
		id := rs.Spec.Template.Annotations[releaseAnnotation]
		e := entry{record: parseRecord(&rs)}
		e.Image = shownContainer(rs.Spec.Template, d.Name).Image
		e.Time = rs.CreationTimestamp.Time
		e.Current = kube.SameTemplate(rs.Spec.Template, d.Spec.Template)
		e.Healthy = rs.Annotations[healthyAnnotation] != "" || e.Current && running
		sent, _ := containerOf(e.record, rs.Spec.Template.Annotations[kube.ContainerAnnotation])["image"].(string)
		switch {
		case by != "":
			e.NoRollback = "it is managed by " + by
		case !isOurs(&d, d.Name):
			e.NoRollback = "this library did not create it"
		case id == "" || seen[id] || sent != e.Image:
			e.NoRollback = "the Deployment was changed outside this library"
		default:
			e.NoRollback = missingSecrets(e.record, d.Name, data)
		}
		e.ID = id
		if id == "" || seen[id] || sent != e.Image {
			e.ID = rs.Name
		}
		seen[id] = true
		out = append(out, e)
	}
	slices.Reverse(out)
	return out, nil
}

func missingSecrets(record map[string]any, app string, data map[string][]byte) string {
	container, _, _ := unstructured.NestedString(record, "metadata", "annotations", kube.ContainerAnnotation)
	var missing []string
	for _, e := range elements(containerOf(record, container)["env"]) {
		name, _ := e["name"].(string)
		ref, _, _ := unstructured.NestedString(e, "valueFrom", "secretKeyRef", "name")
		if _, ok := data[name]; !ok && strings.HasPrefix(ref, secretPrefix(app)) {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "it needs secrets that are no longer set: " + strings.Join(missing, ", ")
}

// Releases implements deployer.Target. The cluster keeps ten old ReplicaSets unless DeploymentPatch says otherwise.
func (t *Target) Releases(ctx context.Context, app string) ([]deployer.Release, error) {
	out, err := t.releases(ctx, app)
	return out, t.redactor(nil).Error(err)
}

func (t *Target) releases(ctx context.Context, app string) ([]deployer.Release, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	u, err := t.get(ctx, deployments, app)
	if err != nil || u == nil {
		return nil, err
	}
	var d appsv1.Deployment
	if err := decode(u, &d); err != nil {
		return nil, err
	}
	// Someone who may only look can still see the history. Which releases can be restored then errs on the side of no.
	own, err := t.ownSecrets(ctx, app)
	if err != nil && !isForbidden(err) {
		return nil, err
	}
	var data map[string][]byte
	if s := inUse(d.Spec.Template.Spec, own); s != nil {
		data = s.Data
	}
	history, err := t.history(ctx, u, data)
	out := make([]deployer.Release, len(history))
	for i, e := range history {
		out[i] = e.Release
	}
	return out, err
}
