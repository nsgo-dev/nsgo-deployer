package k8s

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	segjson "github.com/segmentio/encoding/json"

	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// mask decides which values may be printed. Everything it does not know is hidden, because a patch or another person may have put a credential anywhere.
type mask struct {
	container      string // path of the app's container
	containerBytes []byte
	// before and after hold the environment values, the health path and the arguments that come from an App, by path. The live value counts only if it is the one we sent.
	before, after map[string]string
	red           *redact.Redactor
}

func newMask(container string) *mask {
	c := "spec.template.spec.containers[" + container + "]"
	return &mask{container: c, containerBytes: []byte(c), before: map[string]string{}, after: map[string]string{}}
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
	plainTreesBytes = [][]byte{
		[]byte("spec.selector"),
		[]byte("spec.ports"),
		[]byte("spec.template.spec.imagePullSecrets"),
		[]byte("spec.template.spec.readinessGates"),
	}
	plainContainer       = map[string]bool{".name": true, ".image": true, ".readinessProbe.httpGet.port": true}
	plainContainers      = []string{".resources", ".ports"}
	plainContainersBytes = [][]byte{[]byte(".resources"), []byte(".ports")}
	envPrefixBytes       = []byte(".env[")
	envSuffixName        = []byte("].name")
	envSuffixSecretName  = []byte("].valueFrom.secretKeyRef.name")
	envSuffixSecretKey   = []byte("].valueFrom.secretKeyRef.key")
	maskPathBufPool      = sync.Pool{New: func() any { b := make([]byte, 0, 128); return &b }}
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

func underBytes(path, root []byte) bool {
	rest, ok := bytes.CutPrefix(path, root)
	return ok && (len(rest) == 0 || rest[0] == '.' || rest[0] == '[')
}

func (m *mask) showsBytes(path []byte) bool {
	if plainFields[string(path)] {
		return true
	}
	for _, p := range plainTreesBytes {
		if underBytes(path, p) {
			return true
		}
	}
	in, ok := bytes.CutPrefix(path, m.containerBytes)
	if !ok {
		return false
	}
	for _, p := range plainContainersBytes {
		if underBytes(in, p) {
			return true
		}
	}
	if plainContainer[string(in)] {
		return true
	}
	env, ok := bytes.CutPrefix(in, envPrefixBytes)
	if !ok {
		return false
	}
	return bytes.HasSuffix(env, envSuffixName) || bytes.HasSuffix(env, envSuffixSecretName) || bytes.HasSuffix(env, envSuffixSecretKey)
}

func (m *mask) valueBytes(path []byte, v string, known map[string]string) string {
	if v == "" || v == diff.Shown("") {
		return v
	}
	if k, ok := known[string(path)]; ok && k == v || m.showsBytes(path) {
		return m.red.String(v)
	}
	return redact.Mask
}

// native renders an object with every hidden value masked.
func (m *mask) native(object map[string]any) json.RawMessage {
	bp := maskPathBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	tree, _ := m.tree(buf, object)
	*bp = buf
	maskPathBufPool.Put(bp)
	b, err := segjson.Marshal(tree)
	if err != nil {
		return nil // only strings, numbers, maps and lists go in
	}
	return b
}

func (m *mask) tree(path []byte, v any) (any, bool) {
	switch v := v.(type) {
	case map[string]any:
		var out map[string]any
		prev := len(path)
		for k, c := range v {
			if prev > 0 {
				path = append(path, '.')
			}
			path = append(path, k...)
			nv, changed := m.tree(path, c)
			path = path[:prev]
			if changed {
				if out == nil {
					out = maps.Clone(v)
				}
				out[k] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return v, false
	case []any:
		var out []any
		prev := len(path)
		for i, c := range v {
			var key string
			if e, ok := c.(map[string]any); ok {
				key, _ = e["name"].(string)
			}
			path = append(path, '[')
			if key != "" {
				path = append(path, key...)
			} else {
				path = strconv.AppendInt(path, int64(i), 10)
			}
			path = append(path, ']')
			nv, changed := m.tree(path, c)
			path = path[:prev]
			if changed {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return v, false
	case string:
		mv := m.valueBytes(path, v, m.after)
		return mv, mv != v
	default:
		if m.showsBytes(path) {
			return v, false
		}
	}
	return redact.Mask, true
}
