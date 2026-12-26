// Package k8s deploys an app to a Kubernetes cluster as one Deployment, one Service when the app has a port, and one immutable Secret when it has secrets.
//
// Everything is written with server-side apply, so fields other people set on the same objects survive. The cluster holds all state: a label marks the objects as ours, and the ReplicaSets are the release history.
package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

const (
	// fieldManager is the name every write is recorded under. Changing it would orphan the fields of existing deployments.
	fieldManager = "nsgo-deployer"

	// appLabel marks an object as ours. The common app.kubernetes.io/instance label is deliberately not set: Argo CD in label tracking mode would take the object for its own and could delete it.
	appLabel       = "nsgo-deployer/app"
	managedByLabel = "app.kubernetes.io/managed-by"

	// releaseAnnotation sits in the pod template, so every release gets its own ReplicaSet.
	releaseAnnotation = "nsgo-deployer/release"
	// templateAnnotation records the pod template as we sent it, with the app's port, health path and variable names, and whether the release ran a release command. The Deployment controller copies it to the ReplicaSet, where a rollback finds which fields were ours and which were defaults or someone else's.
	templateAnnotation = "nsgo-deployer/template"
	// healthyAnnotation is put on a ReplicaSet once its release was healthy.
	healthyAnnotation = "nsgo-deployer/healthy"
)

// Config says which cluster and namespace to use and holds the settings only Kubernetes has.
type Config struct {
	Context         string          `json:"context,omitempty"`         // a kubeconfig context; empty is the current one
	Namespace       string          `json:"namespace,omitempty"`       // must already exist; empty is the context's
	CPU             string          `json:"cpu,omitempty"`             // requested, such as "250m"
	Memory          string          `json:"memory,omitempty"`          // requested and the limit, such as "256Mi"
	PullSecret      string          `json:"pullSecret,omitempty"`      // an existing image pull Secret
	DeploymentPatch json.RawMessage `json:"deploymentPatch,omitempty"` // a strategic merge patch, in JSON
	Kubeconfig      string          `json:"-"`                         // empty: KUBECONFIG, the default file, then in-cluster
	AllowExec       bool            `json:"-"`                         // let a non-default Kubeconfig run its helper program; this is not a sandbox
	REST            *rest.Config    `json:"-"`                         // the caller's own connection; wins over Kubeconfig and Context
	Adopt           bool            `json:"-"`                         // take over a same-named Deployment and Service
}

// Target deploys to one namespace of one cluster. Each caller needs to read and write Deployments, Services and Secrets to read and patch ReplicaSets, and to read Pods, their logs and Events there. An app with a release command also needs the right to create, get, list, patch and delete Jobs.
type Target struct {
	context, server string // for Destination
	cfg             Config
	namespace       string
	client          dynamic.Interface
	core            *rest.RESTClient // only for logs, which are not objects
	private         []string         // credentials from the configuration, removed from all output

	poll time.Duration
	// grace is how long a container may be in trouble before the release counts as failed. One failed pull or crash often fixes itself.
	grace time.Duration
	// limit is how long to wait without any progress where the cluster itself sets no limit.
	limit time.Duration
}

var _ deployer.Target = (*Target)(nil)

