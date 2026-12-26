package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
)

// migrations stands in for the Job controller, the garbage collector and the kubelet, all of which envtest lacks. The first argument of a release command says what becomes of its pod.
type migrations struct {
	*cluster
	mu   sync.Mutex
	ran  []corev1.Pod // whose command has started
	over []string     // the image of the Deployment, or "", when each of them started
}

func (c *cluster) migrations() *migrations {
	m := &migrations{cluster: c}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			m.reconcile(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Millisecond):
			}
		}
	}()
	c.Cleanup(func() { cancel(); <-done })
	return m
}

// reconcile makes one step. What fails is tried again on the next round.
func (m *migrations) reconcile(ctx context.Context) {
	batch, core := m.kube.BatchV1().Jobs(m.ns), m.kube.CoreV1().Pods(m.ns)
	jobs, err := batch.List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	all, err := core.List(ctx, metav1.ListOptions{LabelSelector: releaseLabel})
	if err != nil {
		return
	}
	for _, p := range all.Items {
		if !slices.ContainsFunc(jobs.Items, func(j batchv1.Job) bool { return metav1.IsControlledBy(&p, &j) && j.DeletionTimestamp == nil }) {
			_ = core.Delete(ctx, p.Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))})
		}
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		at := slices.IndexFunc(all.Items, func(p corev1.Pod) bool { return metav1.IsControlledBy(&p, j) })
		switch {
		case j.DeletionTimestamp != nil && at < 0:
			j.Finalizers = nil
			_, _ = batch.Update(ctx, j, metav1.UpdateOptions{})
		case j.DeletionTimestamp != nil, *j.Spec.Suspend:
		case at >= 0:
			m.step(ctx, &all.Items[at])
		case j.Spec.Template.Spec.Containers[0].Args[0] == "quota":
			_, _ = m.kube.CoreV1().Events(m.ns).Create(ctx, &corev1.Event{
				ObjectMeta: metav1.ObjectMeta{Name: "quota-" + string(j.UID)}, InvolvedObject: corev1.ObjectReference{Kind: "Job", Namespace: m.ns, Name: j.Name, UID: j.UID},
				Type: corev1.EventTypeWarning, Reason: "FailedCreate", Message: "exceeded quota: pods=10",
			}, metav1.CreateOptions{})
		default:
			p := &corev1.Pod{ObjectMeta: *j.Spec.Template.ObjectMeta.DeepCopy(), Spec: *j.Spec.Template.Spec.DeepCopy()}
			p.GenerateName = j.Name + "-"
			p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(j, batchv1.SchemeGroupVersion.WithKind("Job"))}
			_, _ = core.Create(ctx, p, metav1.CreateOptions{})
		}
	}
}

func (m *migrations) step(ctx context.Context, p *corev1.Pod) {
	args := p.Spec.Containers[0].Args
	state := func(s corev1.ContainerState) []corev1.ContainerStatus {
		out := []corev1.ContainerStatus{{Name: p.Spec.Containers[0].Name, State: s}}
		for _, c := range p.Spec.Containers[1:] {
			out = append(out, corev1.ContainerStatus{Name: c.Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})
		}
		return out
	}
	switch now := stateOf(p, p.Spec.Containers[0].Name); {
	case now.Terminated != nil || now.Waiting != nil || p.Status.Phase == corev1.PodFailed || len(p.Status.Conditions) > 0:
		return
	case args[0] == "noimage":
		p.Status.ContainerStatuses = state(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found; token=" + marker}})
	case args[0] == "nofile":
		p.Status.Phase = corev1.PodFailed
		p.Status.ContainerStatuses = state(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 128, Reason: "StartError", Message: "exec: \"nofile\": executable file not found in $PATH; token=" + marker}})
	case args[0] == "unfit":
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/1 nodes are available"}}
	case args[0] == "evicted":
		p.Status.Phase, p.Status.Reason, p.Status.Message = corev1.PodFailed, "Evicted", "the node was low on memory"
	case now.Running == nil:
		image := ""
		if d, err := m.kube.AppsV1().Deployments(m.ns).Get(ctx, "web", metav1.GetOptions{}); err == nil {
			image = d.Spec.Template.Spec.Containers[0].Image
		}
		m.mu.Lock()
		m.ran, m.over = append(m.ran, *p), append(m.over, image)
		m.mu.Unlock()
		p.Status.Phase, p.Status.ContainerStatuses = corev1.PodRunning, state(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	case args[0] == "hang":
		return
	default:
		end := &corev1.ContainerStateTerminated{Reason: "Completed"}
		if args[0] == "fail" {
			end = &corev1.ContainerStateTerminated{ExitCode: 3, Reason: "Error"}
		}
		p.Status.ContainerStatuses = state(corev1.ContainerState{Terminated: end})
	}
	_, _ = m.kube.CoreV1().Pods(m.ns).UpdateStatus(ctx, p, metav1.UpdateOptions{})
}

