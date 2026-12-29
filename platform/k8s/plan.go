package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	segjson "github.com/segmentio/encoding/json"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// live is what the cluster holds for one app.
type live struct {
	deployment *unstructured.Unstructured // nil if absent
	service    *unstructured.Unstructured // nil if absent
	secrets    []corev1.Secret            // only ours

	container string           // the app's container in the Deployment
	env       []corev1.EnvVar  // of that container
	envFrom   []string         // Secrets and ConfigMaps it takes whole
	ports     []map[string]any // of that container
	record    map[string]any   // the pod template as this library last sent it, plus what it needs to know about the App; nil if unknown
	current   *corev1.Secret   // the Secret in use, nil if there is none
}

// read refuses objects that are not ours to change. A Service we neither need nor own is not looked at.
func (t *Target) read(ctx context.Context, app string, needService, adopt bool) (*live, error) {
	l := &live{container: app}
	var err error
	if l.deployment, err = t.get(ctx, deployments, app); err != nil {
		return nil, err
	}
	if l.service, err = t.get(ctx, services, app); err != nil {
		return nil, err
	}
	if err := refuse(l.deployment, app, adopt); err != nil {
		return nil, err
	}
	if l.service != nil && (needService || isOurs(l.service, app)) {
		if err := refuse(l.service, app, adopt); err != nil {
			return nil, err
		}
	}
	if l.secrets, err = t.ownSecrets(ctx, app); err != nil {
		return nil, err
	}
	for _, u := range []*unstructured.Unstructured{l.deployment, l.service} {
		if u != nil && u.GetDeletionTimestamp() != nil {
			return nil, fmt.Errorf("%s/%s is still being deleted: %w", u.GetKind(), app, deployer.ErrStale)
		}
	}
	if l.deployment == nil {
		// A first deploy that stopped after writing the Secret has nothing pointing at it yet.
		for i := range l.secrets {
			if s := &l.secrets[i]; l.current == nil || l.current.CreationTimestamp.Before(&s.CreationTimestamp) {
				l.current = s
			}
		}
		return l, nil
	}
	var d appsv1.Deployment
	if err := decode(l.deployment, &d); err != nil {
		return nil, err
	}
	i, err := kube.MainContainer(d.Spec.Template, app)
	if err == nil && d.Spec.Selector != nil && len(d.Spec.Selector.MatchExpressions) > 0 {
		err = errors.New("it selects its pods with matchExpressions, which a Service cannot do")
	}
	if err != nil && !isOurs(l.deployment, app) {
		err = fmt.Errorf("%w: %w", err, deployer.ErrNotOwned)
	}
	if err != nil {
		return nil, fmt.Errorf("Deployment/%s: %w", app, err)
	}
	c := d.Spec.Template.Spec.Containers[i]
	l.container, l.env = c.Name, c.Env
	for _, f := range c.EnvFrom {
		if f.SecretRef != nil {
			l.envFrom = append(l.envFrom, "Secret/"+f.SecretRef.Name)
		}
		if f.ConfigMapRef != nil {
			l.envFrom = append(l.envFrom, "ConfigMap/"+f.ConfigMapRef.Name)
		}
	}
	l.ports = elements(containerOf(podTemplate(l.deployment.Object), c.Name)["ports"])
	if isOurs(l.deployment, app) {
		l.record = parseRecord(&d)
	}
	l.current = inUse(d.Spec.Template.Spec, l.secrets)
	return l, nil
}

// inUse returns the one of our Secrets that the pods refer to, or nil.
func inUse(p corev1.PodSpec, own []corev1.Secret) *corev1.Secret {
	for _, name := range kube.SecretNames(p) {
		if i := slices.IndexFunc(own, func(s corev1.Secret) bool { return s.Name == name }); i >= 0 {
			return &own[i]
		}
	}
	return nil
}

func (l *live) currentData() map[string][]byte {
	if l.current == nil {
		return nil
	}
	return l.current.Data
}

// foreignEnv reports whether the container has a variable that someone else added.
func (l *live) foreignEnv(name string) bool {
	return slices.ContainsFunc(l.env, func(e corev1.EnvVar) bool { return e.Name == name }) && named(containerOf(l.record, l.container)["env"], name) == nil
}

func secretRef(e corev1.EnvVar) *corev1.SecretKeySelector {
	if e.ValueFrom == nil {
		return nil
	}
	return e.ValueFrom.SecretKeyRef
}

// escape writes the value of a plain variable, or an argument of the command, so that the container gets it unchanged: Kubernetes replaces $(NAME) and turns $$ into $. It leaves the value of a secret alone. Before 1.36 it also breaks the letter after a $ if that is not ASCII. A single $ before anything else means itself and stays, so an app that has one does not change.
func escape(v string) string {
	idx := strings.IndexByte(v, '$')
	if idx < 0 {
		return v
	}
	var b strings.Builder
	last := 0
	for i := idx; i < len(v); {
		j := i + 1
		for j < len(v) && v[j] == '$' {
			j++
		}
		run := j - i
		if run >= 2 || (j < len(v) && (v[j] == '(' || v[j] >= utf8.RuneSelf)) {
			if b.Cap() == 0 {
				b.Grow(len(v) + run)
			}
			b.WriteString(v[last:i])
			for range 2 * run {
				b.WriteByte('$')
			}
			last = j
		}
		if j >= len(v) {
			break
		}
		next := strings.IndexByte(v[j:], '$')
		if next < 0 {
			break
		}
		i = j + next
	}
	if last == 0 {
		return v
	}
	b.WriteString(v[last:])
	return b.String()
}

// literal returns what the container gets for the value of a plain variable or an argument. ok is false if that depends on other variables.
func literal(v string) (out string, ok bool) {
	if strings.IndexByte(v, '$') < 0 {
		return v, true
	}
	ok = true
	var b strings.Builder
	b.Grow(len(v))
	for i := 0; i < len(v); i++ {
		b.WriteByte(v[i])
		if rest := v[i:]; strings.HasPrefix(rest, "$$") {
			i++
		} else if strings.HasPrefix(rest, "$(") && strings.Contains(rest, ")") {
			ok = false
		}
	}
	return b.String(), ok
}

