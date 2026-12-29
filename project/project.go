// Package project reads nsgo-deployer.yaml: one app and the places it is deployed to. The file is meant to be committed, so it holds secret names, never values or tokens.
package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	segjson "github.com/segmentio/encoding/json"
	"github.com/tidwall/gjson"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/argocd"
	"github.com/nsgo-dev/nsgo-deployer/platform/dockerhost"
	"github.com/nsgo-dev/nsgo-deployer/platform/fly"
	"github.com/nsgo-dev/nsgo-deployer/platform/k8s"
	"github.com/nsgo-dev/nsgo-deployer/platform/railway"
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
	Name string `json:"name,omitempty"` // replaces the app's name

	K8s        *k8s.Config        `json:"k8s,omitempty"`
	Fly        *fly.Config        `json:"fly,omitempty"`
	Railway    *railway.Config    `json:"railway,omitempty"`
	DockerHost *dockerhost.Config `json:"dockerhost,omitempty"`
	ArgoCD     *argocd.Config     `json:"argocd,omitempty"`

	// The manifests in Git say all of these for Argo CD, so they are refused there.
	Env            map[string]string `json:"env,omitempty"`           // added to the app's env, and wins over it
	Command        []string          `json:"command,omitzero"`        // replaces the app's command; an empty list goes back to the image's own, so it has to survive Marshal
	ReleaseCommand []string          `json:"releaseCommand,omitzero"` // the same for the app's release command
	Replicas       *int              `json:"replicas,omitempty"`      // replaces the app's replicas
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
	case t.ArgoCD != nil:
		return "argocd"
	}
	return ""
}

// Credentials is everything a project file must not contain. Only the fields of the target being opened are used.
//
// A project file may come from a stranger, and it names the servers to talk to. So a password carries the server it is meant for, and Open refuses to send it anywhere else.
type Credentials struct {
	FlyToken deployer.Secret

	RailwayToken deployer.Secret
	// RailwayProjectToken says that RailwayToken belongs to one project and not to an account.
	RailwayProjectToken bool
	// RailwayTokenSource gives the token of a login, which does not last, in place of RailwayToken.
	RailwayTokenSource func(context.Context) (deployer.Secret, error)

	// RegistryPassword goes with the registry user a Railway or Docker host target names, for a private image.
	RegistryPassword deployer.Secret
	RegistryServer   string // the registry RegistryPassword is for, such as ghcr.io; empty is Docker Hub

	SSHKey        deployer.Secret // PEM or OpenSSH private key
	SSHPassphrase deployer.Secret // only for an encrypted SSHKey
	SSHPassword   deployer.Secret
	SSHHost       string // the server SSHPassword is for, as the project file writes it; a registry password passes through that server too, so it needs this as well
	SSHHostKey    string // the key a person accepted, for a target whose file has none

	// Kubeconfig is empty for the user's standard one. A project file cannot choose it, because a kubeconfig may run programs.
	Kubeconfig string
	// AllowExec lets a Kubeconfig named here run its helper program.
	AllowExec bool

	// Adopt is the name of the app that may be taken over although something else created it, or empty for none. It has to be the app of the target, so that a setting left in place cannot take over another one. Leave it empty for a target that is to destroy: on Fly.io it also allows deleting what others made.
	Adopt string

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
	jb, err := yaml.YAMLToJSONStrict(b)
	if err != nil {
		if err := checkRawYAML(b); err != nil {
			return nil, err
		}
		var f File
		if err := yaml.UnmarshalStrict(b, &f); err != nil {
			return nil, err
		}
		return &f, f.validate()
	}
	if err := checkRawJSON(jb); err != nil {
		return nil, err
	}
	var f File
	if _, err := segjson.Parse(jb, &f, segjson.DisallowUnknownFields); err != nil {
		var f2 File
		if err2 := yaml.UnmarshalStrict(b, &f2); err2 != nil {
			return nil, err2
		}
		return &f2, f2.validate()
	}
	return &f, f.validate()
}

type rawPart struct {
	Name           json.RawMessage `json:"name"`
	Env            map[string]any  `json:"env"`
	Command        any             `json:"command"`
	ReleaseCommand any             `json:"releaseCommand"`
}

type rawFile struct {
	App struct {
		rawPart
		Secrets []any `json:"secrets"`
	} `json:"app"`
	Targets map[string]rawPart `json:"targets"`
}