// New checks cfg and prepares a connection. It does not contact the cluster.
func New(cfg Config) (*Target, error) {
	for name, q := range map[string]string{"cpu": cfg.CPU, "memory": cfg.Memory} {
		if q == "" {
			continue
		}
		if _, err := resource.ParseQuantity(q); err != nil {
			return nil, fmt.Errorf("%s %q: %w", name, q, err)
		}
	}
	t := &Target{cfg: cfg, poll: time.Second, grace: 15 * time.Second, limit: 10 * time.Minute}
	if len(cfg.DeploymentPatch) > 0 {
		var patch any
		if err := json.Unmarshal(cfg.DeploymentPatch, &patch); err != nil {
			return nil, fmt.Errorf("deploymentPatch is not valid JSON: %w", err)
		}
		if _, ok := patch.(map[string]any); !ok {
			return nil, errors.New("deploymentPatch must be a JSON object")
		}
		t.private = envValues(patch)
	}
	conn, context, namespace, err := kube.Connect(kube.Config{Kubeconfig: cfg.Kubeconfig, Context: cfg.Context, Namespace: cfg.Namespace, AllowExec: cfg.AllowExec, REST: cfg.REST})
	if err != nil {
		return nil, err
	}
	t.namespace, t.context, t.server = namespace, context, conn.Host
	t.private = append(t.private, conn.BearerToken, conn.Password)
	if t.client, err = dynamic.NewForConfig(conn); err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	metav1.AddToGroupVersion(scheme, schema.GroupVersion{Version: "v1"})
	core := rest.CopyConfig(conn)
	core.APIPath = "/api"
	core.GroupVersion = &schema.GroupVersion{Version: "v1"}
	core.NegotiatedSerializer = serializer.NewCodecFactory(scheme).WithoutConversion()
	if t.core, err = rest.RESTClientFor(core); err != nil {
		return nil, err
	}
	return t, nil
}

// Destination names the cluster and namespace this target is bound to. A Config may leave the context to the kubeconfig, whose current context can move at any time, so this is what to show a person, and not the Config. It makes no request.
func (t *Target) Destination() string {
	server := t.server
	if i := strings.LastIndex(server, "@"); i >= 0 { // a password in the address
		scheme, _, ok := strings.Cut(server, "://")
		server = server[i+1:]
		if ok {
			server = scheme + "://" + server
		}
	}
	if t.context == "" {
		return fmt.Sprintf("Kubernetes at %s, namespace %s", server, t.namespace)
	}
	return fmt.Sprintf("Kubernetes context %s at %s, namespace %s", t.context, server, t.namespace)
}

// Format implements fmt.Formatter for every verb, because the fields hold credentials.
func (t *Target) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.Destination()) }

// LogValue implements slog.LogValuer.
func (t *Target) LogValue() slog.Value { return slog.StringValue(t.Destination()) }

// envValues finds the literal environment values anywhere in a patch. They may be credentials.
func envValues(v any) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		for k, c := range v {
			if list, ok := c.([]any); ok && k == "env" {
				for _, e := range list {
					m, _ := e.(map[string]any)
					if s, ok := m["value"].(string); ok {
						out = append(out, s)
					}
				}
			}
			out = append(out, envValues(c)...)
		}
	case []any:
		for _, c := range v {
			out = append(out, envValues(c)...)
		}
	}
	return out
}

// kind is one of the object types this package handles.
type kind struct {
	name string
	gvr  schema.GroupVersionResource
}

var (
	deployments = kind{"Deployment", schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}}
	services    = kind{"Service", schema.GroupVersionResource{Version: "v1", Resource: "services"}}
	secrets     = kind{"Secret", schema.GroupVersionResource{Version: "v1", Resource: "secrets"}}
	replicaSets = kind{"ReplicaSet", schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}}
	jobs        = kind{"Job", schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}}
	pods        = kind{"Pod", schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	events      = kind{"Event", schema.GroupVersionResource{Version: "v1", Resource: "events"}}
)

func (t *Target) of(k kind) dynamic.ResourceInterface {
	return t.client.Resource(k.gvr).Namespace(t.namespace)
}

// get returns nil if the object does not exist.
func (t *Target) get(ctx context.Context, k kind, name string) (*unstructured.Unstructured, error) {
	u, err := t.of(k).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return u, err
}

