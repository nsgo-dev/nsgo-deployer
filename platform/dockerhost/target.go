// Package dockerhost deploys to a plain Linux server that runs Docker, over SSH. It needs nothing on the server but Docker 25 or newer and an sshd that allows forwarding (AllowTcpForwarding yes or local; Alpine Linux ships with no), and starts no local process, so it also runs on a phone.
//
// Each release gets its own containers next to the old ones. When they are healthy, one shared kamal-proxy container switches the traffic over, and only then are the old containers stopped. The proxy, its network and its volume are set up with the first app and removed with the last one. All apps on a server share that network, so they can reach each other.
//
// Secret values end up in the environment of the containers. Anyone who can use Docker on the server can read them with docker inspect, and being able to use Docker is the same as being root there.
//
// Containers keep no data: files written inside one are gone with the next release, and this package mounts no volumes.
//
// All state is in labels on the app's own containers. An app stopped with 0 replicas keeps one stopped container, which is the only place its secrets exist, so docker container prune would delete them.
package dockerhost

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

const (
	defaultTimeout = time.Minute
	// settle is how long a release without a health check must keep running to count as healthy.
	settle = 5 * time.Second
	// stallLimit ends an Apply in which nothing happens, such as a pull from a registry that stopped sending.
	stallLimit = 3 * time.Minute
	// readLimit is how long Plan, Status and Releases may take. Nothing they do needs more than a moment.
	readLimit = 2 * time.Minute
	// maxHistory is how many earlier releases can be rolled back to.
	maxHistory = 5
)

// Config describes one server and what is specific to this app on it. It can be read from a file: credentials and Adopt are left out of JSON, and the caller sets them afterwards.
type Config struct {
	Host string `json:"host"`           // name or address
	Port int    `json:"port,omitempty"` // SSH port; 0 is 22
	User string `json:"user,omitempty"` // root, or a user who may use /var/run/docker.sock

	PrivateKey deployer.Secret `json:"-"` // PEM or OpenSSH format
	Passphrase deployer.Secret `json:"-"` // only for an encrypted PrivateKey
	Password   deployer.Secret `json:"-"` // used when PrivateKey is not set or not accepted

	// HostKey is the server's public key as in authorized_keys, for example "ssh-ed25519 AAAA...". Without it every call fails with a [HostKeyError] that carries the key the server sent, so a person can check it.
	HostKey string `json:"hostKey,omitempty"`

	// Domains are the host names the app is served on. Certificates come from Let's Encrypt, so the names must already point at the server. Without a domain the app answers every host name no other app has, over plain HTTP.
	Domains []string `json:"domains,omitempty"`
	// DisableTLS serves Domains over plain HTTP, for a server on a private network or behind something else that terminates TLS.
	DisableTLS bool `json:"disableTLS,omitempty"`

	// Registry is only needed for a private image. Its password never comes from a file, so set it after loading one: if cfg.Registry != nil { cfg.Registry.Password = deployer.NewSecret(...) }. Until then the registry is asked without a login.
	Registry *Registry `json:"registry,omitempty"`

	MemoryMB int     `json:"memoryMB,omitempty"` // per container; 0 is no limit
	CPUs     float64 `json:"cpus,omitempty"`     // per container; 0 is no limit

	// TimeoutSeconds is how long a release may take to become healthy; 0 is one minute.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`

	// Adopt allows replacing a container that has the app's name and was not created by this library. Its variables are kept.
	Adopt bool `json:"-"`
}

// Registry is a login for the registry that holds the image. It is sent to the Docker daemon with each request and not stored on the server.
type Registry struct {
	Server   string          `json:"server,omitempty"` // for example ghcr.io; empty is Docker Hub
	Username string          `json:"username,omitempty"`
	Password deployer.Secret `json:"-"`
}

// Target deploys apps to one server. It connects for each call and holds no connection in between.
type Target struct {
	cfg                      Config
	timeout                  time.Duration
	stall, keepalive, settle time.Duration // constants, except in tests
	auth                     []ssh.AuthMethod
	hostKey                  ssh.PublicKey
	secrets                  []string // our own credentials, to keep out of messages
}

var _ deployer.Target = (*Target)(nil)

func (t *Target) destination() string {
	return fmt.Sprintf("Docker on %s@%s", t.cfg.User, net.JoinHostPort(t.cfg.Host, strconv.Itoa(t.cfg.Port)))
}

