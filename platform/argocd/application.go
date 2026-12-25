package argocd

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/nsgo-dev/nsgo-deployer"
)

var (
	applications = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	projects     = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "appprojects"}
	updaters     = schema.GroupVersionResource{Group: "argocd-image-updater.argoproj.io", Version: "v1alpha1", Resource: "imageupdaters"}
	deployments  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	replicaSets  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	pods         = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	secrets      = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

const (
	refreshAnnotation = "argocd.argoproj.io/refresh"
	skipAnnotation    = "argocd.argoproj.io/skip-reconcile"
	updaterAnnotation = "argocd-image-updater.argoproj.io/image-list"
)

// application is what matters here of an Application, as pkg/apis/application/v1alpha1/types.go of Argo CD v3.4.4 has it.
type application struct {
	Metadata metav1.ObjectMeta `json:"metadata"`
	Spec     struct {
		Project        string         `json:"project"`
		Source         appSource      `json:"source"`
		Sources        []appSource    `json:"sources"`
		SourceHydrator map[string]any `json:"sourceHydrator"`
		Destination    struct {
			Server string `json:"server"`
			Name   string `json:"name"`
		} `json:"destination"`
		SyncPolicy struct {
			Automated *struct {
				Enabled *bool `json:"enabled"`
			} `json:"automated"`
		} `json:"syncPolicy"`
	} `json:"spec"`
	Operation *operation `json:"operation"` // a sync that was asked for or is running
	Status    struct {
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
		Health struct {
			Status string `json:"status"`
		} `json:"health"`
		Resources  []resource  `json:"resources"`
		Conditions []condition `json:"conditions"`
		History    []struct {
			Revision string `json:"revision"`
		} `json:"history"` // oldest first
		ReconciledAt string `json:"reconciledAt"`
		SourceType   string `json:"sourceType"`
		Summary      struct {
			ExternalURLs []string `json:"externalURLs"`
		} `json:"summary"`
		ControllerNamespace string         `json:"controllerNamespace"`
		OperationState      operationState `json:"operationState"` // of the running sync or the last one
	} `json:"status"`

	Source any `json:"-"` // spec.source with everything in it
}

type appSource struct {
	RepoURL        string         `json:"repoURL"`
	Path           string         `json:"path"`
	TargetRevision string         `json:"targetRevision"`
	Chart          string         `json:"chart"`
	Helm           map[string]any `json:"helm"`
	Plugin         map[string]any `json:"plugin"`
	Kustomize      struct {
		Images     []string `json:"images"`
		NamePrefix string   `json:"namePrefix"`
		NameSuffix string   `json:"nameSuffix"`
	} `json:"kustomize"`
	Directory struct {
		Recurse bool   `json:"recurse"`
		Include string `json:"include"`
		Exclude string `json:"exclude"`
	} `json:"directory"`
}

type resource struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Status    string `json:"status"` // Synced, OutOfSync or Unknown
}

func (r resource) String() string { return r.Kind + "/" + r.Name }

func (r resource) isDeployment() bool { return r.Group == "apps" && r.Kind == "Deployment" }

type condition struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// bad reports whether Argo CD cannot go on because of it. The other types are warnings.
func (c condition) bad() bool {
	return slices.Contains([]string{"SyncError", "ComparisonError", "InvalidSpecError", "UnknownError"}, c.Type)
}

type operation struct {
	Sync struct {
		Revision string `json:"revision"`
	} `json:"sync"`
}

type operationState struct {
	Phase      string    `json:"phase"`
	Message    string    `json:"message"`
	StartedAt  string    `json:"startedAt"`
	RetryCount int64     `json:"retryCount"`
	Operation  operation `json:"operation"`
	SyncResult struct {
		Revision  string `json:"revision"`
		Resources []struct {
			Kind      string `json:"kind"`
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
			Status    string `json:"status"`
			Message   string `json:"message"`
			HookPhase string `json:"hookPhase"`
			SyncPhase string `json:"syncPhase"`
		} `json:"resources"`
	} `json:"syncResult"`
}

func (s operationState) failed() bool { return s.Phase == "Failed" || s.Phase == "Error" }

