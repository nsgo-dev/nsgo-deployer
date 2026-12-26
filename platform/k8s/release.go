package k8s

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

// releaseLabel holds the app's name on the Job of a release command and on its pod. They have no appLabel, because the Service and the Deployment select by that one.
const releaseLabel = "nsgo-deployer/release-command"

// releaseName is the same for every release, so that the cluster itself lets only one release command of an app exist.
func releaseName(app string) string { return app + "-release-command" }

// releaseJob returns the Job that runs the release command. It starts from the finished pod template, because the command may need the volumes, the service account or the sidecars that a patch adds.
func releaseJob(w *want, container string) map[string]any {
	template := runtime.DeepCopyJSON(podTemplate(w.deployment))
	labels, _, _ := unstructured.NestedMap(template, "metadata", "labels")
	selected, _, _ := unstructured.NestedMap(w.deployment, "spec", "selector", "matchLabels")
	maps.DeleteFunc(labels, func(k string, _ any) bool { _, ok := selected[k]; return ok || k == appLabel })
	labels[releaseLabel], labels[managedByLabel] = w.app, fieldManager
	template["metadata"].(map[string]any)["labels"] = labels

	spec := template["spec"].(map[string]any)
	spec["restartPolicy"] = "Never"
	// Nobody ever sets this condition, so the pod is never ready and gets no traffic, not even from a Service of somebody else that selects a label from the patch.
	spec["readinessGates"] = []any{map[string]any{"conditionType": releaseLabel}}
	// These spread the replicas of the app. The pod is none, and next to them there may be no place left that they allow.
	delete(spec, "topologySpreadConstraints")
	unstructured.RemoveNestedField(spec, "affinity", "podAntiAffinity")
	for _, c := range elements(spec["containers"]) {
		for _, k := range []string{"ports", "readinessProbe", "livenessProbe", "startupProbe"} {
			delete(c, k)
		}
	}
	c := containerOf(template, container)
	delete(c, "lifecycle") // a hook written for the server, which may wait for its port
	args := make([]any, len(w.releaseArgs))
	for i, arg := range w.releaseArgs {
		args[i] = arg
	}
	c["args"] = args
	return map[string]any{
		"apiVersion": jobs.gvr.GroupVersion().String(),
		"kind":       jobs.name,
		"metadata":   map[string]any{"name": releaseName(w.app), "labels": map[string]any{releaseLabel: w.app, managedByLabel: fieldManager}},
		// runJob starts it.
		"spec": map[string]any{"suspend": true, "backoffLimit": int64(0), "template": template},
	}
}

// releaseStep returns the step that runs the release command. earlier are the Jobs that go before it.
func (t *Target) releaseStep(ctx context.Context, w *want, container string, shown *mask, earlier []*object) (*object, error) {
	o := &object{kind: jobs, name: releaseName(w.app), want: releaseJob(w, container), container: container}
	if len(earlier) == 0 {
		_, err := t.preview(ctx, o)
		if apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("%s/%s, whose name the release command needs: %w", jobs.name, o.name, deployer.ErrNotOwned)
		}
		if err != nil {
			return nil, shown.red.Error(fmt.Errorf("the cluster refused %s/%s for the release command: %w", jobs.name, o.name, err))
		}
	}
	own := *shown
	own.after = maps.Clone(shown.after)
	o.change = deployer.Change{Action: deployer.Create, Resource: jobs.name + "/" + o.name}
	for i, arg := range w.releaseArgs {
		own.after[own.argPath(i)] = arg
		plain, _ := literal(arg)
		o.change.Fields = append(o.change.Fields, deployer.FieldChange{Path: own.argPath(i), New: diff.Shown(own.red.String(plain))})
	}
	o.change.Native = own.native(o.want)
	return o, nil
}

