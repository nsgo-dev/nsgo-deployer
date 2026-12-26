package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
)

func TestSecondDeployIsEmpty(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target(func(cfg *Config) {
		cfg.CPU, cfg.Memory, cfg.PullSecret = "1000m", "256Mi", "registry"
		cfg.DeploymentPatch = json.RawMessage(`{"spec":{"revisionHistoryLimit":5,"template":{"spec":{"terminationGracePeriodSeconds":5,"containers":[{"name":"web","args":["--serve"]}]}}}}`)
	})
	p := c.plan(target, web())
	if got := resources(p); got != "create Secret, create Service/web, create Deployment/web" {
		t.Fatal(got)
	}
	if l := c.secrets(); len(l) != 0 {
		t.Fatal("Plan wrote something")
	}
	c.apply(p, nil)
	before := c.deployment()
	if n := before.Spec.Template.Spec.Containers[0]; n.Args[0] != "--serve" || *before.Spec.RevisionHistoryLimit != 5 || n.Resources.Limits.Memory().String() != "256Mi" {
		t.Errorf("settings are missing: %+v", n)
	}

	again := c.plan(target, web())
	if !again.Empty() {
		t.Fatalf("an unchanged app plans %s %+v", resources(again), again.Changes)
	}
	c.apply(again, nil)
	if after := c.deployment(); after.ResourceVersion != before.ResourceVersion {
		t.Error("an empty plan changed the Deployment")
	}
	// Leaving the values out keeps them, so it is no change either.
	if p := c.plan(target, web(func(a *deployer.App) { a.Secrets = map[string]deployer.Secret{"KEY": {}, "DB": {}} })); !p.Empty() {
		t.Errorf("kept secrets plan %s", resources(p))
	}
	s, err := target.Status(t.Context(), "web")
	c.must(err)
	if s.State != deployer.Running || s.Ready != 1 || s.Wanted != 1 || s.Image != web().Image || s.Release == "" || len(s.Problems) != 0 {
		t.Errorf("status %+v", s)
	}
}

func TestUpdate(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	c.deploy(web())
	target := c.target()
	next := web(func(a *deployer.App) {
		a.Port = 9090
		a.Env = map[string]string{"MODE": "green", "DB": "sqlite"} // OLD goes, DB is no longer a secret
		a.Secrets = map[string]deployer.Secret{"KEY": {}}
	})
	p := c.plan(target, next)
	if got := resources(p); got != "create Secret, update Service/web, update Deployment/web, delete Secret" {
		t.Fatal(got)
	}
	if f := field(p, "env[MODE].value"); f == nil || f.Old != "blue" || f.New != "green" || f.Drift {
		t.Errorf("MODE: %+v", f)
	}
	if f := field(p, "env[OLD].value"); f == nil || f.New != "" || f.Old != "[secret]" {
		t.Errorf("OLD, which App.Env no longer names: %+v", f)
	}
	c.apply(p, nil)
	d := c.deployment()
	if got := envOf(d); got["MODE"] != "green" || got["DB"] != "sqlite" || got["PORT"] != "9090" || !strings.HasPrefix(got["KEY"], "secret:web-env-") || len(got) != 4 {
		t.Errorf("env %v", got)
	}
	if ports := d.Spec.Template.Spec.Containers[0].Ports; len(ports) != 1 || ports[0].ContainerPort != 9090 {
		t.Errorf("ports %+v", ports)
	}
	if ports := c.service().Spec.Ports; len(ports) != 1 || ports[0].Port != 9090 {
		t.Errorf("service ports %+v", ports)
	}
	if l := c.secrets(); len(l) != 1 || string(l[0].Data["KEY"]) != marker || len(l[0].Data) != 1 || !*l[0].Immutable {
		t.Errorf("%d secrets", len(l))
	}
	if p := c.plan(target, next); !p.Empty() {
		t.Errorf("then plans %s", resources(p))
	}

	// A worker needs no Service, and an app without secrets no Secret.
	worker := web(func(a *deployer.App) { a.Port, a.HealthPath, a.Secrets = 0, "", nil })
	p = c.plan(target, worker)
	if got := resources(p); got != "update Deployment/web, delete Service/web, delete Secret" {
		t.Fatal(got)
	}
	c.apply(p, nil)
	if p := c.plan(target, worker); !p.Empty() {
		t.Errorf("then plans %s", resources(p))
	}
}

// TestEmptyVariable sets a variable to nothing, which is not the same as removing it.
func TestEmptyVariable(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	c.deploy(web())
	with := func(mode string) deployer.App {
		return web(func(a *deployer.App) { a.Env = maps.Clone(a.Env); a.Env["MODE"] = mode })
	}
	for _, step := range []struct{ mode, before, after string }{{"", "blue", `""`}, {"green", `""`, "green"}} {
		p := c.plan(c.target(), with(step.mode))
		if f := field(p, "env[MODE].value"); f == nil || f.Old != step.before || f.New != step.after {
			t.Errorf("MODE set to %q: %+v", step.mode, f)
		}
		c.apply(p, nil)
	}
}

// TestEmptyFields is about the same without a cluster: the preview comes back without the empty value.
func TestEmptyFields(t *testing.T) {
	t.Parallel()
	deployment := func(env ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "web", "env": env}}}}}}}
	}
	shown := newMask("web")
	shown.before[shown.envPath("CLEARED")], shown.before[shown.envPath("GONE")] = "a", "b"
	shown.after[shown.envPath("FILLED")] = "c"
	o := &object{kind: deployments, live: deployment(map[string]any{"name": "CLEARED", "value": "a"}, map[string]any{"name": "GONE", "value": "b"}, map[string]any{"name": "FILLED"})}
	got, err := (&Target{}).fields(o, &live{}, deployment(map[string]any{"name": "CLEARED"}, map[string]any{"name": "FILLED", "value": "c"}), shown)
	want := []deployer.FieldChange{{Path: shown.envPath("CLEARED"), Old: "a", New: `""`}, {Path: shown.envPath("FILLED"), Old: `""`, New: "c"}, {Path: shown.envPath("GONE"), Old: "b"}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got  %+v, %v\nwant %+v", got, err, want)
	}
}

// endState is everything a deploy leaves behind, with random names replaced.
func (c *cluster) endState() string {
	c.Helper()
	d, svc := c.deployment(), c.service()
	text := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	out := text(d.Spec) + text(d.Labels) + text(svc.Labels) + text(svc.Spec.Ports) + text(svc.Spec.Selector) + d.Annotations[templateAnnotation]
	for _, s := range c.secrets() {
		out += text(s.Data) + text(s.Labels)
		out = strings.ReplaceAll(out, s.Name, "SECRET")
	}
	return strings.ReplaceAll(out, d.Spec.Template.Annotations[releaseAnnotation], "RELEASE")
}

func TestCutConnection(t *testing.T) {
	next := web(image("b"), func(a *deployer.App) {
		a.Port = 9090
		a.Env = map[string]string{"MODE": "green"}
		a.Secrets = map[string]deployer.Secret{"KEY": deployer.NewSecret("rotated-value")}
	})
	for name, first := range map[string]bool{"first deploy": true, "later deploy": false} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			c.controllers()
			goal := web()
			prepare := func() {}
			if !first {
				goal, prepare = next, func() { c.deploy(web()) }
			}
			reset := func() { c.apply(c.target().PlanDestroy(c.Context(), "web")) }
			prepare()
			c.deploy(goal)
			want := c.endState()
			cuts := 0
			for limit := int32(1); ; limit++ {
				reset()
				prepare()
				cut := &cutter{limit: limit}
				broken := c.target(func(cfg *Config) {
					cfg.REST = rest.CopyConfig(c.cfg)
					cfg.REST.Wrap(func(rt http.RoundTripper) http.RoundTripper { return &cutTripper{cut, rt} })
				})
				p := c.plan(broken, goal)
				if err := p.Apply(t.Context(), nil); err == nil {
					break
				} else if !strings.Contains(err.Error(), errCut.Error()) {
					t.Fatalf("cut after write %d: %v", limit, err)
				}
				cuts++
				c.deploy(goal)
				if got := c.endState(); got != want {
					t.Errorf("cut after write %d ends as\n%s\nwant\n%s", limit, got, want)
				}
				if p := c.plan(c.target(), goal); !p.Empty() {
					t.Errorf("cut after write %d: then plans %s", limit, resources(p))
				}
				// Whatever the interrupted run left behind, a field dropped later really goes, and the plan says so.
				without := goal
				without.Env = map[string]string{}
				p = c.plan(c.target(), without)
				if f := field(p, "env[MODE].value"); f == nil || f.New != "" {
					t.Errorf("cut after write %d: the plan does not show that MODE goes: %+v", limit, p.Changes)
				}
				c.apply(p, nil)
				if _, still := envOf(c.deployment())["MODE"]; still {
					t.Errorf("cut after write %d: MODE survived its removal", limit)
				}
			}
			if cuts < 4 {
				t.Errorf("only %d cuts were tried", cuts)
			}
		})
	}
}

