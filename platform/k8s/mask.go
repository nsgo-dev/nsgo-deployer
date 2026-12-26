package k8s

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// mask decides which values may be printed. Everything it does not know is hidden, because a patch or another person may have put a credential anywhere.
type mask struct {
	container string // path of the app's container
	// before and after hold the environment values, the health path and the arguments that come from an App, by path. The live value counts only if it is the one we sent.
	before, after map[string]string
	red           *redact.Redactor
}

func newMask(container string) *mask {
	return &mask{container: "spec.template.spec.containers[" + container + "]", before: map[string]string{}, after: map[string]string{}}
}

func (m *mask) envPath(name string) string { return m.container + ".env[" + name + "].value" }
func (m *mask) healthPath() string         { return m.container + ".readinessProbe.httpGet.path" }
func (m *mask) args() string               { return m.container + ".args[" }
func (m *mask) argPath(i int) string       { return m.args() + strconv.Itoa(i) + "]" }

// value returns v as it may be printed. known is before or after. That a value is empty is no secret.
func (m *mask) value(path, v string, known map[string]string) string {
	if v == "" || v == diff.Shown("") {
		return v
	}
	if k, ok := known[path]; ok && k == v || m.shows(path) {
		return m.red.String(v)
	}
	return redact.Mask
}

var (
	plainFields = map[string]bool{
		"apiVersion": true, "kind": true, "type": true, "immutable": true,
		"metadata.name": true, "metadata.labels." + appLabel: true, "metadata.labels." + managedByLabel: true,
		"spec.minReadySeconds": true, "spec.replicas": true,
		"metadata.labels." + releaseLabel: true, "spec.template.metadata.labels." + releaseLabel: true, "spec.template.metadata.labels." + managedByLabel: true,
		"spec.suspend": true, "spec.backoffLimit": true, "spec.template.spec.restartPolicy": true,
		"spec.template.metadata.labels." + appLabel:                      true,
		"spec.template.metadata.annotations." + releaseAnnotation:        true,
		"spec.template.metadata.annotations." + kube.ContainerAnnotation: true,
	}
	plainTrees      = []string{"spec.selector", "spec.ports", "spec.template.spec.imagePullSecrets", "spec.template.spec.readinessGates"}
	plainContainer  = map[string]bool{".name": true, ".image": true, ".readinessProbe.httpGet.port": true}
	plainContainers = []string{".resources", ".ports"}
)

func under(path, root string) bool {
	rest, ok := strings.CutPrefix(path, root)
	return ok && (rest == "" || rest[0] == '.' || rest[0] == '[')
}

// shows reports whether every value at path may be printed. The path has the form package diff uses.
func (m *mask) shows(path string) bool {
	if plainFields[path] {
		return true
	}
	for _, p := range plainTrees {
		if under(path, p) {
			return true
		}
	}
	in, ok := strings.CutPrefix(path, m.container)
	if !ok {
		return false
	}
	for _, p := range plainContainers {
		if under(in, p) {
			return true
		}
	}
	if plainContainer[in] {
		return true
	}
	env, ok := strings.CutPrefix(in, ".env[")
	if !ok {
		return false
	}
	// The name of a variable and the name of the Secret it comes from are not secret.
	return strings.HasSuffix(env, "].name") || strings.HasSuffix(env, "].valueFrom.secretKeyRef.name") || strings.HasSuffix(env, "].valueFrom.secretKeyRef.key")
}

// native renders an object with every hidden value masked.
func (m *mask) native(object map[string]any) json.RawMessage {
	b, err := json.Marshal(m.tree("", object))
	if err != nil {
		return nil // only strings, numbers, maps and lists go in
	}
	return b
}

func (m *mask) tree(path string, v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, c := range v {
			p := k
			if path != "" {
				p = path + "." + k
			}
			out[k] = m.tree(p, c)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, c := range v {
			var key string
			if e, ok := c.(map[string]any); ok {
				key, _ = e["name"].(string)
			}
			if key == "" {
				key = strconv.Itoa(i)
			}
			out[i] = m.tree(path+"["+key+"]", c)
		}
		return out
	case string:
		return m.value(path, v, m.after)
	default:
		if m.shows(path) {
			return v
		}
	}
	return redact.Mask
}