// releaseJobs lists what is left of earlier release commands. Whoever may not see Jobs can still deploy an app that has no release command.
func (t *Target) releaseJobs(ctx context.Context, app string, needed bool) ([]*object, error) {
	l, err := t.of(jobs).List(ctx, metav1.ListOptions{LabelSelector: releaseLabel + "=" + app})
	if isForbidden(err) && !needed {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("looking for earlier release commands: %w", err)
	}
	var out []*object
	for i := range l.Items {
		u := &l.Items[i]
		if u.GetDeletionTimestamp() == nil {
			out = append(out, deletion(jobs, u))
		} else if needed && u.GetName() == releaseName(app) {
			return nil, fmt.Errorf("%s/%s, which ran the release command of an earlier deploy, is still being deleted: %w", jobs.name, u.GetName(), deployer.ErrStale)
		}
	}
	return out, nil
}

// underWay reports whether a Job may still run its command, or start it.
func (t *Target) underWay(ctx context.Context, u *unstructured.Unstructured) (bool, error) {
	var job batchv1.Job
	if err := decode(u, &job); err != nil {
		return false, err
	}
	// A suspended Job has not begun, and the deploy that made it finds out that it is gone when it wants to start it.
	if job.Spec.Suspend != nil && *job.Spec.Suspend || slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue
	}) {
		return false, nil
	}
	pod, err := t.podOf(ctx, u)
	if err != nil {
		return false, err
	}
	if pod != nil {
		// The Job does not complete as long as a sidecar runs.
		state := stateOf(pod, shownContainer(job.Spec.Template, "").Name)
		if state.Running != nil {
			return true, nil
		}
		if state.Terminated != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			return false, nil
		}
	}
	// No deploy waits longer than this for the start.
	return time.Since(job.CreationTimestamp.Time) < t.limit, nil
}

func (t *Target) podOf(ctx context.Context, job *unstructured.Unstructured) (*corev1.Pod, error) {
	all, err := list[corev1.Pod](ctx, t, pods, metav1.ListOptions{LabelSelector: releaseLabel + "=" + job.GetLabels()[releaseLabel]})
	if i := slices.IndexFunc(all, func(p corev1.Pod) bool { return metav1.IsControlledBy(&p, job) }); i >= 0 {
		return &all[i], err
	}
	return nil, err
}

func stateOf(p *corev1.Pod, container string) corev1.ContainerState {
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == container {
			return c.State
		}
	}
	return corev1.ContainerState{}
}

// removeJob deletes a Job that the plan found, but not while its command runs, unless the whole app goes.
func (r *rollout) removeJob(ctx context.Context, o *object) error {
	now, err := r.t.get(ctx, jobs, o.name)
	if err != nil || now == nil {
		return err
	}
	if !r.destroy {
		busy := now.GetUID() != o.live.GetUID()
		if !busy {
			if busy, err = r.t.underWay(ctx, now); err != nil {
				return err
			}
		}
		if busy {
			return fmt.Errorf("it runs the release command of another deploy, or of one that was interrupted; wait until it has ended, or delete it if that deploy is gone: %w", deployer.ErrStale)
		}
	}
	return r.t.deleteJob(ctx, now, metav1.DeletePropagationBackground)
}

func (t *Target) deleteJob(ctx context.Context, job *unstructured.Unstructured, how metav1.DeletionPropagation) error {
	err := t.of(jobs).Delete(ctx, job.GetName(), metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(job.GetUID())), PropagationPolicy: &how})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) { // a conflict means that another one has the name by now
		return nil
	}
	return err
}

// runJob runs the release command and returns its Job once it has succeeded. The caller deletes the Job after writing the Deployment.
//
// Two deploys that planned from the same state must not both run it. The Job of the first has the name until its Deployment is written, so the second gets the name only when it can see that Deployment. That is why the Job is made first, then everything is looked at again, and only then the Job may start.
func (r *rollout) runJob(ctx context.Context, o *object, say func(string)) (*unstructured.Unstructured, error) {
	t := r.t
	job, err := t.of(jobs).Create(ctx, &unstructured.Unstructured{Object: o.want}, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("another deploy has started its release command: %w", deployer.ErrStale)
	}
	if err != nil {
		return nil, err
	}
	over, err := r.startJob(ctx, job, o.container, say)
	if err == nil {
		return job, nil
	}
	// With this policy the Job, and so its name, stays until the pod has stopped. The next deploy then cannot start its command beside this one.
	how := metav1.DeletePropagationForeground
	if over {
		how = metav1.DeletePropagationBackground
	}
	return nil, oneoff.Left(err, jobs.name+"/"+o.name, t.dropJob(ctx, job, how))
}

