// Package argocd deploys an app that Argo CD manages. It changes the app's image in the Git repository Argo CD reads, and follows the rollout until the app is healthy.
//
// Nothing else is changed: everything but the image stays as the manifests say, and the only write to the cluster asks Argo CD to look at Git now. The commit is made with the person's own git, so it has their name, their signature and their access.
package argocd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/nsgo-dev/nsgo-deployer/platform/k8s"
)

// Config says which Argo CD Application deploys the app, and which repository may be changed for it.
type Config struct {
	Repository           string `json:"repository"`                     // the Git repository the Application deploys from, by https or ssh; git talks to no other
	Context              string `json:"context,omitempty"`              // a kubeconfig context; empty is the current one
	Application          string `json:"application,omitempty"`          // empty is the app's name
	ApplicationNamespace string `json:"applicationNamespace,omitempty"` // where the Application is; empty is argocd
	Deployment           string `json:"deployment,omitempty"`           // the Deployment that runs the app; empty is the one with the app's name, or the only one
	PullRequest          bool   `json:"pullRequest,omitempty"`          // open a pull request instead of committing to the branch

	Kubeconfig string       `json:"-"` // empty: KUBECONFIG, the default file, then in-cluster
	AllowExec  bool         `json:"-"` // let a non-default Kubeconfig run its helper program; this is not a sandbox
	REST       *rest.Config `json:"-"` // the caller's own connection; wins over Kubeconfig and Context
}

// Target deploys through one Application. The caller needs to read Applications, AppProjects and ImageUpdaters where the Application is and, where the app runs, Deployments, ReplicaSets, Pods, their logs, Events and Secrets. With the right to patch Applications a deploy does not have to wait for Argo CD's next look at Git.
type Target struct {
	cfg             Config
	address         address // of the repository; its host is empty if none is set
	context, server string  // for Destination
	conn            *rest.Config
	client          dynamic.Interface
	red             *redact.Redactor // hides the credentials of the connection
	clock           clock
}

var _ deployer.Target = (*Target)(nil)

// clock is the time of the wait, so that a test does not have to live through it.
type clock struct {
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

var realClock = clock{time.Now, func(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}}

// New checks cfg and prepares a connection. It contacts neither the cluster nor the repository. A missing Repository is an error only in Plan, which can say what it is.
func New(cfg Config) (*Target, error) {
	cfg.ApplicationNamespace = cmp.Or(cfg.ApplicationNamespace, "argocd")
	if cfg.Application != "" {
		if errs := validation.IsDNS1123Subdomain(cfg.Application); len(errs) > 0 {
			return nil, fmt.Errorf("application %q: %s", cfg.Application, strings.Join(errs, "; "))
		}
	}
	if errs := validation.IsDNS1123Label(cfg.ApplicationNamespace); len(errs) > 0 {
		return nil, fmt.Errorf("applicationNamespace %q: %s", cfg.ApplicationNamespace, strings.Join(errs, "; "))
	}
	if cfg.Deployment != "" && deployer.ValidateName(cfg.Deployment) != nil {
		return nil, errDeployment(cfg.Deployment)
	}
	t := &Target{cfg: cfg, clock: realClock}
	if cfg.Repository != "" {
		var err error
		if t.address, err = checkAddress(cfg.Repository); err != nil {
			return nil, err
		}
	}
	conn, context, _, err := kube.Connect(kube.Config{Kubeconfig: cfg.Kubeconfig, Context: cfg.Context, AllowExec: cfg.AllowExec, REST: cfg.REST})
	if err != nil {
		return nil, err
	}
	t.conn, t.context, t.server = conn, context, conn.Host
	t.red = redact.New(t.private()...)
	t.client, err = dynamic.NewForConfig(conn)
	return t, err
}

func errDeployment(name string) error {
	return fmt.Errorf("deployment %q must be 1 to 40 lowercase letters, digits or hyphens, start with a letter and not end with a hyphen", name)
}

// Destination names the Application, its Deployment if the Config does, the cluster and the repository this target is bound to. As with Kubernetes, the context may come from the kubeconfig, so this is what to show a person, and not the Config. It makes no request.
func (t *Target) Destination() string {
	application := "of the app in namespace " + t.cfg.ApplicationNamespace
	if t.cfg.Application != "" {
		application = t.cfg.ApplicationNamespace + "/" + t.cfg.Application
	}
	if t.cfg.Deployment != "" {
		application += ", Deployment " + t.cfg.Deployment
	}
	server := t.server
	if i := strings.LastIndex(server, "@"); i >= 0 { // a password in the address
		scheme, _, ok := strings.Cut(server, "://")
		server = server[i+1:]
		if ok {
			server = scheme + "://" + server
		}
	}
	cluster := "Kubernetes at " + server
	if t.context != "" {
		cluster = fmt.Sprintf("Kubernetes context %s at %s", t.context, server)
	}
	if t.address.host == "" {
		return fmt.Sprintf("Argo CD application %s, %s", application, cluster)
	}
	return fmt.Sprintf("Argo CD application %s, %s, repository %s", application, cluster, t.address.name())
}

// Format implements fmt.Formatter for every verb, because the fields hold credentials.
func (t *Target) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.Destination()) }

