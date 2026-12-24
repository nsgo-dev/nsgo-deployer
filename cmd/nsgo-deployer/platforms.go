//go:build !demo

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"golang.org/x/crypto/ssh"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/dockerhost"
	"github.com/nsgo-dev/nsgo-deployer/fly"
	"github.com/nsgo-dev/nsgo-deployer/k8s"
	projectfile "github.com/nsgo-dev/nsgo-deployer/project"
	"github.com/nsgo-dev/nsgo-deployer/railway"
)

func platforms() backend {
	return backend{Load: loadTargets, Open: openTarget, Create: createProject}
}

func loadTargets(file string) ([]target, error) {
	f, err := projectfile.Load(file)
	if err != nil {
		return nil, err
	}
	var out []target
	for _, name := range f.TargetNames() {
		t := f.Targets[name]
		out = append(out, target{Name: name, Platform: platformTitle(t), App: f.App.Name, Destination: t.Destination(nil), Needs: needs(f, t)})
	}
	return out, nil
}

func platformTitle(t projectfile.Target) string {
	switch {
	case t.K8s != nil:
		return "Kubernetes"
	case t.Fly != nil:
		return "Fly"
	case t.Railway != nil:
		return "Railway"
	}
	return "Docker"
}

// account names a credential by the place it is sent to. Each part is escaped, so no text in a project file can spell the name of another place.
func account(parts ...string) string {
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func flyAccount(c *fly.Config) string { return account("fly", c.Org) }

func railwayAccounts(c *railway.Config) (project, user string) {
	return account("railway", "project", c.Project, c.Environment), account("railway", "account")
}

// sshServer is the server as the user knows it, the same for every spelling of its name.
func sshServer(c *dockerhost.Config) string {
	return c.User + "@" + net.JoinHostPort(strings.ToLower(c.Host), strconv.Itoa(cmp.Or(c.Port, 22)))
}

func sshAccount(c *dockerhost.Config, what string) string { return account("ssh", sshServer(c), what) }

// registry is where a private image comes from and who signs in there. The password's account names the server it passes through as well: a Docker host sees it, so one given to one host is not for the next.
type registry struct{ server, user, account string }

func registryOf(f *projectfile.File, t projectfile.Target) (r registry, ok bool) {
	switch {
	case t.Railway != nil && t.Railway.RegistryUser != "":
		named, err := reference.ParseNormalizedNamed(f.App.Image)
		if err != nil {
			return r, false // the platform says what is wrong with the image
		}
		r = registry{server: reference.Domain(named), user: t.Railway.RegistryUser}
		r.account = account("railway", "registry", r.server, r.user)
	case t.DockerHost != nil && t.DockerHost.Registry != nil && t.DockerHost.Registry.Username != "":
		r = registry{server: cmp.Or(strings.ToLower(t.DockerHost.Registry.Server), "docker.io"), user: t.DockerHost.Registry.Username}
		r.account = account("ssh", sshServer(t.DockerHost), "registry", r.server, r.user)
	default:
		return r, false
	}
	return r, true
}

// needs lists what a target has to be given, the way to sign in first.
func needs(f *projectfile.File, t projectfile.Target) []need {
	var out []need
	switch {
	case t.K8s != nil:
		out = append(out, need{Kind: needKubeconfig, Account: "kubeconfig", Optional: true})
	case t.Fly != nil:
		out = append(out, need{Kind: needToken, Account: flyAccount(t.Fly)})
	case t.Railway != nil:
		project, user := railwayAccounts(t.Railway)
		out = append(out, need{Kind: needProjectToken, Account: project, Or: true}, need{Kind: needAccountToken, Account: user, Or: true})
	default:
		out = append(out, need{Kind: needKeyFile, Account: sshAccount(t.DockerHost, "key"), Or: true},
			need{Kind: needPassphrase, Account: sshAccount(t.DockerHost, "passphrase"), Optional: true},
			need{Kind: needPassword, Account: sshAccount(t.DockerHost, "password"), Or: true})
	}
	if r, ok := registryOf(f, t); ok {
		out = append(out, need{Kind: needRegistry, Account: r.account, For: r.user + "@" + r.server, Optional: true})
	}
	for _, name := range slices.Sorted(slices.Values(f.App.SecretNames)) {
		out = append(out, need{Kind: needAppSecret, Account: name, Optional: true})
	}
	return out
}

// openTarget reads the file again and looks every credential up by the place the file names now, so an edit since the user answered finds nothing rather than the credential of the old place.
func openTarget(ctx context.Context, file, name string, with connection) (deployer.Target, deployer.App, error) {
	fail := func(err error) (deployer.Target, deployer.App, error) { return nil, deployer.App{}, err }
	f, err := projectfile.Load(file)
	if err != nil {
		return fail(err)
	}
	t := f.Targets[name]
	if to := t.Destination(nil); to != with.Destination {
		return fail(fmt.Errorf("the project file changed: %s now deploys to %q", name, to))
	}
	creds := projectfile.Credentials{Kubeconfig: with.Kubeconfig, Secret: func(name string) (string, bool) { return with.Secrets[name].Reveal() }}
	if r, ok := registryOf(f, t); ok {
		creds.RegistryPassword, creds.RegistryServer = with.Secrets[r.account], r.server
	}
	switch {
	case t.K8s != nil:
		ask, err := helperProgram(t.K8s, with.Kubeconfig)
		if err != nil {
			return fail(err)
		}
		if ask != nil && !with.Helpers[ask.digest()] {
			return fail(ask)
		}
		creds.AllowExec = ask != nil
	case t.Fly != nil:
		creds.FlyToken = with.Secrets[flyAccount(t.Fly)]
	case t.Railway != nil:
		project, user := railwayAccounts(t.Railway)
		creds.RailwayToken = with.Secrets[user]
		// The narrower token wins.
		if token, ok := with.Secrets[project]; ok {
			creds.RailwayToken, creds.RailwayProjectToken = token, true
		}
	case t.DockerHost != nil:
		if creds.SSHHostKey, err = hostKey(t.DockerHost, with); err != nil {
			return fail(err)
		}
		creds.SSHKey, creds.SSHPassphrase = with.Secrets[sshAccount(t.DockerHost, "key")], with.Secrets[sshAccount(t.DockerHost, "passphrase")]
		creds.SSHPassword, creds.SSHHost = with.Secrets[sshAccount(t.DockerHost, "password")], t.DockerHost.Host
	}
	opened, app, err := f.Open(name, creds)
	if err != nil {
		return fail(err)
	}
	if t.DockerHost != nil {
		// Only a call to the server shows its key, and signing in is worth trying before the app is on screen.
		_, err := opened.Status(ctx, app.Name)
		var key *dockerhost.HostKeyError
		if errors.As(err, &key) {
			return fail(&hostKeyQuestion{Server: sshServer(t.DockerHost), Key: key.Key, Fingerprint: key.Fingerprint, Changed: key.Known, Pinned: t.DockerHost.HostKey != ""})
		}
		if err != nil {
			return fail(err)
		}
	}
	return opened, app, nil
}

// hostKey is the key the user accepted for the server, or "" for none. A key in the project file has to be that one.
func hostKey(c *dockerhost.Config, with connection) (string, error) {
	server := sshServer(c)
	accepted := with.HostKeys[server]
	if c.HostKey == "" {
		return accepted, nil
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.HostKey))
	if err != nil {
		return "", fmt.Errorf("hostKey in the project file: %w", err)
	}
	if named := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))); named != accepted {
		return "", &hostKeyQuestion{Server: server, Key: named, Fingerprint: ssh.FingerprintSHA256(key), Changed: accepted != ""}
	}
	return accepted, nil
}

