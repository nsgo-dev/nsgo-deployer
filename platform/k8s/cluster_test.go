package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
)

// server is a real kube-apiserver with etcd, or nil if its programs are not installed.
var server *rest.Config

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir := os.Getenv("KUBEBUILDER_ASSETS")
		if dir == "" {
			dir = "/usr/local/kubebuilder/bin"
		}
		if _, err := os.Stat(filepath.Join(dir, "kube-apiserver")); err == nil {
			env := &envtest.Environment{BinaryAssetsDirectory: dir}
			cfg, err := env.Start()
			if err != nil {
				fmt.Fprintln(os.Stderr, "starting the test API server:", err)
				return 1
			}
			defer env.Stop()
			server = cfg
		}
		return m.Run()
	}())
}

// cluster is one test's own namespace, with a stand-in for the controllers that envtest lacks.
type cluster struct {
	*testing.T
	cfg  *rest.Config
	kube kubernetes.Interface
	ns   string
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	if server == nil {
		t.Skip("no kube-apiserver; set KUBEBUILDER_ASSETS to the directory that `go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use -p path` prints")
	}
	t.Parallel()
	cfg := rest.CopyConfig(server)
	cfg.QPS, cfg.Burst = 500, 500
	c := &cluster{T: t, cfg: cfg, kube: kubernetes.NewForConfigOrDie(cfg)}
	ns, err := c.kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "nsd-"}}, metav1.CreateOptions{})
	c.must(err)
	c.ns = ns.Name
	return c
}

func (c *cluster) must(err error) {
	c.Helper()
	if err != nil {
		c.Fatal(err)
	}
}

func (c *cluster) target(edit ...func(*Config)) *Target {
	c.Helper()
	cfg := Config{REST: c.cfg, Namespace: c.ns}
	for _, e := range edit {
		e(&cfg)
	}
	t, err := New(cfg)
	c.must(err)
	t.poll, t.grace = 50*time.Millisecond, 500*time.Millisecond
	return t
}

func adopt(c *Config) { c.Adopt = true }

func (c *cluster) plan(t *Target, app deployer.App) *deployer.Plan {
	c.Helper()
	p, err := t.Plan(c.Context(), app)
	c.must(err)
	return p
}

func (c *cluster) apply(p *deployer.Plan, err error) {
	c.Helper()
	c.must(err)
	ctx, cancel := context.WithTimeout(c.Context(), 40*time.Second)
	defer cancel()
	c.must(p.Apply(ctx, nil))
}

func (c *cluster) deploy(app deployer.App) {
	c.Helper()
	c.apply(c.target().Plan(c.Context(), app))
}

func (c *cluster) deployment() *appsv1.Deployment {
	c.Helper()
	d, err := c.kube.AppsV1().Deployments(c.ns).Get(c.Context(), "web", metav1.GetOptions{})
	c.must(err)
	return d
}

func (c *cluster) service() *corev1.Service {
	c.Helper()
	s, err := c.kube.CoreV1().Services(c.ns).Get(c.Context(), "web", metav1.GetOptions{})
	c.must(err)
	return s
}

func (c *cluster) secrets() []corev1.Secret {
	c.Helper()
	l, err := c.kube.CoreV1().Secrets(c.ns).List(c.Context(), metav1.ListOptions{})
	c.must(err)
	return l.Items
}

// edit changes the live Deployment the way kubectl would, under another field manager.
func (c *cluster) edit(change func(*appsv1.Deployment)) {
	c.Helper()
	for {
		d := c.deployment()
		change(d)
		_, err := c.kube.AppsV1().Deployments(c.ns).Update(c.Context(), d, metav1.UpdateOptions{FieldManager: "kubectl-edit"})
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "the object has been modified") {
			c.Fatal(err)
		}
	}
}

func envOf(d *appsv1.Deployment) map[string]string {
	out := map[string]string{}
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		out[e.Name] = e.Value
		if ref := secretRef(e); ref != nil {
			out[e.Name] = "secret:" + ref.Name
		}
	}
	return out
}