// started returns how many commands have started so far.
func (m *migrations) started() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.ran)
}

// left names what is there of release commands, once all that is being deleted is gone.
func (m *migrations) left() (out []string) {
	m.Helper()
	for i := 0; ; i++ {
		jobs, err := m.kube.BatchV1().Jobs(m.ns).List(m.Context(), metav1.ListOptions{})
		m.must(err)
		pods, err := m.kube.CoreV1().Pods(m.ns).List(m.Context(), metav1.ListOptions{LabelSelector: releaseLabel})
		m.must(err)
		out = nil
		for _, j := range jobs.Items {
			out = append(out, "Job/"+j.Name)
		}
		going := slices.ContainsFunc(jobs.Items, func(j batchv1.Job) bool { return j.DeletionTimestamp != nil })
		if !going && len(pods.Items) == len(jobs.Items) || i == 500 {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// logs answers the requests for the log of a pod, for which envtest would need a kubelet. The log of a command that hangs stays open.
func (c *cluster) logs(cfg *Config) {
	conn := cfg.REST
	if conn == c.cfg {
		conn = rest.CopyConfig(conn)
	}
	conn.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return tripper(func(req *http.Request) (*http.Response, error) {
			path, ok := strings.CutSuffix(req.URL.Path, "/log")
			if !ok {
				return next.RoundTrip(req)
			}
			p, err := c.kube.CoreV1().Pods(c.ns).Get(req.Context(), path[strings.LastIndex(path, "/")+1:], metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			text := "2026-01-01T00:00:01Z \x1b[32mconnecting\x1b[0m with " + marker + "\n2026-01-01T00:00:02Z one table changed\n"
			var body io.Reader = strings.NewReader(text)
			if p.Spec.Containers[0].Args[0] == "hang" {
				r, w := io.Pipe()
				go func() {
					_, _ = io.WriteString(w, text)
					<-req.Context().Done()
					w.CloseWithError(req.Context().Err())
				}()
				body = r
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body), Request: req}, nil
		})
	})
	cfg.REST = conn
}

func release(args ...string) func(*deployer.App) {
	return func(a *deployer.App) { a.ReleaseCommand = args }
}

func TestReleaseCommand(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	target := c.target(c.logs)
	app := web(release("migrate", "--port=$(PORT)", ""))
	p := c.plan(target, app)
	if got := resources(p); got != "create Secret, create Job/web-release-command, create Service/web, create Deployment/web" {
		t.Fatal(got)
	}
	var shown []string
	for _, f := range p.Changes[1].Fields {
		shown = append(shown, f.Path+" "+f.New)
	}
	if want := []string{"spec.template.spec.containers[web].args[0] migrate", "spec.template.spec.containers[web].args[1] --port=$(PORT)", `spec.template.spec.containers[web].args[2] ""`}; !slices.Equal(shown, want) {
		t.Errorf("the plan shows %q", shown)
	}
	var said []string
	c.must(p.Apply(t.Context(), func(e deployer.Event) {
		if e.Change == 1 {
			said = append(said, fmt.Sprint(e.Message, " ", e.Done))
		}
	}))
	if want := []string{"create Job/web-release-command false", "release command: connecting with [secret] false", "release command: one table changed false", "create Job/web-release-command: done true"}; !slices.Equal(said, want) {
		t.Errorf("progress %q", said)
	}
	if len(m.ran) != 1 || m.over[0] != "" {
		t.Fatalf("%d commands ran, over %q", len(m.ran), m.over)
	}
	box := m.ran[0].Spec.Containers[0]
	if box.Image != app.Image || len(box.Env) != 5 || len(box.Ports) != 0 || box.ReadinessProbe != nil || box.Args[1] != "--port=$$(PORT)" || m.ran[0].Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("ran %+v", m.ran[0].Spec)
	}
	if _, ok := m.ran[0].Labels[appLabel]; ok {
		t.Error("the Service sends traffic to the command")
	}
	if left := m.left(); left != nil {
		t.Errorf("left: %q", left)
	}

	// Only a new release runs it, and to change it makes none.
	for what, same := range map[string]deployer.App{"the same app": app, "another release command": web(release("migrate", "--twice"))} {
		if p := c.plan(target, same); !p.Empty() {
			t.Errorf("%s plans %s", what, resources(p))
		}
	}
	scaled := web(release("migrate"), func(a *deployer.App) { a.Replicas = new(2) })
	c.apply(target.Plan(t.Context(), scaled))
	if m.started() != 1 {
		t.Error("scaling ran the command")
	}
	next := web(release("migrate"), image("b"))
	c.apply(target.Plan(t.Context(), next))
	if m.started() != 2 || m.over[1] != app.Image {
		t.Errorf("%d commands ran, over %q", m.started(), m.over)
	}
	third := web(image("c"))
	c.apply(target.Plan(t.Context(), third))

	history, err := target.Releases(t.Context(), "web")
	c.must(err)
	if len(history) != 3 {
		t.Fatalf("releases %+v", history)
	}
	// The release in between ran one. The scaling in between must not have made the first one forget that it did, too.
	for i, warned := range []bool{false, false, true} {
		p, err := target.PlanRollback(t.Context(), "web", history[i].ID)
		c.must(err)
		if slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "a rollback runs no release command") }) != warned {
			t.Errorf("rolling back to release %d warns %q", i, p.Warnings)
		}
		if strings.Contains(resources(p), "Job") {
			t.Errorf("rolling back to release %d plans %s", i, resources(p))
		}
	}
	c.apply(target.PlanRollback(t.Context(), "web", history[2].ID))
	if m.started() != 2 {
		t.Error("the rollback ran the command")
	}
	if d := c.deployment(); d.Spec.Template.Spec.Containers[0].Args != nil {
		t.Errorf("the app runs %q", d.Spec.Template.Spec.Containers[0].Args)
	}
}