// applied reports whether the sync got as far as r. A Deployment can differ from Git all the same, for example in the number of replicas an autoscaler sets.
func (s operationState) applied(r resource) bool {
	for _, one := range s.SyncResult.Resources {
		if one.Kind == r.Kind && one.Namespace == r.Namespace && one.Name == r.Name && one.Status == "Synced" {
			return true
		}
	}
	return false
}

func (a *application) String() string {
	return "Application " + a.Metadata.Namespace + "/" + a.Metadata.Name
}

// syncing is the commit of the sync that is running or was the last one.
func (a *application) syncing() string {
	s := a.Status.OperationState
	revision := cmp.Or(s.SyncResult.Revision, s.Operation.Sync.Revision)
	if a.Operation != nil && a.Operation.Sync.Revision != "" && revision == "" {
		return a.Operation.Sync.Revision
	}
	return revision
}

// blocked reports whether a sync has begun and a sync window has closed since. Argo CD neither goes on with it nor terminates it before the window opens (SyncAppState in controller/sync.go v3.4.4).
func (a *application) blocked() bool {
	return a.Operation != nil && strings.HasPrefix(a.Status.OperationState.Message, "Sync operation blocked by sync window")
}

func (a *application) automated() bool {
	auto := a.Spec.SyncPolicy.Automated
	return auto != nil && (auto.Enabled == nil || *auto.Enabled)
}

// status is what Argo CD says about r. It is empty if the Application does not have it.
func (a *application) status(r resource) string {
	for _, s := range a.Status.Resources {
		if s.Group == r.Group && s.Kind == r.Kind && s.Namespace == r.Namespace && s.Name == r.Name {
			return s.Status
		}
	}
	return ""
}

// applicationName is the name of the Application that deploys app.
func (t *Target) applicationName(app string) string { return cmp.Or(t.cfg.Application, app) }

// load returns nil if the Application does not exist.
func (t *Target) load(ctx context.Context, app string) (*application, error) {
	if err := deployer.ValidateName(app); err != nil {
		return nil, err
	}
	u, err := t.client.Resource(applications).Namespace(t.cfg.ApplicationNamespace).Get(ctx, t.applicationName(app), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a := &application{}
	if err := decode(u, a); err != nil {
		return nil, err
	}
	a.Source, _, _ = unstructured.NestedFieldNoCopy(u.Object, "spec", "source")
	return a, nil
}

func decode(u *unstructured.Unstructured, into any) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, into)
}

// refuse returns why this library cannot deploy through a, or nil.
func (a *application) refuse() error {
	s := a.Spec.Source
	no := func(why string) error { return fmt.Errorf("%s %s", a, why) }
	switch {
	case a.Metadata.DeletionTimestamp != nil:
		return no("is being deleted")
	case a.Metadata.Annotations[skipAnnotation] == "true":
		return no("is switched off with the annotation " + skipAnnotation + ", so a commit would change nothing")
	case a.Spec.SourceHydrator != nil:
		return no("uses a source hydrator, which is not supported")
	case len(a.Spec.Sources) > 0:
		return no("has several sources, which is not supported")
	case s.Chart != "" || strings.HasPrefix(s.RepoURL, "oci://"):
		return no("deploys a chart from a registry and no files in Git, which is not supported")
	case s.Plugin != nil || a.Status.SourceType == "Plugin":
		return no("uses a plugin, which is not supported")
	case s.Helm != nil || a.Status.SourceType == "Helm":
		return no("uses Helm, and only Kustomize and plain manifests are supported")
	case a.Status.SourceType == "":
		return no("was not compared with Git by Argo CD yet; look at it in Argo CD first")
	case a.Status.SourceType != "Kustomize" && a.Status.SourceType != "Directory":
		return no(fmt.Sprintf("is of the type %q, and only Kustomize and plain manifests are supported", a.Status.SourceType))
	}
	if d := a.Spec.Destination; d.Server != "https://kubernetes.default.svc" && d.Name != "in-cluster" {
		return no("deploys to another cluster than the one Argo CD runs in, which is not supported")
	}
	return nil
}