// startJob starts a Job and follows it to its end. over is false if its command may still run.
func (r *rollout) startJob(ctx context.Context, job *unstructured.Unstructured, container string, say func(string)) (over bool, err error) {
	for _, g := range r.guard {
		if _, err := r.t.unchanged(ctx, g, r.app); err != nil {
			return true, err
		}
	}
	_, err = r.t.of(jobs).Patch(ctx, job.GetName(), types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"uid":%q},"spec":{"suspend":false}}`, job.GetUID()), metav1.PatchOptions{FieldManager: fieldManager})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return true, fmt.Errorf("another deploy removed it: %w", deployer.ErrStale)
	}
	if err != nil {
		return false, err
	}
	return r.watchJob(ctx, job, container, say)
}

// dropJob deletes a Job even if ctx has ended.
func (t *Target) dropJob(ctx context.Context, job *unstructured.Unstructured, how metav1.DeletionPropagation) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.grace)
	defer cancel()
	return t.deleteJob(ctx, job, how)
}

// logged is a line of a log, or why there are no more.
type logged struct {
	deployer.LogLine
	err error
}

// lines sends what a container writes after from, until it ends or ctx does.
func (t *Target) lines(ctx context.Context, pod, container string, from time.Time, to chan<- logged) {
	defer close(to)
	send := func(l logged) bool {
		select {
		case to <- l:
			return true
		case <-ctx.Done():
			return false
		}
	}
	params := sinceParam(from)
	params["follow"] = "true"
	s, err := t.open(ctx, pod, container, params)
	if err != nil {
		send(logged{err: err})
		return
	}
	defer s.body.Close()
	for {
		l, err := s.next()
		if err != nil {
			if err != io.EOF {
				send(logged{err: err})
			}
			return
		}
		// sinceTime counts whole seconds, so the start of a reopened log repeats.
		if !l.Time.IsZero() && !l.Time.After(from) {
			continue
		}
		if !send(logged{LogLine: l}) {
			return
		}
	}
}

// watchJob passes on what the release command writes and returns nil once it has ended with code 0. over is false if it may still run. Only the app's container counts, because the Job of a pod with a sidecar never completes. A command that runs has no limit but ctx: nobody knows how long a migration takes.
func (r *rollout) watchJob(ctx context.Context, job *unstructured.Unstructured, container string, say func(string)) (over bool, err error) {
	t := r.t
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		out     oneoff.Output
		log     chan logged // nil if none is open
		unread  bool        // nothing came from it yet
		logErr  error
		from    time.Time // of the last line
		seen    *corev1.Pod
		said    string
		begun   = time.Now()
		trouble time.Time // since when it cannot start
		silent  time.Time // since when the cluster does not answer
		ended   time.Time
	)
	// The Secrets are read again before anything the cluster or the command says is passed on; see rollout.learn. A short interruption is no reason to stop the command here either.
	learn := func() error {
		if seen == nil {
			return nil
		}
		for since := time.Now(); ; {
			err := r.learn(ctx, &appsv1.Deployment{}, []corev1.Pod{*seen})
			if err == nil || time.Since(since) >= t.grace {
				return err
			}
			if err := t.pause(ctx); err != nil {
				return err
			}
		}
	}
	failed := func(why string) error {
		if err := learn(); err != nil {
			return fmt.Errorf("%w, but the reason cannot be shown: %w", deployer.ErrReleaseCommand, err)
		}
		return out.Failed(why)
	}
	verdict := func(end *corev1.ContainerStateTerminated) error {
		if end.ExitCode == 0 {
			return nil
		}
		reason := end.Reason
		if reason == "StartError" || reason == "ContainerCannotRun" { // containerd's and Docker's words for a program that is not there; it has no log
			return failed(": it could not start: " + reason + ": " + end.Message)
		}
		if reason == "Error" { // which says no more than the code
			reason = ""
		}
		why := oneoff.Exited(int(end.ExitCode), reason)
		if logErr != nil {
			why += fmt.Sprintf(", and its log cannot be read (%v)", logErr)
		}
		return failed(why)
	}
	for {
		var end *corev1.ContainerStateTerminated
		pod, err := t.podOf(ctx, job)
		switch {
		case ctx.Err() != nil:
			return false, ctx.Err()
		case err != nil:
			// The command goes on without us, and to stop a migration because of a short interruption would do harm.
			if silent.IsZero() {
				silent = time.Now()
			}
			if time.Since(silent) >= t.grace {
				return false, fmt.Errorf("the cluster does not say how the release command is doing: %w", err)
			}
		case pod == nil && seen != nil:
			return true, failed(": pod " + seen.Name + " was removed before it had ended")
		case pod == nil:
			silent = time.Time{}
			why, err := r.noPod(ctx, job)
			if err != nil {
				return true, err
			}
			if why != "" && trouble.IsZero() {
				trouble = time.Now()
			}
			if why != "" && time.Since(trouble) >= t.grace {
				return false, failed(": the cluster makes no pod for it: " + why)
			}
			if time.Since(begun) >= t.limit {
				return false, failed(fmt.Sprintf(": the cluster has made no pod for it in %s", t.limit))
			}
		default:
			silent, seen = time.Time{}, pod
			state := stateOf(pod, container)
			if end = state.Terminated; end != nil {
				if ended.IsZero() {
					ended = time.Now()
				}
				if time.Since(ended) >= t.grace {
					return true, verdict(end) // the end of its log does not come
				}
			}
			if end != nil || state.Running != nil {
				if log == nil {
					log, unread = make(chan logged), true
					go t.lines(ctx, pod.Name, container, from, log)
				}
				break
			}
			tr := kube.Diagnose(pod)
			if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
				why := tr.Text
				if pod.Status.Reason != "" { // the node refused or evicted it
					why = "pod " + pod.Name + ": " + pod.Status.Reason + ": " + pod.Status.Message
				}
				return true, failed(": it could not start: " + why + t.evidence(ctx, pod))
			}
			if !tr.Failing {
				trouble = time.Time{}
			} else if trouble.IsZero() {
				trouble = time.Now()
			}
			if tr.Failing && (tr.Final || time.Since(trouble) >= t.grace) {
				return false, failed(": it could not start: " + tr.Text + t.evidence(ctx, pod))
			}
			if time.Since(begun) >= t.limit {
				return false, failed(fmt.Sprintf(": it has not started in %s: %s%s", t.limit, tr.Text, t.evidence(ctx, pod)))
			}
			if tr.Text != "" && tr.Text != said {
				if err := learn(); err != nil {
					return false, err
				}
				said = tr.Text
				say(said)
			}
		}
		for look := time.After(t.poll); look != nil; {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-look:
				look = nil
			case l, more := <-log:
				switch {
				case !more && end != nil:
					return true, verdict(end)
				case !more:
					log = nil
				case l.err != nil:
					logErr = l.err
				default:
					// Once it has written something, it has read its own Secrets.
					if unread {
						if err := learn(); err != nil {
							return false, err
						}
					}
					unread, logErr, from = false, nil, l.Time
					say(out.Add(printable.LogLine(r.red.String(l.Text))))
				}
			}
		}
	}
}

// noPod says why a Job has no pod yet, or returns an empty text.
func (r *rollout) noPod(ctx context.Context, job *unstructured.Unstructured) (string, error) {
	u, err := r.t.get(ctx, jobs, job.GetName())
	if err != nil {
		return "", nil // the next look decides
	}
	if u == nil || u.GetUID() != job.GetUID() {
		return "", fmt.Errorf("another deploy removed it: %w", deployer.ErrStale)
	}
	return strings.TrimSpace(r.t.lastWarning(ctx, job.GetUID())), nil
}
