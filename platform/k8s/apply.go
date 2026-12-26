package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/csaupgrade"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// rollout carries out a plan.
type rollout struct {
	t       *Target
	app     string
	objects []*object
	guard   []*object // everything the plan is based on, changed or not
	release string
	secret  *want
	destroy bool
	hide    []string // the secret values known so far
	red     *redact.Redactor
}

func (r *rollout) apply(ctx context.Context, emit func(deployer.Event)) error {
	err := r.run(ctx, func(e deployer.Event) {
		e.Message = r.red.String(e.Message)
		emit(e)
	})
	return r.red.Error(err) // run may have found more to hide
}

func (r *rollout) run(ctx context.Context, emit func(deployer.Event)) error {
	// Look at everything first, so that an outdated plan writes nothing at all.
	if len(r.objects) > 0 {
		for _, o := range r.guard {
			if _, err := r.t.unchanged(ctx, o, r.app); err != nil {
				return err
			}
		}
	}
	step := func(i int, do func() error) error {
		c := r.objects[i].change
		emit(deployer.Event{Change: i, Message: fmt.Sprintf("%s %s", c.Action, c.Resource)})
		if err := do(); err != nil {
			return fmt.Errorf("%s %s: %w", c.Action, c.Resource, err)
		}
		emit(deployer.Event{Change: i, Done: true, Message: fmt.Sprintf("%s %s: done", c.Action, c.Resource)})
		return nil
	}
	var job *unstructured.Unstructured // of a release command that has succeeded
	tidy := func() {
		if job == nil {
			return
		}
		if err := r.t.dropJob(ctx, job, metav1.DeletePropagationBackground); err != nil {
			emit(deployer.Event{Change: -1, Message: fmt.Sprintf("%s/%s could not be removed after its work was done; the next deploy does it: %v", jobs.name, job.GetName(), err)})
		}
		job = nil
	}
	defer tidy()
	for i, o := range r.objects {
		if o.want == nil && !r.destroy && o.kind != jobs {
			continue // clean up last
		}
		err := step(i, func() (err error) {
			switch {
			case o.kind == jobs && o.want == nil:
				return r.removeJob(ctx, o)
			case o.kind == jobs:
				job, err = r.runJob(ctx, o, func(text string) { emit(deployer.Event{Change: i, Message: text}) })
				return err
			case o.want == nil:
				return r.t.remove(ctx, o, r.app)
			}
			return r.t.write(ctx, o, r.app)
		})
		if err != nil {
			// A Secret written before this stays, even if another deploy won: that one may have found it and be using it. The next deploy removes it if not.
			return err
		}
		if o.kind == deployments && !r.destroy {
			tidy()
			if err := r.restoreSecret(ctx); err != nil {
				return err
			}
		}
	}
	if r.destroy {
		return r.waitGone(ctx, emit)
	}
	if err := r.waitHealthy(ctx, emit); err != nil {
		return err
	}
	for i, o := range r.objects {
		if o.want == nil && o.kind != jobs {
			if err := step(i, func() error { return r.t.remove(ctx, o, r.app) }); err != nil {
				return err
			}
		}
	}
	return nil
}

// restoreSecret puts the Secret back if another deploy cleaned it up in the moment before the Deployment referred to it.
func (r *rollout) restoreSecret(ctx context.Context) error {
	if r.secret.secret == "" {
		return nil
	}
	s, err := r.t.get(ctx, secrets, r.secret.secret)
	if err != nil || s != nil {
		return err
	}
	return r.t.createSecret(ctx, &unstructured.Unstructured{Object: secretDocument(r.secret)})
}