// The command gets what a patch gives the app, but nothing that belongs to a server.
func TestReleaseCommandInPatch(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	target := c.target(c.logs, func(cfg *Config) {
		cfg.DeploymentPatch = json.RawMessage(`{"spec":{"template":{"metadata":{"labels":{"team":"shop"}},"spec":{
			"terminationGracePeriodSeconds":5,"volumes":[{"name":"data","emptyDir":{}}],
			"topologySpreadConstraints":[{"maxSkew":1,"topologyKey":"zone","whenUnsatisfiable":"DoNotSchedule","labelSelector":{"matchLabels":{"team":"shop"}}}],
			"affinity":{"podAntiAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":[{"topologyKey":"kubernetes.io/hostname","labelSelector":{"matchLabels":{"team":"shop"}}}]}},
			"containers":[{"name":"web","command":["/tini"],"volumeMounts":[{"name":"data","mountPath":"/data"}],"livenessProbe":{"tcpSocket":{"port":8080}},"lifecycle":{"postStart":{"exec":{"command":["wait-for-port"]}}}},
				{"name":"proxy","image":"proxy:1","ports":[{"containerPort":5432}],"readinessProbe":{"tcpSocket":{"port":5432}}}]}}}}`)
	})
	p := c.plan(target, web(release("migrate")))
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "with the release command as its arguments") }) {
		t.Errorf("warnings %q", p.Warnings)
	}
	c.apply(p, nil) // although the proxy goes on
	if len(m.ran) != 1 {
		t.Fatalf("%d commands ran", len(m.ran))
	}
	ran := m.ran[0]
	box, proxy := ran.Spec.Containers[0], ran.Spec.Containers[1]
	if ran.Labels["team"] != "shop" || *ran.Spec.TerminationGracePeriodSeconds != 5 || len(box.VolumeMounts) != 1 || !slices.Equal(box.Command, []string{"/tini"}) || !slices.Equal(box.Args, []string{"migrate"}) {
		t.Errorf("the patch is missing: %+v", ran)
	}
	if box.LivenessProbe != nil || box.Lifecycle != nil || len(proxy.Ports) != 0 || proxy.ReadinessProbe != nil || ran.Spec.TopologySpreadConstraints != nil || ran.Spec.Affinity.PodAntiAffinity != nil || len(ran.Spec.ReadinessGates) != 1 {
		t.Errorf("it runs like a server: %+v", ran.Spec)
	}
	if left := m.left(); left != nil {
		t.Errorf("left: %q", left)
	}
}

