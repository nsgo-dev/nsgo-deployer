package kube

import (
	"math"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// deployment runs image and has missed its deadline.
func deployment(image string) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "d", Generation: 2}, Spec: appsv1.DeploymentSpec{Template: template(image)}}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1, Conditions: []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Reason: "MinimumReplicasAvailable"},
		{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"},
	}}
	return d
}

func template(image string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image}}}}
}

// TestNewestChange has a change that repairs a broken release: until the cluster has seen it, nothing in the status is about it.
func TestNewestChange(t *testing.T) {
	d := deployment("web:2")
	sets := []appsv1.ReplicaSet{replicaSet(d, "web-a", "web:2", 0)}
	if c := Condition(d, appsv1.DeploymentProgressing); c.Reason != "ProgressDeadlineExceeded" {
		t.Errorf("seen: got %+v", c)
	}
	if done, note := Progress(d); !done || Current(d, sets) == nil {
		t.Errorf("seen: got %v %q, %v", done, note, Current(d, sets))
	}
	if c := Condition(d, appsv1.DeploymentReplicaFailure); c != (appsv1.DeploymentCondition{}) {
		t.Errorf("a condition it does not have: got %+v", c)
	}
	d.Generation++
	if c := Condition(d, appsv1.DeploymentProgressing); c != (appsv1.DeploymentCondition{}) {
		t.Errorf("not seen yet: got %+v", c)
	}
	if done, note := Progress(d); done || Current(d, sets) != nil {
		t.Errorf("not seen yet: got %v %q, %v", done, note, Current(d, sets))
	}
}

func replicaSet(d *appsv1.Deployment, name, image string, age time.Duration) appsv1.ReplicaSet {
	rs := appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: name, CreationTimestamp: metav1.NewTime(time.Unix(1e9, 0).Add(-age)),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}, Spec: appsv1.ReplicaSetSpec{Template: template(image)}}
	rs.Spec.Template.Labels = map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: name}
	return rs
}

func TestCurrent(t *testing.T) {
	d := deployment("web:2")
	other := deployment("web:2")
	other.UID = "other"
	old, theirs := replicaSet(d, "web-old", "web:1", 3*time.Hour), replicaSet(other, "web-theirs", "web:2", 4*time.Hour)
	first, second := replicaSet(d, "web-first", "web:2", 2*time.Hour), replicaSet(d, "web-second", "web:2", time.Hour)
	for name, tc := range map[string]struct {
		sets []appsv1.ReplicaSet
		want string
	}{
		"none yet":                {sets: []appsv1.ReplicaSet{old, theirs}},
		"one":                     {sets: []appsv1.ReplicaSet{old, theirs, second}, want: "web-second"},
		"two, the older is first": {sets: []appsv1.ReplicaSet{first, second}, want: "web-first"},
		"two, the older is last":  {sets: []appsv1.ReplicaSet{second, first}, want: "web-first"},
	} {
		got := ""
		if rs := Current(d, tc.sets); rs != nil {
			got = rs.Name
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestPatience(t *testing.T) {
	for name, tc := range map[string]struct {
		deadline *int32
		want     time.Duration
	}{
		"none":  {nil, time.Hour},
		"never": {new(int32(math.MaxInt32)), time.Hour},
		"60 s":  {new(int32(60)), 90 * time.Second},
	} {
		if got := Patience(&appsv1.Deployment{Spec: appsv1.DeploymentSpec{ProgressDeadlineSeconds: tc.deadline}}, 15*time.Second, time.Hour); got != tc.want {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}

func TestMainContainer(t *testing.T) {
	for name, tc := range map[string]struct {
		annotation string
		containers []string
		want       int // -1: cannot tell
	}{
		"the only one":      {containers: []string{"nginx"}, want: 0},
		"named like it":     {containers: []string{"proxy", "web"}, want: 1},
		"the template's":    {annotation: "proxy", containers: []string{"web", "proxy"}, want: 1},
		"none fits":         {containers: []string{"a", "b"}, want: -1},
		"annotation is old": {annotation: "gone", containers: []string{"a", "web"}, want: 1},
	} {
		pod := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{ContainerAnnotation: tc.annotation}}}
		for _, c := range tc.containers {
			pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: c})
		}
		i, err := MainContainer(pod, "web")
		if err != nil {
			i = -1
		}
		if i != tc.want || err != nil && !strings.Contains(err.Error(), ContainerAnnotation) {
			t.Errorf("%s: got %d, %v", name, i, err)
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
		if got := Diagnose(p); got.Failing != tc.failing || got.Final != tc.final || (got.Text == "") != (tc.text == "") || !strings.Contains(got.Text, tc.text) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