// createSecret accepts one that is already there: the name is random, so it has the same content.
func (t *Target) createSecret(ctx context.Context, u *unstructured.Unstructured) error {
	_, err := t.of(secrets).Create(ctx, u, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// unchanged reads the object again and returns it if nothing that matters differs from what the plan saw.
func (t *Target) unchanged(ctx context.Context, o *object, app string) (*unstructured.Unstructured, error) {
	now, err := t.get(ctx, o.kind, o.name)
	if err != nil {
		return nil, err
	}
	what := o.kind.name + "/" + o.name
	switch {
	case o.live == nil && now == nil:
		return nil, nil
	case o.live == nil && !isOurs(now, app):
		return nil, fmt.Errorf("%s was created by someone else after the plan was made: %w", what, errors.Join(deployer.ErrNotOwned, deployer.ErrStale))
	case o.live == nil:
		return nil, fmt.Errorf("%s was created by another deploy: %w", what, deployer.ErrStale)
	case now == nil:
		return nil, fmt.Errorf("%s was deleted: %w", what, deployer.ErrStale)
	case !same(o.live, now, o.keepReplicas):
		return nil, fmt.Errorf("%s was changed: %w", what, deployer.ErrStale)
	}
	return now, nil
}

// same ignores status, rollout progress and, if the plan leaves it alone, the replica count. Otherwise a crash loop or an autoscaler would block the deploy that fixes it.
func same(a, b *unstructured.Unstructured, ignoreReplicas bool) bool {
	if a.GetUID() != b.GetUID() || b.GetDeletionTimestamp() != nil || !reflect.DeepEqual(a.GetLabels(), b.GetLabels()) {
		return false
	}
	part := func(u *unstructured.Unstructured) (map[string]string, map[string]any) {
		annotations := u.GetAnnotations()
		maps.DeleteFunc(annotations, func(k, _ string) bool { return strings.HasPrefix(k, "deployment.kubernetes.io/") })
		spec, _, _ := unstructured.NestedMap(u.Object, "spec")
		if ignoreReplicas {
			delete(spec, "replicas")
		}
		return annotations, spec
	}
	aa, as := part(a)
	ba, bs := part(b)
	return maps.Equal(aa, ba) && reflect.DeepEqual(as, bs)
}

// write creates or applies one object.
func (t *Target) write(ctx context.Context, o *object, app string) error {
	if o.live == nil {
		// Create, unlike apply, fails if someone else got there first.
		made, err := t.of(o.kind).Create(ctx, &unstructured.Unstructured{Object: o.want}, metav1.CreateOptions{FieldManager: fieldManager})
		if apierrors.IsAlreadyExists(err) {
			if _, stale := t.unchanged(ctx, o, app); stale != nil {
				return stale
			}
		}
		if err != nil {
			return err
		}
		if o.kind != secrets {
			t.convertNew(ctx, o, made)
		}
		return nil
	}
	now := o.live
	for {
		err := t.applyOnto(ctx, o, now)
		if !apierrors.IsConflict(err) {
			return err
		}
		fresh, stale := t.unchanged(ctx, o, app)
		if stale != nil {
			return stale
		}
		if fresh.GetResourceVersion() == now.GetResourceVersion() {
			return err // not a race, so trying again would not help
		}
		now = fresh
	}
}

func (t *Target) applyOnto(ctx context.Context, o *object, now *unstructured.Unstructured) error {
	if unconverted(now) || len(o.takeOver) > 0 {
		var err error
		if now, err = t.convert(ctx, o, now); err != nil {
			return err
		}
	}
	doc := onto(o, now, true)
	_, err := t.of(o.kind).Apply(ctx, o.name, doc, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	return err
}

// onto returns the wanted object addressed to one existing object: uid makes the server refuse if that one was deleted, and the version if it was changed.
func onto(o *object, now *unstructured.Unstructured, pin bool) *unstructured.Unstructured {
	doc := (&unstructured.Unstructured{Object: o.want}).DeepCopy()
	doc.SetUID(now.GetUID())
	if pin {
		doc.SetResourceVersion(now.GetResourceVersion())
	}
	if ours, others := owners(now, "f:spec", "f:replicas"); o.keepReplicas && ours && !others {
		// Kubernetes resets a field to its default when its only owner stops sending it, so send back what is there.
		if n, ok, _ := unstructured.NestedInt64(now.Object, "spec", "replicas"); ok {
			doc.Object["spec"].(map[string]any)["replicas"] = n
		}
	}
	return doc
}

// owners reports whether we and whether others are recorded as owners of a field. A field that others own stays when we stop sending it.
func owners(u *unstructured.Unstructured, path ...string) (ours, others bool) {
	for _, f := range u.GetManagedFields() {
		if f.FieldsV1 == nil {
			continue
		}
		var tree map[string]any
		if json.Unmarshal(f.FieldsV1.GetRawBytes(), &tree) != nil {
			continue
		}
		if _, ok, _ := unstructured.NestedFieldNoCopy(tree, path...); ok {
			ours = ours || f.Manager == fieldManager
			others = others || f.Manager != fieldManager
		}
	}
	return ours, others
}

// listKey names a list element in an ownership record.
func listKey(key map[string]any) string {
	b, _ := json.Marshal(key) // strings and numbers always marshal
	return "k:" + string(b)
}

// unconverted reports whether the object still records our Create as an ordinary update. Until that is turned into apply ownership, fields we stop sending would stay for ever.
func unconverted(u *unstructured.Unstructured) bool {
	return slices.ContainsFunc(u.GetManagedFields(), func(f metav1.ManagedFieldsEntry) bool {
		return f.Manager == fieldManager && f.Operation == metav1.ManagedFieldsOperationUpdate && f.Subresource == ""
	})
}

// convert rewrites only the object's ownership records, so it starts no rollout: our Create becomes apply ownership, and the variables to take over become ours. The apply that follows then removes what it does not send.
func (t *Target) convert(ctx context.Context, o *object, u *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	u = u.DeepCopy()
	if err := csaupgrade.UpgradeManagedFields(u, sets.New(fieldManager), fieldManager); err != nil {
		return nil, err
	}
	fields := u.GetManagedFields()
	for _, name := range o.takeOver {
		var err error
		if fields, err = ownEnv(fields, o.kind, o.container, name); err != nil {
			return nil, err
		}
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/metadata/managedFields", "value": fields},
		// Replacing the version makes the server answer with a conflict if the object has changed, as csaupgrade does.
		{"op": "replace", "path": "/metadata/resourceVersion", "value": u.GetResourceVersion()},
	})
	if err != nil {
		return nil, err
	}
	return t.of(o.kind).Patch(ctx, u.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
}

// ownEnv moves everything recorded about one variable from its present owners to us.
func ownEnv(all []metav1.ManagedFieldsEntry, k kind, container, name string) ([]metav1.ManagedFieldsEntry, error) {
	path := []string{"f:spec", "f:template", "f:spec", "f:containers", listKey(map[string]any{"name": container}), "f:env", listKey(map[string]any{"name": name})}
	ours := slices.IndexFunc(all, func(f metav1.ManagedFieldsEntry) bool {
		return f.Manager == fieldManager && f.Operation == metav1.ManagedFieldsOperationApply && f.Subresource == ""
	})
	if ours < 0 {
		all = append(all, metav1.ManagedFieldsEntry{Manager: fieldManager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: k.gvr.GroupVersion().String(), FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1("{}")})
		ours = len(all) - 1
	}
	taken := map[string]any{}
	trees := make([]map[string]any, len(all))
	for i, f := range all {
		if f.FieldsV1 == nil {
			continue
		}
		if err := json.Unmarshal(f.FieldsV1.GetRawBytes(), &trees[i]); err != nil {
			return nil, err
		}
		if owned, ok, _ := unstructured.NestedMap(trees[i], path...); ok {
			maps.Copy(taken, owned)
			unstructured.RemoveNestedField(trees[i], path...)
		}
	}
	if err := unstructured.SetNestedMap(trees[ours], taken, path...); err != nil {
		return nil, err
	}
	for i, tree := range trees {
		if tree == nil {
			continue
		}
		b, err := json.Marshal(tree)
		if err != nil {
			return nil, err
		}
		all[i].FieldsV1 = metav1.NewFieldsV1(string(b))
	}
	return all, nil
}

// convertNew converts an object right after its creation. The cluster's controllers write to it at the same time, so it may take a few tries. If it does not work out, the next deploy does it.
func (t *Target) convertNew(ctx context.Context, o *object, u *unstructured.Unstructured) {
	for range 5 {
		if _, err := t.convert(ctx, o, u); !apierrors.IsConflict(err) {
			return
		}
		var err error
		if u, err = t.get(ctx, o.kind, o.name); err != nil || u == nil || !unconverted(u) {
			return
		}
	}
}

// remove deletes one object, but only the one the plan saw.
func (t *Target) remove(ctx context.Context, o *object, app string) error {
	if o.kind == secrets {
		return t.removeSecret(ctx, o, app)
	}
	now := o.live
	for {
		uid, version := now.GetUID(), now.GetResourceVersion()
		err := t.of(o.kind).Delete(ctx, o.name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}, PropagationPolicy: new(metav1.DeletePropagationBackground)})
		if apierrors.IsNotFound(err) {
			return nil // gone is what we wanted
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		fresh, stale := t.unchanged(ctx, o, app)
		if stale != nil {
			return stale
		}
		if fresh.GetResourceVersion() == version {
			return err
		}
		now = fresh
	}
}

// removeSecret deletes one of our Secrets unless a newer deploy uses it. They are immutable, so the uid says it all.
func (t *Target) removeSecret(ctx context.Context, o *object, app string) error {
	saved, err := t.get(ctx, secrets, o.name)
	if err != nil || saved == nil {
		return err
	}
	if err := t.unused(ctx, o.name, app); err != nil {
		return err
	}
	err = t.of(secrets).Delete(ctx, o.name, metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(o.live.GetUID()))})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	// Another deploy may have started to use it between the check and the deletion. It looks for the Secret after writing its Deployment, as we look at the Deployment after deleting, so one of the two always notices and puts it back.
	err = t.unused(ctx, o.name, app)
	if errors.Is(err, deployer.ErrStale) {
		saved.SetUID("")
		saved.SetResourceVersion("")
		saved.SetManagedFields(nil)
		return errors.Join(err, t.createSecret(ctx, saved))
	}
	return err
}

