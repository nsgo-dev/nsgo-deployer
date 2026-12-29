package fly

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"
	segjson "github.com/segmentio/encoding/json"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/superfly/fly-go"
)

// Our record of what we did lives in the Machine's metadata, inside the config, because Fly keeps that with every version. It holds names and Fly's digests, never a value.
const (
	metaApp     = "nsgo_deployer"        // the app name; marks a Machine as ours
	metaRelease = "nsgo_release"         // the release ID
	metaWrite   = "nsgo_write"           // one random ID per create or update, to find it again when the answer was lost
	metaEnv     = "nsgo_env"             // names of the env variables we set
	metaPatch   = "nsgo_patch"           // paths MachinePatch set, so they can be removed again
	metaCommand = "nsgo_command"         // present if the command is from the app, so that it can be removed again
	metaSecrets = "nsgo_secrets"         // digests of the declared secrets the Machine started with
	metaSet     = "nsgo_secrets_set"     // digests of the secrets we wrote; only these are ever deleted
	metaHealthy = "nsgo_healthy"         // releases that were healthy at least once
	metaRan     = "nsgo_ran_command"     // present if the release began with a release command
	metaOneOff  = "nsgo_release_command" // the app name; marks the Machine of a release command, which is no replica
	metaPaused  = "nsgo_paused"          // present while stopped by Replicas 0; the services whose autostart we turned off
	healthCheck = "nsgo_deployer"        // our check in config.checks, for apps without a public service
	maxHealthy  = 50                     // releases remembered in metaHealthy
)

// recordKeys change with every write and say nothing about how the Machine runs, so they are never a reason for an update.
var recordKeys = []string{metaRelease, metaWrite, metaEnv, metaPatch, metaCommand, metaSecrets, metaSet, metaHealthy, metaRan, metaOneOff, metaPaused}

func metaOf(cfg map[string]any, key string) string {
	meta, _ := cfg["metadata"].(map[string]any)
	s, _ := meta[key].(string)
	return s
}

func setMeta(cfg map[string]any, key, value string) {
	meta, _ := cfg["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		cfg["metadata"] = meta
	}
	if value == "" {
		delete(meta, key)
		return
	}
	meta[key] = value
}

// record encodes a list or map for one metadata value.
func record(v any) string {
	if reflect.ValueOf(v).Len() == 0 {
		return ""
	}
	b, _ := segjson.Marshal(v)
	return string(b)
}

func recorded[T any](cfg map[string]any, key string) (v T) {
	if s := metaOf(cfg, key); s != "" {
		_ = segjson.Unmarshal([]byte(s), &v)
	}
	return v
}

// clone copies v into a plain JSON-native map, avoiding a marshal/unmarshal round trip for JSON-native trees.
func clone(v any) (map[string]any, error) {
	if v == nil {
		return map[string]any{}, nil
	}
	if m, ok := v.(map[string]any); ok {
		if m == nil {
			return map[string]any{}, nil
		}
		if out, ok := cloneMap(m); ok {
			return out, nil
		}
	}
	b, err := segjson.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = segjson.Unmarshal(b, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out, err
}

func cloneMap(m map[string]any) (map[string]any, bool) {
	out := make(map[string]any, len(m))
	for k, v := range m {
		cv, ok := cloneValue(v)
		if !ok {
			return nil, false
		}
		out[k] = cv
	}
	return out, true
}

func cloneValue(v any) (any, bool) {
	switch v := v.(type) {
	case nil, string, bool:
		return v, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false
		}
		return v, true
	case int:
		if int64(v) >= -(1<<53) && int64(v) <= (1<<53) {
			return float64(v), true
		}
		return nil, false
	case int64:
		if v >= -(1<<53) && v <= (1<<53) {
			return float64(v), true
		}
		return nil, false
	case map[string]any:
		if v == nil {
			return nil, true
		}
		return cloneMap(v)
	case []any:
		if v == nil {
			return nil, true
		}
		out := make([]any, len(v))
		for i, c := range v {
			cv, ok := cloneValue(c)
			if !ok {
				return nil, false
			}
			out[i] = cv
		}
		return out, true
	default:
		return nil, false
	}
}

// overlayInPlace applies want over a freshly cloned live tree without cloning untouched maps.
func overlayInPlace(live, want any) any {
	switch want := want.(type) {
	case map[string]any:
		out, ok := live.(map[string]any)
		if !ok || out == nil {
			out = make(map[string]any, len(want))
		}
		for k, v := range want {
			if v == nil {
				delete(out, k)
			} else {
				out[k] = overlayInPlace(out[k], v)
			}
		}
		return out
	case []any:
		l, _ := live.([]any)
		out := make([]any, len(want))
		for i, v := range want {
			var old any
			if len(l) == len(want) {
				old = l[i]
			}
			out[i] = overlayInPlace(old, v)
		}
		return out
	}
	return want
}

