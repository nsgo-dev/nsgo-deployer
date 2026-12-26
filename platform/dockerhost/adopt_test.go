package dockerhost

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// stranger puts a running container called app on the server that somebody made with docker run. inspect is laid over what Docker reports for one without any options.
func (f *fakeServer) stranger(t *testing.T, inspect string) {
	t.Helper()
	id := strings.Repeat("c", 64)
	c := &container.InspectResponse{
		ID: id, Name: "/app", Image: imageID("z"), State: &container.State{Status: container.StateRunning, Running: true, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)},
		Config: &container.Config{Image: "theirs:1", Hostname: id[:12], WorkingDir: "/srv", Cmd: []string{"serve"}, Env: []string{"PATH=/bin", "TOKEN=their-token"}, Labels: map[string]string{"from": "image"}, AttachStdout: true},
		HostConfig: &container.HostConfig{
			NetworkMode: "bridge", IpcMode: container.IPCModePrivate, CgroupnsMode: container.CgroupnsModePrivate, ShmSize: 64 << 20, Runtime: "runc",
			LogConfig: container.LogConfig{Type: "json-file", Config: map[string]string{}}, RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
			MaskedPaths: []string{"/proc/kcore"}, ReadonlyPaths: []string{"/proc/sys"},
		},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"bridge": {}}},
	}
	if err := json.Unmarshal([]byte(inspect), c); err != nil {
		t.Fatal(err)
	}
	f.change(func() {
		f.config = map[string]any{"WorkingDir": "/srv", "Cmd": []string{"serve"}, "Env": []string{"PATH=/bin"}, "Labels": map[string]string{"from": "image"}}
		f.images["theirs:1"] = imageID("z")
		f.containers = append(f.containers, c)
	})
}

func adopting(t *testing.T, target *Target) *Target {
	t.Helper()
	cfg := target.cfg
	cfg.Adopt = true
	out, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	out.settle = target.settle
	return out
}