// LogValue implements slog.LogValuer.
func (t *Target) LogValue() slog.Value { return slog.StringValue(t.Destination()) }

// PlanDestroy implements deployer.Target. It always fails.
func (t *Target) PlanDestroy(context.Context, string) (*deployer.Plan, error) {
	return nil, fmt.Errorf("argocd: remove the app's Application and its manifests from Git instead: %w", errors.ErrUnsupported)
}

// Status implements deployer.Target. The app is what its Deployment does; what Argo CD says is among the problems, or makes the app Updating while it is about to change.
func (t *Target) Status(ctx context.Context, app string) (deployer.Status, error) {
	s, err := t.status(ctx, app)
	return s, t.mask().error(err)
}

func (t *Target) status(ctx context.Context, app string) (deployer.Status, error) {
	none := deployer.Status{State: deployer.Absent}
	a, r, k, err := t.find(ctx, app)
	if err != nil || a == nil {
		return none, err
	}
	s, err := k.Status(ctx, r.Name)
	if err != nil {
		return none, err
	}
	m := t.mask(r)
	for _, u := range a.Status.Summary.ExternalURLs {
		s.URLs = append(s.URLs, m.text(u))
	}
	last := a.Status.OperationState
	if s.State == deployer.Running || s.State == deployer.Idle {
		differs := a.status(r) == "OutOfSync"
		switch {
		case a.Operation == nil && last.failed() && differs && !last.applied(r): // the sync failed before the Deployment got the new release
			s.State, s.NewerFailed = deployer.Failing, true
		case a.Operation != nil || differs:
			s.State = deployer.Updating
		}
	}
	said := false
	for _, c := range a.Status.Conditions {
		if c.bad() {
			s.Problems = append(s.Problems, "Argo CD: "+c.Type+": "+m.message(ctx, c.Message))
			said = said || c.Type == "SyncError"
		}
	}
	if last.failed() && !said {
		s.Problems = append(s.Problems, "Argo CD: the last sync failed: "+m.message(ctx, last.Message))
	}
	if s.State == deployer.Running && a.Status.Health.Status == "Degraded" {
		s.Problems = append(s.Problems, fmt.Sprintf("Argo CD: %s is Degraded, but %s runs; look at its other resources in Argo CD", a, r))
	}
	return s, nil
}

// find returns the Application of app, its Deployment, and what reads that. All are nil if there is no such Application.
func (t *Target) find(ctx context.Context, app string) (*application, resource, *k8s.Target, error) {
	a, err := t.load(ctx, app)
	if err != nil || a == nil {
		return nil, resource{}, nil, err
	}
	r, err := a.pick(app, t.cfg.Deployment)
	if err != nil {
		return nil, resource{}, nil, err
	}
	k, err := t.k8s(r.Namespace)
	return a, r, k, err
}

// Releases implements deployer.Target. The releases are the ReplicaSets the cluster still has, because neither Git nor Argo CD keeps a list of images. Whether an earlier one was healthy is unknown.
func (t *Target) Releases(ctx context.Context, app string) ([]deployer.Release, error) {
	all, err := t.releases(ctx, app)
	return all, t.mask().error(err)
}

func (t *Target) releases(ctx context.Context, app string) ([]deployer.Release, error) {
	a, r, k, err := t.find(ctx, app)
	if err != nil || a == nil {
		return nil, err
	}
	all, err := k.Releases(ctx, r.Name)
	if err != nil {
		return nil, err
	}
	who := map[string]string{} // by repository
	for i := range all {
		one := &all[i]
		repository, tag, digest := split(one.Image)
		if _, ok := who[repository]; !ok {
			if who[repository], _, err = t.updater(ctx, a, repository); err != nil {
				return nil, err
			}
		}
		one.NoRollback = ""
		switch {
		case one.Current: // Git may name a newer image that never got into the cluster
		case who[repository] != "":
			one.NoRollback = who[repository] + " chooses the version of this image"
		case tag == "" && digest == "":
			one.NoRollback = "its image has neither a tag nor a digest"
		}
	}
	return all, nil
}

// Logs implements deployer.Target.
func (t *Target) Logs(ctx context.Context, app string, opts deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		a, r, k, err := t.find(ctx, app)
		if err != nil {
			yield(deployer.LogLine{}, t.mask().error(err))
			return
		}
		if a == nil {
			return
		}
		for l, err := range k.Logs(ctx, r.Name, opts) {
			if !yield(l, err) {
				return
			}
		}
	}
}