// checkRawYAML validates YAML-level typing and empty target names in a single YAML pass:
// - refuses a variable, a secret or an argument of a command whose name or value YAML did not read as text (1.10 -> 1.1, 0022 -> 18, NO -> false);
// - refuses a target whose name is written but empty, as a template leaves it when its variable is not set.
func checkRawYAML(b []byte) error {
	var file rawFile
	if err := yaml.Unmarshal(b, &file); err != nil {
		return err
	}
	return checkRaw(&file)
}

func checkRawJSON(jb []byte) error {
	root := gjson.ParseBytes(jb)
	if !root.IsObject() {
		var file rawFile
		if err := segjson.Unmarshal(jb, &file); err != nil {
			return err
		}
		return checkRaw(&file)
	}
	var errs []error
	partHasError := func(part gjson.Result) bool {
		if !part.IsObject() {
			return false
		}
		bad := false
		if env := part.Get("env"); env.IsObject() {
			env.ForEach(func(k, v gjson.Result) bool {
				if k.Str == "true" || k.Str == "false" || v.Type != gjson.String {
					bad = true
					return false
				}
				return true
			})
			if bad {
				return true
			}
		}
		for _, key := range [2]string{"command", "releaseCommand"} {
			val := part.Get(key)
			if !val.Exists() || val.Type == gjson.Null {
				continue
			}
			if !val.IsArray() {
				return true
			}
			val.ForEach(func(_, arg gjson.Result) bool {
				if arg.Type != gjson.String {
					bad = true
					return false
				}
				return true
			})
			if bad {
				return true
			}
		}
		return false
	}
	checkPart := func(where string, part gjson.Result) {
		if !part.IsObject() {
			return
		}
		if env := part.Get("env"); env.IsObject() {
			var names []string
			vals := map[string]gjson.Result{}
			env.ForEach(func(k, v gjson.Result) bool {
				names = append(names, k.Str)
				vals[k.Str] = v
				return true
			})
			slices.Sort(names)
			for _, name := range names {
				if name == "true" || name == "false" {
					errs = append(errs, fmt.Errorf("%s: env has a name that YAML reads as %s, such as Y, N, ON or NO: put the name in quotes", where, name))
				} else if vals[name].Type != gjson.String {
					errs = append(errs, fmt.Errorf("%s: env %s is not text: put the value in quotes", where, name))
				}
			}
		}
		for _, c := range [2]struct{ key, name, example string }{
			{"command", "command", "[bundle, exec, sidekiq]"},
			{"releaseCommand", "release command", "[bin/rails, db:migrate]"},
		} {
			val := part.Get(c.key)
			if !val.Exists() || val.Type == gjson.Null {
				continue
			}
			if !val.IsArray() {
				errs = append(errs, fmt.Errorf("%s: %s is not a list: write each argument as an element of its own, such as %s", where, c.key, c.example))
				continue
			}
			i := 0
			val.ForEach(func(_, arg gjson.Result) bool {
				if arg.Type != gjson.String {
					errs = append(errs, fmt.Errorf("%s: argument %d of the %s is not text: put it in quotes", where, i+1, c.name))
				}
				i++
				return true
			})
		}
	}
	app := root.Get("app")
	if partHasError(app) {
		checkPart("app", app)
	}
	if secrets := app.Get("secrets"); secrets.IsArray() {
		secrets.ForEach(func(_, item gjson.Result) bool {
			if item.Type != gjson.String {
				errs = append(errs, fmt.Errorf("app: secrets has a name that YAML reads as %v: put the name in quotes", item.Value()))
			}
			return true
		})
	}
	targets := root.Get("targets")
	var emptyTargetNames []string
	if targets.IsObject() {
		targetsBad := false
		targets.ForEach(func(k, v gjson.Result) bool {
			if partHasError(v) {
				targetsBad = true
			}
			if v.IsObject() {
				if name := v.Get("name"); name.Exists() && (name.Type == gjson.Null || (name.Type == gjson.String && name.Str == "")) {
					emptyTargetNames = append(emptyTargetNames, k.Str)
				}
			}
			return true
		})
		if targetsBad {
			var targetNames []string
			targetMap := map[string]gjson.Result{}
			targets.ForEach(func(k, v gjson.Result) bool {
				targetNames = append(targetNames, k.Str)
				targetMap[k.Str] = v
				return true
			})
			slices.Sort(targetNames)
			for _, name := range targetNames {
				if partHasError(targetMap[name]) {
					checkPart("target "+name, targetMap[name])
				}
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if len(emptyTargetNames) > 0 {
		slices.Sort(emptyTargetNames)
		for _, target := range emptyTargetNames {
			errs = append(errs, fmt.Errorf("target %s: name is empty: leave it out to use the app's name", target))
		}
		return errors.Join(errs...)
	}
	return nil
}

func checkRaw(file *rawFile) error {
	var errs []error
	check := func(where string, p rawPart) {
		env := p.Env
		envBad := false
		for name, val := range env {
			if name == "true" || name == "false" {
				envBad = true
				break
			}
			if _, ok := val.(string); !ok {
				envBad = true
				break
			}
		}
		if envBad {
			for _, name := range slices.Sorted(maps.Keys(env)) {
				// The decoder has turned names into text already. Numbers fail as names later; Y, N, ON and the like became these two, which nobody calls a variable.
				if name == "true" || name == "false" {
					errs = append(errs, fmt.Errorf("%s: env has a name that YAML reads as %s, such as Y, N, ON or NO: put the name in quotes", where, name))
				} else if _, ok := env[name].(string); !ok {
					errs = append(errs, fmt.Errorf("%s: env %s is not text: put the value in quotes", where, name))
				}
			}
		}
		for _, c := range [2]struct {
			key, name, example string
			value              any
		}{
			{"command", "command", "[bundle, exec, sidekiq]", p.Command},
			{"releaseCommand", "release command", "[bin/rails, db:migrate]", p.ReleaseCommand},
		} {
			args, isList := c.value.([]any)
			if c.value != nil && !isList {
				errs = append(errs, fmt.Errorf("%s: %s is not a list: write each argument as an element of its own, such as %s", where, c.key, c.example))
			}
			for i, arg := range args {
				if _, ok := arg.(string); !ok {
					errs = append(errs, fmt.Errorf("%s: argument %d of the %s is not text: put it in quotes", where, i+1, c.name))
				}
			}
		}
	}
	check("app", file.App.rawPart)
	for _, name := range file.App.Secrets {
		if _, ok := name.(string); !ok {
			errs = append(errs, fmt.Errorf("app: secrets has a name that YAML reads as %v: put the name in quotes", name))
		}
	}
	var targetNames []string
	if len(file.Targets) > 0 {
		targetNames = slices.Sorted(maps.Keys(file.Targets))
		for _, name := range targetNames {
			check("target "+name, file.Targets[name])
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	for _, target := range targetNames {
		if name := string(file.Targets[target].Name); name == "null" || name == `""` {
			errs = append(errs, fmt.Errorf("target %s: name is empty: leave it out to use the app's name", target))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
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
	names := f.TargetNames()
	var errs []error
	for _, name := range names {
		t, set := f.Targets[name], 0
		for _, ok := range [5]bool{t.K8s != nil, t.Fly != nil, t.Railway != nil, t.DockerHost != nil, t.ArgoCD != nil} {
			if ok {
				set++
			}
		}
		if set != 1 {
			errs = append(errs, fmt.Errorf("target %s: set exactly one of k8s, fly, railway, dockerhost and argocd, found %d", name, set))
			continue
		}
		if err := f.app(t, Credentials{}).Validate(); err != nil {
			errs = append(errs, fmt.Errorf("target %s: %w", name, err))
		}
		if err := t.checkArgoCD(); err != nil {
			errs = append(errs, fmt.Errorf("target %s: %w", name, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return f.checkDistinct(names)
}

// checkDistinct refuses two targets that are one app. No platform can tell: a deploy to the second finds an app this library made and changes it, so staging would take the place of production.
//
// Only what the file proves counts. Whether a context left out is the one another target names, an environment's name belongs to another target's ID, or an Application has only one Deployment, which it then uses for every name, takes a kubeconfig or a server to know.
func (f *File) checkDistinct(names []string) error {
	var errs []error
	seen := make(map[string]string, len(names))
	for _, name := range names {
		t := f.Targets[name]
		app := t.identity(f.App.Name)
		key := app
		if t.ArgoCD != nil {
			// One Application can run several Deployments, and a target that does not say which means the one with its name.
			key = app + "\x00" + cmp.Or(t.ArgoCD.Deployment, t.Name, f.App.Name)
		}
		if other, dup := seen[key]; dup {
			fix := `give one of them a name of its own with "name:"`
			if t.ArgoCD != nil {
				fix = `name another Application for one of them with "application:", or if this one runs several Deployments, give each target its own with "deployment:"`
			}
			errs = append(errs, fmt.Errorf("targets %s and %s are the same app, %s: %s", other, name, app, fix))
			continue
		}
		seen[key] = name
	}
	return errors.Join(errs...)
}

// identity says in words which app t deploys, where app is the name in the file. Two targets with the same words are one app, except that an Argo CD Application may run several.
func (t Target) identity(app string) string {
	app = cmp.Or(t.Name, app)
	switch {
	case t.Fly != nil:
		return app + " on Fly.io, whose app names all organizations share"
	case t.DockerHost != nil:
		return app + " in Docker on " + net.JoinHostPort(strings.ToLower(t.DockerHost.Host), strconv.Itoa(cmp.Or(t.DockerHost.Port, 22)))
	case t.ArgoCD != nil:
		cfg := *t.ArgoCD
		cfg.Application = cmp.Or(cfg.ApplicationNamespace, "argocd") + "/" + cmp.Or(cfg.Application, app)
		return Target{ArgoCD: &cfg}.Destination(nil)
	}
	return app + " in " + t.Destination(nil)
}

func (t Target) checkArgoCD() error {
	if t.ArgoCD == nil {
		return nil
	}
	if len(t.Env) > 0 || t.Command != nil || t.ReleaseCommand != nil || t.Replicas != nil {
		return errors.New("env, command, releaseCommand and replicas cannot be set for argocd: change them in the manifests in Git")
	}
	// The address of a repository can hold a token, which must not get into a file that is committed. With a connection given, New reads no kubeconfig and checks only the settings.
	cfg := *t.ArgoCD
	cfg.REST = &rest.Config{}
	_, err := argocd.New(cfg)
	return err
}

// TargetNames returns the targets in alphabetical order.
func (f *File) TargetNames() []string { return slices.Sorted(maps.Keys(f.Targets)) }

// Open connects one target with its credentials and returns the app as it should run there.
func (f *File) Open(name string, creds Credentials) (deployer.Target, deployer.App, error) {
	t, ok := f.Targets[name]
	if !ok {
		return nil, deployer.App{}, fmt.Errorf("no target %q; there is %v", name, f.TargetNames())
	}
	app := f.app(t, creds)
	if err := t.mayAdopt(creds.Adopt, app.Name); err != nil {
		return nil, deployer.App{}, fmt.Errorf("target %s: %w", name, err)
	}
	target, err := t.open(creds, app)
	if err != nil {
		return nil, deployer.App{}, fmt.Errorf("target %s: %w", name, err)
	}
	return target, app, nil
}

// Destination says in words where opened, which Open returned for this target, deploys to. It is for a person to check before confirming a plan. A target on Kubernetes or Argo CD answers for itself, because the file may leave the cluster to whatever context is current. With a nil opened the text says only what the file says, which is not enough to confirm a plan for these two.
func (t Target) Destination(opened deployer.Target) string {
	if d, ok := opened.(interface{ Destination() string }); ok {
		return d.Destination()
	}
	cluster := func(context string) string {
		if context == "" {
			return "the current Kubernetes context"
		}
		return "Kubernetes context " + context
	}
	switch {
	case t.K8s != nil:
		namespace := "its default namespace"
		if t.K8s.Namespace != "" {
			namespace = "namespace " + t.K8s.Namespace
		}
		return cluster(t.K8s.Context) + ", " + namespace
	case t.Fly != nil:
		return "Fly.io organization " + t.Fly.Org + ", region " + t.Fly.Region
	case t.Railway != nil:
		return "Railway project " + t.Railway.Project + ", environment " + t.Railway.Environment
	case t.DockerHost != nil:
		return fmt.Sprintf("Docker on %s@%s", t.DockerHost.User, net.JoinHostPort(t.DockerHost.Host, strconv.Itoa(cmp.Or(t.DockerHost.Port, 22))))
	case t.ArgoCD != nil:
		application := cmp.Or(t.ArgoCD.Application, t.Name, "with the name of the app")
		return "Argo CD application " + application + ", " + cluster(t.ArgoCD.Context)
	}
	return ""
}

// mayAdopt refuses to take over any app but the one called adopt.
func (t Target) mayAdopt(adopt, app string) error {
	switch {
	case adopt == "":
		return nil
	case t.ArgoCD != nil:
		return errors.New("with Argo CD there is nothing to take over: this target only changes the image of an app that is there already, whoever created it")
	case adopt != app:
		return fmt.Errorf("the app to take over is %q, but the app of this target is %q", adopt, app)
	}
	return nil
}

// mayReceive refuses to hand a password to a server its owner did not name. An SSH key needs no such check, because signing in with one does not reveal it.
func (t Target) mayReceive(creds Credentials, image string) error {
	_, password := creds.SSHPassword.Reveal()
	_, registry := creds.RegistryPassword.Reveal()
	var server string
	switch {
	case t.DockerHost != nil:
		registry = registry && t.DockerHost.Registry != nil
		if (password || registry) && !strings.EqualFold(creds.SSHHost, t.DockerHost.Host) {
			if creds.SSHHost == "" {
				return fmt.Errorf("the project file sends passwords to the server %q, but Credentials.SSHHost does not name the server they were given for", t.DockerHost.Host)
			}
			return fmt.Errorf("the project file sends passwords to the server %q, but they were given for %q", t.DockerHost.Host, creds.SSHHost)
		}
		if registry {
			server = t.DockerHost.Registry.Server
		}
	case t.Railway != nil:
		registry = registry && t.Railway.RegistryUser != ""
		if registry {
			named, err := reference.ParseNormalizedNamed(image)
			if err != nil {
				return fmt.Errorf("image %q: %w", image, err)
			}
			server = reference.Domain(named)
		}
	default:
		registry = false
	}
	if registry && registryName(server) != registryName(creds.RegistryServer) {
		return fmt.Errorf("the project file uses the registry password for %s, but it was given for %s", registryName(server), registryName(creds.RegistryServer))
	}
	return nil
}

func registryName(server string) string {
	switch server = strings.ToLower(server); server {
	case "", "index.docker.io", "registry-1.docker.io":
		return "docker.io"
	}
	return server
}

// open returns an untyped nil on error: a nil *k8s.Target inside the interface would not compare equal to nil.
func (t Target) open(creds Credentials, app deployer.App) (deployer.Target, error) {
	var (
		target deployer.Target
		err    error
	)
	if err := t.mayReceive(creds, app.Image); err != nil {
		return nil, err
	}
	switch {
	case t.K8s != nil:
		cfg := *t.K8s
		cfg.Kubeconfig, cfg.AllowExec, cfg.Adopt = creds.Kubeconfig, creds.AllowExec, creds.Adopt != ""
		target, err = k8s.New(cfg)
	case t.Fly != nil:
		cfg := *t.Fly
		cfg.Token, cfg.Adopt = creds.FlyToken, creds.Adopt != ""
		target, err = fly.New(cfg)
	case t.Railway != nil:
		cfg := *t.Railway
		cfg.Token, cfg.ProjectToken, cfg.TokenSource, cfg.Adopt = creds.RailwayToken, creds.RailwayProjectToken, creds.RailwayTokenSource, creds.Adopt != ""
		if cfg.RegistryUser != "" {
			// The caller may still change the image, so the target checks the server again.
			cfg.RegistryPass, cfg.RegistryServer = creds.RegistryPassword, registryName(creds.RegistryServer)
		}
		target, err = railway.New(cfg)
	case t.DockerHost != nil:
		cfg := *t.DockerHost
		cfg.PrivateKey, cfg.Passphrase, cfg.Password, cfg.Adopt = creds.SSHKey, creds.SSHPassphrase, creds.SSHPassword, creds.Adopt != ""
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
	case t.ArgoCD != nil:
		cfg := *t.ArgoCD
		// Named here, so that Destination can say which one it is.
		cfg.Application = cmp.Or(cfg.Application, app.Name)
		cfg.Kubeconfig, cfg.AllowExec = creds.Kubeconfig, creds.AllowExec
		target, err = argocd.New(cfg)
	default:
		err = errors.New("no platform is set")
	}
	if err != nil {
		return nil, err
	}
	return target, nil
}

func (f *File) app(t Target, creds Credentials) deployer.App {
	app := f.App.App
	app.Name = cmp.Or(t.Name, app.Name)
	app.Env = maps.Clone(app.Env)
	if len(t.Env) > 0 && app.Env == nil {
		app.Env = map[string]string{}
	}
	maps.Copy(app.Env, t.Env)
	if t.Command != nil {
		app.Command = t.Command
	}
	if t.ReleaseCommand != nil {
		app.ReleaseCommand = t.ReleaseCommand
	}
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