func TestReleaseCommandFails(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	target := c.target(c.logs)
	c.apply(target.Plan(t.Context(), web(release("migrate"))))
	before := c.deployment()
	for how, want := range map[string]string{
		"fail":    "the release command failed with exit code 3; nothing of the new release was started\nlast log lines:\nconnecting with [secret]\none table changed",
		"noimage": "the release command failed: it could not start: pod web-release-command-",
		"nofile":  `the release command failed: it could not start: StartError: exec: "nofile": executable file not found in $PATH; token=[secret]; nothing of the new release was started`,
		"evicted": ": Evicted: the node was low on memory; nothing of the new release was started",
		"quota":   "the release command failed: the cluster makes no pod for it: FailedCreate: exceeded quota: pods=10; nothing",
		"unfit":   ": Unschedulable: 0/1 nodes are available; nothing",
	} {
		short := c.target(c.logs)
		if how == "unfit" {
			short.limit = time.Second
		}
		err := c.plan(short, web(release(how), image("b"))).Apply(t.Context(), nil)
		if !errors.Is(err, deployer.ErrReleaseCommand) || errors.Is(err, deployer.ErrUnhealthy) || !strings.Contains(fmt.Sprint(err), want) || strings.Contains(fmt.Sprint(err), marker) {
			t.Errorf("%s: %v", how, err)
		}
		if after := c.deployment(); after.ResourceVersion != before.ResourceVersion {
			t.Errorf("%s: the running release was changed", how)
		}
		if left := m.left(); left != nil {
			t.Errorf("%s: left: %q", how, left)
		}
	}
	so := m.started()
	c.apply(target.Plan(t.Context(), web(release("migrate"), image("b"))))
	if m.started() != so+1 {
		t.Error("the repeated deploy did not run the command again")
	}
}

// Whether the Secrets can be read says nothing about the migration, so nobody stops it for that.
func TestReleaseCommandOutlivesAnOutage(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	var left atomic.Int32
	target := c.target(c.logs, func(cfg *Config) {
		cfg.REST.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return tripper(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/log") {
					left.CompareAndSwap(0, 3)
				} else if strings.Contains(req.URL.Path, "/secrets/") && left.Load() > 1 {
					left.Add(-1)
					return nil, errors.New("try again")
				}
				return next.RoundTrip(req)
			})
		})
	})
	c.apply(target.Plan(t.Context(), web(release("migrate"))))
	if m.started() != 1 || left.Load() != 1 {
		t.Errorf("%d commands ran, and %d answers were lost", m.started(), 3-left.Load())
	}
}

