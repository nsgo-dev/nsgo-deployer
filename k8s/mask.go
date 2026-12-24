package k8s

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// mask decides which values may be printed. Everything it does not know is hidden, because a patch or another person may have put a credential anywhere.
type mask struct {
	container string // path of the app's container
	env       map[string]any
	red       *redact.Redactor
}

func newMask(container string, env map[string]any) *mask {
	return &mask{container: "spec.template.spec.containers[" + container + "]", env: env}
}

var (
	plainFields = map[string]bool{
		"apiVersion": true, "kind": true, "type": true, "immutable": true,
		"metadata.name": true, "metadata.labels." + appLabel: true, "metadata.labels." + managedByLabel: true,
		"spec.minReadySeconds": true, "spec.replicas": true,
		"spec.template.metadata.labels." + appLabel:                 true,
		"spec.template.metadata.annotations." + releaseAnnotation:   true,
		"spec.template.metadata.annotations." + containerAnnotation: true,
	}
	plainTrees      = []string{"spec.selector", "spec.ports", "spec.template.spec.imagePullSecrets"}
	plainContainer  = map[string]bool{".name": true, ".image": true, ".readinessProbe.httpGet.path": true, ".readinessProbe.httpGet.port": true}
	plainContainers = []string{".resources", ".ports"}
)

func under(path, root string) bool {
	rest, ok := strings.CutPrefix(path, root)
	return ok && (rest == "" || rest[0] == '.' || rest[0] == '[')
}

// shows takes a path in the form package diff uses.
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
	// The name of a variable and the name of the Secret it comes from are not secret. Its value is, unless App.Env declares it.
	for _, s := range []string{"].name", "].valueFrom.secretKeyRef.name", "].valueFrom.secretKeyRef.key"} {
		if strings.HasSuffix(env, s) {
			return true
		}
	}
	name, ok := strings.CutSuffix(env, "].value")
	_, declared := m.env[name]
	return ok && declared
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
			key := fmt.Sprint(i)
			if e, ok := c.(map[string]any); ok {
				if name, _ := e["name"].(string); name != "" {
					key = name
				}
			}
			out[i] = m.tree(path+"["+key+"]", c)
		}
		return out
	case string:
		if m.shows(path) {
			return m.red.String(v)
		}
	default:
		if m.shows(path) {
			return v
		}
	}
	return redact.Mask
}
