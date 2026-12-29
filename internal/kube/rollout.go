package kube

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ContainerAnnotation is kubectl's own way to name the main container of a pod.
const ContainerAnnotation = "kubectl.kubernetes.io/default-container"

// Observed reports whether the cluster has seen the newest change to d. Until then the status still speaks of the release before.
func Observed(d *appsv1.Deployment) bool { return d.Status.ObservedGeneration >= d.Generation }

// Condition returns one condition of d, or an empty one if d has none or it is not [Observed]. So a deploy that repairs an app is not blamed for the deadline the broken release missed.
func Condition(d *appsv1.Deployment, t appsv1.DeploymentConditionType) appsv1.DeploymentCondition {
	if !Observed(d) {
		return appsv1.DeploymentCondition{}
	}
	for _, c := range d.Status.Conditions {
		if c.Type == t {
			return c
		}
	}
	return appsv1.DeploymentCondition{}
}

// WantedReplicas is what Kubernetes makes of spec.replicas: a missing one means 1.
func WantedReplicas(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

// Progress is the check `kubectl rollout status` makes.
func Progress(d *appsv1.Deployment) (done bool, note string) {
	s := d.Status
	wanted := WantedReplicas(d)
	switch {
	case !Observed(d):
		return false, "waiting for the cluster to pick up the change"
	case s.UpdatedReplicas < wanted:
		return false, fmt.Sprintf("%d of %d new replicas started", s.UpdatedReplicas, wanted)
	case s.Replicas > s.UpdatedReplicas:
		return false, fmt.Sprintf("%d old replicas still running", s.Replicas-s.UpdatedReplicas)
	case s.AvailableReplicas < s.UpdatedReplicas:
		return false, fmt.Sprintf("%d of %d replicas available", s.AvailableReplicas, s.UpdatedReplicas)
	case wanted == 0:
		return true, "stopped"
	}
	return true, fmt.Sprintf("%d of %d replicas available", s.AvailableReplicas, wanted)
}

// Patience is how long to wait for d without any progress: a little more than its own deadline, so that the cluster's verdict comes first, or limit if it has none.
func Patience(d *appsv1.Deployment, grace, limit time.Duration) time.Duration {
	if s := d.Spec.ProgressDeadlineSeconds; s != nil && *s != math.MaxInt32 { // which Kubernetes takes as "never"
		return time.Duration(*s)*time.Second + 2*grace
	}
	return limit
}

func labelsEqualIgnoringHash(a, b map[string]string) bool {
	na := len(a)
	if _, ok := a[appsv1.DefaultDeploymentUniqueLabelKey]; ok {
		na--
	}
	nb := len(b)
	if _, ok := b[appsv1.DefaultDeploymentUniqueLabelKey]; ok {
		nb--
	}
	if na != nb {
		return false
	}
	for k, va := range a {
		if k == appsv1.DefaultDeploymentUniqueLabelKey {
			continue
		}
		if vb, ok := b[k]; !ok || vb != va {
			return false
		}
	}
	return true
}

// SameTemplate compares pod templates the way the Deployment controller does.
func SameTemplate(a, b corev1.PodTemplateSpec) bool {
	if len(a.Spec.Containers) != len(b.Spec.Containers) || len(a.Spec.InitContainers) != len(b.Spec.InitContainers) {
		return false
	}
	for i := range a.Spec.Containers {
		if a.Spec.Containers[i].Image != b.Spec.Containers[i].Image || a.Spec.Containers[i].Name != b.Spec.Containers[i].Name {
			return false
		}
	}
	if !labelsEqualIgnoringHash(a.Labels, b.Labels) {
		return false
	}
	if len(a.Annotations) != len(b.Annotations) {
		return false
	}
	for k, va := range a.Annotations {
		if vb, ok := b.Annotations[k]; !ok || vb != va {
			return false
		}
	}
	a.Labels, b.Labels = nil, nil
	a.Annotations, b.Annotations = nil, nil
	return equality.Semantic.DeepEqual(a, b)
}

// Current returns the one of sets that runs the present template of d, or nil if there is none yet or d is not [Observed]. Of several with that template it takes the oldest, as the Deployment controller does (FindNewReplicaSet in kubernetes/pkg/controller/deployment/util). Its pods are those that [metav1.IsControlledBy] it.
func Current(d *appsv1.Deployment, sets []appsv1.ReplicaSet) *appsv1.ReplicaSet {
	if !Observed(d) {
		return nil
	}
	var found *appsv1.ReplicaSet
	for i := range sets {
		rs := &sets[i]
		if !metav1.IsControlledBy(rs, d) || !SameTemplate(rs.Spec.Template, d.Spec.Template) {
			continue
		}
		if found == nil || cmp.Or(rs.CreationTimestamp.Compare(found.CreationTimestamp.Time), cmp.Compare(rs.Name, found.Name)) < 0 {
			found = rs
		}
	}
	return found
}

// MainContainer finds the app's container: the one the template names, the one called like the app, or the only one.
func MainContainer(t corev1.PodTemplateSpec, app string) (int, error) {
	for _, name := range []string{t.Annotations[ContainerAnnotation], app} {
		if i := slices.IndexFunc(t.Spec.Containers, func(c corev1.Container) bool { return c.Name == name }); i >= 0 {
			return i, nil
		}
	}
	if len(t.Spec.Containers) == 1 {
		return 0, nil
	}
	return 0, fmt.Errorf("cannot tell which of its %d containers runs the app; name it in the pod template annotation %s", len(t.Spec.Containers), ContainerAnnotation)
}

// Trouble is what keeps a pod from becoming ready.
type Trouble struct {
	Text    string // the cluster's own words, with the pod's name; they may repeat a secret
	Failing bool   // a container cannot run
	Final   bool   // and trying again cannot help
}

// Diagnose says what keeps a pod from becoming ready, or returns an empty text if it is merely starting.
func Diagnose(p *corev1.Pod) Trouble {
	say := func(reason, message string) string {
		return strings.TrimSuffix(fmt.Sprintf("pod %s: %s: %s", p.Name, reason, message), ": ")
	}
	for _, list := range [2][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for i := range list {
			c := &list[i]
			w := c.State.Waiting
			if w != nil && w.Reason == "CrashLoopBackOff" {
				text := say(w.Reason, w.Message)
				if last := c.LastTerminationState.Terminated; last != nil {
					text = say(w.Reason, fmt.Sprintf("the container exited with code %d (%s), restarts: %d", last.ExitCode, last.Reason, c.RestartCount))
				}
				return Trouble{Text: text, Failing: c.RestartCount > 0}
			}
			if w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
				return Trouble{Text: say(w.Reason, w.Message), Failing: true, Final: w.Reason == "InvalidImageName" || w.Reason == "ErrImageNeverPull"}
			}
		}
	}
	// An init container is meant to finish, the others are not, not even with code 0.
	for i := range p.Status.ContainerStatuses {
		c := &p.Status.ContainerStatuses[i]
		if term := c.State.Terminated; term != nil {
			// The first crash is often an app that started before its database, so one alone is no failure.
			return Trouble{Text: say(term.Reason, fmt.Sprintf("the container exited with code %d, restarts: %d", term.ExitCode, c.RestartCount)), Failing: c.RestartCount > 0}
		}
	}
	for i := range p.Status.InitContainerStatuses {
		c := &p.Status.InitContainerStatuses[i]
		if term := c.State.Terminated; term != nil && term.ExitCode != 0 {
			return Trouble{Text: say(term.Reason, fmt.Sprintf("the container exited with code %d, restarts: %d", term.ExitCode, c.RestartCount)), Failing: c.RestartCount > 0}
		}
	}
	for i := range p.Status.Conditions {
		c := &p.Status.Conditions[i]
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			// An autoscaler may be adding a node, so this alone never fails a release.
			return Trouble{Text: fmt.Sprintf("pod %s: %s: %s", p.Name, c.Reason, c.Message)}
		}
	}
	return Trouble{}
}

// Ready reports whether the pod is ready to serve.
func Ready(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// SecretNames returns the Secrets whose values a pod can see. Its log and the messages about it may repeat them.
func SecretNames(p corev1.PodSpec) []string {
	var out []string
	for _, list := range [2][]corev1.Container{p.InitContainers, p.Containers} {
		for i := range list {
			c := &list[i]
			for j := range c.Env {
				e := &c.Env[j]
				if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
					out = append(out, e.ValueFrom.SecretKeyRef.Name)
				}
			}
			for j := range c.EnvFrom {
				f := &c.EnvFrom[j]
				if f.SecretRef != nil {
					out = append(out, f.SecretRef.Name)
				}
			}
		}
	}
	for i := range p.Volumes {
		v := &p.Volumes[i]
		if v.Secret != nil {
			out = append(out, v.Secret.SecretName)
		}
		if v.Projected != nil {
			for j := range v.Projected.Sources {
				from := &v.Projected.Sources[j]
				if from.Secret != nil {
					out = append(out, from.Secret.Name)
				}
			}
		}
	}
	return out
}
