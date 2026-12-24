package dockerhost

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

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