func (t *Target) unused(ctx context.Context, secret, app string) error {
	u, err := t.get(ctx, deployments, app)
	if err != nil || u == nil {
		return err
	}
	containers, _, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "template", "spec", "containers")
	for _, c := range elements(containers) {
		for _, e := range elements(c["env"]) {
			if name, _, _ := unstructured.NestedString(e, "valueFrom", "secretKeyRef", "name"); name == secret {
				return fmt.Errorf("another deploy uses it: %w", deployer.ErrStale)
			}
		}
	}
	return nil
}

func (t *Target) pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(t.poll):
		return nil
	}
}

// waitHealthy follows the rollout of our release until it is complete or has clearly failed.
func (r *rollout) waitHealthy(ctx context.Context, emit func(deployer.Event)) error {
	since := map[types.UID]time.Time{} // when each pod, or the Deployment itself, was first seen in trouble
	said := ""
	var last appsv1.DeploymentStatus
	moved := time.Now() // when the counts last changed
	for {
		u, err := r.t.get(ctx, deployments, r.app)
		if err != nil {
			return err
		}
		if u == nil {
			return fmt.Errorf("Deployment/%s was deleted during the rollout: %w", r.app, deployer.ErrStale)
		}
		var d appsv1.Deployment
		if err := decode(u, &d); err != nil {
			return err
		}
		if now := d.Spec.Template.Annotations[releaseAnnotation]; now != r.release {
			return fmt.Errorf("release %s was replaced by %s during the rollout: %w", r.release, now, deployer.ErrStale)
		}
		done, note := kube.Progress(&d)
		if done {
			r.markHealthy(ctx, &d)
			emit(deployer.Event{Change: -1, Message: note})
			return nil
		}
		all, err := r.t.pods(ctx, &d)
		if err != nil {
			return err
		}
		if d.Spec.Paused {
			return fmt.Errorf("%w: the Deployment is paused, so Kubernetes does not roll it out", deployer.ErrUnhealthy)
		}
		late := kube.Condition(&d, appsv1.DeploymentProgressing).Reason == "ProgressDeadlineExceeded"
		var failed *corev1.Pod
		var why string
		overdue := func(id types.UID) bool {
			if since[id].IsZero() {
				since[id] = time.Now()
			}
			return time.Since(since[id]) >= r.t.grace
		}
		if c := kube.Condition(&d, appsv1.DeploymentReplicaFailure); c.Status == corev1.ConditionTrue {
			note = c.Message
			if overdue(d.UID) {
				why = c.Reason + ": " + c.Message
			}
		}
		for i := range all {
			p := &all[i]
			if p.Annotations[releaseAnnotation] != r.release || p.DeletionTimestamp != nil {
				continue
			}
			tr := kube.Diagnose(p)
			if tr.Text == "" {
				continue
			}
			note = tr.Text
			if tr.Failing && (overdue(p.UID) || tr.Final) || late {
				failed, why = p, tr.Text
				break
			}
		}
		if late {
			c := kube.Condition(&d, appsv1.DeploymentProgressing)
			why = strings.TrimSuffix(c.Reason+": "+c.Message+"\n"+why, "\n")
			if failed == nil {
				failed = notReady(all, r.release)
			}
		}
		if why != "" {
			more, err := r.evidence(ctx, &d, all, failed)
			if err != nil {
				return fmt.Errorf("%w, but the reason cannot be shown: %w", deployer.ErrUnhealthy, err)
			}
			return fmt.Errorf("%w: %s%s", deployer.ErrUnhealthy, why, more)
		}
		if note != said {
			if err := r.learn(ctx, &d, all); err != nil {
				return err
			}
		}
		if s := d.Status; s.ObservedGeneration != last.ObservedGeneration || s.Replicas != last.Replicas || s.UpdatedReplicas != last.UpdatedReplicas || s.AvailableReplicas != last.AvailableReplicas {
			last, moved = s, time.Now()
		}
		// Kubernetes only times a new pod template, not scaling or a release that was complete once, and it says nothing if its controller is down.
		if limit := kube.Patience(&d, r.t.grace, r.t.limit); time.Since(moved) > limit {
			more, err := r.evidence(ctx, &d, all, notReady(all, r.release))
			if err != nil {
				return fmt.Errorf("%w: no progress for %s, but the reason cannot be shown: %w", deployer.ErrUnhealthy, limit, err)
			}
			return fmt.Errorf("%w: no progress for %s: %s%s", deployer.ErrUnhealthy, limit, note, more)
		}
		if note != said {
			said = note
			emit(deployer.Event{Change: -1, Message: note})
		}
		if err := r.t.pause(ctx); err != nil {
			return err
		}
	}
}