func TestTwoWriters(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	letters := "abcdef"
	for round := range 3 {
		var plans []*deployer.Plan
		var apps []deployer.App
		for i := range 2 {
			app := web(image(letters[2*round+i:2*round+i+1]), func(a *deployer.App) {
				a.Secrets = map[string]deployer.Secret{"KEY": deployer.NewSecret(fmt.Sprintf("value-%d-%d", round, i))}
			})
			apps, plans = append(apps, app), append(plans, c.plan(c.target(), app))
		}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, p := range plans {
			wg.Go(func() { errs[i] = p.Apply(t.Context(), nil) })
		}
		wg.Wait()
		winner := slices.IndexFunc(errs, func(err error) bool { return err == nil })
		if winner < 0 || !errors.Is(errs[1-winner], deployer.ErrStale) || errors.Is(errs[1-winner], deployer.ErrNotOwned) {
			t.Fatalf("round %d: %v", round, errs)
		}
		// The loser leaves its Secret, and the next deploy removes it.
		p := c.plan(c.target(), apps[winner])
		if got := resources(p); got != "" && got != "delete Secret" {
			t.Errorf("round %d: the winner's app is not what runs: %s", round, got)
		}
		c.apply(p, nil)
		if l := c.secrets(); len(l) != 1 {
			t.Errorf("round %d leaves %d secrets", round, len(l))
		}
	}
}

// Two pipelines deploy the same commit. The second finds the Secret the first has just written, uses it and wins.
func TestLoserKeepsTheSecret(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	slow := c.target(c.before(http.MethodPost, "/deployments", func() { c.deploy(web()) }))
	if err := c.plan(slow, web()).Apply(t.Context(), nil); !errors.Is(err, deployer.ErrStale) {
		t.Errorf("the slower deploy: %v", err)
	}
	if l := c.secrets(); len(l) != 1 || envOf(c.deployment())["KEY"] != "secret:"+l[0].Name {
		t.Errorf("the winner refers to %s, and there are %d secrets", envOf(c.deployment())["KEY"], len(l))
	}
}

// Someone goes back to the old release, and so to its Secret, in the instant before a deploy cleans it up.
func TestCleanupPutsBackAUsedSecret(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	c.deploy(web())
	old := c.deployment().Spec.Template
	target := c.target(c.before(http.MethodDelete, "/"+c.secrets()[0].Name, func() {
		c.edit(func(d *appsv1.Deployment) { d.Spec.Template = old })
	}))
	err := c.plan(target, web(func(a *deployer.App) { a.Secrets["KEY"] = deployer.NewSecret("rotated-value") })).Apply(t.Context(), nil)
	if !errors.Is(err, deployer.ErrStale) {
		t.Errorf("the deploy that was undone: %v", err)
	}
	used := strings.TrimPrefix(envOf(c.deployment())["KEY"], "secret:")
	if !slices.ContainsFunc(c.secrets(), func(s corev1.Secret) bool { return s.Name == used && string(s.Data["KEY"]) == marker }) {
		t.Errorf("Secret %s is gone although the Deployment uses it", used)
	}
}

func TestStale(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	c.deploy(web())
	next := web(image("b"))

	p := c.plan(c.target(), next)
	d := c.deployment()
	// What a crash loop and an autoscaler do.
	d.Status.UnavailableReplicas = 1
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"}}
	_, err := c.kube.AppsV1().Deployments(c.ns).UpdateStatus(t.Context(), d, metav1.UpdateOptions{FieldManager: "kube-controller-manager"})
	c.must(err)
	c.scale(4)
	c.apply(p, nil)
	if d := c.deployment(); *d.Spec.Replicas != 4 || d.Spec.Template.Spec.Containers[0].Image != next.Image {
		t.Errorf("%d replicas of %s", *d.Spec.Replicas, d.Spec.Template.Spec.Containers[0].Image)
	}

	stale := func(what string, p *deployer.Plan, outside func()) {
		t.Helper()
		outside()
		secrets, version := len(c.secrets()), ""
		if d, err := c.kube.AppsV1().Deployments(c.ns).Get(t.Context(), "web", metav1.GetOptions{}); err == nil {
			version = d.Spec.Template.Annotations[releaseAnnotation]
		}
		if err := p.Apply(t.Context(), nil); !errors.Is(err, deployer.ErrStale) {
			t.Errorf("%s: %v", what, err)
		}
		if len(c.secrets()) != secrets {
			t.Errorf("%s: a stale plan still wrote a Secret", what)
		}
		if d, err := c.kube.AppsV1().Deployments(c.ns).Get(t.Context(), "web", metav1.GetOptions{}); err == nil && d.Spec.Template.Annotations[releaseAnnotation] != version {
			t.Errorf("%s: a stale plan still wrote the Deployment", what)
		}
	}
	rotated := web(image("c"), func(a *deployer.App) { a.Secrets["KEY"] = deployer.NewSecret("another-value") })
	stale("outside edit", c.plan(c.target(), rotated), func() {
		c.edit(func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = "example.com/hotfix:1" })
	})
	stale("scaled although replicas are set", c.plan(c.target(), web(func(a *deployer.App) { a.Replicas = new(2) })), func() { c.scale(5) })
	stale("Service edited", c.plan(c.target(), web(func(a *deployer.App) { a.Port = 81 })), func() {
		s := c.service()
		s.Annotations = map[string]string{"note": "mine"}
		_, err := c.kube.CoreV1().Services(c.ns).Update(t.Context(), s, metav1.UpdateOptions{})
		c.must(err)
	})
	// Deleted in the instant between the check and the write.
	target := c.target()
	l, err := target.read(t.Context(), "web", true, false)
	c.must(err)
	o := &object{kind: services, name: "web", live: l.service, want: document(services, "web", map[string]any{"ports": []any{map[string]any{"port": int64(80)}}})}
	c.must(c.kube.CoreV1().Services(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{}))
	if err := target.write(t.Context(), o, "web"); !errors.Is(err, deployer.ErrStale) {
		t.Errorf("deleted before the write: %v", err)
	}
	if _, err := c.kube.CoreV1().Services(c.ns).Get(t.Context(), "web", metav1.GetOptions{}); err == nil {
		t.Error("the deleted Service came back")
	}
	stale("deleted", c.plan(c.target(), rotated), func() {
		c.must(c.kube.AppsV1().Deployments(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{}))
	})
}

// scale sets the count like an autoscaler, through the scale subresource.
func (c *cluster) scale(n int32) {
	c.Helper()
	d := c.deployment()
	_, err := c.kube.AppsV1().Deployments(c.ns).UpdateScale(c.Context(), "web", &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: c.ns, UID: d.UID}, Spec: autoscalingv1.ScaleSpec{Replicas: n}}, metav1.UpdateOptions{FieldManager: "kube-controller-manager"})
	c.must(err)
}

