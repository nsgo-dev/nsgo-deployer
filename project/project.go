// Package project reads nsgo-deployer.yaml: one app and the places it is deployed to. The file is meant to be committed, so it holds secret names, never values or tokens.
package project

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"sigs.k8s.io/yaml"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/dockerhost"
	"github.com/nsgo-dev/nsgo-deployer/fly"
	"github.com/nsgo-dev/nsgo-deployer/k8s"
	"github.com/nsgo-dev/nsgo-deployer/railway"
)

// FileName is the name tools look for.
const FileName = "nsgo-deployer.yaml"

// File is a project file.
type File struct {
	App     App               `json:"app"`
	Targets map[string]Target `json:"targets"`
}

// App is the app as every target starts from it.
type App struct {
	deployer.App
	SecretNames []string `json:"secrets,omitempty"`
}

// Target is one place to deploy to. Exactly one platform is set.
type Target struct {
	K8s        *k8s.Config        `json:"k8s,omitempty"`
	Fly        *fly.Config        `json:"fly,omitempty"`
	Railway    *railway.Config    `json:"railway,omitempty"`
	DockerHost *dockerhost.Config `json:"dockerhost,omitempty"`

	Env      map[string]string `json:"env,omitempty"`      // added to the app's env, and wins over it
	Replicas *int              `json:"replicas,omitempty"` // replaces the app's replicas
}

// Platform names the platform that is set.
func (t Target) Platform() string {
	switch {
	case t.K8s != nil:
		return "k8s"
	case t.Fly != nil:
		return "fly"
	case t.Railway != nil:
		return "railway"
	case t.DockerHost != nil:
		return "dockerhost"
	}
	return ""
}

// Credentials is everything a project file must not contain. Only the fields of the target being opened are used.
type Credentials struct {
	FlyToken deployer.Secret

	RailwayToken deployer.Secret
	// RailwayProjectToken says that RailwayToken belongs to one project and not to an account.
	RailwayProjectToken bool

	// RegistryPassword goes with the registry user a Railway or Docker host target names, for a private image.
	RegistryPassword deployer.Secret

	SSHKey        deployer.Secret // PEM or OpenSSH private key
	SSHPassphrase deployer.Secret // only for an encrypted SSHKey
	SSHPassword   deployer.Secret
	SSHHostKey    string // the key a person accepted, for a target whose file has none

	// Kubeconfig is empty for the user's standard one. A project file cannot choose it, because a kubeconfig may run programs.
	Kubeconfig string
	// AllowExec lets a Kubeconfig named here run its helper program.
	AllowExec bool

	// Secret returns the value of an app secret, or false to keep the one on the platform. nil keeps them all.
	Secret func(name string) (value string, ok bool)
}

// Load reads and checks a project file.
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// Parse reads and checks the contents of a project file. An unknown key is an error, so a typo cannot silently drop a setting.
func Parse(b []byte) (*File, error) {
	var f File
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		return nil, err
	}
	return &f, f.validate()
}

// Marshal writes the file as YAML.
func (f *File) Marshal() ([]byte, error) {
	if err := f.validate(); err != nil {
		return nil, err
	}
	return yaml.Marshal(f)
}

func (f *File) validate() error {
	if len(f.Targets) == 0 {
		return errors.New("no targets")
	}
	var errs []error
	for _, name := range f.TargetNames() {
		t, set := f.Targets[name], 0
		for _, ok := range []bool{t.K8s != nil, t.Fly != nil, t.Railway != nil, t.DockerHost != nil} {
			if ok {
				set++
			}
		}
		if set != 1 {
			errs = append(errs, fmt.Errorf("target %s: set exactly one of k8s, fly, railway and dockerhost, found %d", name, set))
			continue
		}
		if err := f.app(t, Credentials{}).Validate(); err != nil {
			errs = append(errs, fmt.Errorf("target %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// TargetNames returns the targets in alphabetical order.
func (f *File) TargetNames() []string { return slices.Sorted(maps.Keys(f.Targets)) }

// Open connects one target with its credentials and returns the app as it should run there.
func (f *File) Open(name string, creds Credentials) (deployer.Target, deployer.App, error) {
	t, ok := f.Targets[name]
	if !ok {
		return nil, deployer.App{}, fmt.Errorf("no target %q; there is %v", name, f.TargetNames())
	}
	target, err := t.open(creds)
	if err != nil {
		return nil, deployer.App{}, fmt.Errorf("target %s: %w", name, err)
	}
	return target, f.app(t, creds), nil
}

// open returns an untyped nil on error: a nil *k8s.Target inside the interface would not compare equal to nil.
func (t Target) open(creds Credentials) (deployer.Target, error) {
	var (
		target deployer.Target
		err    error
	)
	switch {
	case t.K8s != nil:
		cfg := *t.K8s
		cfg.Kubeconfig, cfg.AllowExec = creds.Kubeconfig, creds.AllowExec
		target, err = k8s.New(cfg)
	case t.Fly != nil:
		cfg := *t.Fly
		cfg.Token = creds.FlyToken
		target, err = fly.New(cfg)
	case t.Railway != nil:
		cfg := *t.Railway
		cfg.Token, cfg.ProjectToken, cfg.RegistryPass = creds.RailwayToken, creds.RailwayProjectToken, creds.RegistryPassword
		target, err = railway.New(cfg)
	default:
		cfg := *t.DockerHost
		cfg.PrivateKey, cfg.Passphrase, cfg.Password = creds.SSHKey, creds.SSHPassphrase, creds.SSHPassword
		// The committed key wins, so one person's click cannot replace what the team agreed on.
		if cfg.HostKey == "" {
			cfg.HostKey = creds.SSHHostKey
		}
		if cfg.Registry != nil {
			registry := *cfg.Registry
			registry.Password = creds.RegistryPassword
			cfg.Registry = &registry
		}
		target, err = dockerhost.New(cfg)
	}
	if err != nil {
		return nil, err
	}
	return target, nil
}

func (f *File) app(t Target, creds Credentials) deployer.App {
	app := f.App.App
	app.Env = maps.Clone(app.Env)
	if len(t.Env) > 0 && app.Env == nil {
		app.Env = map[string]string{}
	}
	maps.Copy(app.Env, t.Env)
	if t.Replicas != nil {
		app.Replicas = t.Replicas
	}
	app.Secrets = make(map[string]deployer.Secret, len(f.App.SecretNames))
	for _, name := range f.App.SecretNames {
		app.Secrets[name] = deployer.Secret{}
		if creds.Secret == nil {
			continue
		}
		if v, ok := creds.Secret(name); ok {
			app.Secrets[name] = deployer.NewSecret(v)
		}
	}
	return app
}
