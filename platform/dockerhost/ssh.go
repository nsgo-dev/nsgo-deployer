package dockerhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"golang.org/x/crypto/ssh"

	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

const (
	dockerSocket   = "/var/run/docker.sock"
	connectTimeout = 20 * time.Second
	keepalive      = 15 * time.Second
	// minAPI is Docker 25. Older daemons allow two networks with the same name, so two first deploys could each create one.
	minAPI = "1.44"
)

// HostKeyError means the server's key is not the one in Config.HostKey. It is raised before logging in, so the server has seen neither the user name nor a credential. If Known is false there was no key to compare with: show Fingerprint to a person, and once they confirm it, set Config.HostKey to Key.
type HostKeyError struct {
	Host        string
	Key         string // the key the server sent, in the format of Config.HostKey
	Fingerprint string // as ssh-keygen -l prints it, "SHA256:..."
	Known       bool   // true: another key was expected, so the server was reinstalled or this is not the server
}

func (e *HostKeyError) Error() string {
	if e.Known {
		return fmt.Sprintf("the host key of %s has changed: it now sends %s", e.Host, e.Fingerprint)
	}
	return fmt.Sprintf("the host key of %s is not known: it sends %s", e.Host, e.Fingerprint)
}

// host is one connection to the server.
type host struct {
	ssh     *ssh.Client
	docker  *client.Client
	red     *redact.Redactor
	secrets []string
	done    chan struct{}
	lost    context.Context // ends, with the reason as its cause, when the server stops answering
	giveUp  context.CancelCauseFunc
}

// hide keeps values out of every message from now on. Following the logs reads the same containers every second, so values that are known already cost nothing.
func (h *host) hide(values ...string) {
	known := len(h.secrets)
	for _, v := range values {
		if !slices.Contains(h.secrets, v) {
			h.secrets = append(h.secrets, v)
		}
	}
	if len(h.secrets) > known {
		h.red = redact.New(h.secrets...)
	}
}

func (h *host) close() {
	close(h.done)
	h.giveUp(nil)
	_ = h.docker.Close()
	_ = h.ssh.Close()
}

func (t *Target) connect(ctx context.Context) (*host, error) {
	dialCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	addr := net.JoinHostPort(t.cfg.Host, strconv.Itoa(t.cfg.Port))
	tcp, err := new(net.Dialer).DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// The handshake takes no context, so end it by closing the connection.
	stop := context.AfterFunc(dialCtx, func() { _ = tcp.Close() })
	conn, chans, reqs, err := ssh.NewClientConn(tcp, addr, &ssh.ClientConfig{User: t.cfg.User, Auth: t.auth, HostKeyCallback: t.checkHostKey, HostKeyAlgorithms: t.hostKeyAlgorithms()})
	if !stop() && err != nil {
		err = context.Cause(dialCtx)
	}
	if err != nil {
		_ = tcp.Close()
		var bad *HostKeyError
		if errors.As(err, &bad) {
			return nil, bad
		}
		return nil, fmt.Errorf("SSH to %s as %s: %w", addr, t.cfg.User, err)
	}
	h := &host{ssh: ssh.NewClient(conn, chans, reqs), done: make(chan struct{})}
	h.lost, h.giveUp = context.WithCancelCause(context.Background())
	h.hide(t.secrets...)
	h.docker, err = client.New(client.WithHost("http://docker"), client.WithDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
		return h.ssh.DialContext(ctx, "unix", dockerSocket)
	}))
	if err != nil {
		_ = h.ssh.Close()
		return nil, err
	}
	go h.keepalive(t.keepalive)
	ping, err := h.docker.Ping(dialCtx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		h.close()
		return nil, fmt.Errorf("connected to %s, but user %s cannot reach Docker at %s: Docker must run, the user must be root or in the docker group, and sshd_config must have AllowTcpForwarding yes or local: %w", t.cfg.Host, t.cfg.User, dockerSocket, err)
	}
	if versions.LessThan(ping.APIVersion, minAPI) {
		h.close()
		return nil, fmt.Errorf("Docker on %s is too old: it speaks API %s and %s is needed, which is Docker 25", t.cfg.Host, ping.APIVersion, minAPI)
	}
	return h, nil
}

func (t *Target) checkHostKey(_ string, _ net.Addr, key ssh.PublicKey) error {
	if t.hostKey != nil && bytes.Equal(t.hostKey.Marshal(), key.Marshal()) {
		return nil
	}
	return &HostKeyError{Host: t.cfg.Host, Key: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), Fingerprint: ssh.FingerprintSHA256(key), Known: t.hostKey != nil}
}

// hostKeyAlgorithms prefers the type of the known key: a server has one key per type and would otherwise send another one. The rest stay allowed, so a server without that type gives a HostKeyError and not a failed negotiation.
func (t *Target) hostKeyAlgorithms() []string {
	algos := []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	if t.hostKey == nil {
		return algos
	}
	known := t.hostKey.Type()
	slices.SortStableFunc(algos, func(a, b string) int {
		rank := func(s string) int {
			if s == known || known == ssh.KeyAlgoRSA && strings.HasPrefix(s, "rsa-") {
				return 0
			}
			return 1
		}
		return rank(a) - rank(b)
	})
	return algos
}

// keepalive closes a connection that no longer answers. A phone that changes networks would otherwise wait for a reply that never comes.
func (h *host) keepalive(every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-tick.C:
		}
		late := time.AfterFunc(every, func() { _ = h.ssh.Close() })
		_, _, err := h.ssh.SendRequest("keepalive@openssh.com", true, nil)
		late.Stop()
		if err != nil {
			h.giveUp(errors.New("the server stopped answering"))
			return
		}
	}
}

// probe makes the same request as the proxy's health check and judges it the same way: 200 to 299 after redirects.
func (h *host) probe(ctx context.Context, ip netip.Addr, port int, path, hostHeader string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	u := (&url.URL{Scheme: "http", Host: net.JoinHostPort(ip.String(), strconv.Itoa(port))}).JoinPath(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Host = hostHeader
	resp, err := (&http.Client{Transport: &http.Transport{DialContext: h.ssh.DialContext, DisableKeepAlives: true}}).Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err // the address of the container means nothing to the reader
		}
		return fmt.Errorf("GET %s: %w", path, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("GET %s answered %s, and 200 to 299 is needed", path, resp.Status)
	}
	return nil
}