func TestDrift(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	c.deploy(web())
	c.edit(func(d *appsv1.Deployment) {
		e := d.Spec.Template.Spec.Containers[0].Env
		e[slices.IndexFunc(e, func(e corev1.EnvVar) bool { return e.Name == "MODE" })].Value = "hotfix"
		d.Spec.Template.Spec.Containers[0].Env = append(e, corev1.EnvVar{Name: "EXTRA", Value: "extra-" + marker})
	})
	p := c.plan(c.target(), web(image("b")))
	if f := field(p, "env[MODE].value"); f == nil || !f.Drift || f.Old != "[secret]" || f.New != "blue" { // whoever set it may have put a credential there
		t.Errorf("MODE: %+v", f)
	}
	if f := field(p, "[web].image"); f == nil || f.Drift {
		t.Errorf("image: %+v", f)
	}
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "EXTRA") && !strings.Contains(w, marker) }) {
		t.Errorf("warnings %q", p.Warnings)
	}
	c.apply(p, nil)
	if got := envOf(c.deployment()); got["MODE"] != "blue" || got["EXTRA"] != "extra-"+marker {
		t.Errorf("env %v", got)
	}
}

// A variable may change between plain and secret, whoever set it last, and never stays behind in its old form.
func TestEnvAndSecretsSwap(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	plain := web(func(a *deployer.App) {
		a.Env, a.Secrets = map[string]string{"SWAP": "one-" + marker, "MODE": "blue"}, nil
	})
	secret := web(func(a *deployer.App) {
		a.Env, a.Secrets = map[string]string{"MODE": "blue"}, map[string]deployer.Secret{"SWAP": {}}
	})
	outside := func(e corev1.EnvVar) {
		t.Helper()
		c.edit(func(d *appsv1.Deployment) {
			env := d.Spec.Template.Spec.Containers[0].Env
			env[slices.IndexFunc(env, func(x corev1.EnvVar) bool { return x.Name == "SWAP" })] = e
			d.Spec.Template.Spec.Containers[0].Env = append(env, corev1.EnvVar{Name: fmt.Sprint("THEIRS", len(env)), Value: "x"})
		})
	}
	target := c.target()
	step := func(what string, app deployer.App, value string, drift bool) {
		t.Helper()
		p := c.plan(target, app)
		text, _ := json.Marshal(p.Changes)
		if app.Secrets != nil && strings.Contains(string(text), marker) {
			t.Errorf("%s: the plan shows the value: %s", what, text)
		}
		if f := field(p, "env[SWAP].value"); drift && (f == nil || !f.Drift || f.Old != "" && f.Old != "[secret]") {
			t.Errorf("%s: %+v", what, f)
		}
		before := len(c.deployment().Spec.Template.Spec.Containers[0].Env)
		c.apply(p, nil)
		env := envOf(c.deployment())
		if got := env["SWAP"]; app.Secrets == nil && got != value || app.Secrets != nil && !strings.HasPrefix(got, "secret:web-env-") {
			t.Errorf("%s: SWAP is %q", what, got)
		}
		if l := c.secrets(); app.Secrets != nil && (len(l) != 1 || string(l[0].Data["SWAP"]) != value) || app.Secrets == nil && len(l) != 0 {
			t.Errorf("%s: %d secrets", what, len(l))
		}
		if len(env) != before {
			t.Errorf("%s: %d variables, had %d", what, len(env), before)
		}
		if p := c.plan(target, app); !p.Empty() {
			t.Errorf("%s: then plans %+v", what, p.Changes)
		}
	}
	c.deploy(plain)
	step("plain to secret", secret, "one-"+marker, false)
	step("secret to plain", plain, "one-"+marker, false)
	outside(corev1.EnvVar{Name: "SWAP", Value: "two-" + marker})
	step("someone else's plain to secret", secret, "two-"+marker, true)
	other := &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "other"}, Key: "k"}}
	outside(corev1.EnvVar{Name: "SWAP", ValueFrom: other})
	step("someone else's secret to plain", plain, "one-"+marker, true)
	outside(corev1.EnvVar{Name: "SWAP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}})
	step("someone else's reference to secret", web(func(a *deployer.App) {
		a.Env, a.Secrets = map[string]string{"MODE": "blue"}, map[string]deployer.Secret{"SWAP": deployer.NewSecret("three")}
	}), "three", false)
}

// An old value is shown only if this library took it from App.Env itself.
func TestOldValuesOfOthersAreHidden(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	patch := func(v string) func(*Config) {
		return func(cfg *Config) {
			cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","env":[{"name":"PATCHED","value":"` + v + `"}]}]}}}}`)
		}
	}
	c.apply(c.target(patch("patch-"+marker)).Plan(t.Context(), web()))
	c.edit(func(d *appsv1.Deployment) {
		box := &d.Spec.Template.Spec.Containers[0]
		box.Env = append(box.Env, corev1.EnvVar{Name: "THEIRS", Value: "their-" + marker})
		box.ReadinessProbe.HTTPGet.Path = "/up?key=" + marker
	})
	p := c.plan(c.target(), web(func(a *deployer.App) {
		a.Env = map[string]string{"MODE": "green", "PATCHED": "mine", "THEIRS": "mine"}
	}))
	for path, want := range map[string]deployer.FieldChange{
		"env[MODE].value":             {Old: "blue", New: "green"},
		"env[PATCHED].value":          {Old: "[secret]", New: "mine"},
		"env[THEIRS].value":           {Old: "[secret]", New: "mine", Drift: true},
		"readinessProbe.httpGet.path": {Old: "[secret]", New: "/up", Drift: true},
	} {
		f := field(p, path)
		if f == nil {
			t.Errorf("%s is not in the plan", path)
		} else if want.Path = f.Path; *f != want {
			t.Errorf("%+v, want %+v", *f, want)
		}
	}
	if text, _ := json.Marshal(p.Changes); strings.Contains(string(text), marker) {
		t.Errorf("%s", text)
	}
}

// The wait ends by itself even when the cluster never gives a verdict.
func TestWaitHasALimit(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target()
	target.limit = 2 * time.Second
	c.deploy(web())
	// Scaling a complete release: Kubernetes applies no deadline to it.
	c.edit(func(d *appsv1.Deployment) { d.Spec.ProgressDeadlineSeconds = new(int32(math.MaxInt32)) })
	err := c.plan(target, web(func(a *deployer.App) { a.Image = "stuck:1"; a.Replicas = new(2) })).Apply(t.Context(), nil)
	if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "Unschedulable: 0/1 nodes are available: 1 Insufficient cpu") {
		t.Errorf("unschedulable: %v", err)
	}
	p, err := target.PlanDestroy(t.Context(), "web")
	c.must(err)
	if err := p.Apply(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "everything is deleted") || !strings.Contains(err.Error(), "-pod") {
		t.Errorf("a pod that never goes away: %v", err)
	}
}

func TestRefusal(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		annotations, labels map[string]string
		want                string
	}{
		"argo cd": {annotations: map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Deployment:default/web"}, want: `Deployment/web is managed by Argo CD application "shop", which would revert any change made here; change it at its source: ` + deployer.ErrNotOwned.Error() + "; use an argocd target for it"},
		"flux":    {labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}, want: `Deployment/web is managed by Flux Kustomization "flux-system/apps", which would revert any change made here; change it at its source: ` + deployer.ErrNotOwned.Error()},
		"nobody":  {want: "Deployment/web: " + deployer.ErrNotOwned.Error()},
	} {
		u := &unstructured.Unstructured{Object: map[string]any{"kind": "Deployment"}}
		u.SetName("web")
		u.SetAnnotations(tc.annotations)
		u.SetLabels(tc.labels)
		if err := refuse(u, "web", false); !errors.Is(err, deployer.ErrNotOwned) || err.Error() != tc.want {
			t.Errorf("%s: got %v", name, err)
		} else if can := refuse(u, "web", true) == nil; errors.Is(err, deployer.ErrAdoptable) != can {
			t.Errorf("%s: adopting helps: %v, but the error is %v", name, can, err)
		}
	}
}