func TestReleaseCommandStops(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	for name, limited := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"canceled": context.WithCancel,
		"timed out": func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancelCause(ctx)
			timed := expired{ctx}
			return timed, func() { cancel(context.DeadlineExceeded) }
		},
	} {
		ctx, stop := limited(t.Context())
		err := c.plan(c.target(c.logs), web(release("hang"))).Apply(ctx, func(e deployer.Event) {
			if strings.Contains(e.Message, "one table changed") {
				stop()
			}
		})
		stop()
		want := context.Canceled
		if name == "timed out" {
			want = context.DeadlineExceeded
		}
		if !errors.Is(err, want) {
			t.Errorf("%s: %v", name, err)
		}
		if left := m.left(); left != nil {
			t.Errorf("%s: left: %q", name, left)
		}
	}
	if s, err := c.target().Status(t.Context(), "web"); err != nil || s.State != deployer.Absent {
		t.Errorf("status %+v %v", s, err)
	}
	c.apply(c.target().PlanDestroy(t.Context(), "web")) // the Secret
}

// expired is a context whose time is up as soon as it is cancelled.
type expired struct{ context.Context }

// Value hides the context inside, or one made from this would end with that one's error.
func (e expired) Value(any) any { return nil }

func (e expired) Err() error {
	if e.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// A deploy that was killed leaves its Job. It is no part of the app, and it goes as soon as its command is over.
func TestReleaseCommandLeftBehind(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	target := c.target(c.logs)
	c.apply(target.Plan(t.Context(), web(release("migrate"))))
	next := web(release("hang"), image("b"))
	killed := func() {
		t.Helper()
		p := c.plan(target, next)
		var job batchv1.Job
		c.must(json.Unmarshal(p.Changes[len(p.Changes)-2].Native, &job))
		job.Spec.Suspend = new(false)
		job.Spec.Template.Spec.Containers[0].Env = nil // masked
		_, err := c.kube.BatchV1().Jobs(c.ns).Create(t.Context(), &job, metav1.CreateOptions{})
		c.must(err)
		for so := m.started(); m.started() == so; {
			time.Sleep(10 * time.Millisecond)
		}
	}
	killed()
	if s, err := target.Status(t.Context(), "web"); err != nil || s.State != deployer.Running || s.Ready != 1 || s.Wanted != 1 {
		t.Errorf("status %+v %v", s, err)
	}
	again := web(release("migrate"), image("b"))
	p := c.plan(target, again)
	if got := resources(p); got != "delete Job/web-release-command, create Job/web-release-command, update Deployment/web" || !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "still runs the release command of another deploy") }) {
		t.Errorf("plans %s, warns %q", got, p.Warnings)
	}
	if err := p.Apply(t.Context(), nil); !errors.Is(err, deployer.ErrStale) || !strings.Contains(err.Error(), "wait until it has ended") {
		t.Errorf("got %v", err)
	}
	if so := m.started(); so != 2 {
		t.Errorf("%d commands ran", so)
	}
	pods, err := c.kube.CoreV1().Pods(c.ns).List(t.Context(), metav1.ListOptions{LabelSelector: releaseLabel})
	c.must(err)
	pods.Items[0].Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	_, err = c.kube.CoreV1().Pods(c.ns).UpdateStatus(t.Context(), &pods.Items[0], metav1.UpdateOptions{})
	c.must(err)
	p = c.plan(target, web()) // no other change
	if got := resources(p); got != "delete Job/web-release-command" || len(p.Warnings) != 0 {
		t.Errorf("plans %s, warns %q", got, p.Warnings)
	}
	c.apply(target.Plan(t.Context(), again))
	if so := m.started(); so != 3 {
		t.Errorf("%d commands ran", so)
	}
	if left := m.left(); left != nil {
		t.Errorf("left: %q", left)
	}
	next = web(release("hang"), image("c"))
	killed()
	c.apply(target.PlanDestroy(t.Context(), "web"))
	if left := m.left(); left != nil {
		t.Errorf("destroying leaves %q", left)
	}
}

