// Package deployer puts a container image onto a platform through that platform's own API.
//
// Build a target from one of the platform packages, ask it for a [Plan], show the plan, and apply it. A plan changes nothing until [Plan.Apply] runs. State lives on the platform, never in a file of this library, so planning again is always the way to recover from a crash or a failed deploy.
package deployer

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Target is one place to deploy to.
type Target interface {
	// Plan compares app with what is running and returns the changes that would make them match.
	Plan(ctx context.Context, app App) (*Plan, error)
	// PlanRollback returns the changes that bring back an earlier release. It uses today's secrets: a rollback never restores an old secret value. It runs no release command, and warns if one has run since that release. With Argo CD only the image goes back.
	PlanRollback(ctx context.Context, app, release string) (*Plan, error)
	// PlanDestroy returns the changes that remove app. A platform that keeps an app as one thing, as Fly.io and Railway do, removes what others added to it too. With Argo CD the app is removed in Git and not from here, and the error is errors.ErrUnsupported.
	PlanDestroy(ctx context.Context, app string) (*Plan, error)
	// Status reports what is running now. An app that was never deployed is Absent, not an error.
	Status(ctx context.Context, app string) (Status, error)
	// Releases lists the releases the platform still knows, newest first.
	Releases(ctx context.Context, app string) ([]Release, error)
	// Logs yields log lines. An error ends the sequence. An app that is not deployed has no lines, which is not an error, and following ends when the app is destroyed.
	Logs(ctx context.Context, app string, opts LogOptions) iter.Seq2[LogLine, error]
}

// App is what every platform supports. Everything else is in the target's own Config. With Argo CD the manifests in Git say everything but the image, and a plan warns about what is set here and left out.
type App struct {
	Name    string            `json:"name"`
	Image   string            `json:"image"`             // a digest is best; a tag can move
	Env     map[string]string `json:"env,omitempty"`     // readable by anyone who can read the deployment
	Secrets map[string]Secret `json:"-"`                 // a zero Secret keeps the value already on the platform
	Command []string          `json:"command,omitempty"` // replaces the image's CMD and keeps its ENTRYPOINT, except on Railway, which replaces both; one argument per element, and no shell reads it. Empty leaves it to the image. As readable as Env. A Target that cannot set it has to refuse it or warn
	// ReleaseCommand runs once with the new image, variables and secrets, before anything of the new release starts; typically it migrates a database. It has the form of Command and replaces the same as that. It runs with every new release, so it has to be safe to repeat, and what runs already goes on until it has succeeded, so that has to work with what it changed. A rollback runs none. A Target that cannot run it has to refuse it or warn.
	ReleaseCommand []string `json:"releaseCommand,omitempty"`
	Port           int      `json:"port,omitempty"`       // 0 is a worker without a port; otherwise PORT is set too
	HealthPath     string   `json:"healthPath,omitempty"` // the platform's HTTP check on this path must pass; needs Port
	Replicas       *int     `json:"replicas,omitempty"`   // nil keeps the current count, or 1 on the first deploy; 0 stops the app, except on Railway and with Argo CD, whose Plan then returns an error that is errors.ErrUnsupported
}