func (c *cluster) foreign(labels map[string]string) *appsv1.Deployment {
	c.Helper()
	pod := map[string]string{"run": "other"}
	d, err := c.kube.AppsV1().Deployments(c.ns).Create(c.Context(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Labels: labels},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(3)), Selector: &metav1.LabelSelector{MatchLabels: pod}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: pod},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1", Env: []corev1.EnvVar{{Name: "THEIRS", Value: "x"}, {Name: "KEY", Value: "live"}}, Ports: []corev1.ContainerPort{{Name: "web", ContainerPort: 8080}}}}},
		}},
	}, metav1.CreateOptions{FieldManager: "kubectl-create"})
	c.must(err)
	return d
}

func TestNotOwned(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	p := c.plan(c.target(), web())
	c.foreign(nil)
	if err := p.Apply(t.Context(), nil); !errors.Is(err, deployer.ErrNotOwned) || !errors.Is(err, deployer.ErrStale) {
		t.Errorf("created after the plan: %v", err)
	}
	if n := len(c.secrets()); n != 0 {
		t.Errorf("%d secrets were written", n)
	}
	if _, err := c.target().Plan(t.Context(), web()); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("Plan: %v", err)
	}
	if _, err := c.target(adopt).PlanDestroy(t.Context(), "web"); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("PlanDestroy: %v", err)
	}
	if _, err := c.target().PlanRollback(t.Context(), "web", "x"); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("PlanRollback: %v", err)
	}

	// Adopting keeps what the existing objects are known by.
	_, err := c.kube.CoreV1().Services(c.ns).Create(t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, Selector: map[string]string{"run": "other"}, Ports: []corev1.ServicePort{{Name: "main", Port: 8080, TargetPort: intstr.FromInt32(8080)}}}}, metav1.CreateOptions{})
	c.must(err)
	app := web(func(a *deployer.App) { a.Secrets = map[string]deployer.Secret{"KEY": {}} })
	p = c.plan(c.target(adopt), app)
	if len(p.Warnings) != 3 {
		t.Errorf("warnings %q", p.Warnings)
	}
	// Everything the server would change is in the plan, so nothing of the old objects goes unseen.
	named := map[string]string{}
	for _, change := range p.Changes {
		for _, f := range change.Fields {
			named[change.Resource+" "+f.Path] = f.Old
		}
	}
	if named["Deployment/web spec.template.spec.containers[nginx].image"] != "nginx:1" {
		t.Errorf("the plan does not name the old image: %v", named)
	}
	c.apply(p, nil)
	d := c.deployment()
	box := d.Spec.Template.Spec.Containers
	if len(box) != 1 || box[0].Name != "nginx" || box[0].Image != app.Image || box[0].Ports[0].Name != "web" || *d.Spec.Replicas != 3 {
		t.Errorf("adopted as %+v", d.Spec)
	}
	// A name declared as a secret does not stay plain. Its value is kept, in our Secret.
	if env := envOf(d); env["THEIRS"] != "x" || !strings.HasPrefix(env["KEY"], "secret:web-env-") || env["MODE"] != "blue" {
		t.Errorf("env %v", env)
	}
	if l := c.secrets(); len(l) != 1 || string(l[0].Data["KEY"]) != "live" {
		t.Errorf("%d secrets", len(l))
	}
	if s := c.service().Spec; s.Type != corev1.ServiceTypeNodePort || !maps.Equal(s.Selector, map[string]string{"run": "other"}) || s.Ports[0].Name != "main" || s.Ports[0].TargetPort != intstr.FromInt32(8080) {
		t.Errorf("Service %+v", s)
	}
	if p := c.plan(c.target(), app); !p.Empty() {
		t.Errorf("after adopting, plans %s", resources(p))
	}
}

// TestServiceOfOtherPods checks that the plan says when taking over a Service stops the traffic to the pods it has now.
func TestServiceOfOtherPods(t *testing.T) {
	c := newCluster(t)
	for _, tc := range []struct {
		selector   map[string]string
		deployment bool
		warned     bool
	}{
		{map[string]string{"app": "shop"}, false, true},
		{map[string]string{"run": "other"}, true, false},
		{map[string]string{"run": "third"}, true, true},
	} {
		if tc.deployment {
			_ = c.kube.AppsV1().Deployments(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{})
			c.foreign(nil)
		}
		_ = c.kube.CoreV1().Services(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{})
		_, err := c.kube.CoreV1().Services(c.ns).Create(t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: corev1.ServiceSpec{Selector: tc.selector, Ports: []corev1.ServicePort{{Port: 8080}}}}, metav1.CreateOptions{FieldManager: "kubectl-create"})
		c.must(err)
		p := c.plan(c.target(adopt), web())
		if got := strings.Contains(strings.Join(p.Warnings, "\n"), "Service/web sends traffic to other pods"); got != tc.warned {
			t.Errorf("selector %v: warnings %q", tc.selector, p.Warnings)
		}
	}
}

// TestNotAdoptable checks that nobody is told to adopt a Deployment that cannot be.
func TestNotAdoptable(t *testing.T) {
	c := newCluster(t)
	c.foreign(nil)
	c.edit(func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar"})
	})
	refused := func(want string) {
		t.Helper()
		for _, target := range []*Target{c.target(), c.target(adopt)} {
			if _, err := target.Plan(t.Context(), web()); !errors.Is(err, deployer.ErrNotOwned) || errors.Is(err, deployer.ErrAdoptable) || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want %s", err, want)
			}
		}
	}
	refused("which of its 2 containers")
	c.must(c.kube.AppsV1().Deployments(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{}))
	labels := map[string]string{"run": "other"}
	_, err := c.kube.AppsV1().Deployments(c.ns).Create(t.Context(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "run", Operator: metav1.LabelSelectorOpExists}}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx:1"}}}},
	}}, metav1.CreateOptions{})
	c.must(err)
	refused("matchExpressions")
}

// The ports of an adopted object that someone else set stay, so a new one must not take the name of any of them.
func TestAdoptedPortCanChange(t *testing.T) {
	for name, first := range map[string]int{"after adopting": 80, "while adopting": 8080} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			c.controllers()
			c.foreign(nil)
			c.edit(func(d *appsv1.Deployment) {
				pod := &d.Spec.Template.Spec
				pod.Containers[0].Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 80}}
				pod.Containers = append(pod.Containers, corev1.Container{Name: "sidecar", Image: "side:1", Ports: []corev1.ContainerPort{{Name: "http-8080", ContainerPort: 9100}}})
				metav1.SetMetaDataAnnotation(&d.Spec.Template.ObjectMeta, kube.ContainerAnnotation, "nginx")
			})
			// As `kubectl expose` makes it: a single port needs no name.
			_, err := c.kube.CoreV1().Services(c.ns).Create(t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"run": "other"}, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(80)}}}}, metav1.CreateOptions{FieldManager: "kubectl-expose"})
			c.must(err)
			ports := []int{first, 8080, 9090, 80}
			for _, port := range ports {
				app := web(func(a *deployer.App) { a.Port = port })
				c.apply(c.target(adopt).Plan(t.Context(), app))
				if p := c.plan(c.target(), app); !p.Empty() {
					t.Errorf("port %d: then plans %+v", port, p.Changes)
				}
				names := map[string]int32{}
				for _, box := range c.deployment().Spec.Template.Spec.Containers {
					for _, p := range box.Ports {
						if names[p.Name] != 0 {
							t.Errorf("port %d: two ports are named %s", port, p.Name)
						}
						names[p.Name] = p.ContainerPort
					}
				}
				i := slices.IndexFunc(c.service().Spec.Ports, func(p corev1.ServicePort) bool { return int(p.Port) == port })
				if i < 0 {
					t.Fatalf("port %d: the Service has %+v", port, c.service().Spec.Ports)
				}
				if to := c.service().Spec.Ports[i].TargetPort; to.IntValue() != port && int(names[to.StrVal]) != port {
					t.Errorf("port %d: the Service sends to %s of %v", port, to.String(), names)
				}
			}
			if p := c.service().Spec.Ports; len(p) != 1 {
				t.Errorf("ports of ours stay behind: %+v", p)
			}
		})
	}
}