// mergePatch applies an RFC 7396 JSON merge patch map onto target without mutating target or patch.
func mergePatch(target, patch any) any {
	pm, ok := patch.(map[string]any)
	if !ok {
		if cv, ok := cloneValue(patch); ok {
			return cv
		}
		return patch
	}
	var out map[string]any
	if tm, ok := target.(map[string]any); ok && tm != nil {
		out = maps.Clone(tm)
	} else {
		out = make(map[string]any, len(pm))
	}
	for k, v := range pm {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = mergePatch(out[k], v)
		}
	}
	return out
}

// render returns the Machine config for app, starting from the live config of the Machine, or nil for a new one.
func (t *Target) render(app deployer.App, live map[string]any) (map[string]any, error) {
	base, err := clone(live)
	if err != nil {
		return nil, err
	}
	for _, path := range recorded[[]string](live, metaPatch) {
		remove(base, strings.Split(path, "/"))
	}
	env := app.RuntimeEnv()
	setEnv := map[string]any{}
	for _, name := range recorded[[]string](live, metaEnv) {
		setEnv[name] = nil
	}
	// Fly does not say which one wins if a name is both, so a plain value goes when the name is declared as a secret, whoever set it.
	for name := range app.Secrets {
		setEnv[name] = nil
	}
	for k, v := range env {
		setEnv[k] = v
	}
	want := map[string]any{
		"image":    app.Image,
		"env":      setEnv,
		"guest":    t.guest(base["guest"]),
		"restart":  map[string]any{"policy": "always"},
		"services": nil,
		"checks":   map[string]any{healthCheck: nil},
		"metadata": map[string]any{metaApp: app.Name},
	}
	// The canonical forms Fly returns: false for "off", and Go's own spelling of durations.
	var check map[string]any
	if app.HealthPath != "" {
		check = map[string]any{"type": "http", "method": "GET", "path": app.HealthPath, "interval": "10s", "timeout": "5s", "grace_period": "5s"}
	}
	switch {
	case t.cfg.Public && app.Port != 0:
		service := map[string]any{
			"protocol": "tcp", "internal_port": float64(app.Port), "autostart": true, "autostop": false, "checks": nil,
			"ports": []any{
				map[string]any{"port": float64(80), "handlers": []any{"http"}, "force_https": true},
				map[string]any{"port": float64(443), "handlers": []any{"tls", "http"}},
			},
		}
		if check != nil {
			service["checks"] = []any{check}
		}
		want["services"] = []any{service}
	case check != nil:
		check["port"] = float64(app.Port)
		want["checks"] = map[string]any{healthCheck: check}
	}
	command := ""
	if len(app.Command) > 0 {
		command = "app"
		// Fly runs exec in place of both the entrypoint and cmd, so a left-over one would win over the command.
		want["init"] = map[string]any{"cmd": anySlice(app.Command), "exec": nil}
	} else if metaOf(live, metaCommand) != "" {
		want["init"] = map[string]any{"cmd": nil}
	}
	before, _ := overlayInPlace(base, want).(map[string]any)
	cfg, err := t.patch(before)
	if err != nil {
		return nil, err
	}
	for _, name := range sortedKeys(app.Secrets) {
		if _, both := object(cfg["env"])[name]; both {
			return nil, fmt.Errorf("machinePatch must not set env.%s, which is declared as a secret", name)
		}
	}
	if init := object(cfg["init"]); command != "" && (!reflect.DeepEqual(init["cmd"], object(before["init"])["cmd"]) || !empty(init["exec"])) {
		return nil, errors.New("machinePatch must not set init.cmd or init.exec together with the app's command")
	}
	setMeta(cfg, metaCommand, command)
	setMeta(cfg, metaEnv, record(sortedKeys(env)))
	setMeta(cfg, metaPatch, t.patchMeta())
	return cfg, nil
}