// helperProgram is the program that the target's context signs in with, or nil. The user's own kubeconfig is asked about as well: the project file chooses the context, and so the program.
func helperProgram(c *k8s.Config, kubeconfig string) (*helperQuestion, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: c.Context})
	conn, err := loader.ClientConfig()
	if err != nil {
		return nil, err
	}
	if conn.ExecProvider == nil {
		return nil, nil
	}
	q := &helperQuestion{Kubeconfig: kubeconfig, Command: conn.ExecProvider.Command, Args: conn.ExecProvider.Args}
	for _, v := range conn.ExecProvider.Env {
		q.Env = append(q.Env, v.Name+"="+v.Value)
	}
	// Several files can make up one kubeconfig, so the user is told which one names the program.
	if raw, err := loader.RawConfig(); err == nil {
		if in := raw.Contexts[cmp.Or(c.Context, raw.CurrentContext)]; in != nil && raw.AuthInfos[in.AuthInfo] != nil {
			q.Kubeconfig = cmp.Or(raw.AuthInfos[in.AuthInfo].LocationOfOrigin, kubeconfig)
		}
	}
	return q, nil
}

func createProject(file string, p newProject) error {
	var t projectfile.Target
	set := p.Settings
	switch p.Platform {
	case platformKubernetes:
		t.K8s = &k8s.Config{Context: set["context"], Namespace: set["namespace"]}
	case platformFly:
		t.Fly = &fly.Config{Org: set["org"], Region: set["region"], Public: set["public"] != ""}
	case platformRailway:
		t.Railway = &railway.Config{Project: set["project"], Environment: set["environment"], Public: set["public"] != ""}
	case platformDocker:
		t.DockerHost = &dockerhost.Config{Host: set["host"], User: set["user"]}
		if set["domain"] != "" {
			t.DockerHost.Domains = []string{set["domain"]}
		}
	}
	f := projectfile.File{App: projectfile.App{App: p.App}, Targets: map[string]projectfile.Target{p.Target: t}}
	text, err := f.Marshal()
	if err != nil {
		return err
	}
	w, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = w.Write(text)
	if err = errors.Join(err, w.Close()); err != nil {
		// Half a file would be in the way of the next try.
		return errors.Join(err, os.Remove(file))
	}
	return nil
}