func TestKeepSecrets(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	noValues := web(func(a *deployer.App) {
		a.Secrets = map[string]deployer.Secret{"KEY": {}, "DB": {}}
		a.Env["MODE"] = "green"
	})
	if _, err := c.target().Plan(t.Context(), noValues); err == nil || !strings.Contains(err.Error(), "DB, KEY") {
		t.Errorf("nothing to keep: %v", err)
	}
	c.deploy(web())
	before := c.secrets()
	p := c.plan(c.target(), noValues)
	if got := resources(p); got != "update Deployment/web" {
		t.Fatal(got)
	}
	c.apply(p, nil)
	after := c.secrets()
	if len(after) != 1 || after[0].UID != before[0].UID || envOf(c.deployment())["MODE"] != "green" {
		t.Error("changing one variable touched the Secret")
	}
	noValues.Secrets["NEW"] = deployer.Secret{}
	if _, err := c.target().Plan(t.Context(), noValues); err == nil || !strings.Contains(err.Error(), "NEW") || strings.Contains(err.Error(), "KEY") {
		t.Errorf("one missing: %v", err)
	}
	// One value changes, the other is kept.
	c.deploy(web(func(a *deployer.App) {
		a.Secrets = map[string]deployer.Secret{"KEY": deployer.NewSecret("rotated"), "DB": {}}
	}))
	if l := c.secrets(); len(l) != 1 || string(l[0].Data["KEY"]) != "rotated" || string(l[0].Data["DB"]) != "postgres-password" {
		t.Errorf("%d secrets after the rotation", len(l))
	}
}

func TestReplicas(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	count := func(n int32, app deployer.App) {
		t.Helper()
		c.deploy(app)
		if got := *c.deployment().Spec.Replicas; got != n {
			t.Errorf("%d replicas, want %d", got, n)
		}
	}
	with := func(n int, letter string) deployer.App {
		return web(image(letter), func(a *deployer.App) { a.Replicas = &n })
	}
	count(1, web())
	count(3, with(3, "b"))
	count(3, web(image("c")))
	count(3, web(image("d"))) // still ours after being sent back once
	c.scale(5)
	count(5, web(image("e")))
	count(0, with(0, "e"))
	if s, err := c.target().Status(t.Context(), "web"); err != nil || s.State != deployer.Idle || s.Wanted != 0 {
		t.Errorf("stopped: %+v %v", s, err)
	}
	count(0, web(image("f")))
	release := c.deployment().Spec.Template.Annotations[releaseAnnotation]
	p := c.plan(c.target(), with(2, "f"))
	if f := field(p, "spec.replicas"); f == nil || f.Old != "0" || f.New != "2" || len(p.Changes) != 1 {
		t.Errorf("scaling: %+v", p.Changes)
	}
	c.apply(p, nil)
	if c.deployment().Spec.Template.Annotations[releaseAnnotation] != release {
		t.Error("scaling made a new release")
	}
}

func TestReleasesAndRollback(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target()
	if r, err := target.Releases(t.Context(), "web"); err != nil || len(r) != 0 {
		t.Errorf("never deployed: %v %v", r, err)
	}
	if _, err := target.PlanRollback(t.Context(), "web", "x"); !errors.Is(err, deployer.ErrNoRelease) {
		t.Errorf("never deployed: %v", err)
	}
	c.deploy(web())
	leaked := c.secrets()[0].Name
	c.deploy(web(image("b"), func(a *deployer.App) {
		a.Port = 9090
		a.Env = map[string]string{"MODE": "green"}
		a.Secrets = map[string]deployer.Secret{"KEY": deployer.NewSecret("rotated-value"), "DB": {}}
	}))
	c.edit(func(d *appsv1.Deployment) {
		box := &d.Spec.Template.Spec.Containers[0]
		box.Env = append(box.Env, corev1.EnvVar{Name: "THEIRS", Value: "x"})
	})
	for { // until the edit has its own ReplicaSet
		if r, err := target.Releases(t.Context(), "web"); err != nil || len(r) == 3 {
			c.must(err)
			break
		}
	}
	bad := func(tag string) {
		t.Helper()
		err := c.plan(target, web(func(a *deployer.App) {
			a.Image = "bad:" + tag
			a.Secrets = map[string]deployer.Secret{"KEY": {}, "DB": {}}
		})).Apply(t.Context(), nil)
		if !errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(err.Error(), "ImagePullBackOff") {
			t.Errorf("bad image: %v", err)
		}
	}
	bad("1")
	bad("2")
	if s, err := target.Status(t.Context(), "web"); err != nil || s.State != deployer.Failing || len(s.Problems) == 0 {
		t.Errorf("status of a bad release: %+v %v", s, err)
	}

	list, err := target.Releases(t.Context(), "web")
	c.must(err)
	var got []string
	for _, r := range list {
		got = append(got, fmt.Sprintf("%s healthy=%v current=%v rollback=%v", r.Image[:min(20, len(r.Image))], r.Healthy, r.Current, r.NoRollback == ""))
	}
	want := []string{
		"bad:2 healthy=false current=true rollback=true",
		"bad:1 healthy=false current=false rollback=true",
		"example.com/web@sha2 healthy=false current=false rollback=false", // the outside edit; replaced before it was recorded as healthy
		"example.com/web@sha2 healthy=true current=false rollback=true",
		"example.com/web@sha2 healthy=true current=false rollback=true",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("releases\n%s", strings.Join(got, "\n"))
	}
	if _, err := target.PlanRollback(t.Context(), "web", list[2].ID); !errors.Is(err, deployer.ErrNoRelease) || !strings.Contains(err.Error(), "outside") {
		t.Errorf("rolling back to an outside edit: %v", err)
	}
	if _, err := target.PlanRollback(t.Context(), "web", "nope"); !errors.Is(err, deployer.ErrNoRelease) {
		t.Errorf("unknown release: %v", err)
	}

	first := list[4]
	c.must(c.kube.CoreV1().Pods(c.ns).DeleteCollection(t.Context(), metav1.DeleteOptions{}, metav1.ListOptions{}))
	c.apply(target.PlanRollback(t.Context(), "web", first.ID))
	d := c.deployment()
	env := envOf(d)
	if d.Spec.Template.Spec.Containers[0].Image != web().Image || env["MODE"] != "blue" || env["OLD"] != "1" || env["PORT"] != "8080" || env["THEIRS"] != "x" {
		t.Errorf("rolled back to %s %v", d.Spec.Template.Spec.Containers[0].Image, env)
	}
	if p := c.service().Spec.Ports; len(p) != 1 || p[0].Port != 8080 {
		t.Errorf("Service ports %+v", p)
	}
	s := c.secrets()
	if len(s) != 1 || s[0].Name == leaked || string(s[0].Data["KEY"]) != "rotated-value" || env["KEY"] != "secret:"+s[0].Name {
		t.Errorf("rollback did not use today's secrets: %v", env)
	}
	list, err = target.Releases(t.Context(), "web")
	c.must(err)
	if len(list) != 6 || !list[0].Current || list[0].ID == first.ID || list[0].Image != first.Image || !list[0].Healthy {
		t.Errorf("after the rollback: %+v", list[0])
	}
	// The rolled back state is what the original app describes, apart from the secret.
	if p := c.plan(target, web(func(a *deployer.App) { a.Secrets = map[string]deployer.Secret{"KEY": {}, "DB": {}} })); !p.Empty() {
		t.Errorf("the original app then plans %+v", p.Changes)
	}

	// A release that needs a secret which is gone cannot come back.
	c.deploy(web(image("c"), func(a *deployer.App) { a.Secrets = nil }))
	if _, err := target.PlanRollback(t.Context(), "web", first.ID); !errors.Is(err, deployer.ErrNoRelease) || !strings.Contains(err.Error(), "DB, KEY") {
		t.Errorf("secrets are gone: %v", err)
	}
}