// plainEnv returns the variables in a record that came from an App, not from a patch.
func plainEnv(record map[string]any, container string) map[string]string {
	names, _ := record["env"].([]any)
	out := make(map[string]string, len(names))
	for _, n := range names {
		if name, ok := n.(string); ok {
			out[name] = ""
		}
	}
	if len(out) == 0 {
		return out
	}
	envList, _ := containerOf(record, container)["env"].([]any)
	// Walk in reverse so the first entry with a given name wins, matching namedMap.
	for i := len(envList) - 1; i >= 0; i-- {
		if m, ok := envList[i].(map[string]any); ok {
			if name, ok := m["name"].(string); ok {
				if _, want := out[name]; want {
					val, _ := m["value"].(string)
					out[name] = val
				}
			}
		}
	}
	return out
}

// plainArgs returns the arguments in a record if they came from an App and not from a patch.
func plainArgs(record map[string]any, container string) []string {
	if record["command"] != true {
		return nil
	}
	var out []string
	args, _ := containerOf(record, container)["args"].([]any)
	for _, a := range args {
		arg, _ := a.(string)
		out = append(out, arg)
	}
	return out
}

// mixed lists the variables that someone else changed to a kind that cannot be merged with the one we want.
func (l *live) mixed(w *want) []string {
	var out []string
	wantedRaw := containerOf(podTemplate(w.deployment), l.container)["env"]
	wantedList, _ := wantedRaw.([]any)
	var wanted map[string]map[string]any
	var sent map[string]map[string]any
	sentBuilt := false
	for i, e := range l.env {
		var m map[string]any
		if wanted == nil {
			if i < len(wantedList) {
				if cand, ok := wantedList[i].(map[string]any); ok && cand["name"] == e.Name {
					m = cand
				}
			}
			if m == nil {
				wanted = namedMap(wantedRaw)
				m = wanted[e.Name]
			}
		} else {
			m = wanted[e.Name]
		}
		_, plain := m["value"]
		if m == nil || plain == (e.ValueFrom == nil) && (plain || secretRef(e) != nil) {
			continue
		}
		if !sentBuilt {
			sent = namedMap(containerOf(l.record, l.container)["env"])
			sentBuilt = true
		}
		// What we sent ourselves, apply replaces without help.
		before := sent[e.Name]
		if v, ok := before["value"]; ok && e.ValueFrom == nil && v == e.Value {
			continue
		}
		if ref := secretRef(e); ref != nil && reflect.DeepEqual(before["valueFrom"], map[string]any{"secretKeyRef": map[string]any{"name": ref.Name, "key": ref.Key}}) {
			continue
		}
		out = append(out, e.Name)
	}
	return out
}

func parseRecord(o metav1.Object) map[string]any {
	var record map[string]any
	if utiljson.Unmarshal([]byte(o.GetAnnotations()[templateAnnotation]), &record) != nil {
		return nil
	}
	return record
}

// Helpers for the untyped documents. Missing parts read as nil.

func podTemplate(deployment map[string]any) map[string]any {
	tpl, _, _ := unstructured.NestedFieldNoCopy(deployment, "spec", "template")
	m, _ := tpl.(map[string]any)
	return m
}

func containerOf(template map[string]any, name string) map[string]any {
	c, _, _ := unstructured.NestedFieldNoCopy(template, "spec", "containers")
	return named(c, name)
}

func elements(v any) []map[string]any {
	l, _ := v.([]any)
	out := make([]map[string]any, 0, len(l))
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func named(v any, name string) map[string]any {
	l, _ := v.([]any)
	for _, e := range l {
		if m, ok := e.(map[string]any); ok && m["name"] == name {
			return m
		}
	}
	return nil
}

func namedMap(v any) map[string]map[string]any {
	l, _ := v.([]any)
	if len(l) == 0 {
		return nil
	}
	out := make(map[string]map[string]any, len(l))
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			if name, ok := m["name"].(string); ok {
				if _, dup := out[name]; !dup {
					out[name] = m
				}
			}
		}
	}
	return out
}

func portEntry(ports []map[string]any, key string, port int) map[string]any {
	for _, p := range ports {
		if proto := p["protocol"]; p[key] == int64(port) && (proto == nil || proto == "TCP") {
			return p
		}
	}
	return nil
}

// want is the complete state a plan aims for.
type want struct {
	app         string
	deployment  map[string]any
	service     map[string]any // nil: none
	secret      string         // name of the Secret to use, "" for none
	secretData  map[string][]byte
	env         map[string]string // the plain variables that come from an App, escaped
	args        []string          // the command that comes from an App, escaped
	releaseArgs []string          // the release command, escaped
	healthPath  string
	replicas    *int // nil: leave alone
	port        int
	warnings    []string
}

// Plan implements deployer.Target.
func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	var given []string
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			given = append(given, v)
		}
	}
	p, err := t.plan(ctx, app, given)
	return p, redact.New(append(given, t.private...)...).Error(err)
}

