package dockerhost

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/diff"
)

const composeLabel = "com.docker.compose."

// adoptable refuses a container this library cannot replace, whatever the caller allows, before one that only needs Adopt.
func (t *Target) adoptable(c *container.InspectResponse, name string) error {
	if len(c.Mounts) > 0 {
		return fmt.Errorf("%w: container %s cannot be adopted: it has a volume or directory at %s, and containers of this library keep no data", deployer.ErrNotOwned, name, c.Mounts[0].Destination)
	}
	if !t.cfg.Adopt {
		return fmt.Errorf("%w: container %s", deployer.ErrAdoptable, name)
	}
	return nil
}

// adopt says what replacing the container of someone else means, and finds the settings that go with it.
func (b *builder) adopt(ctx context.Context) (err error) {
	c := b.l.foreign
	b.warn("container %s was not created by this library: a new container replaces it, and files written inside it are deleted with it", b.l.app)
	if project := c.Config.Labels[composeLabel+"project"]; project != "" {
		b.warn("container %s belongs to the Docker Compose project %s; docker compose up makes it again, so take it out of the Compose file", b.l.app, project)
	}
	b.lost, err = b.h.losses(ctx, *c, len(b.l.current()) == 0)
	return err
}

// freeText matches the settings whose values are written by hand or come from a program, so they may hold a password. The rest are names, numbers and switches.
var freeText = regexp.MustCompile(`^(Config\.(Cmd|Entrypoint|Shell|Healthcheck\.Test)|HostConfig\.(LogConfig\.Config|Annotations|SecurityOpt|StorageOpt|Sysctls))\b`)

// losses lists what a container was started with and the one that replaces it will not have, by the names docker inspect uses. What Docker or the image sets by itself is left out, and so are the settings a release has too: the plan compares those. envKept says that the variables move to the new container.
func (h *host) losses(ctx context.Context, c container.InspectResponse, envKept bool) ([]deployer.FieldChange, error) {
	img, err := h.docker.ImageInspect(ctx, c.Image)
	if err != nil {
		return nil, fmt.Errorf("image of container %s: %w", strings.TrimPrefix(c.Name, "/"), err)
	}
	conf, host, image := settings(c.Config), settings(c.HostConfig), settings(img.Config)

	for _, k := range []string{"Image", "Env", "ExposedPorts", "Volumes", "AttachStdin", "AttachStdout", "AttachStderr"} {
		delete(conf, k)
	}
	mode := c.HostConfig.NetworkMode
	if name, _ := conf["Hostname"].(string); strings.HasPrefix(c.ID, name) || mode.IsHost() {
		delete(conf, "Hostname")
	}
	labels := map[string]string{}
	for k, v := range c.Config.Labels {
		if img.Config == nil || img.Config.Labels[k] != v {
			labels[k] = v
		}
	}
	maps.DeleteFunc(labels, func(k, _ string) bool { return strings.HasPrefix(k, composeLabel) })
	delete(conf, "Labels")
	maps.DeleteFunc(conf, func(k string, v any) bool { return reflect.DeepEqual(v, image[k]) })
	if len(labels) > 0 {
		conf["Labels"] = strings.Join(slices.Sorted(maps.Keys(labels)), ", ")
	}
	if !envKept {
		env, err := h.environment(ctx, c, nil)
		if err != nil {
			return nil, err
		}
		if len(env) > 0 {
			conf["Env"] = strings.Join(slices.Sorted(maps.Keys(env)), ", ")
		}
	}

	var networks []string
	if c.NetworkSettings != nil {
		networks = slices.Sorted(maps.Keys(c.NetworkSettings.Networks))
		networks = slices.DeleteFunc(networks, func(n string) bool { return slices.Contains([]string{"bridge", "host", "none", networkName}, n) })
	}
	defaults := map[string][]any{
		"NetworkMode": {"default", "bridge", networkName},
		"IpcMode":     {"private", "shareable"},
		"Runtime":     {"runc"},
		"ShmSize":     {float64(64 << 20)},
		"MemorySwap":  {float64(2 * c.HostConfig.Memory)},
	}
	for _, n := range networks {
		defaults["NetworkMode"] = append(defaults["NetworkMode"], n)
	}
	for k, values := range defaults {
		if slices.Contains(values, host[k]) {
			delete(host, k)
		}
	}
	for _, k := range []string{"Memory", "NanoCpus", "ConsoleSize", "MaskedPaths", "ReadonlyPaths", "CgroupnsMode", "ContainerIDFile"} {
		delete(host, k)
	}
	if slices.Contains([]container.RestartPolicyMode{container.RestartPolicyDisabled, policyRunning}, c.HostConfig.RestartPolicy.Name) {
		delete(host, "RestartPolicy")
	}
	if log := c.HostConfig.LogConfig; log.Type == logConfig().Type && len(log.Config) == 0 || reflect.DeepEqual(log, logConfig()) {
		delete(host, "LogConfig")
	}

	doc := map[string]any{"Config": conf, "HostConfig": host}
	if len(networks) > 0 {
		doc["Networks"] = strings.Join(networks, ", ")
	}
	maps.DeleteFunc(doc, func(_ string, v any) bool { return reflect.ValueOf(v).Len() == 0 })
	if len(doc) == 0 {
		return nil, nil
	}
	return diff.Fields(doc, nil, func(path string) bool { return !freeText.MatchString(path) })
}

// settings returns v as Docker writes it, without what is empty and with each list of words as one.
func settings(v any) map[string]any {
	raw, _ := json.Marshal(v) // plain data, cannot fail
	var doc any
	_ = json.Unmarshal(raw, &doc)
	out, _ := filled(doc).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

// filled returns nil for a value that is empty.
func filled(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, c := range v {
			if c = filled(c); c != nil {
				out[k] = c
			}
		}
		if len(out) > 0 {
			return out
		}
		return nil
	case []any:
		var out []any
		var words []string
		for _, c := range v {
			if s, ok := c.(string); ok {
				words = append(words, s)
			}
			if c = filled(c); c != nil {
				out = append(out, c)
			}
		}
		if len(words) > 0 {
			return strings.Join(words, " ")
		}
		if len(out) > 0 {
			return out
		}
		return nil
	}
	if v == nil || reflect.ValueOf(v).IsZero() {
		return nil
	}
	return v
}