// A patch may add ports of its own. The Service must still follow the app's port when a rollback changes it.
func TestRollbackFindsThePort(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target(func(cfg *Config) {
		cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","ports":[{"name":"metrics","containerPort":9100}]}]}}}}`)
	})
	c.apply(target.Plan(t.Context(), web()))
	first := c.deployment().Spec.Template.Annotations[releaseAnnotation]
	c.apply(target.Plan(t.Context(), web(func(a *deployer.App) { a.Port = 9090 })))
	c.apply(target.PlanRollback(t.Context(), "web", first))
	if p := c.service().Spec.Ports; len(p) != 1 || p[0].Port != 8080 {
		t.Errorf("Service ports %+v", p)
	}
	if p := c.deployment().Spec.Template.Spec.Containers[0].Ports; len(p) != 2 {
		t.Errorf("container ports %+v", p)
	}
	if p := c.plan(target, web()); !p.Empty() {
		t.Errorf("the original app then plans %+v", p.Changes)
	}
}

func TestDestroy(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target()
	if p, err := target.PlanDestroy(t.Context(), "web"); err != nil || !p.Empty() {
		t.Errorf("nothing there: %v", err)
	}
	c.deploy(web())
	p, err := target.PlanDestroy(t.Context(), "web")
	c.must(err)
	if got := resources(p); got != "delete Deployment/web, delete Service/web, delete Secret" {
		t.Fatal(got)
	}
	c.apply(p, nil)
	if s, err := target.Status(t.Context(), "web"); err != nil || s.State != deployer.Absent {
		t.Errorf("%+v %v", s, err)
	}
	if n := len(c.secrets()); n != 0 {
		t.Errorf("%d secrets left", n)
	}
	// Someone else's Service next to our worker stays.
	c.deploy(web(func(a *deployer.App) { a.Port, a.HealthPath = 0, "" }))
	_, err = c.kube.CoreV1().Services(c.ns).Create(t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}, metav1.CreateOptions{})
	c.must(err)
	p, err = target.PlanDestroy(t.Context(), "web")
	c.must(err)
	if got := resources(p); got != "delete Deployment/web, delete Secret" || len(p.Warnings) != 1 {
		t.Errorf("%s %q", got, p.Warnings)
	}
	c.apply(p, nil)
	c.service()
}

// wipe deletes the Deployment without asking the target.
// A plan that is refused as stale must not have deleted anything.
func TestStaleDeletion(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	editService := func() {
		s := c.service()
		metav1.SetMetaDataAnnotation(&s.ObjectMeta, "note", time.Now().String())
		_, err := c.kube.CoreV1().Services(c.ns).Update(t.Context(), s, metav1.UpdateOptions{})
		c.must(err)
	}
	destroy := func(target *Target) *deployer.Plan {
		t.Helper()
		p, err := target.PlanDestroy(t.Context(), "web")
		c.must(err)
		return p
	}
	refused := func(what string, p *deployer.Plan) {
		t.Helper()
		done := 0
		err := p.Apply(t.Context(), func(e deployer.Event) {
			if e.Done {
				done++
			}
		})
		if !errors.Is(err, deployer.ErrStale) || done != 0 {
			t.Errorf("%s: %d changes were made before %v", what, done, err)
		}
		c.service()
		if l := c.secrets(); len(l) != 1 || envOf(c.deployment())["KEY"] != "secret:"+l[0].Name {
			t.Errorf("%s: %d secrets are left", what, len(l))
		}
	}
	c.deploy(web())
	p := destroy(c.target())
	c.deploy(web(image("b")))
	refused("destroy after another deploy", p)

	p = destroy(c.target())
	editService()
	refused("destroy after an edit of the Service", p)

	// Between the check of all objects and the first deletion.
	refused("destroy during another deploy", destroy(c.target(c.before(http.MethodDelete, "/web", func() { c.deploy(web(image("c"))) }))))

	// Without a port the Service goes at the end, but whether it may is known before the Deployment is written.
	p = c.plan(c.target(), web(func(a *deployer.App) { a.Port, a.HealthPath = 0, "" }))
	editService()
	refused("dropping the port after an edit of the Service", p)

	// An autoscaler is no other deploy.
	p = destroy(c.target())
	c.scale(3)
	c.apply(p, nil)

	// A Service appears next to a worker.
	c.deploy(web(func(a *deployer.App) { a.Port, a.HealthPath = 0, "" }))
	p = destroy(c.target())
	c.deploy(web())
	refused("destroy after a deploy that added a Service", p)

	// Only the Service was there, and the other deploy did not have to change it.
	c.must(c.kube.AppsV1().Deployments(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{}))
	p = destroy(c.target())
	c.deploy(web())
	refused("destroy after a deploy that added the Deployment", p)
}

func (c *cluster) wipe() {
	c.Helper()
	c.must(c.kube.AppsV1().Deployments(c.ns).Delete(c.Context(), "web", metav1.DeleteOptions{PropagationPolicy: new(metav1.DeletePropagationBackground)}))
}

func TestGitOps(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	for name, tc := range map[string]struct {
		labels, annotations map[string]string
		manager             string
		want                string // empty: not managed by GitOps
	}{
		"argo annotation":      {annotations: map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Deployment:default/web"}, want: `Argo CD application "shop"`},
		"argo own label":       {labels: map[string]string{"argocd.argoproj.io/instance": "shop"}, want: `Argo CD application "shop"`},
		"argo standard label":  {labels: map[string]string{"app.kubernetes.io/instance": "shop"}, manager: "argocd-controller", want: `Argo CD application "shop"`},
		"flux kustomization":   {labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}, want: `Flux Kustomization "flux-system/apps"`},
		"flux helm release":    {labels: map[string]string{"helm.toolkit.fluxcd.io/name": "shop", "helm.toolkit.fluxcd.io/namespace": "default"}, want: `Flux HelmRelease "default/shop"`},
		"plain helm, not argo": {labels: map[string]string{"app.kubernetes.io/instance": "shop"}, manager: "helm"},
	} {
		c.deploy(web())
		release := c.deployment().Spec.Template.Annotations[releaseAnnotation]
		d := c.deployment()
		for k, v := range tc.labels {
			d.Labels[k] = v
		}
		for k, v := range tc.annotations {
			d.Annotations[k] = v
		}
		d.ResourceVersion = ""
		_, err := c.kube.AppsV1().Deployments(c.ns).Update(t.Context(), d, metav1.UpdateOptions{FieldManager: tc.manager})
		c.must(err)

		target := c.target(adopt)
		_, plan := target.Plan(t.Context(), web(image("b")))
		_, rollback := target.PlanRollback(t.Context(), "web", release)
		_, destroy := target.PlanDestroy(t.Context(), "web")
		for op, err := range map[string]error{"Plan": plan, "PlanRollback": rollback, "PlanDestroy": destroy} {
			if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, deployer.ErrNotOwned) || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s: %s: %v", name, op, err)
			}
		}
		if s, err := target.Status(t.Context(), "web"); err != nil || s.State == deployer.Absent || s.Release != release {
			t.Errorf("%s: Status: %+v %v", name, s, err)
		}
		if r, err := target.Releases(t.Context(), "web"); err != nil || len(r) == 0 || strings.Contains(r[0].NoRollback, tc.want) != true {
			t.Errorf("%s: Releases: %+v %v", name, r, err)
		}
		c.wipe()
	}

	// A Deployment that was never ours, with containers we know nothing about, can still be looked at.
	c.foreign(map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"})
	c.edit(func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar"})
	})
	if s, err := c.target().Status(t.Context(), "web"); err != nil || s.Image != "nginx:1" || s.Wanted != 3 {
		t.Errorf("Status: %+v %v", s, err)
	}
	if _, err := c.target().Releases(t.Context(), "web"); err != nil {
		t.Errorf("Releases: %v", err)
	}
	for _, err := range c.target().Logs(t.Context(), "web", deployer.LogOptions{}) {
		t.Errorf("Logs: %v", err)
	}
	if _, err := c.target(adopt).Plan(t.Context(), web()); !errors.Is(err, deployer.ErrNotOwned) || !strings.Contains(err.Error(), "Flux") {
		t.Errorf("Plan: %v", err)
	}

	// The Service counts too, even when the Deployment is ours or absent.
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "shop:/Service:default/web"}}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
	c.wipe()
	c.must(c.kube.CoreV1().Services(c.ns).Delete(t.Context(), "web", metav1.DeleteOptions{}))
	_, err := c.kube.CoreV1().Services(c.ns).Create(t.Context(), s, metav1.CreateOptions{})
	c.must(err)
	if _, err := c.target(adopt).Plan(t.Context(), web()); !errors.Is(err, deployer.ErrNotOwned) || !strings.Contains(err.Error(), "shop") {
		t.Errorf("Plan with their Service: %v", err)
	}
}