// evidence returns what is known about the trouble of p. The Secrets are read before and after it, because one may be changed or removed in between.
func (r *rollout) evidence(ctx context.Context, d *appsv1.Deployment, all []corev1.Pod, p *corev1.Pod) (string, error) {
	if err := r.learn(ctx, d, all); err != nil {
		return "", err
	}
	text := r.t.evidence(ctx, p)
	return text, r.learn(ctx, d, all)
}

// learn hides the values of all Secrets that the pods can see by now, as well as those learned earlier. It is called after something the cluster or the app says was read and before it is passed on, because a Secret may be created, rotated or added by an admission webhook at any time.
func (r *rollout) learn(ctx context.Context, d *appsv1.Deployment, all []corev1.Pod) error {
	known, err := r.t.secretsOf(ctx, nil, podSpecs(d, all)...)
	if err != nil {
		return err
	}
	r.hide = append(r.hide, values(known)...)
	r.red = r.t.redactor(nil, r.hide...)
	return nil
}

// markHealthy records on the ReplicaSet that this release worked, so a later rollback can tell a good release from a bad one. Failing to do so only makes the history say "unknown".
func (r *rollout) markHealthy(ctx context.Context, d *appsv1.Deployment) {
	if kube.WantedReplicas(d) == 0 {
		return // it never ran
	}
	sets, err := r.t.replicaSets(ctx, d)
	if err != nil {
		return
	}
	for _, rs := range sets {
		if kube.SameTemplate(rs.Spec.Template, d.Spec.Template) && rs.Annotations[healthyAnnotation] == "" {
			_, _ = r.t.of(replicaSets).Patch(ctx, rs.Name, types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{%q:"true"}}}`, healthyAnnotation), metav1.PatchOptions{FieldManager: fieldManager})
		}
	}
}

// waitGone waits for the app's pods to stop. The objects themselves are deleted by then, and the cluster collects the ReplicaSets.
func (r *rollout) waitGone(ctx context.Context, emit func(deployer.Event)) error {
	said := -1
	moved := time.Now()
	for {
		var left []corev1.Pod
		for _, label := range []string{appLabel, releaseLabel} {
			more, err := list[corev1.Pod](ctx, r.t, pods, metav1.ListOptions{LabelSelector: label + "=" + r.app})
			if err != nil {
				return err
			}
			left = append(left, more...)
		}
		if len(left) == 0 {
			return nil
		}
		if len(left) != said {
			said, moved = len(left), time.Now()
			emit(deployer.Event{Change: -1, Message: fmt.Sprintf("waiting for %d pods to stop", said)})
		}
		if time.Since(moved) > r.t.limit {
			return fmt.Errorf("everything is deleted, but after %s there is still %s", r.t.limit, lingering(&left[0]))
		}
		if err := r.t.pause(ctx); err != nil {
			return err
		}
	}
}

// lingering says what the cluster knows about a pod that does not go away.
func lingering(p *corev1.Pod) string {
	text := fmt.Sprintf("pod %s on node %q in phase %s", p.Name, p.Spec.NodeName, p.Status.Phase)
	if p.Status.Reason != "" {
		text += ": " + p.Status.Reason + ": " + p.Status.Message
	}
	if len(p.Finalizers) > 0 {
		text += ", held by finalizers " + strings.Join(p.Finalizers, ", ")
	}
	return text
}
