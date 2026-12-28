package kube

import (
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func benchPodTemplate(image, hash string, envCount int) corev1.PodTemplateSpec {
	env := make([]corev1.EnvVar, 0, envCount)
	for i := range envCount {
		if i%4 == 0 {
			env = append(env, corev1.EnvVar{
				Name: fmt.Sprintf("SECRET_%02d", i),
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "web-env-abc123"},
						Key:                  fmt.Sprintf("SECRET_%02d", i),
					},
				},
			})
		} else {
			env = append(env, corev1.EnvVar{
				Name:  fmt.Sprintf("VAR_%02d", i),
				Value: fmt.Sprintf("value-%02d", i),
			})
		}
	}
	labels := map[string]string{
		"nsgo-deployer/app":            "web",
		"app.kubernetes.io/managed-by": "nsgo-deployer",
	}
	if hash != "" {
		labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: labels,
			Annotations: map[string]string{
				ContainerAnnotation:     "web",
				"nsgo-deployer/release": "20261227-120000-abcdef",
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:    "init",
					Image:   "busybox:1.36",
					Command: []string{"sh", "-c", "echo ready"},
				},
			},
			Containers: []corev1.Container{
				{
					Name:  "web",
					Image: image,
					Args:  []string{"serve", "--port", "8080", "--workers", "4"},
					Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}},
					Env:   env,
					ReadinessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/healthz",
								Port: intstr.FromInt32(8080),
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("250m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name:         "certs",
					VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "tls-certs"}},
				},
			},
		},
	}
}

func BenchmarkSameTemplate(b *testing.B) {
	a := benchPodTemplate("ghcr.io/acme/web:v1", "hash-12345", 30)
	c := benchPodTemplate("ghcr.io/acme/web:v1", "", 30)
	b.ReportAllocs()
	for b.Loop() {
		if !SameTemplate(a, c) {
			b.Fatal("expected same")
		}
	}
}

func BenchmarkCurrent(b *testing.B) {
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "dep-uid", Generation: 5},
		Spec:       appsv1.DeploymentSpec{Template: benchPodTemplate("ghcr.io/acme/web:v10", "", 30)},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 5},
	}
	sets := make([]appsv1.ReplicaSet, 10)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	for i := range sets {
		img := fmt.Sprintf("ghcr.io/acme/web:v%d", i+1)
		sets[i] = appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("web-%d", i+1),
				CreationTimestamp: metav1.NewTime(now.Add(time.Duration(i) * time.Hour)),
				OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			},
			Spec: appsv1.ReplicaSetSpec{
				Template: benchPodTemplate(img, fmt.Sprintf("hash-%d", i+1), 30),
			},
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if rs := Current(d, sets); rs == nil || rs.Name != "web-10" {
			b.Fatalf("got %v", rs)
		}
	}
}

func BenchmarkDiagnoseAndSecretNames(b *testing.B) {
	tpl := benchPodTemplate("ghcr.io/acme/web:v1", "hash-1", 30)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-abc123"},
		Spec:       tpl.Spec,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: "init", Ready: true, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "web", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	b.Run("Diagnose", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if tr := Diagnose(pod); tr.Text != "" {
				b.Fatal(tr)
			}
		}
	})
	b.Run("SecretNames", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if names := SecretNames(pod.Spec); len(names) == 0 {
				b.Fatal("empty")
			}
		}
	})
}