func (t *Target) plan(ctx context.Context, app deployer.App, given []string) (*deployer.Plan, error) {
	l, err := t.read(ctx, app.Name, app.Port != 0, t.cfg.Adopt)
	if errors.Is(err, deployer.ErrAdoptable) {
		// Nobody is told to adopt what cannot be.
		if _, other := t.read(ctx, app.Name, app.Port != 0, true); other != nil {
			err = other
		}
	}
	if err != nil {
		return nil, err
	}
	w := &want{app: app.Name, replicas: app.Replicas, env: app.RuntimeEnv(), healthPath: app.HealthPath}
	for name, v := range w.env {
		w.env[name] = escape(v)
	}
	for _, arg := range app.Command {
		w.args = append(w.args, escape(arg))
	}
	for _, arg := range app.ReleaseCommand {
		w.releaseArgs = append(w.releaseArgs, escape(arg))
	}

	var missing []string
	w.secretData = map[string][]byte{}
	for _, name := range slices.Sorted(maps.Keys(app.Secrets)) {
		if v, ok := app.Secrets[name].Reveal(); ok {
			w.secretData[name] = []byte(v)
		} else if v, ok := l.currentData()[name]; ok {
			w.secretData[name] = v
		} else if i := slices.IndexFunc(l.env, func(e corev1.EnvVar) bool { return e.Name == name && e.Value != "" }); i >= 0 {
			// So far a plain variable: keep the value, but as a secret from now on.
			v, ok := literal(l.env[i].Value)
			if !ok {
				return nil, fmt.Errorf("no value was given for %s, and the one in the cluster refers to other variables, which a secret cannot do", name)
			}
			w.secretData[name] = []byte(v)
		} else if !l.foreignEnv(name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no value was given for %s, and the cluster has none to keep", strings.Join(missing, ", "))
	}
	w.secret = l.secretFor(app.Name, w.secretData)

	var env []any
	for _, name := range slices.Sorted(maps.Keys(w.env)) {
		env = append(env, map[string]any{"name": name, "value": w.env[name]})
	}
	env = append(env, secretEnv(w.secret, w.secretData)...)

	if err := t.build(w, l, t.template(app, l, env, w.args), app.Port, t.cfg.DeploymentPatch); err != nil {
		return nil, err
	}
	c := containerOf(podTemplate(w.deployment), l.container)
	if app.HealthPath != "" && c["readinessProbe"] == nil {
		w.warnings = append(w.warnings, "deploymentPatch removes the health check, so a release counts as healthy as soon as its container starts")
	}
	if app.Port != 0 && portEntry(elements(c["ports"]), "containerPort", app.Port) == nil {
		w.warnings = append(w.warnings, fmt.Sprintf("deploymentPatch removes port %d, so the Service has nothing to send traffic to", app.Port))
	}
	if !strings.Contains(app.Image, "@") {
		w.warnings = append(w.warnings, fmt.Sprintf("image %s is a tag, which can move; pin it by digest so that every release and rollback runs what you tested", app.Image))
	}
	if t.cfg.PullSecret != "" {
		// Not being allowed to look is no reason to refuse: the kubelet reads it, not us.
		if s, err := t.get(ctx, secrets, t.cfg.PullSecret); err == nil && s == nil {
			w.warnings = append(w.warnings, fmt.Sprintf("pull secret %s does not exist in namespace %s", t.cfg.PullSecret, t.namespace))
		}
	}
	return t.finish(ctx, l, w, given)
}

// PlanRollback implements deployer.Target. It re-applies the pod template of an earlier release with the secrets of today, as a new release.
func (t *Target) PlanRollback(ctx context.Context, app, release string) (*deployer.Plan, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	l, err := t.read(ctx, app, false, false)
	if err != nil {
		return nil, t.redactor(nil).Error(err)
	}
	red := t.redactor(l.secrets)
	if l.deployment == nil {
		return nil, fmt.Errorf("%s is not deployed: %w", app, deployer.ErrNoRelease)
	}
	history, err := t.history(ctx, l.deployment, l.currentData())
	if err != nil {
		return nil, red.Error(err)
	}
	i := slices.IndexFunc(history, func(e entry) bool { return e.ID == release })
	if i < 0 {
		return nil, fmt.Errorf("release %s: %w", release, deployer.ErrNoRelease)
	}
	if why := history[i].NoRollback; why != "" {
		return nil, fmt.Errorf("release %s: %s: %w", release, why, deployer.ErrNoRelease)
	}

	w := &want{app: app, secretData: l.currentData()}
	if slices.ContainsFunc(history[:i], func(e entry) bool { return e.record["releaseCommand"] == true }) {
		w.warnings = append(w.warnings, oneoff.Stays)
	}
	if l.current != nil {
		w.secret = l.current.Name
	}
	template := history[i].record
	container, _, _ := unstructured.NestedString(template, "metadata", "annotations", kube.ContainerAnnotation)
	c := containerOf(template, container)
	// Today's secrets replace the old references. They also win over a plain variable of the same name, because its old value may be the reason it became a secret.
	var env []any
	for _, e := range elements(c["env"]) {
		name, _ := e["name"].(string)
		ref, _, _ := unstructured.NestedString(e, "valueFrom", "secretKeyRef", "name")
		if _, secret := w.secretData[name]; secret || strings.HasPrefix(ref, secretPrefix(app)) {
			continue
		}
		env = append(env, e)
	}
	port, _ := template["port"].(int64)
	w.healthPath, _ = template["healthPath"].(string)
	w.env, w.args = plainEnv(template, container), plainArgs(template, container)
	maps.DeleteFunc(w.env, func(name, _ string) bool { _, secret := w.secretData[name]; return secret })
	for _, k := range []string{"port", "healthPath", "env", "command", "releaseCommand"} {
		delete(template, k)
	}
	c["env"] = append(env, secretEnv(w.secret, w.secretData)...)
	if port != 0 {
		// Whether the Service is needed was not known when it was read.
		if err := refuse(l.service, app, false); err != nil {
			return nil, err
		}
	}
	patch, err := withoutTemplate(t.cfg.DeploymentPatch)
	if err != nil {
		return nil, err
	}
	if err := t.build(w, l, template, int(port), patch); err != nil {
		return nil, red.Error(err)
	}
	return t.finish(ctx, l, w, nil)
}

// secretFor names the Secret that holds data: an existing one if its content is the same, so an unchanged app plans no change and an interrupted deploy is picked up again.
func (l *live) secretFor(app string, data map[string][]byte) string {
	if len(data) == 0 {
		return ""
	}
	if reflect.DeepEqual(l.currentData(), data) {
		return l.current.Name
	}
	for _, s := range l.secrets {
		if reflect.DeepEqual(s.Data, data) {
			return s.Name
		}
	}
	return secretPrefix(app) + rand.String(10)
}

func secretEnv(secret string, data map[string][]byte) []any {
	var env []any
	for _, name := range slices.Sorted(maps.Keys(data)) {
		env = append(env, map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secret, "key": name}}})
	}
	return env
}