// guest fills in the size. Whatever Config leaves at zero stays as it is on the Machine, and starts as Fly's smallest.
func (t *Target) guest(live any) map[string]any {
	g, _ := live.(map[string]any)
	cpus, mem := number(g["cpus"]), number(g["memory_mb"])
	kind, _ := g["cpu_kind"].(string)
	if kind == "" {
		kind = "shared"
	}
	if t.cfg.CPUs > 0 {
		cpus = t.cfg.CPUs
	}
	cpus = max(cpus, 1)
	// Fly refuses less than this much memory for each CPU.
	perCPU := 256
	if kind == "performance" {
		perCPU = 2048
	}
	if t.cfg.MemoryMB > 0 {
		mem = t.cfg.MemoryMB
	} else {
		mem = max(mem, cpus*perCPU)
	}
	return map[string]any{"cpu_kind": kind, "cpus": float64(cpus), "memory_mb": float64(mem)}
}

func number(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// patch applies MachinePatch and refuses one that would make App or our ownership record untrue.
func (t *Target) patch(cfg map[string]any) (map[string]any, error) {
	if len(t.cfg.MachinePatch) == 0 {
		return cfg, nil
	}
	var out map[string]any
	if pm, ok := t.parsedMachinePatch(); ok {
		out, _ = mergePatch(cfg, pm).(map[string]any)
	} else {
		doc, err := segjson.Marshal(cfg)
		if err != nil {
			return nil, err
		}
		merged, err := jsonpatch.MergePatch(doc, t.cfg.MachinePatch)
		if err != nil {
			return nil, fmt.Errorf("MachinePatch: %w", err)
		}
		out = map[string]any{}
		if err := segjson.Unmarshal(merged, &out); err != nil {
			return nil, fmt.Errorf("MachinePatch: %w", err)
		}
	}
	if out["image"] != cfg["image"] {
		return nil, errors.New("machinePatch must not change image; set the app's image")
	}
	if out["containers"] != nil {
		return nil, errors.New("machinePatch must not set containers; they would run other images than the app's")
	}
	if metaOf(out, metaApp) != metaOf(cfg, metaApp) {
		return nil, fmt.Errorf("machinePatch must not change metadata.%s", metaApp)
	}
	for _, key := range recordKeys {
		if metaOf(out, key) != metaOf(cfg, key) {
			return nil, fmt.Errorf("machinePatch must not change metadata.%s", key)
		}
	}
	return out, nil
}

// patchWarnings says what MachinePatch took away from the generated config.
func (t *Target) patchWarnings(app deployer.App, cfg map[string]any) (out []string) {
	if app.HealthPath != "" && !slices.Contains(checkPaths(cfg), app.HealthPath) {
		out = append(out, "MachinePatch removes the health check on "+app.HealthPath+"; a release that does not answer there will count as healthy")
	}
	if t.cfg.Public && app.Port != 0 && !slices.ContainsFunc(objects(cfg["services"]), func(s map[string]any) bool { return number(s["internal_port"]) == app.Port }) {
		out = append(out, fmt.Sprintf("MachinePatch removes the public service on port %d", app.Port))
	}
	return out
}

func object(v any) map[string]any { m, _ := v.(map[string]any); return m }

func anySlice(list []string) []any {
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

func objects(v any) (out []map[string]any) {
	list, _ := v.([]any)
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// checks returns every check the config defines, on services and on the Machine.
func checks(cfg map[string]any) (out []map[string]any) {
	for _, s := range objects(cfg["services"]) {
		out = append(out, objects(s["checks"])...)
	}
	top, _ := cfg["checks"].(map[string]any)
	for _, k := range sortedKeys(top) {
		if c, ok := top[k].(map[string]any); ok {
			out = append(out, c)
		}
	}
	return out
}

func checkPaths(cfg map[string]any) (out []string) {
	for _, c := range checks(cfg) {
		p, _ := c["path"].(string)
		out = append(out, p)
	}
	return out
}

// patchPaths lists the values a merge patch sets, as slash-separated paths. Arrays are replaced whole, so they count as one value.
func patchPaths(patch json.RawMessage) (out []string) {
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			out = append(out, prefix)
			return
		}
		for _, k := range sortedKeys(m) {
			// A key with a slash cannot be recorded this way; removing it from the patch later leaves it in place.
			if !strings.Contains(k, "/") {
				walk(strings.TrimPrefix(prefix+"/"+k, "/"), m[k])
			}
		}
	}
	var v any
	if segjson.Unmarshal(patch, &v) == nil && v != nil {
		walk("", v)
	}
	return out
}

func remove(cfg map[string]any, path []string) {
	if len(path) == 1 {
		delete(cfg, path[0])
	} else if next, ok := cfg[path[0]].(map[string]any); ok {
		remove(next, path[1:])
	}
}

// pause turns off autostart, so Fly Proxy does not wake a Machine that was stopped with Replicas 0.
func pause(cfg map[string]any) {
	touched := []int{}
	for i, s := range objects(cfg["services"]) {
		if on, set := s["autostart"].(bool); on || !set {
			s["autostart"] = false
			touched = append(touched, i)
		}
	}
	b, _ := segjson.Marshal(touched)
	setMeta(cfg, metaPaused, string(b))
}

func unpause(cfg map[string]any) {
	services := objects(cfg["services"])
	for _, i := range recorded[[]int](cfg, metaPaused) {
		if i < len(services) {
			services[i]["autostart"] = true
		}
	}
	setMeta(cfg, metaPaused, "")
}

// mayStop reports whether the config lets a Machine stop by itself without that being a fault.
func mayStop(cfg map[string]any) bool {
	restart, _ := cfg["restart"].(map[string]any)
	if schedule, _ := cfg["schedule"].(string); schedule != "" || restart["policy"] != "always" {
		return true
	}
	return slices.ContainsFunc(objects(cfg["services"]), func(s map[string]any) bool {
		return s["autostop"] == true || s["autostop"] == "stop" || s["autostop"] == "suspend"
	})
}

// comparable returns cfg in the one spelling used to compare and show it: without our records, without empty values Fly may add or leave out or what it knows about a mounted volume, and with one form of each duration and autostop value. autostart is kept when false, because leaving it out means true.
// The returned tree is read-only and may share unchanged subtrees with cfg.
func comparable(cfg map[string]any) map[string]any {
	var walk func(key string, v any) (any, bool)
	walk = func(key string, v any) (any, bool) {
		switch v := v.(type) {
		case map[string]any:
			if key == "env" || key == "metadata" {
				return v, false
			}
			var out map[string]any
			for k, c := range v {
				nc, changed := walk(k, c)
				drop := empty(nc) && !(k == "autostart" && nc == false)
				if drop || changed {
					if out == nil {
						out = maps.Clone(v)
					}
					if drop {
						delete(out, k)
					} else {
						out[k] = nc
					}
				}
			}
			if out != nil {
				return out, true
			}
			return v, false
		case []any:
			var out []any
			for i, c := range v {
				nc, changed := walk("", c)
				if key == "mounts" {
					if m, ok := nc.(map[string]any); ok && m["volume"] != nil {
						_, hasName := m["name"]
						_, hasEnc := m["encrypted"]
						_, hasSize := m["size_gb"]
						if hasName || hasEnc || hasSize {
							if !changed {
								m = maps.Clone(m)
							}
							delete(m, "name")
							delete(m, "encrypted")
							delete(m, "size_gb")
							nc, changed = m, true
						}
					}
				}
				if changed {
					if out == nil {
						out = slices.Clone(v)
					}
					out[i] = nc
				}
			}
			if out != nil {
				return out, true
			}
			return v, false
		case string:
			switch key {
			case "autostop":
				switch v {
				case "off":
					return false, true
				case "stop":
					return true, true
				case "suspend":
					return "suspend", false
				default:
					return nil, true
				}
			case "interval", "timeout", "grace_period":
				if d, err := fly.ParseDuration(v); err == nil {
					if ds := d.String(); ds != v {
						return ds, true
					}
				}
			}
		}
		return v, false
	}
	res, rootCloned := walk("", cfg)
	out, _ := res.(map[string]any)
	if meta, ok := out["metadata"].(map[string]any); ok {
		hasRec := false
		for _, rk := range recordKeys {
			if _, ok := meta[rk]; ok {
				hasRec = true
				break
			}
		}
		if hasRec {
			if !rootCloned {
				out = maps.Clone(out)
			}
			clean := maps.Clone(meta)
			for _, rk := range recordKeys {
				delete(clean, rk)
			}
			out["metadata"] = clean
		}
	}
	return out
}

func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case bool:
		return !v
	case float64:
		return v == 0
	case int:
		return v == 0
	case int64:
		return v == 0
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return reflect.ValueOf(v).IsZero()
}