var (
	appName = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// maxNameLen leaves room for the suffixes targets add within the 63 characters a DNS label allows.
const maxNameLen = 40

// ValidateName reports whether name can be used for an app on every platform.
func ValidateName(name string) error {
	if len(name) > maxNameLen || !appName.MatchString(name) {
		return fmt.Errorf("app name %q must be 1 to %d lowercase letters, digits or hyphens, start with a letter and not end with a hyphen", name, maxNameLen)
	}
	return nil
}

// Validate reports every problem that can be found without asking a platform.
func (a App) Validate() error {
	var errs []error
	if err := ValidateName(a.Name); err != nil {
		errs = append(errs, err)
	}
	if a.Image == "" {
		errs = append(errs, errors.New("image is required"))
	}
	errs = append(errs, checkCommand("command", a.Command), checkCommand("release command", a.ReleaseCommand))
	if a.Port < 0 || a.Port > 65535 {
		errs = append(errs, fmt.Errorf("port %d is out of range", a.Port))
	}
	if a.HealthPath != "" {
		if a.Port == 0 {
			errs = append(errs, errors.New("a health path needs a port"))
		}
		if a.HealthPath[0] != '/' {
			errs = append(errs, fmt.Errorf("health path %q must start with /", a.HealthPath))
		}
	}
	if a.Replicas != nil && *a.Replicas < 0 {
		errs = append(errs, fmt.Errorf("replicas %d is negative", *a.Replicas))
	}
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		if !envName.MatchString(k) {
			errs = append(errs, fmt.Errorf("env name %q is not valid", k))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(a.Secrets)) {
		if !envName.MatchString(k) {
			errs = append(errs, fmt.Errorf("secret name %q is not valid", k))
		}
		if _, dup := a.Env[k]; dup {
			errs = append(errs, fmt.Errorf("%s is both an env variable and a secret", k))
		}
		// An unset variable in the caller's environment must not blank a live secret.
		if v, ok := a.Secrets[k].Reveal(); ok && v == "" {
			errs = append(errs, fmt.Errorf("secret %s is empty; leave its value out to keep the one on the platform", k))
		}
	}
	return errors.Join(errs...)
}

// checkCommand reports what is wrong with a command that the errors call name.
func checkCommand(name string, args []string) error {
	var errs []error
	if len(args) > 0 && args[0] == "" {
		errs = append(errs, fmt.Errorf("the %s starts with an empty argument", name))
	}
	for i, arg := range args {
		// A program gets its arguments as C strings, so it would see only the part before the NUL, if it started at all.
		if strings.ContainsRune(arg, 0) {
			errs = append(errs, fmt.Errorf("argument %d of the %s contains a NUL byte", i+1, name))
		}
	}
	return errors.Join(errs...)
}

// RuntimeEnv returns the plain variables the container gets: Env, plus PORT when a port is set and neither Env nor Secrets defines it.
func (a App) RuntimeEnv() map[string]string {
	env := maps.Clone(a.Env)
	if env == nil {
		env = map[string]string{}
	}
	if a.Port != 0 {
		_, inEnv := env["PORT"]
		_, inSecrets := a.Secrets["PORT"]
		if !inEnv && !inSecrets {
			env["PORT"] = strconv.Itoa(a.Port)
		}
	}
	return env
}

// State is the overall condition of an app.
type State string

const (
	Absent   State = "absent"
	Updating State = "updating"
	Running  State = "running"
	Idle     State = "idle" // stopped or sleeping, and nothing is wrong
	Failing  State = "failing"
)

// Status is what is running now.
type Status struct {
	State    State
	Release  string
	Image    string
	Ready    int
	Wanted   int
	URLs     []string
	Problems []string // the platform's own words
	// NewerFailed says that a release newer than Release failed and Release still serves. State and Problems are then about the newer one.
	NewerFailed bool
}

// Release is one running configuration. Scaling or a route change does not make a new one.
type Release struct {
	ID         string // opaque; its format differs per platform
	Image      string
	Time       time.Time
	Current    bool
	Healthy    bool   // it became healthy at least once; false also means unknown
	NoRollback string // why this release cannot be restored; empty if it can
}

// LogOptions selects log lines.
type LogOptions struct {
	Follow bool
	Since  time.Time // zero means everything the platform still has
}

// LogLine is one line of output.
type LogLine struct {
	Time     time.Time
	Instance string // pod, Machine or container
	Text     string
}

var (
	// ErrStale means the live state moved after the plan was made. Plan again.
	ErrStale = errors.New("live state changed since the plan was made")
	// ErrNotOwned means a resource with the same name exists and this library did not create it.
	ErrNotOwned = errors.New("resource exists and was not created by this library")
	// ErrAdoptable is an ErrNotOwned that the Adopt setting of the platform's Config lifts: planned again with it, the app is taken over. A plain ErrNotOwned stays.
	ErrAdoptable = fmt.Errorf("%w", ErrNotOwned)
	// ErrUnhealthy means the new release did not become healthy.
	ErrUnhealthy = errors.New("the new release did not become healthy")
	// ErrReleaseCommand means that App.ReleaseCommand failed or could not run. Nothing of the new release was started, and what ran before still runs.
	ErrReleaseCommand = errors.New("the release command failed")
	// ErrPending means that the change is made but is not running yet, because it waits for something outside this library, such as somebody who merges a pull request. Nothing failed. A Target puts the reason before it, as in "the pull request waits to be merged: %w".
	ErrPending = errors.New("the change is made but not deployed yet")
	// ErrPlanUsed means Apply was called twice on one plan.
	ErrPlanUsed = errors.New("plan was already applied")
	// ErrNoRelease means the release asked for does not exist or cannot be restored.
	ErrNoRelease = errors.New("release is not available")
)