// template returns the pod template for app, with only the fields we want to own.
func (t *Target) template(app deployer.App, l *live, env []any, args []string) map[string]any {
	c := map[string]any{"name": l.container, "image": app.Image}
	if len(env) > 0 {
		c["env"] = env
	}
	if len(args) > 0 {
		// The field named command would replace the image's ENTRYPOINT.
		list := make([]any, len(args))
		for i, arg := range args {
			list[i] = arg
		}
		c["args"] = list
	}
	if app.Port != 0 {
		c["ports"] = []any{map[string]any{"name": portName(portEntry(l.ports, "containerPort", app.Port), app.Port, l.othersPorts()), "containerPort": int64(app.Port), "protocol": "TCP"}}
	}
	if app.HealthPath != "" {
		c["readinessProbe"] = map[string]any{"httpGet": map[string]any{"path": app.HealthPath, "port": int64(app.Port)}}
	}
	requests := map[string]any{}
	if t.cfg.CPU != "" {
		requests["cpu"] = t.cfg.CPU
	}
	if t.cfg.Memory != "" {
		requests["memory"] = t.cfg.Memory
	}
	if len(requests) > 0 {
		c["resources"] = map[string]any{"requests": requests}
	}
	if t.cfg.Memory != "" {
		// Without a limit, one leaking app takes memory from everything else on the node. CPU needs none: it is shared by request.
		c["resources"].(map[string]any)["limits"] = map[string]any{"memory": t.cfg.Memory}
	}
	spec := map[string]any{"containers": []any{c}}
	if t.cfg.PullSecret != "" {
		spec["imagePullSecrets"] = []any{map[string]any{"name": t.cfg.PullSecret}}
	}
	labels := map[string]any{appLabel: app.Name}
	for k, v := range selector(l, app.Name) {
		labels[k] = v
	}
	return map[string]any{
		"metadata": map[string]any{"labels": labels, "annotations": map[string]any{kube.ContainerAnnotation: l.container}},
		"spec":     spec,
	}
}

// portName keeps the name of a live port, because other objects may refer to it. A port without one gets a name that is not in taken.
func portName(live map[string]any, port int, taken map[string]bool) string {
	if name, _ := live["name"].(string); name != "" {
		return name
	}
	name := "http"
	for i := port; taken[name]; i++ {
		name = fmt.Sprintf("http-%d", i)
	}
	return name
}

// othersPorts returns the names of the container ports that someone else set. They stay when the app moves to another port. Those of sidecars count too, because a Service looks for a name in the whole pod.
func (l *live) othersPorts() map[string]bool {
	names := map[string]bool{}
	containers, _, _ := unstructured.NestedFieldNoCopy(podTemplate(objectOf(l.deployment)), "spec", "containers")
	for _, c := range elements(containers) {
		for _, p := range elements(c["ports"]) {
			name, _ := p["name"].(string)
			key := listKey(map[string]any{"containerPort": p["containerPort"], "protocol": p["protocol"]})
			if _, others := owners(l.deployment, "f:spec", "f:template", "f:spec", "f:containers", listKey(map[string]any{"name": c["name"]}), "f:ports", key); others {
				names[name] = true
			}
		}
	}
	return names
}

// servicePorts returns the app's port and what has to be said about those that someone else added to an adopted Service. They stay, and Kubernetes wants a name for each as soon as there are two.
func (l *live) servicePorts(port int, target any) []any {
	var all []map[string]any
	if l.service != nil {
		p, _, _ := unstructured.NestedFieldNoCopy(l.service.Object, "spec", "ports")
		all = elements(p)
	}
	path := func(p map[string]any) []string {
		return []string{"f:spec", "f:ports", listKey(map[string]any{"port": p["port"], "protocol": p["protocol"]})}
	}
	app := portEntry(all, "port", port)
	staying := slices.DeleteFunc(slices.Clone(all), func(p map[string]any) bool {
		if app != nil && p["port"] == app["port"] && p["protocol"] == app["protocol"] {
			return true
		}
		_, others := owners(l.service, path(p)...)
		return !others
	})
	taken := map[string]bool{}
	for _, p := range staying {
		name, _ := p["name"].(string)
		taken[name] = true
	}
	// By name, so that each pod gets traffic on its own port while a new port number rolls out. An adopted Service that already sends to the number keeps doing so, because the pods it has now may not name their port.
	if app["targetPort"] == int64(port) {
		target = int64(port)
	}
	name := portName(app, port, taken)
	taken[name] = true
	out := []any{map[string]any{"name": name, "port": int64(port), "protocol": "TCP", "targetPort": target}}
	for _, p := range staying {
		if _, others := owners(l.service, append(path(p), "f:name")...); others {
			continue
		}
		number, _ := p["port"].(int64)
		name := portName(p, int(number), taken)
		taken[name] = true
		out = append(out, map[string]any{"name": name, "port": number, "protocol": p["protocol"]})
	}
	return out
}

// selector returns the labels that pick the app's pods. A Deployment's selector can never change, so an adopted one keeps its own.
func selector(l *live, app string) map[string]any {
	if l.deployment != nil {
		if m, _, _ := unstructured.NestedMap(l.deployment.Object, "spec", "selector", "matchLabels"); len(m) > 0 {
			return m
		}
	}
	return map[string]any{appLabel: app}
}

func document(k kind, name string, spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": k.gvr.GroupVersion().String(),
		"kind":       k.name,
		"metadata": map[string]any{
			"name":   name,
			"labels": map[string]any{appLabel: name, managedByLabel: fieldManager},
		},
		"spec": spec,
	}
}