// TestNoSecretInOutput puts one marker in every secret input and searches everything the target says.
func TestNoSecretInOutput(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	var out strings.Builder
	show := func(v any, err error) {
		if p, ok := v.(*deployer.Plan); ok && p != nil {
			v = []any{p.Changes, p.Warnings}
		}
		b, _ := json.Marshal(v)
		fmt.Fprintf(&out, "%+v\n%s\n%s\n", v, b, chain(err))
	}
	target := c.target(func(cfg *Config) {
		cfg.DeploymentPatch = json.RawMessage(`{"metadata":{"annotations":{"x":"` + marker + `"}},"spec":{"template":{"spec":{"containers":[{"name":"web","args":["--key=` + marker + `"],"env":[{"name":"PATCHED","value":"` + marker + `"}]}]}}}}`)
	})
	run := func(p *deployer.Plan, err error) {
		show(p, err)
		if err == nil {
			err = p.Apply(t.Context(), func(e deployer.Event) { show(e, nil) })
			show(nil, err)
		}
	}
	run(target.Plan(t.Context(), web()))
	first := c.deployment().Spec.Template.Annotations[releaseAnnotation]
	c.edit(func(d *appsv1.Deployment) {
		box := &d.Spec.Template.Spec.Containers[0]
		box.Env = append(box.Env, corev1.EnvVar{Name: "THEIRS", Value: marker})
		box.Command = []string{"sh", marker}
	})
	// KEY moves from secret to plain and back, DB is rotated to the marker.
	run(target.Plan(t.Context(), web(func(a *deployer.App) { a.Secrets = map[string]deployer.Secret{"DB": deployer.NewSecret(marker)} })))
	run(target.Plan(t.Context(), web(func(a *deployer.App) { a.Image = "bad:1"; a.Secrets["DB"] = deployer.NewSecret(marker) })))
	show(target.Status(t.Context(), "web"))
	show(target.Releases(t.Context(), "web"))
	run(target.PlanRollback(t.Context(), "web", first))
	// Errors in which the API server or the patch library repeats its input.
	broken := c.target(func(cfg *Config) {
		cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","env":[{"value":"` + marker + `"}]}]}}}}`)
	})
	_, err := broken.Plan(t.Context(), web())
	show(nil, err)
	_, err = target.Plan(t.Context(), web(func(a *deployer.App) { a.Env["BAD"] = "x"; a.Image = " " + marker }))
	show(nil, err)
	c.must(c.kube.CoreV1().Pods(c.ns).DeleteCollection(t.Context(), metav1.DeleteOptions{}, metav1.ListOptions{}))
	run(target.PlanDestroy(t.Context(), "web"))

	text := out.String()
	for _, secret := range []string{marker, base64.StdEncoding.EncodeToString([]byte(marker)), "postgres-password"} {
		if i := strings.Index(text, secret); i >= 0 {
			t.Errorf("%s leaked: ...%s...", secret, text[max(0, i-300):min(len(text), i+50)])
		}
	}
	for _, want := range []string{"ImagePullBackOff", "Deployment/web", "[secret]", "example.com/web"} {
		if !strings.Contains(text, want) {
			t.Errorf("the output has no %s, so this test checks too little", want)
		}
	}
}