// Of two deploys that planned from the same state, one runs its command and the other finds out.
func TestReleaseCommandOnce(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	c.deploy(web())
	next := web(release("migrate"), image("b"))
	for when, hook := range map[string]func(func()) func(*Config){
		"before it has made its Job":    func(do func()) func(*Config) { return c.before(http.MethodPost, "/jobs", do) },
		"before it has started its Job": func(do func()) func(*Config) { return c.before(http.MethodPatch, "/jobs/web-release-command", do) },
	} {
		so := m.started()
		var first error
		slow := c.target(hook(func() { first = c.plan(c.target(c.logs), next).Apply(t.Context(), nil) }), c.logs)
		second := c.plan(slow, next).Apply(t.Context(), nil)
		// The suspended Job of the slow one goes, because nobody has started it. It then finds it gone.
		if first != nil || !errors.Is(second, deployer.ErrStale) {
			t.Errorf("%s: %v and %v", when, first, second)
		}
		if m.started() != so+1 {
			t.Errorf("%s: %d commands ran", when, m.started()-so)
		}
		if left := m.left(); left != nil {
			t.Errorf("%s: left: %q", when, left)
		}
		c.apply(c.target(c.logs).Plan(t.Context(), web(image("c"))))
	}

	// While the first one's command runs, its Job keeps the name.
	busy := c.plan(c.target(c.logs), web(release("hang"), image("d")))
	late := c.plan(c.target(c.logs), web(release("hang"), image("d")))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var second error
	_ = busy.Apply(ctx, func(e deployer.Event) {
		if strings.Contains(e.Message, "one table changed") {
			second = late.Apply(t.Context(), nil)
			stop()
		}
	})
	if !errors.Is(second, deployer.ErrStale) || !strings.Contains(second.Error(), "another deploy has started its release command") {
		t.Errorf("got %v", second)
	}
}

// Whoever loses the connection in the middle deploys again, and nothing is left of the first try.
func TestReleaseCommandCut(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	m := c.migrations()
	app := web(release("migrate"))
	cuts := 0
	for limit := int32(1); ; limit++ {
		cut := &cutter{limit: limit}
		broken := c.target(c.logs, func(cfg *Config) {
			cfg.REST.Wrap(func(rt http.RoundTripper) http.RoundTripper { return &cutTripper{cut, rt} })
		})
		if err := c.plan(broken, app).Apply(t.Context(), nil); err == nil {
			break
		} else if !strings.Contains(err.Error(), errCut.Error()) {
			t.Fatalf("cut after write %d: %v", limit, err)
		}
		cuts++
		target := c.target(c.logs)
		for try := 0; ; try++ { // until the command of the first try is over
			err := c.plan(target, app).Apply(t.Context(), nil)
			if err == nil {
				break
			}
			if !errors.Is(err, deployer.ErrStale) || try == 200 {
				t.Fatalf("after a cut after write %d: %v", limit, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if p := c.plan(target, app); !p.Empty() {
			t.Errorf("after a cut after write %d it plans %s", limit, resources(p))
		}
		if left := m.left(); left != nil {
			t.Errorf("after a cut after write %d: left: %q", limit, left)
		}
		c.apply(target.PlanDestroy(t.Context(), "web"))
	}
	if cuts < 6 {
		t.Errorf("only %d cuts were tried", cuts)
	}
}

func TestReleaseCommandNeedsRights(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	noJobs := c.target(func(cfg *Config) {
		cfg.REST = rest.CopyConfig(c.cfg)
		cfg.REST.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return tripper(func(req *http.Request) (*http.Response, error) {
				if !strings.Contains(req.URL.Path, "/jobs") {
					return next.RoundTrip(req)
				}
				body := `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"jobs.batch is forbidden"}`
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})
		})
	})
	c.apply(noJobs.Plan(t.Context(), web()))
	if _, err := noJobs.Plan(t.Context(), web(release("migrate"), image("b"))); err == nil || !strings.Contains(err.Error(), "looking for earlier release commands: jobs.batch is forbidden") {
		t.Errorf("got %v", err)
	}
	c.apply(noJobs.PlanDestroy(t.Context(), "web"))

	// A Job of somebody else with the name.
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "web-release-command"}, Spec: batchv1.JobSpec{Suspend: new(true), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "x", Image: "x"}}}}}}
	_, err := c.kube.BatchV1().Jobs(c.ns).Create(t.Context(), job, metav1.CreateOptions{})
	c.must(err)
	if _, err := c.target().Plan(t.Context(), web(release("migrate"))); !errors.Is(err, deployer.ErrNotOwned) {
		t.Errorf("got %v", err)
	}
}