// build fills in the Deployment and Service documents and applies the caller's patch.
func (t *Target) build(w *want, l *live, template map[string]any, port int, patch []byte) error {
	spec := map[string]any{"selector": map[string]any{"matchLabels": selector(l, w.app)}, "template": template}
	if w.replicas != nil {
		spec["replicas"] = int64(*w.replicas)
	}
	if containerOf(template, l.container)["readinessProbe"] == nil {
		// Without a health check a container is ready the moment it starts, even if it crashes a second later.
		spec["minReadySeconds"] = int64(10)
	}
	w.port = port
	w.deployment = document(deployments, w.app, spec)
	if len(patch) > 0 {
		patched, err := applyPatch(w.deployment, patch, l.container)
		if err != nil {
			return err
		}
		w.deployment = patched
	}
	if port == 0 {
		return nil
	}
	// The name comes from the finished template, because a patch or an old release may call the port something else.
	target := portEntry(elements(containerOf(podTemplate(w.deployment), l.container)["ports"]), "containerPort", port)["name"]
	if target == nil {
		target = int64(port)
	}
	w.service = document(services, w.app, map[string]any{
		"selector": selector(l, w.app),
		"ports":    l.servicePorts(port, target),
	})
	return nil
}

// applyPatch applies the caller's strategic merge patch and refuses one that would make App, Status or the ownership check untrue.
func applyPatch(doc map[string]any, patch []byte, container string) (map[string]any, error) {
	before, err := segjson.Marshal(doc)
	if err != nil {
		return nil, err
	}
	after, err := strategicpatch.StrategicMergePatch(before, patch, appsv1.Deployment{})
	if err != nil {
		return nil, fmt.Errorf("deploymentPatch: %w", err)
	}
	var out map[string]any
	if err := utiljson.Unmarshal(after, &out); err != nil {
		return nil, err
	}
	check := func(path string, a, b any) error {
		if !reflect.DeepEqual(a, b) {
			return fmt.Errorf("deploymentPatch must not change %s; it is set from the app", path)
		}
		return nil
	}
	at := func(m map[string]any, path ...string) any {
		v, _, _ := unstructured.NestedFieldNoCopy(m, path...)
		return v
	}
	var errs []error
	for _, p := range [][]string{
		{"apiVersion"}, {"kind"}, {"metadata", "name"}, {"metadata", "namespace"},
		{"metadata", "labels", appLabel}, {"metadata", "labels", managedByLabel},
		{"spec", "replicas"}, {"spec", "selector"},
		{"spec", "template", "metadata", "annotations", kube.ContainerAnnotation},
	} {
		errs = append(errs, check(strings.Join(p, "."), at(doc, p...), at(out, p...)))
	}
	labels, _ := at(doc, "spec", "template", "metadata", "labels").(map[string]any)
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		errs = append(errs, check("spec.template.metadata.labels."+k, labels[k], at(out, "spec", "template", "metadata", "labels", k)))
	}
	path := "spec.template.spec.containers[" + container + "]"
	a, b := containerOf(podTemplate(doc), container), containerOf(podTemplate(out), container)
	errs = append(errs, check(path+".image", a["image"], b["image"]))
	if a["args"] != nil {
		errs = append(errs, check(path+".args", a["args"], b["args"]))
	}
	bEnv := namedMap(b["env"])
	for _, e := range elements(a["env"]) {
		name := e["name"].(string)
		errs = append(errs, check(path+".env["+name+"]", e, bEnv[name]))
	}
	return out, errors.Join(errs...)
}

// withoutTemplate leaves only the parts of the patch that are not about pods. A rollback takes those from the old release.
func withoutTemplate(patch []byte) ([]byte, error) {
	if len(patch) == 0 {
		return nil, nil
	}
	var m map[string]any
	if err := utiljson.Unmarshal(patch, &m); err != nil {
		return nil, err
	}
	unstructured.RemoveNestedField(m, "spec", "template")
	return segjson.Marshal(m)
}

// object is one step of a plan.
type object struct {
	kind   kind
	name   string
	live   *unstructured.Unstructured // nil: create it
	want   map[string]any             // nil: delete it
	change deployer.Change
	// keepReplicas is set when the caller left the count alone.
	keepReplicas bool
	// takeOver names variables of container that someone else set in another way, such as a plain value where we want a secret. Apply merges the two, which Kubernetes refuses, so their ownership has to move to us first.
	takeOver  []string
	container string
}

