// Command nsgo-deploy deploys the app described in nsgo-deployer.yaml.
//
// Credentials come from the environment and never from the project file: FLY_API_TOKEN for Fly.io, RAILWAY_TOKEN (one project) or RAILWAY_API_TOKEN (an account) for Railway, the normal kubeconfig for Kubernetes and Argo CD, and DEPLOY_SSH_KEY_FILE (with DEPLOY_SSH_KEY_PASSPHRASE if it is encrypted) or DEPLOY_SSH_PASSWORD for a Docker host. REGISTRY_PASSWORD goes with the registry user named in the file.
//
// Without those variables for Fly.io and Railway, the login of the fly or railway command line tool on this machine is used.
//
// For Argo CD, the Git repository is reached with the git of this machine and its logins, and a pull request on github.com is opened with gh.
//
// A project file names the servers, so a password must say where it belongs: DEPLOY_SSH_HOST is the server for DEPLOY_SSH_PASSWORD, and REGISTRY_SERVER the registry for REGISTRY_PASSWORD, with Docker Hub as the default. A registry password for a Docker host passes through that server and needs both.
//
// The app's own secrets are read from environment variables of the same name; one that is not set keeps the value already on the platform.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo-deployer/login"
	"github.com/nsgo-dev/nsgo-deployer/platform/dockerhost"
	"github.com/nsgo-dev/nsgo-deployer/project"
)

func main() {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// Closing the terminal must not end this program before it has stopped git and deleted its files. Under nohup it goes on.
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	c := command{
		in: os.Stdin, out: os.Stdout, err: os.Stderr,
		tty:  term.IsTerminal(int(os.Stdin.Fd())),
		load: func(file string) (targets, error) { return load(file) },
	}
	code := exitCode(c.run(ctx, os.Args[1:]), os.Stderr)
	stop()
	os.Exit(code)
}

// exitCode is what the command ends with after err, which it prints to w unless that is done already.
func exitCode(err error, w io.Writer) int {
	var key *dockerhost.HostKeyError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		return 2
	case errors.Is(err, errPending):
		return 3
	}
	fmt.Fprintln(w, "nsgo-deploy:", printable.Text(err.Error(), "\n\t"))
	if errors.As(err, &key) && !key.Known {
		fmt.Fprintf(w, "If that is the fingerprint of your server, add this to the target's dockerhost settings:\n  hostKey: %q\n", key.Key)
	}
	return 1
}

type file struct{ *project.File }

func load(path string) (file, error) {
	f, err := project.Load(path)
	return file{f}, err
}

func (f file) Targets() []string { return f.TargetNames() }

func (f file) Destination(name string, opened deployer.Target) string {
	return f.File.Targets[name].Destination(opened)
}

// own are the variables this command reads its credentials from.
var own = []string{"FLY_API_TOKEN", "RAILWAY_TOKEN", "RAILWAY_API_TOKEN", "REGISTRY_PASSWORD", "DEPLOY_SSH_KEY_PASSPHRASE", "DEPLOY_SSH_PASSWORD"}

func (f file) Open(name, adopt string) (deployer.Target, deployer.App, error) {
	// A project file may come from a stranger. Listed as a secret, a credential of the person deploying would go to the app.
	for _, secret := range f.App.SecretNames {
		for _, name := range own {
			// Windows finds a variable by its name in any letter case.
			if _, set := os.LookupEnv(name); set && strings.EqualFold(name, secret) {
				return nil, deployer.App{}, fmt.Errorf("the project file lists %s as a secret of the app, which would give your own credential to it: use another name", secret)
			}
		}
	}
	t := f.File.Targets[name]
	creds := project.Credentials{Secret: os.LookupEnv, SSHHost: os.Getenv("DEPLOY_SSH_HOST"), RegistryServer: os.Getenv("REGISTRY_SERVER"), Adopt: adopt}
	if v, ok := os.LookupEnv("FLY_API_TOKEN"); ok {
		creds.FlyToken = deployer.NewSecret(v)
	} else if t.Fly != nil {
		token, ok, err := login.FlyTool()
		if err != nil {
			return nil, deployer.App{}, err
		}
		if !ok {
			return nil, deployer.App{}, errors.New("not signed in to Fly: run fly auth login, or set FLY_API_TOKEN")
		}
		fmt.Fprintln(os.Stderr, "Using the login of the fly command line tool.")
		creds.FlyToken = token
	}
	// The names are those of Railway's own CLI. The narrower token wins.
	if v, ok := os.LookupEnv("RAILWAY_TOKEN"); ok {
		creds.RailwayToken, creds.RailwayProjectToken = deployer.NewSecret(v), true
	} else if v, ok := os.LookupEnv("RAILWAY_API_TOKEN"); ok {
		creds.RailwayToken = deployer.NewSecret(v)
	} else if t.Railway != nil {
		tokens, ok, err := login.RailwayTool()
		if err != nil {
			return nil, deployer.App{}, err
		}
		if !ok {
			return nil, deployer.App{}, errors.New("not signed in to Railway: run railway login, or set RAILWAY_TOKEN or RAILWAY_API_TOKEN")
		}
		// Railway says "Not Authorized" both to an old login and to one without access to the project, so the first is found out here.
		token, err := tokens(context.Background())
		if err == nil {
			_, err = login.RailwayUser(context.Background(), token)
		}
		if errors.Is(err, login.ErrExpired) {
			return nil, deployer.App{}, errors.New("the login of the railway command line tool has expired: run railway login, or set RAILWAY_TOKEN or RAILWAY_API_TOKEN")
		}
		if err != nil {
			return nil, deployer.App{}, err
		}
		fmt.Fprintln(os.Stderr, "Using the login of the railway command line tool.")
		creds.RailwayTokenSource = tokens
	}
	if v, ok := os.LookupEnv("REGISTRY_PASSWORD"); ok {
		creds.RegistryPassword = deployer.NewSecret(v)
	}
	if v, ok := os.LookupEnv("DEPLOY_SSH_KEY_PASSPHRASE"); ok {
		creds.SSHPassphrase = deployer.NewSecret(v)
	}
	if v, ok := os.LookupEnv("DEPLOY_SSH_PASSWORD"); ok {
		creds.SSHPassword = deployer.NewSecret(v)
	}
	if path, ok := os.LookupEnv("DEPLOY_SSH_KEY_FILE"); ok && t.DockerHost != nil {
		key, err := os.ReadFile(path)
		if err != nil {
			return nil, deployer.App{}, fmt.Errorf("DEPLOY_SSH_KEY_FILE: %w", err)
		}
		creds.SSHKey = deployer.NewSecret(string(key))
	}
	return f.File.Open(name, creds)
}