// The pods can also see Secrets that this library did not create, and the cluster or the app may repeat their values.
func TestOtherSecretsAreHidden(t *testing.T) {
	bad := func(a *deployer.App) {
		a.Image = "bad:1"
		a.Secrets = map[string]deployer.Secret{"KEY": deployer.NewSecret("our-own-value")}
	}
	start := func(t *testing.T, value string) *cluster {
		c := newCluster(t)
		c.controllers()
		_, err := c.kube.CoreV1().Secrets(c.ns).Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "theirs"}, StringData: map[string]string{"TOKEN": value}}, metav1.CreateOptions{})
		c.must(err)
		return c
	}
	// The simulated kubelet repeats the marker in its message.
	check := func(c *cluster, p *deployer.Plan, err error) {
		c.Helper()
		c.must(err)
		var out strings.Builder
		err = p.Apply(c.Context(), func(e deployer.Event) { out.WriteString(e.Message + "\n") })
		if !errors.Is(err, deployer.ErrUnhealthy) {
			c.Errorf("Apply: %v", err)
		}
		for what, text := range map[string]string{"the events": out.String(), "the error": chain(err)} {
			if strings.Contains(text, marker) || !strings.Contains(text, "token=[secret]") {
				c.Errorf("%s: %s", what, text)
			}
		}
	}
	t.Run("added by someone else", func(t *testing.T) {
		c := start(t, marker)
		c.deploy(web(bad, image("a")))
		c.edit(func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "theirs"}}}}
		})
		p, err := c.target().Plan(t.Context(), web(bad))
		check(c, p, err)
	})
	t.Run("new in the patch", func(t *testing.T) {
		c := start(t, marker)
		p, err := c.target(func(cfg *Config) {
			cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","env":[{"name":"T","valueFrom":{"secretKeyRef":{"name":"theirs","key":"TOKEN"}}}]}]}}}}`)
		}).Plan(t.Context(), web(bad))
		check(c, p, err)
	})
	t.Run("rotated after the plan", func(t *testing.T) {
		c := start(t, "the-value-before")
		p, err := c.target(func(cfg *Config) {
			cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"volumes":[{"name":"v","projected":{"sources":[{"secret":{"name":"theirs"}}]}}]}}}}`)
		}).Plan(t.Context(), web(bad))
		c.must(err)
		_, err = c.kube.CoreV1().Secrets(c.ns).Update(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "theirs"}, StringData: map[string]string{"TOKEN": marker}}, metav1.UpdateOptions{})
		check(c, p, err)
	})
	t.Run("rotated again during the rollout", func(t *testing.T) {
		c := start(t, "the-value-before")
		p, err := c.target(func(cfg *Config) {
			cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","envFrom":[{"secretRef":{"name":"theirs"}}]}]}}}}`)
		}).Plan(t.Context(), web(bad))
		c.must(err)
		put := func(value string) {
			_, err := c.kube.CoreV1().Secrets(c.ns).Update(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "theirs"}, StringData: map[string]string{"TOKEN": value}}, metav1.UpdateOptions{})
			c.must(err)
		}
		// The pod starts with this value, and the next is there before the release has failed.
		put(marker)
		err = p.Apply(t.Context(), func(e deployer.Event) {
			if strings.Contains(e.Message, "ImagePullBackOff") {
				put("the-value-after")
			}
		})
		if !errors.Is(err, deployer.ErrUnhealthy) || strings.Contains(chain(err), marker) || !strings.Contains(err.Error(), "token=[secret]") {
			t.Errorf("Apply: %v", err)
		}
	})
	t.Run("back with a rollback", func(t *testing.T) {
		c := start(t, "unused-value")
		p, err := c.target(func(cfg *Config) {
			cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[{"name":"web","env":[{"name":"T","value":"` + marker + `"}]}]}}}}`)
		}).Plan(t.Context(), web(bad))
		check(c, p, err)
		first := c.deployment().Spec.Template.Annotations[releaseAnnotation]
		c.deploy(web(bad, image("a")))
		p, err = c.target().PlanRollback(t.Context(), "web", first)
		check(c, p, err)
	})
}

func TestCancelStopsWaiting(t *testing.T) {
	c := newCluster(t) // no controllers, so nothing ever becomes healthy
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := c.plan(c.target(), web())
	err := p.Apply(ctx, func(e deployer.Event) {
		if e.Change < 0 { // everything is written and the wait has begun
			cancel()
		}
	})
	var failed *deployer.ApplyError
	if !errors.As(err, &failed) || !errors.Is(err, context.Canceled) || len(failed.Done) != 3 {
		t.Fatalf("%v", err)
	}
	c.controllers()
	again := c.plan(c.target(), web())
	if !again.Empty() {
		t.Errorf("re-attaching plans %s", resources(again))
	}
	c.apply(again, nil)
	list, err := c.target().Releases(t.Context(), "web")
	if err != nil || len(list) != 1 || !list[0].Healthy {
		t.Errorf("%+v %v", list, err)
	}
}

func TestDiffPath(t *testing.T) {
	if got := diffPath(`.spec.template.spec.containers[name="web"].env[name="A.B"].value`); got != "spec.template.spec.containers[web].env[A.B].value" {
		t.Error(got)
	}
	if got := diffPath(`.spec.ports[port=80,protocol="TCP"].targetPort`); got != "spec.ports" {
		t.Error(got)
	}
}

// TestArgs is the part of TestCommand that needs no cluster.
func TestArgs(t *testing.T) {
	t.Parallel()
	app := deployer.App{Name: "web", Image: "nginx"}
	l := &live{container: "web"}
	build := func(args []string, patch string) (*want, error) {
		w := &want{app: "web", args: args}
		return w, (&Target{}).build(w, l, (&Target{}).template(app, l, nil, args), 0, []byte(patch))
	}
	w, err := build([]string{"work", "$$(PORT)"}, "")
	if err != nil {
		t.Fatal(err)
	}
	box := containerOf(podTemplate(w.deployment), "web")
	if box["command"] != nil || !slices.Equal(box["args"].([]any), []any{"work", "$$(PORT)"}) {
		t.Errorf("the container is %v", box)
	}
	const patch = `{"spec":{"template":{"spec":{"containers":[{"name":"web","args":["serve"]}]}}}}`
	if _, err := build([]string{"work"}, patch); err == nil || !strings.Contains(err.Error(), "deploymentPatch must not change spec.template.spec.containers[web].args") {
		t.Errorf("a patch over a command: %v", err)
	}
	if w, err = build(nil, patch); err != nil {
		t.Fatal(err)
	}
	if got := plainArgs(podTemplate(w.deployment), "web"); got != nil {
		t.Errorf("the arguments of a patch count as the app's: %q", got)
	}
}

// argsAsRun returns the arguments of the app's container as it gets them.
func argsAsRun(d *appsv1.Deployment) []string {
	var out []string
	for _, a := range d.Spec.Template.Spec.Containers[0].Args {
		out = append(out, kubelet([]corev1.EnvVar{{Name: "PORT", Value: "8080"}, {Name: "ARG", Value: a}})["ARG"])
	}
	return out
}

func TestCommand(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target()
	command := func(args ...string) func(*deployer.App) { return func(a *deployer.App) { a.Command = args } }
	shows := func(p *deployer.Plan, want ...string) {
		t.Helper()
		var got []string
		for _, ch := range p.Changes {
			for _, f := range ch.Fields {
				if _, path, ok := strings.Cut(f.Path, "[web].args"); ok {
					got = append(got, fmt.Sprintf("%s %s -> %s %v", path, f.Old, f.New, f.Drift))
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("planned %q, want %q", got, want)
		}
	}
	first := []string{"work", "--name=a b", "$(PORT) $$ $HOME"}
	p := c.plan(target, web(command(first...)))
	shows(p, "[0]  -> work false", "[1]  -> --name=a b false", "[2]  -> $(PORT) $$ $HOME false")
	c.apply(p, nil)
	if d := c.deployment(); !slices.Equal(argsAsRun(d), first) || d.Spec.Template.Spec.Containers[0].Command != nil {
		t.Errorf("runs %q %q", d.Spec.Template.Spec.Containers[0].Command, argsAsRun(d))
	}
	if p := c.plan(target, web(command(first...))); !p.Empty() {
		t.Errorf("then plans %+v", p.Changes)
	}
	withCommand := c.deployment().Spec.Template.Annotations[releaseAnnotation]
	p = c.plan(target, web(command("serve")))
	shows(p, "[0] work -> serve false", "[1] --name=a b ->  false", "[2] $(PORT) $$ $HOME ->  false")
	c.apply(p, nil)
	p = c.plan(target, web())
	shows(p, "[0] serve ->  false")
	c.apply(p, nil)
	if got := argsAsRun(c.deployment()); got != nil {
		t.Errorf("without a command it runs %q", got)
	}
	without := c.deployment().Spec.Template.Annotations[releaseAnnotation]

	p, err := target.PlanRollback(t.Context(), "web", withCommand)
	c.must(err)
	shows(p, "[0]  -> work false", "[1]  -> --name=a b false", "[2]  -> $(PORT) $$ $HOME false")
	c.apply(p, nil)
	if got := argsAsRun(c.deployment()); !slices.Equal(got, first) {
		t.Errorf("rolled back to %q", got)
	}
	if p := c.plan(target, web(command(first...))); !p.Empty() {
		t.Errorf("after the rollback it plans %+v", p.Changes)
	}
	c.apply(target.PlanRollback(t.Context(), "web", without))
	if got := argsAsRun(c.deployment()); got != nil {
		t.Errorf("rolled back to %q", got)
	}

	// Arguments that somebody else set stay as long as the app has no command, and are never shown.
	c.edit(func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].Args = []string{"theirs", "--password=" + marker}
	})
	c.apply(target.Plan(t.Context(), web(image("b"))))
	if got := argsAsRun(c.deployment()); len(got) != 2 || got[0] != "theirs" {
		t.Errorf("runs %q", got)
	}
	p = c.plan(target, web(image("b"), command("work")))
	shows(p, "[0] [secret] -> work true", "[1] [secret] ->  true")
	c.apply(p, nil)
	if got := argsAsRun(c.deployment()); !slices.Equal(got, []string{"work"}) {
		t.Errorf("runs %q", got)
	}

	// A command may repeat the value of a secret.
	p = c.plan(target, web(image("b"), command("work", "--key="+marker)))
	shows(p, "[1]  -> --key=[secret] false")
	if text, _ := json.Marshal(p.Changes); strings.Contains(string(text), marker) {
		t.Errorf("%s", text)
	}
}

// A patch may set args as long as the app has no command, and an app can move from one to the other. The entrypoint, which Kubernetes calls command, stays the patch's.
func TestCommandInPatch(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	patched := func(container string) *Target {
		return c.target(func(cfg *Config) {
			cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"spec":{"containers":[` + container + `]}}}}`)
		})
	}
	app := web(func(a *deployer.App) { a.Command = []string{"work"} })
	args := patched(`{"name":"web","args":["serve","--key=` + marker + `"]}`)
	for _, target := range []*Target{args, patched(`{"name":"web","args":null}`)} {
		if _, err := target.Plan(t.Context(), app); err == nil || !strings.Contains(err.Error(), "deploymentPatch must not change spec.template.spec.containers[web].args") || strings.Contains(err.Error(), marker) {
			t.Errorf("got %v", err)
		}
	}
	c.apply(args.Plan(t.Context(), web()))
	entrypoint := patched(`{"name":"web","command":["/tini"]}`)
	p := c.plan(entrypoint, app)
	if f := field(p, "[web].args[0]"); f == nil || f.Old != "[secret]" || f.New != "work" {
		t.Errorf("the plan shows %+v", f)
	}
	c.apply(p, nil)
	if box := c.deployment().Spec.Template.Spec.Containers[0]; !slices.Equal(box.Args, []string{"work"}) || !slices.Equal(box.Command, []string{"/tini"}) {
		t.Errorf("runs %q %q", box.Command, box.Args)
	}
}