// finish compares the wanted state with the live one and returns the plan. given holds the secret values passed in by the caller.
func (t *Target) finish(ctx context.Context, l *live, w *want, given []string) (*deployer.Plan, error) {
	shown := newMask(l.container)
	for name, v := range w.env {
		shown.after[shown.envPath(name)] = v
	}
	shown.after[shown.healthPath()] = w.healthPath
	sentBefore := plainEnv(l.record, l.container)
	more := slices.Clone(given)
	for _, e := range l.env {
		_, declared := w.env[e.Name]
		if v, ok := sentBefore[e.Name]; ok && v == e.Value && declared {
			shown.before[shown.envPath(e.Name)] = v
		} else {
			more = append(more, e.Value)
		}
	}
	shown.before[shown.healthPath()], _ = l.record["healthPath"].(string)
	for i, arg := range w.args {
		shown.after[shown.argPath(i)] = arg
	}
	for i, arg := range plainArgs(l.record, l.container) {
		shown.before[shown.argPath(i)] = arg
	}
	var before, next appsv1.Deployment
	if l.deployment != nil {
		if err := decode(l.deployment, &before); err != nil {
			return nil, err
		}
	}
	if err := decode(&unstructured.Unstructured{Object: w.deployment}, &next); err != nil {
		return nil, t.redactor(l.secrets, more...).Error(fmt.Errorf("Deployment/%s: %w", w.app, err))
	}
	for _, c := range next.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if _, ok := w.env[e.Name]; !ok || c.Name != l.container {
				more = append(more, e.Value) // from a patch, maybe that of an earlier release
			}
		}
	}
	known, err := t.secretsOf(ctx, l.secrets, before.Spec.Template.Spec, next.Spec.Template.Spec)
	if err != nil {
		return nil, t.redactor(l.secrets, more...).Error(err)
	}
	hide := slices.Concat(more, values(known))
	shown.red = t.redactor(nil, hide...)

	// A rollback needs to know the app's port, because a patch may have added others to the container. The names say which variables are from the app and which from a patch, and command says it of the arguments.
	sent := maps.Clone(podTemplate(w.deployment))
	if len(w.args) > 0 {
		sent["command"] = true // left out otherwise, so that the record of an app without one stays the same
	}
	sent["port"], sent["healthPath"], sent["env"] = w.port, w.healthPath, slices.Sorted(maps.Keys(w.env))
	set := func(value string, path ...string) error {
		return unstructured.SetNestedField(w.deployment, value, path...)
	}
	// ran says whether the release ran a release command, which a later rollback warns about.
	setRecord := func(ran bool) error {
		if delete(sent, "releaseCommand"); ran {
			sent["releaseCommand"] = true
		}
		record, err := segjson.Marshal(sent)
		if err != nil {
			return err
		}
		return set(string(record), "metadata", "annotations", templateAnnotation)
	}
	if err := setRecord(l.record["releaseCommand"] == true); err != nil {
		return nil, err
	}
	release, _, _ := unstructured.NestedString(objectOf(l.deployment), "spec", "template", "metadata", "annotations", releaseAnnotation)
	fresh := release == ""
	starts := fresh // whether there will be new pods
	if fresh {
		release = newRelease()
	}
	setRelease := func() error { return set(release, "spec", "template", "metadata", "annotations", releaseAnnotation) }
	if err := setRelease(); err != nil {
		return nil, err
	}

	// Order matters: until the Deployment is written, the running version is untouched.
	var objects []*object
	if w.secret != "" && !slices.ContainsFunc(l.secrets, func(s corev1.Secret) bool { return s.Name == w.secret }) {
		objects = append(objects, &object{kind: secrets, name: w.secret, want: secretDocument(w)})
	}
	var service *object
	if w.service != nil {
		service = &object{kind: services, name: w.app, live: l.service, want: w.service}
		objects = append(objects, service)
	}
	deployment := &object{kind: deployments, name: w.app, live: l.deployment, want: w.deployment, keepReplicas: w.replicas == nil, container: l.container, takeOver: l.mixed(w)}
	objects = append(objects, deployment)

	var changed []*object
	var after *unstructured.Unstructured
	for _, o := range objects {
		preview, err := t.preview(ctx, o)
		if err != nil {
			return nil, shown.red.Error(fmt.Errorf("the cluster refused %s/%s: %w", o.kind.name, o.name, err))
		}
		if o == deployment {
			after = preview
		}
		fields, err := t.fields(o, l, preview, shown)
		if err != nil {
			return nil, err
		}
		if o == deployment && !fresh && slices.ContainsFunc(fields, func(f deployer.FieldChange) bool { return strings.HasPrefix(f.Path, "spec.template.") }) {
			release, starts = newRelease(), true
			if err := errors.Join(setRelease(), unstructured.SetNestedField(preview.Object, release, "spec", "template", "metadata", "annotations", releaseAnnotation)); err != nil {
				return nil, err
			}
			if fields, err = t.fields(o, l, preview, shown); err != nil {
				return nil, err
			}
		}
		if len(fields) == 0 {
			continue
		}
		action := deployer.Create
		if o.live != nil {
			action = deployer.Update
			if fields, err = t.drift(ctx, o, fields); err != nil {
				return nil, shown.red.Error(err)
			}
		}
		// The repeated reference in every variable says nothing the Secret's own change does not.
		fields = slices.DeleteFunc(fields, func(f deployer.FieldChange) bool {
			return !f.Drift && f.Old != "" && f.New != "" && strings.HasSuffix(f.Path, ".valueFrom.secretKeyRef.name")
		})
		o.change = deployer.Change{Action: action, Resource: o.kind.name + "/" + o.name, Fields: fields, Native: shown.native(o.want)}
		changed = append(changed, o)
	}
	if w.service == nil && l.service != nil && isOurs(l.service, w.app) {
		changed = append(changed, deletion(services, l.service))
	}
	for _, s := range l.secrets {
		if s.Name != w.secret {
			changed = append(changed, deletion(secrets, &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": s.Name, "uid": string(s.UID)}}}))
		}
	}
	if starts {
		if err := setRecord(len(w.releaseArgs) > 0); err != nil {
			return nil, err
		}
	}
	earlier, err := t.releaseJobs(ctx, w.app, starts && len(w.releaseArgs) > 0)
	if err != nil {
		return nil, shown.red.Error(err)
	}
	for _, o := range earlier {
		busy, err := t.underWay(ctx, o.live)
		if err != nil {
			return nil, shown.red.Error(err)
		}
		if busy {
			w.warnings = append(w.warnings, fmt.Sprintf("%s/%s still runs the release command of another deploy, or of one that was interrupted; this plan can be applied when it has ended", jobs.name, o.name))
		}
	}
	if starts && len(w.releaseArgs) > 0 {
		step, err := t.releaseStep(ctx, w, l.container, shown, earlier)
		if err != nil {
			return nil, err
		}
		// Right after the Secret, which it reads.
		at := 0
		if changed[0].kind == secrets {
			at = 1
		}
		changed = slices.Insert(changed, at, step)
		if containerOf(podTemplate(w.deployment), l.container)["command"] != nil {
			w.warnings = append(w.warnings, "deploymentPatch sets the command of the container, and Kubernetes runs that one with the release command as its arguments")
		}
	}
	changed = append(earlier, changed...)

	w.warnings = append(w.warnings, l.warnings(w, after)...)
	run := &rollout{t: t, app: w.app, objects: changed, guard: []*object{deployment}, release: release, secret: w, hide: hide, red: shown.red}
	if service != nil {
		run.guard = append(run.guard, service)
	} else if l.service != nil && isOurs(l.service, w.app) {
		run.guard = append(run.guard, deletion(services, l.service))
	}
	return deployer.NewPlan(changes(changed), w.warnings, run.apply), nil
}

// warnings reports what will be taken over and what stays although nobody declared it. after is the Deployment as it will be.
func (l *live) warnings(w *want, after *unstructured.Unstructured) []string {
	var out []string
	if l.deployment != nil && !isOurs(l.deployment, w.app) {
		out = append(out, fmt.Sprintf("Deployment/%s was not created by this library and will be taken over", w.app))
	}
	if w.service != nil && l.service != nil && !isOurs(l.service, w.app) {
		out = append(out, fmt.Sprintf("Service/%s was not created by this library and will be taken over", w.app))
		// The Service is written before the Deployment, which is fine only if the pods it has now are the Deployment's.
		selects, _, _ := unstructured.NestedStringMap(l.service.Object, "spec", "selector")
		labels, _, _ := unstructured.NestedStringMap(podTemplate(objectOf(l.deployment)), "metadata", "labels")
		for k, v := range selects {
			if labels[k] != v {
				out = append(out, fmt.Sprintf("Service/%s sends traffic to other pods than those of Deployment/%s; it leaves them at once, and answers again when pods of Deployment/%s are ready", w.app, w.app, w.app))
				break
			}
		}
	}
	declared := namedMap(containerOf(podTemplate(w.deployment), l.container)["env"])
	var foreign []string
	for _, e := range elements(containerOf(podTemplate(after.Object), l.container)["env"]) {
		if name, _ := e["name"].(string); declared[name] == nil {
			foreign = append(foreign, name)
		}
	}
	if len(foreign) > 0 {
		out = append(out, "left alone, because someone else set them on the Deployment: "+strings.Join(foreign, ", "))
	}
	if len(l.envFrom) > 0 {
		out = append(out, "left alone: the container also takes all variables from "+strings.Join(l.envFrom, ", "))
	}
	return out
}

func secretDocument(w *want) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":   w.secret,
			"labels": map[string]any{appLabel: w.app, managedByLabel: fieldManager},
		},
		"type":      string(corev1.SecretTypeOpaque),
		"immutable": true,
		"data":      encode(w.secretData),
	}
}