// checkRepository checks that a deploys from the repository this target may change. Nothing here contacts it.
func (t *Target) checkRepository(a *application) error {
	there := cmp.Or(repositoryName(a.Spec.Source.RepoURL), "an address that is no https or ssh Git address")
	switch {
	case t.address.host == "":
		return fmt.Errorf("argocd: repository is missing; %s deploys from %s", a, there)
	case !t.address.same(a.Spec.Source.RepoURL):
		return fmt.Errorf("argocd: repository is %s, but %s deploys from %s", t.address.name(), a, there)
	}
	return nil
}

// files says which files Argo CD reads.
func (a *application) files() (source, error) {
	s := a.Spec.Source
	dir := path.Clean(s.Path)
	if path.IsAbs(dir) || dir == ".." || strings.HasPrefix(dir, "../") {
		return source{}, fmt.Errorf("%s reads %q, which is outside the repository", a, s.Path)
	}
	if dir == "." {
		dir = ""
	}
	return source{
		path: dir, kustomize: a.Status.SourceType == "Kustomize", recurse: s.Directory.Recurse, include: s.Directory.Include, exclude: s.Directory.Exclude,
		application: a.Metadata.Name, namespace: a.Metadata.Namespace, overrides: s.Kustomize.Images, prefix: s.Kustomize.NamePrefix, suffix: s.Kustomize.NameSuffix,
		has: func(kind, name string) bool {
			return slices.ContainsFunc(a.Status.Resources, func(r resource) bool { return r.Kind == kind && r.Name == name })
		},
	}, nil
}

// pick chooses the Deployment that runs app.
func (a *application) pick(app, setting string) (resource, error) {
	var all []resource
	var names []string
	for _, r := range a.Status.Resources {
		if r.isDeployment() {
			all, names = append(all, r), append(names, r.Name)
		}
	}
	slices.Sort(names)
	named := func(name string) []resource {
		return slices.DeleteFunc(slices.Clone(all), func(r resource) bool { return r.Name != name })
	}
	found := named(cmp.Or(setting, app))
	switch {
	case len(all) == 0 && slices.ContainsFunc(a.Status.Resources, func(r resource) bool { return r.Group == applications.Group && r.Kind == "Application" }):
		return resource{}, fmt.Errorf("%s has no Deployment; it manages other Applications: deploy one of those", a)
	case len(all) == 0:
		return resource{}, fmt.Errorf("%s has no Deployment, and only Deployments are supported", a)
	case setting != "" && len(found) == 0:
		return resource{}, fmt.Errorf("%s has no Deployment %q; it has %s", a, setting, some(names))
	case len(found) == 0 && len(all) == 1:
		found = all
	case len(found) == 0:
		return resource{}, fmt.Errorf("%s has several Deployments: %s; name the one that runs this app in the target's deployment setting", a, some(names))
	case len(found) > 1:
		return resource{}, fmt.Errorf("%s has a Deployment %s in more than one namespace, which is not supported", a, found[0].Name)
	}
	if deployer.ValidateName(found[0].Name) != nil {
		return resource{}, errDeployment(found[0].Name)
	}
	return found[0], nil
}