// TestAdoptNamesWhatGoes checks that the plan lists every setting of a foreign container that the new one will not have, and hides the values that may be secret.
func TestAdoptNamesWhatGoes(t *testing.T) {
	for name, test := range map[string]struct {
		inspect  string
		want     map[string]string
		warnings []string
	}{
		"docker run without options": {`{}`, map[string]string{}, nil},
		"everything": {`{
			"Config": {"User": "1000", "Hostname": "shop", "Cmd": ["serve", "--key", "their-key"], "Entrypoint": ["/run.sh", "their-key"], "Tty": true, "StopSignal": "SIGQUIT", "WorkingDir": "/other",
				"Healthcheck": {"Test": ["CMD", "curl", "their-key"], "Interval": 5000000000}, "Labels": {"from": "image", "traefik.http.routers.shop.rule": "their-key"}},
			"HostConfig": {"NetworkMode": "shop_default", "PortBindings": {"8080/tcp": [{"HostIp": "", "HostPort": "9000"}]}, "RestartPolicy": {"Name": "on-failure", "MaximumRetryCount": 3}, "Privileged": true, "CapAdd": ["NET_ADMIN", "SYS_TIME"],
				"ShmSize": 134217728, "PidsLimit": 100, "Runtime": "nvidia", "Tmpfs": {"/run": "size=1m"}, "ExtraHosts": ["db:10.0.0.2"], "SecurityOpt": ["seccomp={}"], "Memory": 536870912, "MemorySwap": -1,
				"LogConfig": {"Type": "splunk", "Config": {"splunk-token": "their-key"}}},
			"NetworkSettings": {"Networks": {"shop_default": {}, "metrics": {}}}
		}`, map[string]string{
			"Config.User": "1000", "Config.Hostname": "shop", "Config.Cmd": redact.Mask, "Config.Entrypoint": redact.Mask, "Config.Tty": "true", "Config.StopSignal": "SIGQUIT", "Config.WorkingDir": "/other",
			"Config.Healthcheck.Test": redact.Mask, "Config.Healthcheck.Interval": "5000000000", "Config.Labels": "traefik.http.routers.shop.rule",
			"HostConfig.PortBindings.8080/tcp[0].HostPort": "9000", "HostConfig.RestartPolicy.Name": "on-failure", "HostConfig.RestartPolicy.MaximumRetryCount": "3", "HostConfig.Privileged": "true", "HostConfig.CapAdd": "NET_ADMIN SYS_TIME",
			"HostConfig.ShmSize": "134217728", "HostConfig.PidsLimit": "100", "HostConfig.Runtime": "nvidia", "HostConfig.Tmpfs./run": "size=1m", "HostConfig.ExtraHosts": "db:10.0.0.2", "HostConfig.SecurityOpt": redact.Mask, "HostConfig.MemorySwap": "-1",
			"HostConfig.LogConfig.Type": "splunk", "HostConfig.LogConfig.Config.splunk-token": redact.Mask, "Networks": "metrics, shop_default",
		}, nil},
		"host network":   {`{"Config": {"Hostname": "server"}, "HostConfig": {"NetworkMode": "host"}, "NetworkSettings": {"Networks": {"host": {}}}}`, map[string]string{"HostConfig.NetworkMode": "host"}, nil},
		"docker compose": {`{"Config": {"Labels": {"from": "image", "com.docker.compose.project": "shop", "com.docker.compose.service": "app"}}}`, map[string]string{}, []string{"belongs to the Docker Compose project shop"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, target := newFake(t)
			f.push("a")
			f.stranger(t, test.inspect)
			if _, err := target.Plan(t.Context(), worker("a", 1)); !errors.Is(err, deployer.ErrAdoptable) {
				t.Errorf("got %v, want ErrAdoptable", err)
			}
			p := planned(t, adopting(t, target), worker("a", 1))
			last := p.Changes[len(p.Changes)-1]
			if last.Action != deployer.Delete || last.Resource != "Container/app" {
				t.Fatalf("the last change is %+v", last)
			}
			got := map[string]string{}
			for _, f := range last.Fields {
				if got[f.Path] = f.Old; f.New != "" {
					t.Errorf("%+v has a new value", f)
				}
			}
			for path, old := range test.want {
				if got[path] != old {
					t.Errorf("%s was %q, but the plan says %q", path, old, got[path])
				}
				delete(got, path)
			}
			if len(got) > 0 {
				t.Errorf("the plan also lists %v", got)
			}
			all, _ := json.Marshal(p.Changes)
			if s := string(all) + strings.Join(p.Warnings, "\n"); strings.Contains(s, "their-") {
				t.Errorf("a value of someone else is shown: %s", s)
			}
			if f := p.Changes[0].Fields; !strings.Contains(string(all), `"theirs:1"`) {
				t.Errorf("the old image is not named: %+v", f)
			}
			for _, want := range append(test.warnings, "files written inside it are deleted", "TOKEN is set on the container but was never declared; it is kept") {
				if !strings.Contains(strings.Join(p.Warnings, "\n"), want) {
					t.Errorf("no warning has %q: %q", want, p.Warnings)
				}
			}
			if err := p.Apply(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			// It is ours now, also without Adopt.
			if p := planned(t, target, worker("a", 1)); !p.Empty() {
				t.Errorf("planned %+v", p.Changes)
			}
		})
	}
}

// TestDataIsNotAdopted checks that nobody is told to adopt a container that cannot be.
func TestDataIsNotAdopted(t *testing.T) {
	f, target := newFake(t)
	f.push("a")
	f.stranger(t, `{"Mounts": [{"Type": "volume", "Destination": "/data"}]}`)
	for _, target := range []*Target{target, adopting(t, target)} {
		_, err := target.Plan(t.Context(), worker("a", 1))
		if !errors.Is(err, deployer.ErrNotOwned) || errors.Is(err, deployer.ErrAdoptable) || !strings.Contains(err.Error(), "/data") {
			t.Errorf("got %v", err)
		}
	}
}