func deletion(k kind, u *unstructured.Unstructured) *object {
	return &object{kind: k, name: u.GetName(), live: u, keepReplicas: true, change: deployer.Change{Action: deployer.Delete, Resource: k.name + "/" + u.GetName()}}
}

func changes(objects []*object) []deployer.Change {
	out := make([]deployer.Change, len(objects))
	for i, o := range objects {
		out[i] = o.change
	}
	return out
}

func objectOf(u *unstructured.Unstructured) map[string]any {
	if u == nil {
		return nil
	}
	return u.Object
}

// newRelease returns a random ID that sorts by time. Nothing about the release can be derived from it.
func newRelease() string {
	return time.Now().UTC().Format("20060102-150405") + "-" + rand.String(6)
}

// fields compares an object with its preview. A new object is compared with what we send, because listing every default would hide the settings that matter.
func (t *Target) fields(o *object, l *live, preview *unstructured.Unstructured, shown *mask) ([]deployer.FieldChange, error) {
	var before, after any = nil, o.want
	switch {
	case o.kind == secrets:
		// Every deploy has a new Secret, so compare it with the one it replaces.
		before, after = map[string]any{"data": encode(l.currentData())}, map[string]any{"data": o.want["data"]}
		if l.current == nil {
			before = nil
		}
	case o.live != nil:
		before, after = visible(o.live.Object), visible(preview.Object)
	default:
		after = visible(o.want)
	}
	// Old and new are masked one by one below, because the live value may be someone else's where ours is not.
	all, err := diff.Fields(before, after, func(string) bool { return true })
	if err != nil {
		return nil, err
	}
	// The name of a new or removed list element is in its path already, unless it is all there is to show.
	// diff.Fields emits all fields of a named element contiguously, so checking neighbors suffices in O(1).
	hasSibling := func(i int, element string) bool {
		match := func(path string) bool {
			return len(path) > len(element)+2 && path[len(element)] == ']' && path[len(element)+1] == '.' && strings.HasPrefix(path, element)
		}
		return i > 0 && match(all[i-1].Path) || i+1 < len(all) && match(all[i+1].Path)
	}
	out := make([]deployer.FieldChange, 0, len(all))
	for i, f := range all {
		if element, isName := strings.CutSuffix(f.Path, "].name"); isName && hasSibling(i, element) {
			continue
		}
		name, isValue := strings.CutSuffix(f.Path, "].value")
		if isValue && !hasSibling(i, name) {
			// The API server leaves out an empty value. Nothing else about the variable changes, so it is there before and after.
			f.Old, f.New = diff.Shown(f.Old), diff.Shown(f.New)
		}
		f.Old, f.New = shown.value(f.Path, f.Old, shown.before), shown.value(f.Path, f.New, shown.after)
		if isValue || strings.HasPrefix(f.Path, shown.args()) {
			// As declared, not as Kubernetes wants it written.
			f.Old, _ = literal(f.Old)
			f.New, _ = literal(f.New)
		}
		out = append(out, f)
	}
	return out, nil
}

// visible drops the parts of an object that the cluster keeps for itself, and our own record, which repeats the template.
// Only the top-level map, metadata, and metadata.annotations are shallow-copied; spec is left untouched (read-only).
func visible(object map[string]any) map[string]any {
	if object == nil {
		return nil
	}
	out := make(map[string]any, len(object))
	for k, v := range object {
		if k == "status" {
			continue
		}
		out[k] = v
	}
	meta, ok := out["metadata"].(map[string]any)
	if !ok {
		return out
	}
	m := make(map[string]any, len(meta))
	for k, v := range meta {
		switch k {
		case "managedFields", "resourceVersion", "uid", "generation", "creationTimestamp", "namespace":
			continue
		case "annotations":
			if ann, ok := v.(map[string]any); ok {
				filtered := make(map[string]any, len(ann))
				for ak, av := range ann {
					if ak == templateAnnotation || strings.HasPrefix(ak, "deployment.kubernetes.io/") {
						continue
					}
					filtered[ak] = av
				}
				m["annotations"] = filtered
			}
			continue
		}
		m[k] = v
	}
	out["metadata"] = m
	return out
}