func list[T any](ctx context.Context, t *Target, k kind, opts metav1.ListOptions) ([]T, error) {
	l, err := t.of(k).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	out := make([]T, len(l.Items))
	for i := range l.Items {
		if err := decode(&l.Items[i], &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func decode(u *unstructured.Unstructured, into any) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, into)
}

// ownSecrets lists the Secrets this library created for app.
func (t *Target) ownSecrets(ctx context.Context, app string) ([]corev1.Secret, error) {
	return list[corev1.Secret](ctx, t, secrets, metav1.ListOptions{LabelSelector: appLabel + "=" + app})
}

func secretPrefix(app string) string { return app + "-env-" }

// redactor hides the configuration's credentials and every value in the given Secrets.
func (t *Target) redactor(from []corev1.Secret, more ...string) *redact.Redactor {
	hide := slices.Concat(t.private, more, values(from))
	for _, v := range hide {
		// A plain variable may contain the value, and is written differently in a Deployment than in the app's own output.
		if strings.Contains(v, "$") {
			plain, _ := literal(v)
			hide = append(hide, escape(v), plain)
		}
	}
	return redact.New(hide...)
}

func values(from []corev1.Secret) []string {
	var out []string
	for _, s := range from {
		for _, v := range s.Data {
			out = append(out, string(v))
		}
	}
	return out
}

func isOurs(u metav1.Object, app string) bool { return u.GetLabels()[appLabel] == app }

// controller names the GitOps controller that manages u and the application it belongs to, or returns "".
//
// Argo CD, from its docs/user-guide/resource_tracking.md and common/common.go: the tracking-id annotation is the default, and label mode uses app.kubernetes.io/instance or, as its docs suggest instead, argocd.argoproj.io/instance. Helm charts also set app.kubernetes.io/instance, so that label only counts when Argo CD's field manager has written to the object.
//
// Flux, from SetOwnerLabels in fluxcd/pkg/ssa and the origin labels of helm-controller: <group>/name and <group>/namespace.
func controller(u *unstructured.Unstructured) string {
	labels := u.GetLabels()
	if id := u.GetAnnotations()["argocd.argoproj.io/tracking-id"]; id != "" {
		name, _, _ := strings.Cut(id, ":")
		return fmt.Sprintf("Argo CD application %q", name)
	}
	if name := labels["argocd.argoproj.io/instance"]; name != "" {
		return fmt.Sprintf("Argo CD application %q", name)
	}
	if name := labels["app.kubernetes.io/instance"]; name != "" && slices.ContainsFunc(u.GetManagedFields(), func(f metav1.ManagedFieldsEntry) bool {
		return strings.HasPrefix(f.Manager, "argocd-")
	}) {
		return fmt.Sprintf("Argo CD application %q", name)
	}
	for _, flux := range []struct{ group, kind string }{
		{"kustomize.toolkit.fluxcd.io", "Kustomization"},
		{"helm.toolkit.fluxcd.io", "HelmRelease"},
	} {
		if name := labels[flux.group+"/name"]; name != "" {
			return fmt.Sprintf("Flux %s %q", flux.kind, labels[flux.group+"/namespace"]+"/"+name)
		}
	}
	return ""
}

// refuse returns the error for an object that must not be changed, or nil. Adopting does not help against a GitOps controller: it would put its own version back.
func refuse(u *unstructured.Unstructured, app string, adopt bool) error {
	if u == nil {
		return nil
	}
	name := u.GetKind() + "/" + u.GetName()
	if by := controller(u); by != "" {
		err := fmt.Errorf("%s is managed by %s, which would revert any change made here; change it at its source: %w", name, by, deployer.ErrNotOwned)
		if strings.HasPrefix(by, "Argo CD") {
			err = fmt.Errorf("%w; use an argocd target for it", err)
		}
		return err
	}
	if !adopt && !isOurs(u, app) {
		return fmt.Errorf("%s: %w", name, deployer.ErrAdoptable)
	}
	return nil
}

func isStatus(err error, code int32) bool {
	var s apierrors.APIStatus
	return errors.As(err, &s) && s.Status().Code == code
}

func isForbidden(err error) bool { return isStatus(err, http.StatusForbidden) }

func encode(data map[string][]byte) map[string]any {
	out := make(map[string]any, len(data))
	for k, v := range data {
		out[k] = base64.StdEncoding.EncodeToString(v)
	}
	return out
}
