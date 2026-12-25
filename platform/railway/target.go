// Package railway deploys an app as a service in one environment of a Railway project.
//
// A deploy is one environmentApplyChangeSet request: image, settings, variables and ownership travel together, and Railway refuses it if the environment's configEtag moved after the plan was made. Railway marks that request experimental. Its JSON form is taken from Railway's own CLI, and api.go and changeset.go name the source of every shape.
//
// # One environment
//
// Every request that changes something names one environment and one service. If changes made in the dashboard are waiting to be deployed there, the package refuses to write, because Railway would ship them in the same step. It looks right before it applies, but Railway offers no way to make that look and the apply one step. A change staged in between would go out too; Apply then reports it as an error.
//
// # Ownership
//
// The environment records which configuration owns a service. This package claims each app under the name "nsgo-deployer.<app>" and touches nothing owned by anyone else. What it set last, by name and never by value, is kept in the message of the change set in the environment's history.
//
// # Variables
//
// Railway lets everyone with access read variables back unless they are sealed. A plan shows old and new values only for names in App.Env, and everything else is masked. The value of a sealed variable is unknown here too, so it cannot be removed from log lines.
package railway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"

	"github.com/nsgo-dev/nsgo-deployer"
)

// Config is one environment of one Railway project.
type Config struct {
	Token deployer.Secret `json:"-"`
	// TokenSource gives an account token that does not last, as a login does. It is asked before every request and used in place of Token.
	TokenSource    func(context.Context) (deployer.Secret, error) `json:"-"`
	ProjectToken   bool                                           `json:"-"`                      // Token is a project token, which Railway takes in a different header
	Project        string                                         `json:"project"`                // project ID
	Environment    string                                         `json:"environment"`            // name or ID
	Region         string                                         `json:"region,omitempty"`       // such as "us-west2"; empty keeps the current one, or Railway's default
	Public         bool                                           `json:"public,omitempty"`       // give the app a generated Railway domain; needs App.Port
	RegistryUser   string                                         `json:"registryUser,omitempty"` // for a private image
	RegistryServer string                                         `json:"-"`                      // the registry RegistryPass is for, such as "ghcr.io" or "docker.io"; required with it, and it is sent nowhere else
	RegistryPass   deployer.Secret                                `json:"-"`                      // left out, the one on Railway is kept, but never for another registry
	Adopt          bool                                           `json:"-"`                      // take over a service nobody owns
	Transport      http.RoundTripper                              `json:"-"`                      // nil is http.DefaultTransport
}

// Target deploys to one environment. It is safe for concurrent use.
type Target struct {
	cfg Config
	api client

	mu  sync.Mutex
	env string // the ID behind cfg.Environment, once known
}

var _ deployer.Target = (*Target)(nil)

func (t *Target) destination() string {
	return "Railway project " + t.cfg.Project + ", environment " + t.cfg.Environment
}

// Format implements fmt.Formatter for every verb, because the fields hold the token.
func (t *Target) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.destination()) }

// LogValue implements slog.LogValuer.
func (t *Target) LogValue() slog.Value { return slog.StringValue(t.destination()) }

// New returns a Target. It sends nothing.
func New(cfg Config) (*Target, error) {
	token, _ := cfg.Token.Reveal()
	var errs []error
	switch {
	case cfg.TokenSource != nil && (token != "" || cfg.ProjectToken):
		errs = append(errs, errors.New("a token source takes the place of a token"))
	case cfg.TokenSource == nil && token == "":
		errs = append(errs, errors.New("a token is required"))
	}
	if cfg.Project == "" {
		errs = append(errs, errors.New("a project ID is required"))
	}
	if cfg.Environment == "" {
		errs = append(errs, errors.New("an environment is required"))
	}
	if pass, ok := cfg.RegistryPass.Reveal(); ok && (pass == "" || cfg.RegistryUser == "" || cfg.RegistryServer == "") {
		errs = append(errs, errors.New("a registry password needs a value, a registry user and the registry it is for"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("railway: %w", err)
	}
	return &Target{cfg: cfg, api: newClient(cfg, token)}, nil
}

// environment returns the ID of the configured environment.
func (t *Target) environment(ctx context.Context) (string, error) {
	t.mu.Lock()
	id := t.env
	t.mu.Unlock()
	if id != "" {
		return id, nil
	}
	find := t.findEnvironment
	if t.cfg.ProjectToken {
		find = t.tokenEnvironment
	}
	id, err := find(ctx)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.env = id
	return id, nil
}

func (t *Target) findEnvironment(ctx context.Context) (string, error) {
	var out struct {
		Project struct {
			Environments connection[named] `json:"environments"`
		} `json:"project"`
	}
	if err := t.api.do(ctx, opEnvironments, map[string]any{"project": t.cfg.Project}, &out); err != nil {
		return "", err
	}
	var id string
	for _, e := range out.Project.Environments.nodes() {
		if e.ID == t.cfg.Environment {
			return e.ID, nil
		}
		if e.Name == t.cfg.Environment {
			if id != "" {
				return "", fmt.Errorf("railway: the project has two environments named %q; use the ID", e.Name)
			}
			id = e.ID
		}
	}
	if id == "" {
		return "", fmt.Errorf("railway: the project has no environment %q", t.cfg.Environment)
	}
	return id, nil
}

// tokenEnvironment asks which environment a project token belongs to. A token for staging in a production config must stop here, not deploy to staging.
func (t *Target) tokenEnvironment(ctx context.Context) (string, error) {
	var out struct {
		Token struct {
			ProjectID   string `json:"projectId"`
			Environment named  `json:"environment"`
		} `json:"projectToken"`
	}
	if err := t.api.do(ctx, opToken, nil, &out); err != nil {
		return "", err
	}
	env := out.Token.Environment
	if out.Token.ProjectID != t.cfg.Project {
		return "", errors.New("railway: the project token belongs to another project")
	}
	if env.ID == "" || env.ID != t.cfg.Environment && env.Name != t.cfg.Environment {
		return "", fmt.Errorf("railway: the project token is for environment %q, not %q", env.Name, t.cfg.Environment)
	}
	return env.ID, nil
}