// preview asks the API server what the object would look like. Nothing is saved.
func (t *Target) preview(ctx context.Context, o *object) (*unstructured.Unstructured, error) {
	doc := &unstructured.Unstructured{Object: o.want}
	if o.live == nil {
		return t.of(o.kind).Create(ctx, doc, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: fieldManager})
	}
	if !unconverted(o.live) {
		out, err := t.of(o.kind).Apply(ctx, o.name, o.withoutTaken(), metav1.ApplyOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: fieldManager, Force: true})
		if err != nil || len(o.takeOver) == 0 {
			return out, err
		}
		c, wanted := containerOf(podTemplate(out.Object), o.container), containerOf(podTemplate(o.want), o.container)["env"]
		env := dropNamed(c["env"], o.takeOver)
		for _, name := range o.takeOver {
			env = append(env, named(wanted, name))
		}
		c["env"] = env
		return out, nil
	}
	// The object was created and never converted to apply ownership, because that deploy was interrupted. Apply does the conversion first, which a dry run cannot. Replacing the object shows the same result.
	doc = onto(o, o.live, false)
	if o.keepReplicas {
		if n, ok, _ := unstructured.NestedInt64(o.live.Object, "spec", "replicas"); ok {
			if err := unstructured.SetNestedField(doc.Object, n, "spec", "replicas"); err != nil {
				return nil, err
			}
		}
	}
	return t.of(o.kind).Update(ctx, doc, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: fieldManager})
}

// withoutTaken is the document for a dry run. The variables to take over are left out, since a dry run cannot move their ownership first.
func (o *object) withoutTaken() *unstructured.Unstructured {
	doc := onto(o, o.live, false)
	if len(o.takeOver) > 0 {
		c := containerOf(podTemplate(doc.Object), o.container)
		c["env"] = dropNamed(c["env"], o.takeOver)
	}
	return doc
}

func dropNamed(list any, names []string) []any {
	var out []any
	for _, m := range elements(list) {
		if name, _ := m["name"].(string); !slices.Contains(names, name) {
			out = append(out, m)
		}
	}
	return out
}

// drift marks the fields whose live value someone else wrote. A dry run without force lists them.
func (t *Target) drift(ctx context.Context, o *object, fields []deployer.FieldChange) ([]deployer.FieldChange, error) {
	for i, f := range fields {
		for _, name := range o.takeOver {
			if strings.Contains(f.Path, ".containers["+o.container+"].env["+name+"].") {
				fields[i].Drift = true
			}
		}
	}
	_, err := t.of(o.kind).Apply(ctx, o.name, o.withoutTaken(), metav1.ApplyOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: fieldManager})
	var status apierrors.APIStatus
	if !errors.As(err, &status) || !apierrors.IsConflict(err) {
		return fields, err
	}
	details := status.Status().Details
	if details == nil {
		return fields, nil
	}
	for _, c := range details.Causes {
		// Before the conversion, our own Create counts as another manager.
		if c.Type != metav1.CauseTypeFieldManagerConflict || strings.Contains(c.Message, fmt.Sprintf("%q", fieldManager)) {
			continue
		}
		path := diffPath(c.Field)
		for i, f := range fields {
			if rest, ok := strings.CutPrefix(f.Path, path); ok && (rest == "" || rest[0] == '.' || rest[0] == '[') {
				fields[i].Drift = true
			}
		}
	}
	return fields, nil
}

// diffPath turns an apply path such as .spec.containers[name="web"].image into the form package diff uses. An element with another key ends the path there.
func diffPath(field string) string {
	path := strings.TrimPrefix(field, ".")
	var out strings.Builder
	for {
		before, after, found := strings.Cut(path, "[")
		out.WriteString(before)
		if !found {
			return out.String()
		}
		name, rest, ok := strings.Cut(after, `"]`)
		name, isName := strings.CutPrefix(name, `name="`)
		if !ok || !isName {
			return out.String()
		}
		out.WriteString("[" + name + "]")
		path = rest
	}
}

// PlanDestroy implements deployer.Target. It never touches the namespace or anything without our label.
func (t *Target) PlanDestroy(ctx context.Context, app string) (*deployer.Plan, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	var objects, guard []*object
	var foreign []*unstructured.Unstructured
	var pod corev1.PodSpec
	// The Deployment goes first: every deploy changes it, so if one gets in between, nothing has been deleted yet.
	for _, k := range []kind{deployments, services} {
		u, err := t.get(ctx, k, app)
		if err != nil {
			return nil, t.redactor(nil).Error(err)
		}
		switch {
		case u == nil:
			guard = append(guard, &object{kind: k, name: app})
		case !isOurs(u, app):
			foreign = append(foreign, u)
		default:
			if err := refuse(u, app, false); err != nil {
				return nil, err
			}
			objects = append(objects, deletion(k, u))
			guard = append(guard, objects[len(objects)-1])
			if k == deployments {
				var d appsv1.Deployment
				if err := decode(u, &d); err != nil {
					return nil, err
				}
				pod = d.Spec.Template.Spec
			}
		}
	}
	own, err := t.ownSecrets(ctx, app)
	if err != nil {
		return nil, t.redactor(nil).Error(err)
	}
	for _, s := range own {
		objects = append(objects, deletion(secrets, &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": s.Name, "uid": string(s.UID)}}}))
	}
	var warnings []string
	for _, u := range foreign {
		// Adopting takes something over in order to run it. It is no permission to delete it.
		if len(objects) == 0 || u.GetKind() == deployments.name {
			return nil, refuse(u, app, false)
		}
		warnings = append(warnings, fmt.Sprintf("%s/%s stays, because this library did not create it", u.GetKind(), app))
	}
	known, err := t.secretsOf(ctx, own, pod)
	if err != nil {
		return nil, t.redactor(own).Error(err)
	}
	commands, err := t.releaseJobs(ctx, app, false)
	if err != nil {
		return nil, t.redactor(known).Error(err)
	}
	objects = append(objects, commands...)
	run := &rollout{t: t, app: app, objects: objects, guard: guard, destroy: true, red: t.redactor(known)}
	return deployer.NewPlan(changes(objects), warnings, run.apply), nil
}