func trimIndexedPrefix(s, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return "", false
	}
	idx, after, ok := strings.Cut(rest, "]")
	if !ok || len(idx) == 0 || strings.TrimLeft(idx, "0123456789") != "" {
		return "", false
	}
	return after, true
}

func isCheckField(s string) bool {
	switch s {
	case "type", "method", "path", "port", "interval", "timeout", "grace_period":
		return true
	}
	return false
}

// isOwnSetting matches the paths this package writes itself from App and Config. They are never secret. A header or an env variable someone else added is.
func isOwnSetting(path string) bool {
	switch path {
	case "image", "state", "region", "name",
		"guest.cpu_kind", "guest.cpus", "guest.memory_mb",
		"restart.policy", "metadata." + metaApp:
		return true
	}
	if rest, ok := trimIndexedPrefix(path, "init.cmd["); ok {
		return rest == ""
	}
	if rest, ok := strings.CutPrefix(path, "checks."+healthCheck+"."); ok {
		return isCheckField(rest)
	}
	rest, ok := trimIndexedPrefix(path, "services[")
	if !ok || !strings.HasPrefix(rest, ".") {
		return false
	}
	rest = rest[1:]
	switch rest {
	case "protocol", "internal_port", "autostart", "autostop":
		return true
	}
	if sub, ok := trimIndexedPrefix(rest, "ports["); ok && strings.HasPrefix(sub, ".") {
		sub = sub[1:]
		if sub == "port" || sub == "force_https" {
			return true
		}
		if tail, ok := trimIndexedPrefix(sub, "handlers["); ok {
			return tail == ""
		}
		return false
	}
	if sub, ok := trimIndexedPrefix(rest, "checks["); ok && strings.HasPrefix(sub, ".") {
		return isCheckField(sub[1:])
	}
	return false
}

