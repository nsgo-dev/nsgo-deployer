package dockerhost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/container"

	"github.com/nsgo-dev/nsgo-deployer"
)

func fullConfig() Config {
	return Config{
		Host: "example.com", Port: 2222, User: "deploy", HostKey: "ssh-ed25519 AAAA",
		PrivateKey: deployer.NewSecret("MARKER-key"), Passphrase: deployer.NewSecret("MARKER-phrase"), Password: deployer.NewSecret("MARKER-password"),
		Domains: []string{"a.example.com"}, DisableTLS: true,
		Registry: &Registry{Server: "ghcr.io", Username: "me", Password: deployer.NewSecret("MARKER-registry")},
		MemoryMB: 256, CPUs: 0.5, TimeoutSeconds: 90, Adopt: true,
	}
}

func TestConfigFile(t *testing.T) {
	full := fullConfig()
	// A field added later has to be filled in here too, or the test would say nothing about it.
	for _, v := range []reflect.Value{reflect.ValueOf(full), reflect.ValueOf(*full.Registry)} {
		for i := range v.NumField() {
			if v.Field(i).IsZero() {
				t.Errorf("%s.%s is not set", v.Type(), v.Type().Field(i).Name)
			}
		}
	}
	got, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"host":"example.com","port":2222,"user":"deploy","hostKey":"ssh-ed25519 AAAA","domains":["a.example.com"],"disableTLS":true,"registry":{"server":"ghcr.io","username":"me"},"memoryMB":256,"cpus":0.5,"timeoutSeconds":90}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	var back Config
	dec := json.NewDecoder(bytes.NewReader(got))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&back); err != nil {
		t.Fatal(err)
	}
	if again, _ := json.Marshal(back); string(again) != want {
		t.Errorf("after reading it back: %s", again)
	}
	for _, name := range []string{"privateKey", "passphrase", "password", "adopt", "registry\":{\"password"} {
		dec := json.NewDecoder(strings.NewReader(`{"` + name + `":"x"}`))
		dec.DisallowUnknownFields()
		if err := dec.Decode(new(Config)); err == nil {
			t.Errorf("%s is accepted from a file", name)
		}
	}
}

// TestPrintingATarget logs a target the ways a program may do it. The target knows credentials.
func TestPrintingATarget(t *testing.T) {
	t.Parallel()
	target, err := New(Config{Host: "example.com", User: "root", Password: deployer.NewSecret("MARKER-password"), Registry: &Registry{Password: deployer.NewSecret("MARKER-registry")}})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Info("deploying", "target", target)
	fmt.Fprintf(&out, "%v|%+v|%#v|%s|%x", target, target, target, target, target)
	if got, want := out.String(), "Docker on root@example.com:22"; strings.Contains(got, "MARKER") || strings.Count(got, want) != 6 {
		t.Errorf("got  %s\nwant %s 6 times and nothing else", got, want)
	}
}

func TestNew(t *testing.T) {
	ok := Config{Host: "example.com", User: "root", Password: deployer.NewSecret("MARKER-password")}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
	for want, edit := range map[string]func(*Config){
		"host is required":        func(c *Config) { c.Host = "" },
		"user is required":        func(c *Config) { c.User = "" },
		"out of range":            func(c *Config) { c.Port = 70000 },
		"cannot be negative":      func(c *Config) { c.MemoryMB = -1 },
		"private key:":            func(c *Config) { c.PrivateKey = deployer.NewSecret("MARKER-not-a-key") },
		"or a password is":        func(c *Config) { c.Password = deployer.Secret{} },
		"host key:":               func(c *Config) { c.HostKey = "SHA256:abc" },
		"without a scheme":        func(c *Config) { c.Domains = []string{"https://a.example.com"} },
		"cannot issue a wildcard": func(c *Config) { c.Domains = []string{"*.example.com"} },
		"listed twice":            func(c *Config) { c.Domains = []string{"a.com", "a.com"} },
	} {
		c := ok
		edit(&c)
		if _, err := New(c); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "MARKER") {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

// TestHealthPathWithoutQuery checks that a path the proxy cannot ask for is refused before anything is contacted.
func TestHealthPathWithoutQuery(t *testing.T) {
	t.Parallel()
	target, err := New(Config{Host: "127.0.0.1", Port: 1, User: "root", Password: deployer.NewSecret("MARKER-password")})
	if err != nil {
		t.Fatal(err)
	}
	for path, refused := range map[string]bool{"/health?ready=1": true, "/health#top": true, "/health": false} {
		_, err := target.Plan(t.Context(), deployer.App{Name: "web", Image: "web", Port: 80, HealthPath: path})
		if err == nil || strings.Contains(err.Error(), "cannot send a query") != refused {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// TestReadAgain reads the same container many times, as following the logs does.
func TestReadAgain(t *testing.T) {
	info := container.InspectResponse{
		ID:         strings.Repeat("a", 64),
		HostConfig: &container.HostConfig{},
		Config: &container.Config{
			Env:    []string{"TOKEN=MARKER-token", "FOUND=MARKER-found"},
			Labels: map[string]string{labelRevision: "1", labelRelease: `{"secrets":["TOKEN"],"kept":["FOUND"]}`, labelHistory: "[]"},
		},
	}
	h := &host{}
	for range 100 {
		if _, err := h.replica("app.1.1", info); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.secrets) != 2 {
		t.Errorf("2 secrets are held as %d", len(h.secrets))
	}
	if got := h.red.String("MARKER-token MARKER-found"); strings.Contains(got, "MARKER") {
		t.Errorf("got %q", got)
	}
}

// TestRegistryAuth checks which images the login is sent for. Docker Hub has several names.
func TestRegistryAuth(t *testing.T) {
	const digest = "@sha256:c148dadc4ff3dd24059421f0daa437c0aa2c963a3c532d205f989714cc4ee881"
	for _, c := range []struct {
		server, image string
		address       string // that the login is for; empty is Docker Hub
		sent          bool
	}{
		{"", "me/app", "", true},
		{"docker.io", "me/app" + digest, "", true},
		{"index.docker.io", "me/app", "", true},
		{"registry-1.docker.io", "me/app", "", true},
		{"Docker.IO", "docker.io/me/app", "", true},
		{"", "index.docker.io/me/app", "", true},
		{"docker.io", "registry-1.docker.io/me/app", "", true},
		{"GHCR.io", "ghcr.io/me/app", "ghcr.io", true},
		{"ghcr.io", "me/app", "", false},
		{"", "ghcr.io/me/app", "", false},
		{"docker.io.example.com", "me/app", "", false},
	} {
		named, err := reference.ParseDockerRef(c.image)
		if err != nil {
			t.Fatal(err)
		}
		target := &Target{cfg: Config{Registry: &Registry{Server: c.server, Username: "me", Password: deployer.NewSecret("MARKER-registry")}}}
		header, err := target.registryAuth(named)
		if err != nil {
			t.Fatal(err)
		}
		if (header != "") != c.sent {
			t.Errorf("login for %q, image %s: sent is %v", c.server, c.image, header != "")
			continue
		}
		if auth, err := authconfig.Decode(header); err != nil {
			t.Error(err)
		} else if auth.ServerAddress != c.address {
			t.Errorf("login for %q, image %s: address %q", c.server, c.image, auth.ServerAddress)
		}
	}
}