// updater names what chooses the versions of an image by itself, or returns "". known is false if the rights to find out are missing.
//
// From argocd-image-updater v1.2.1: a resource selects Applications of its own namespace by name and labels (FilterApplicationsForUpdate). It uses only the most specific reference that fits; here every one counts, which errs towards refusing. Versions before 1.0 have no such resource and go by the annotation alone.
func (t *Target) updater(ctx context.Context, a *application, repository string) (name string, known bool, err error) {
	chooses := func(image string) bool {
		r, _, _ := split(strings.TrimSpace(image))
		return normal(r) == normal(repository)
	}
	annotated := false
	for image := range strings.SplitSeq(a.Metadata.Annotations[updaterAnnotation], ",") {
		if _, after, ok := strings.Cut(image, "="); ok && !strings.ContainsAny(image[:len(image)-len(after)-1], ":/") {
			image = after
		}
		annotated = annotated || strings.TrimSpace(image) != "" && chooses(image)
	}
	all, err := t.client.Resource(updaters).Namespace(a.Metadata.Namespace).List(ctx, metav1.ListOptions{})
	switch {
	case apierrors.IsNotFound(err) && annotated:
		return "the image updater, asked by the annotation " + updaterAnnotation + ",", true, nil
	case apierrors.IsNotFound(err):
		return "", true, nil
	case apierrors.IsForbidden(err):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	for i := range all.Items {
		var u struct {
			Spec struct {
				ApplicationRefs []struct {
					NamePattern    string                `json:"namePattern"`
					LabelSelectors *metav1.LabelSelector `json:"labelSelectors"`
					UseAnnotations bool                  `json:"useAnnotations"`
					Images         []struct {
						ImageName string `json:"imageName"`
					} `json:"images"`
				} `json:"applicationRefs"`
			} `json:"spec"`
		}
		if err := decode(&all.Items[i], &u); err != nil {
			return "", false, err
		}
		for _, ref := range u.Spec.ApplicationRefs {
			if ok, _ := path.Match(ref.NamePattern, a.Metadata.Name); !ok {
				continue
			}
			if ref.LabelSelectors != nil {
				s, err := metav1.LabelSelectorAsSelector(ref.LabelSelectors)
				if err != nil || !s.Matches(labels.Set(a.Metadata.Labels)) {
					continue
				}
			}
			found := ref.UseAnnotations && annotated
			for _, image := range ref.Images {
				found = found || !ref.UseAnnotations && chooses(image.ImageName)
			}
			if found {
				return "ImageUpdater " + all.Items[i].GetNamespace() + "/" + all.Items[i].GetName(), true, nil
			}
		}
	}
	return "", true, nil
}

// project returns whether syncs are limited to certain times and whether every commit has to be signed. known is false if the rights to find out are missing.
func (t *Target) project(ctx context.Context, a *application) (windows, signed, known bool, err error) {
	u, err := t.client.Resource(projects).Namespace(cmp.Or(a.Status.ControllerNamespace, a.Metadata.Namespace)).Get(ctx, cmp.Or(a.Spec.Project, "default"), metav1.GetOptions{})
	if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, err
	}
	some := func(field string) bool {
		l, _, _ := unstructured.NestedSlice(u.Object, "spec", field)
		return len(l) > 0
	}
	return some("syncWindows"), some("signatureKeys"), true, nil
}

// neighbours names the other Applications in the namespace that may read the files too. known is false if the rights to find out are missing.
func (t *Target) neighbours(ctx context.Context, a *application, r *repo, files []string) (names []string, known bool, err error) {
	all, err := t.client.Resource(applications).Namespace(a.Metadata.Namespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	head := ""
	reads := func(s appSource) (bool, error) {
		if !t.address.same(s.RepoURL) {
			return false, nil
		}
		dir := path.Clean("/" + s.Path)
		if !slices.ContainsFunc(files, func(f string) bool {
			of := path.Dir("/" + f)
			return within(of, dir) || within(dir, of)
		}) {
			return false, nil
		}
		branch, err := checkBranch(s.TargetRevision)
		if err != nil {
			return false, nil // it stays at a version or a commit
		}
		if branch == "" && head == "" {
			if head, err = r.findBranch(ctx, ""); err != nil {
				return false, err
			}
		}
		return cmp.Or(branch, head) == r.branch(), nil
	}
	for i := range all.Items {
		var o application
		if all.Items[i].GetUID() == a.Metadata.UID {
			continue
		}
		if err := decode(&all.Items[i], &o); err != nil {
			return nil, false, err
		}
		for _, s := range append(o.Spec.Sources, o.Spec.Source) {
			found, err := reads(s)
			if err != nil {
				return nil, false, err
			}
			if found {
				names = append(names, o.Metadata.Namespace+"/"+o.Metadata.Name)
				break
			}
		}
	}
	return names, true, nil
}

// within reports whether the directory p is dir or below it. Both start with a slash.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// ask makes Argo CD look at Git now. It takes the annotation away in the same write that has the result.
func (t *Target) ask(ctx context.Context, app string) error {
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:"normal"}}}`, refreshAnnotation)
	_, err := t.client.Resource(applications).Namespace(t.cfg.ApplicationNamespace).Patch(ctx, t.applicationName(app), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "nsgo-deployer"})
	return err
}