// controllers makes ReplicaSets and writes status like the Deployment controller and the kubelet do. An image containing "bad" gets a pod that cannot pull it, and "stuck" one that fits on no node.
func (c *cluster) controllers() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			l, err := c.kube.AppsV1().Deployments(c.ns).List(ctx, metav1.ListOptions{})
			for i := range l.Items {
				if err == nil {
					_ = c.reconcile(ctx, &l.Items[i]) // a conflict is retried on the next round
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	c.Cleanup(func() { cancel(); <-done })
}

func (c *cluster) reconcile(ctx context.Context, d *appsv1.Deployment) error {
	apps := c.kube.AppsV1()
	all, err := apps.ReplicaSets(c.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	revision := 0
	var current *appsv1.ReplicaSet
	for i := range all.Items {
		rs := &all.Items[i]
		if !metav1.IsControlledBy(rs, d) {
			continue
		}
		var n int
		fmt.Sscan(rs.Annotations["deployment.kubernetes.io/revision"], &n)
		revision = max(revision, n)
		if kube.SameTemplate(rs.Spec.Template, d.Spec.Template) {
			current = rs
		}
	}
	if current == nil {
		hash := rand.String(8)
		rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Name: d.Name + "-" + hash, Labels: maps.Clone(d.Spec.Template.Labels), Annotations: maps.Clone(d.Annotations),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		}}
		if rs.Annotations == nil {
			rs.Annotations = map[string]string{}
		}
		rs.Annotations["deployment.kubernetes.io/revision"] = fmt.Sprint(revision + 1)
		rs.Spec.Template = *d.Spec.Template.DeepCopy()
		rs.Spec.Template.Labels["pod-template-hash"] = hash
		rs.Spec.Selector = d.Spec.Selector.DeepCopy()
		rs.Spec.Selector.MatchLabels["pod-template-hash"] = hash
		rs.Spec.Replicas = d.Spec.Replicas
		if current, err = apps.ReplicaSets(c.ns).Create(ctx, rs, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	if want := current.Annotations["deployment.kubernetes.io/revision"]; d.Annotations["deployment.kubernetes.io/revision"] != want {
		metav1.SetMetaDataAnnotation(&d.ObjectMeta, "deployment.kubernetes.io/revision", want)
		if d, err = apps.Deployments(c.ns).Update(ctx, d, metav1.UpdateOptions{FieldManager: "kube-controller-manager"}); err != nil {
			return err
		}
	}
	n := *d.Spec.Replicas
	s := appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n}
	if image := d.Spec.Template.Spec.Containers[0].Image; strings.Contains(image, "bad") || strings.Contains(image, "stuck") {
		s.ReadyReplicas, s.AvailableReplicas, s.UnavailableReplicas = 0, 0, n
		if err := c.badPod(ctx, current); err != nil {
			return err
		}
	}
	if d.Status.ObservedGeneration == s.ObservedGeneration && d.Status.Replicas == s.Replicas && d.Status.AvailableReplicas == s.AvailableReplicas {
		return nil
	}
	d.Status = s
	_, err = apps.Deployments(c.ns).UpdateStatus(ctx, d, metav1.UpdateOptions{FieldManager: "kube-controller-manager"})
	return err
}

func (c *cluster) badPod(ctx context.Context, rs *appsv1.ReplicaSet) error {
	api := c.kube.CoreV1().Pods(c.ns)
	if _, err := api.Get(ctx, rs.Name+"-pod", metav1.GetOptions{}); err == nil {
		return nil
	}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: rs.Name + "-pod", Labels: rs.Spec.Template.Labels, Annotations: rs.Spec.Template.Annotations}, Spec: rs.Spec.Template.Spec}
	p, err := api.Create(ctx, p, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	container, image := p.Spec.Containers[0].Name, p.Spec.Containers[0].Image
	p.Status.Phase = corev1.PodPending
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: container, Image: image, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image " + image + ": not found; token=" + marker}}}}
	if strings.Contains(image, "stuck") {
		p.Status.ContainerStatuses = nil
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/1 nodes are available: 1 Insufficient cpu."}}
	}
	_, err = api.UpdateStatus(ctx, p, metav1.UpdateOptions{})
	return err
}

// marker is a secret value that must never be seen in any output.
const marker = "hunter2-marker-value"

// cutter lets a number of writes through and then breaks the connection, before the last answer arrives.
type cutter struct {
	writes atomic.Int32
	limit  int32
}

// cutTripper is one of the client's transports; all of them share the cutter.
type cutTripper struct {
	*cutter
	next http.RoundTripper
}

var errCut = errors.New("connection cut")

func (r *cutTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if r.writes.Load() >= r.limit {
		return nil, errCut
	}
	resp, err := r.next.RoundTrip(req)
	if err != nil || req.Method == http.MethodGet || req.URL.Query().Has("dryRun") {
		return resp, err
	}
	if r.writes.Add(1) >= r.limit {
		resp.Body.Close()
		return nil, errCut
	}
	return resp, nil
}

// before runs do once, right before the first real request that method and path suffix match is sent.
func (c *cluster) before(method, suffix string, do func()) func(*Config) {
	var once sync.Once
	return func(cfg *Config) {
		cfg.REST = rest.CopyConfig(c.cfg)
		cfg.REST.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return tripper(func(req *http.Request) (*http.Response, error) {
				if req.Method == method && !req.URL.Query().Has("dryRun") && strings.HasSuffix(req.URL.Path, suffix) {
					once.Do(do)
				}
				return next.RoundTrip(req)
			})
		})
	}
}

type tripper func(*http.Request) (*http.Response, error)

func (f tripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func web(edit ...func(*deployer.App)) deployer.App {
	app := deployer.App{
		Name: "web", Image: "example.com/web@sha256:" + strings.Repeat("a", 64), Port: 8080, HealthPath: "/up",
		Env:     map[string]string{"MODE": "blue", "OLD": "1"},
		Secrets: map[string]deployer.Secret{"KEY": deployer.NewSecret(marker), "DB": deployer.NewSecret("postgres-password")},
	}
	for _, e := range edit {
		e(&app)
	}
	return app
}

func image(letter string) func(*deployer.App) {
	return func(a *deployer.App) { a.Image = "example.com/web@sha256:" + strings.Repeat(letter, 64) }
}

func field(p *deployer.Plan, path string) *deployer.FieldChange {
	for _, c := range p.Changes {
		if i := slices.IndexFunc(c.Fields, func(f deployer.FieldChange) bool { return strings.HasSuffix(f.Path, path) }); i >= 0 {
			return &c.Fields[i]
		}
	}
	return nil
}

func resources(p *deployer.Plan) string {
	var out []string
	for _, c := range p.Changes {
		name := c.Resource
		if strings.HasPrefix(name, "Secret/") {
			name = "Secret"
		}
		out = append(out, string(c.Action)+" "+name)
	}
	return strings.Join(out, ", ")
}