// visible returns which paths of a config may be shown. env holds the names whose values came from App.Env, patched the paths MachinePatch set, and command says that init.cmd came from App.Command: one that somebody else set may hold a password.
func visible(env, patched []string, command bool) func(path string) bool {
	var normPatched []string
	if len(patched) > 0 {
		normPatched = make([]string, len(patched))
		for i, p := range patched {
			normPatched[i] = strings.ReplaceAll(p, "/", ".")
		}
	}
	var envSet map[string]struct{}
	if len(env) > 0 {
		envSet = make(map[string]struct{}, len(env))
		for _, name := range env {
			envSet[name] = struct{}{}
		}
	}
	return func(path string) bool {
		if !command && strings.HasPrefix(path, commandPath) {
			return false
		}
		for _, p := range normPatched {
			if rest, ok := strings.CutPrefix(path, p); ok && (rest == "" || rest[0] == '.' || rest[0] == '[') {
				return false
			}
		}
		if name, isEnv := strings.CutPrefix(path, "env."); isEnv {
			_, ok := envSet[name]
			return ok
		}
		return isOwnSetting(path)
	}
}

// commandPath is how the path of each argument of the command starts.
const commandPath = "init.cmd["

// compare returns the fields that differ between two configs.
func compare(before, after map[string]any, show func(string) bool) ([]deployer.FieldChange, error) {
	return diff.Fields(comparable(before), comparable(after), show)
}

// masked returns the object as it is sent to Fly, with every value that may be secret hidden and our own records left out.
func masked(cfg map[string]any, show func(string) bool) json.RawMessage {
	var buf [128]byte
	var walk func(path []byte, v any) (any, bool)
	walk = func(path []byte, v any) (any, bool) {
		switch v := v.(type) {
		case map[string]any:
			var out map[string]any
			prev := len(path)
			for k, c := range v {
				if prev > 0 {
					path = append(path, '.')
				}
				path = append(path, k...)
				nc, changed := walk(path, c)
				path = path[:prev]
				if changed {
					if out == nil {
						out = maps.Clone(v)
					}
					out[k] = nc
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
				path = append(path, '[')
				path = strconv.AppendInt(path, int64(i), 10)
				path = append(path, ']')
				nc, changed := walk(path, c)
				path = path[:prev]
				if changed {
					if out == nil {
						out = slices.Clone(v)
					}
					out[i] = nc
				}
			}
			if out != nil {
				return out, true
			}
			return v, false
		}
		if show(string(path)) {
			return v, false
		}
		return redact.Mask, true
	}
	wrapped := struct {
		Config any `json:"config"`
	}{}
	wrapped.Config, _ = walk(buf[:0], comparable(cfg))
	b, _ := segjson.Marshal(wrapped)
	return b
}

// patchSecrets returns the patch's string values that could be secret, for the redactor. Words from Fly's own vocabulary stay readable in Fly's messages.
func patchSecrets(patch json.RawMessage) (out []string) {
	words := []string{"cpu_kind", "policy", "autostop", "type", "protocol", "schedule", "persist_rootfs", "method", "interval", "timeout", "grace_period"}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, c := range v {
				walk(k, c)
			}
		case []any:
			for _, c := range v {
				walk(key, c)
			}
		case string:
			if !slices.Contains(words, key) {
				out = append(out, v)
			}
		}
	}
	var v any
	if segjson.Unmarshal(patch, &v) == nil {
		walk("", v)
	}
	return out
}