// Format implements fmt.Formatter for every verb, because the fields hold the credentials.
func (t *Target) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.destination()) }

// LogValue implements slog.LogValuer.
func (t *Target) LogValue() slog.Value { return slog.StringValue(t.destination()) }

var domainName = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// New checks cfg. It does not connect.
func New(cfg Config) (*Target, error) {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	t := &Target{cfg: cfg, stall: stallLimit, keepalive: keepalive, settle: settle}
	if cfg.Host == "" {
		fail("host is required")
	}
	if cfg.User == "" {
		fail("user is required")
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		fail("SSH port %d is out of range", cfg.Port)
	}
	if cfg.MemoryMB < 0 || cfg.CPUs < 0 || cfg.TimeoutSeconds < 0 {
		fail("memory, CPUs and timeout cannot be negative")
	}
	t.cfg.Port = cmp.Or(cfg.Port, 22)
	t.timeout = cmp.Or(time.Duration(cfg.TimeoutSeconds)*time.Second, defaultTimeout)

	if key, ok := cfg.PrivateKey.Reveal(); ok {
		signer, err := parseKey(key, cfg.Passphrase)
		if err != nil {
			fail("private key: %w", err)
		} else {
			t.auth = append(t.auth, ssh.PublicKeys(signer))
		}
		t.secrets = append(t.secrets, key)
	}
	if password, ok := cfg.Password.Reveal(); ok {
		// Many servers offer passwords only through keyboard-interactive.
		t.auth = append(t.auth, ssh.Password(password), ssh.KeyboardInteractive(func(_, _ string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				if echos[i] {
					return nil, fmt.Errorf("the server asks %q, which a password cannot answer", questions[i])
				}
				answers[i] = password
			}
			return answers, nil
		}))
		t.secrets = append(t.secrets, password)
	}
	if len(t.auth) == 0 && len(errs) == 0 {
		fail("a private key or a password is required")
	}
	if phrase, ok := cfg.Passphrase.Reveal(); ok {
		t.secrets = append(t.secrets, phrase)
	}
	if cfg.Registry != nil {
		if password, ok := cfg.Registry.Password.Reveal(); ok {
			t.secrets = append(t.secrets, password)
		}
	}
	if cfg.HostKey != "" {
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(cfg.HostKey))
		if err != nil {
			fail("host key: %w", err)
		}
		t.hostKey = key
	}
	for i, d := range cfg.Domains {
		switch {
		case !domainName.MatchString(d):
			fail("domain %q must be a lowercase host name without a scheme or port", d)
		case strings.HasPrefix(d, "*") && !cfg.DisableTLS:
			fail("domain %q: Let's Encrypt cannot issue a wildcard certificate this way; list each name", d)
		case slices.Contains(cfg.Domains[:i], d):
			fail("domain %q is listed twice", d)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, redact.New(t.secrets...).Error(err)
	}
	return t, nil
}

func parseKey(key string, passphrase deployer.Secret) (ssh.Signer, error) {
	if phrase, ok := passphrase.Reveal(); ok {
		return ssh.ParsePrivateKeyWithPassphrase([]byte(key), []byte(phrase))
	}
	return ssh.ParsePrivateKey([]byte(key))
}

// tls reports whether the proxy gets certificates for the app.
func (t *Target) tls() bool { return len(t.cfg.Domains) > 0 && !t.cfg.DisableTLS }

// healthHost is the Host header for health checks: frameworks that only accept known host names would refuse a container's address.
func (t *Target) healthHost() string {
	for _, d := range t.cfg.Domains {
		if !strings.HasPrefix(d, "*") {
			return d
		}
	}
	return ""
}

func (t *Target) withLive(ctx context.Context, app deployer.App, plan func(context.Context, *host, *live) (*deployer.Plan, error)) (*deployer.Plan, error) {
	ctx, cancel := reading(ctx)
	defer cancel()
	h, err := t.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer h.close()
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			h.hide(v)
		}
	}
	l, err := h.read(ctx, app.Name)
	if err != nil {
		return nil, h.red.Error(err)
	}
	p, err := plan(ctx, h, l)
	return p, h.red.Error(err)
}

// reading limits a call that only looks at the server.
func reading(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, readLimit)
}
