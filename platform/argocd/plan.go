package argocd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/distribution/reference"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
)

// job is one change of the image, from the plan to the end of the rollout.
type job struct {
	*mask
	app    string
	image  string       // the wanted one
	title  string       // of the commit
	before *application // as the plan saw it
	main   resource     // the Deployment that runs the app
	live   string       // the image it ran when the plan was made
	from   source
	set    []id       // the containers to change, the app's own first
	known  []record   // all containers at the commit set was chosen at
	follow []resource // the Deployments they are in, main first

	fields  []field // what the plan changes, to see whether it still does
	base    string  // the branch Argo CD follows
	branch  string  // of the pull request, or empty
	waiting string  // a pull request of an earlier attempt
}

// Plan implements deployer.Target. Only the image is changed. It clones the repository for a moment and changes nothing there.
func (t *Target) Plan(ctx context.Context, app deployer.App) (*deployer.Plan, error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if app.Replicas != nil && *app.Replicas == 0 {
		return nil, fmt.Errorf("argocd: stopping an app means changing its manifests in Git: %w", errors.ErrUnsupported)
	}
	var warnings, unused []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"env", len(app.Env) > 0}, {"secrets", len(app.Secrets) > 0}, {"command", len(app.Command) > 0}, {"releaseCommand", len(app.ReleaseCommand) > 0}, {"port", app.Port != 0}, {"healthPath", app.HealthPath != ""}, {"replicas", app.Replicas != nil},
	} {
		if f.set {
			unused = append(unused, f.name)
		}
	}
	if len(unused) > 0 {
		warnings = append(warnings, fmt.Sprintf("only the image is deployed here: %s of this app come from its manifests in Git", strings.Join(unused, ", ")))
	}
	return t.plan(ctx, app.Name, app.Image, "Deploy "+app.Name+" ", warnings)
}

// PlanRollback implements deployer.Target. It puts the image of an earlier release into Git, and nothing else of it.
func (t *Target) PlanRollback(ctx context.Context, app, release string) (*deployer.Plan, error) {
	all, err := t.Releases(ctx, app)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(all, func(r deployer.Release) bool { return r.ID == release })
	if i < 0 {
		return nil, fmt.Errorf("release %s: %w", release, deployer.ErrNoRelease)
	}
	if why := all[i].NoRollback; why != "" {
		return nil, fmt.Errorf("release %s: %s: %w", release, why, deployer.ErrNoRelease)
	}
	return t.plan(ctx, app, all[i].Image, "Roll back "+app+" to ", []string{"only the image goes back: everything else stays as Git has it today"})
}

func (t *Target) plan(ctx context.Context, app, image, title string, warnings []string) (*deployer.Plan, error) {
	j := &job{mask: t.mask(), app: app, image: image}
	version, err := versionOf(image)
	if err != nil {
		return nil, err
	}
	j.title = title + version
	changes, more, err := j.make(ctx)
	if err != nil {
		return nil, j.error(err)
	}
	if _, _, digest := split(image); digest == "" {
		more = append(more, image+" is a tag, and a tag can move; use a digest to always get the same image")
	}
	for i, w := range more {
		more[i] = j.text(w)
	}
	p := deployer.NewPlan(changes, append(warnings, more...), j.apply)
	p.NotRunning = p.Empty() && !sameImage(j.live, image)
	return p, nil
}

// versionOf is the tag, or the start of the digest.
func versionOf(image string) (string, error) {
	if _, err := reference.ParseNormalizedNamed(image); err != nil {
		return "", fmt.Errorf("image %q: %w", image, err)
	}
	_, tag, digest := split(image)
	if tag == "" && digest == "" {
		return "", fmt.Errorf("image %q has neither a tag nor a digest, so Argo CD would not see a new version", image)
	}
	_, hex, _ := strings.Cut(digest, ":")
	return cmp.Or(tag, hex[:min(12, len(hex))]), nil
}

// make finds out what to change. The cluster is asked first, and git runs only when the Application deploys from the repository of the target.
func (j *job) make(ctx context.Context) (changes []deployer.Change, warnings []string, err error) {
	t := j.t
	warn := func(format string, a ...any) { warnings = append(warnings, fmt.Sprintf(format, a...)) }
	a, err := t.load(ctx, j.app)
	if err != nil {
		return nil, nil, err
	}
	if a == nil {
		return nil, nil, fmt.Errorf("Application %s/%s does not exist; this target changes apps that Argo CD already manages", t.cfg.ApplicationNamespace, t.applicationName(j.app))
	}
	j.before = a
	if err := cmp.Or(a.refuse(), t.checkRepository(a)); err != nil {
		return nil, nil, err
	}
	if j.from, err = a.files(); err != nil {
		return nil, nil, err
	}
	if j.main, err = a.pick(j.app, t.cfg.Deployment); err != nil {
		return nil, nil, err
	}
	j.of = []resource{j.main}
	d, err := t.deployment(ctx, j.main)
	if err != nil {
		return nil, nil, err
	}
	if d == nil {
		return nil, nil, fmt.Errorf("%s is not in the cluster yet; let Argo CD sync %s once first", j.main, a)
	}
	i, err := kube.MainContainer(d.Spec.Template, d.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", j.main, err)
	}
	j.live = d.Spec.Template.Spec.Containers[i].Image
	repository, _, _ := split(j.live)
	if wanted, _, _ := split(j.image); normal(wanted) != normal(repository) {
		return nil, nil, fmt.Errorf("%s runs an image of %s and not of %s: change the image's repository in Git first, then deploy its versions from here", j.main, repository, wanted)
	}
	who, known, err := t.updater(ctx, a, repository)
	if err != nil {
		return nil, nil, err
	}
	if who != "" {
		return nil, nil, fmt.Errorf("%s chooses the version of %s and would replace this one; take the image out there first", who, repository)
	}
	if !known {
		warn("whether an image updater chooses the version of %s could not be checked, because listing ImageUpdaters is not allowed; it would replace this version", repository)
	}

	r, err := openRepo(ctx, t.address.String(), a.Spec.Source.TargetRevision)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if left := r.close(); left != nil && err == nil {
			err = left
		}
	}()
	tip, err := r.tip(ctx)
	if err != nil {
		return nil, nil, err
	}
	files, err := r.at(ctx, tip)
	if err != nil {
		return nil, nil, err
	}
	if there, err := files.list(ctx, j.from.path); err != nil {
		return nil, nil, err
	} else if len(there) == 0 {
		return nil, nil, fmt.Errorf("%s reads %s, which is not on branch %s", a, shown(j.from.path), r.branch())
	}
	if err := j.choose(ctx, r, tip, d.Spec.Template.Spec.Containers[i].Name, warn); err != nil {
		return nil, nil, err
	}
	j.from = j.source(tip)
	e, err := edit(ctx, files, j.from, j.set, j.image)
	if err != nil {
		return nil, nil, err
	}
	j.set = e.set // the wait must not look at a container that has another image by now
	others, err := j.followed(ctx, files, e)
	if err != nil {
		return nil, nil, err
	}

	if a.blocked() {
		warn("%s; it goes on by itself when the window opens", j.syncing(ctx, a))
	} else if a.Operation != nil {
		warn("%s; it looks at this change when that ends, and if it does not end, terminate that sync in Argo CD", j.syncing(ctx, a))
	}
	if h := a.Status.Health.Status; h != "Healthy" {
		w := &wait{job: j, repo: r, began: a, named: map[string]verdict{}}
		all, err := w.read(ctx)
		if err != nil {
			return nil, nil, err
		}
		if w.wasIll(ctx, all, len(e.files) > 0) {
			warn("%s is already %s, so whether this deploy is healthy is decided by %s alone", a, cmp.Or(h, "without a health status"), names(j.follow))
		} else {
			warn("%s is %s now; this deploy counts as done only when it is Healthy", a, cmp.Or(h, "without a health status"))
		}
	}
	var kept []string
	for _, r := range e.kept {
		// One that has another version for longer has it on purpose.
		if !slices.ContainsFunc(j.known, func(k record) bool { return k.id == r.id && k.image() == r.image() }) {
			kept = append(kept, r.kind+"/"+r.name+" ("+r.image()+")")
		}
	}
	if len(kept) > 0 {
		warn("this does not change every workload that uses %s; these keep the version Git has for them: %s", repository, some(kept))
	}
	if len(e.files) == 0 {
		if !sameImage(j.live, j.image) {
			warn("Git already names %s; the cluster still runs %s", j.image, j.live)
		}
		return nil, warnings, nil
	}
	if len(j.follow)+len(others) > 1 {
		text := fmt.Sprintf("%s use the same image and change too", names(append(slices.Clone(j.follow[1:]), others...)))
		if len(others) > 0 {
			text += fmt.Sprintf("; whether %s works with it is not checked", names(others))
		}
		warn("%s", text)
	}
	near, known, err := t.neighbours(ctx, a, r, slices.Collect(maps.Keys(e.files)))
	switch {
	case err != nil:
		return nil, nil, err
	case !known:
		warn("whether other Applications read the same files could not be checked, because listing Applications is not allowed")
	case len(near) > 0:
		warn("other Applications read the same folder and may change too: %s", some(near))
	}

	s, err := r.author(ctx)
	if err != nil {
		return nil, nil, err
	}
	windows, signed, known, err := t.project(ctx, a)
	project := cmp.Or(a.Spec.Project, "default")
	switch {
	case err != nil:
		return nil, nil, err
	case !known:
		warn("project %s could not be read, so its sync windows and whether it wants signed commits are unknown", project)
	case signed && !s.signed && t.cfg.PullRequest:
		warn("project %s wants signed commits, and yours are not signed: Argo CD takes the change only if the commit that the merge makes is signed with a key of the project", project)
	case signed && !s.signed:
		return nil, nil, fmt.Errorf("project %s wants signed commits, and yours are not signed: one of them would stop every app of the project on this branch; set commit.gpgsign", project)
	case windows:
		warn("project %s has sync windows, so Argo CD may sync this later", project)
	}
	if !a.automated() {
		warn("automated sync is off: after the commit, sync %s in Argo CD", a)
	}
	return j.changes(ctx, r, tip, e, s, warnings)
}

// source says how to read a commit. What Argo CD manages is known for the commit it compared last. At another one there may be more, and all of it counts.
func (j *job) source(commit string) source {
	s := j.from
	if commit != j.before.Status.Sync.Revision {
		s.has = nil
	}
	return s
}

// take fills in the set from records, and reports whether the app's container is among them.
func (j *job) take(rs []record, container string) bool {
	own := slices.IndexFunc(rs, func(r record) bool { return j.runs(r, container) })
	if own < 0 {
		return false
	}
	j.set = []id{rs[own].id}
	for _, r := range rs {
		if r.id != j.set[0] {
			j.set = append(j.set, r.id)
		}
	}
	return true
}

// choose finds the containers whose image to change: those that have the live image at a commit Argo CD has applied. That also proves that nothing this library does not know decides the image.
func (j *job) choose(ctx context.Context, r *repo, tip, container string, warn func(string, ...any)) error {
	a := j.before
	var commits []string
	last := a.Status.OperationState.SyncResult.Revision
	if a.status(j.main) == "Synced" && fullSHA.MatchString(a.Status.Sync.Revision) {
		commits = []string{a.Status.Sync.Revision}
	} else {
		commits = append(commits, last)
		h := a.Status.History
		for i := len(h) - 1; i >= max(0, len(h)-3); i-- {
			commits = append(commits, h[i].Revision)
		}
		commits = append(commits, tip)
	}
	var first error
	unread := ""
	for i, commit := range commits {
		if !fullSHA.MatchString(commit) || slices.Contains(commits[:i], commit) {
			continue
		}
		files, err := r.at(ctx, commit)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			unread = commit
			continue
		}
		rs, err := find(ctx, files, j.source(commit))
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if lost(err) {
			return err
		}
		j.known = rs
		if err == nil {
			rs, err = choose(rs, j.live)
		}
		if err == nil && !j.take(rs, container) {
			err = fmt.Errorf("the manifests name %s, but not for %s", j.live, j.main)
		}
		if err == nil {
			return nil
		}
		if first == nil {
			first = fmt.Errorf("commit %s: %w", short(commit), err)
		}
	}
	if unread == "" {
		return fmt.Errorf("%s runs %s, and the files of %s do not explain that, so it cannot be changed here: %w", j.main, j.live, a, first)
	}
	// The server does not send old commits. What is left is the newest one.
	files, err := r.at(ctx, tip)
	if err != nil {
		return err
	}
	rs, err := find(ctx, files, j.source(tip))
	if err != nil {
		return err
	}
	j.known = rs
	repository, _, _ := split(j.live)
	var images []string
	var same []record
	for _, r := range rs {
		if normal(r.repository) == normal(repository) {
			images = append(images, r.image())
			same = append(same, r)
		}
	}
	slices.Sort(images)
	if images = slices.Compact(images); len(images) != 1 || !j.take(same, container) {
		return fmt.Errorf("commit %s could not be read from the server, and the newest commit does not say clearly which image of %s belongs to %s", short(unread), repository, j.main)
	}
	warn("commit %s could not be read from the server, so it is not proven that these files decide the image of %s", short(unread), j.main)
	return nil
}

// runs reports whether r is the app's container.
func (j *job) runs(r record, container string) bool {
	if r.kind != j.main.Kind || r.name != j.main.Name || !strings.Contains(r.path, "spec.template.spec.containers[") {
		return false
	}
	// Two containers with one name, which Kubernetes refuses, would be numbered.
	return strings.HasSuffix(r.path, "["+container+"].image")
}

// followed fills in which Deployments change, and returns the other objects that do.
func (j *job) followed(ctx context.Context, files tree, e *edited) (others []resource, err error) {
	rs, err := find(ctx, files, j.from)
	if err != nil {
		return nil, err
	}
	touched := slices.Clone(e.touched)
	for _, r := range rs {
		if slices.Contains(e.set, r.id) {
			touched = append(touched, r.kind+"/"+r.name)
		}
	}
	slices.Sort(touched)
	j.follow = []resource{j.main}
	for _, name := range slices.Compact(touched) {
		i := slices.IndexFunc(j.before.Status.Resources, func(r resource) bool { return r.String() == name })
		switch {
		case name == j.main.String():
		case i >= 0 && j.before.Status.Resources[i].isDeployment():
			j.follow = append(j.follow, j.before.Status.Resources[i])
		default:
			kind, name, _ := strings.Cut(name, "/")
			others = append(others, resource{Kind: kind, Name: name})
		}
	}
	j.of = j.follow
	return others, nil
}

func names(rs []resource) string {
	var out []string
	for _, r := range rs {
		out = append(out, r.String())
	}
	if len(out) < 2 {
		return strings.Join(out, "")
	}
	return strings.Join(out[:len(out)-1], ", ") + " and " + out[len(out)-1]
}

// syncing says what Argo CD is doing.
func (j *job) syncing(ctx context.Context, a *application) string {
	s := a.Status.OperationState
	text := "Argo CD is syncing"
	if commit := a.syncing(); commit != "" {
		text += " commit " + short(commit)
	}
	if s.StartedAt != "" {
		text += " since " + s.StartedAt
	}
	if s.RetryCount > 0 {
		text += fmt.Sprintf(", retry %d", s.RetryCount)
	}
	if s.Message != "" {
		text += " (" + j.message(ctx, s.Message) + ")"
	}
	return text
}

// changes shows the edit and the commit. The names of files and branches come from the repository.
func (j *job) changes(ctx context.Context, r *repo, tip string, e *edited, s signer, warnings []string) ([]deployer.Change, []string, error) {
	j.fields, j.base = e.fields, r.branch()
	branch := r.branch()
	if j.t.cfg.PullRequest {
		j.branch = pullBranch(j.before.Metadata.Name, j.from.path, j.main.Name, j.image, tip)
		url, err := r.findPull(ctx, j.branch)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("whether a pull request for this change is already open could not be checked: %v", err))
		}
		if url != "" {
			j.waiting = url
			return nil, append(warnings, fmt.Sprintf("pull request %s for this change is already open; merge it to deploy", url)), nil
		}
		branch = j.branch
		warnings = append(warnings, "the pull request has to be merged before anything is deployed")
	}

	repository := j.t.address.String()
	var out []deployer.Change
	for _, file := range slices.Sorted(maps.Keys(e.files)) {
		c := deployer.Change{Action: deployer.Update, Resource: "File/" + file}
		for _, f := range e.fields {
			if f.file == file {
				c.Fields = append(c.Fields, deployer.FieldChange{Path: f.path, Old: f.old, New: f.new})
			}
		}
		out = append(out, c)
	}
	commit := deployer.Change{Action: deployer.Create, Resource: "Commit/" + branch, Fields: []deployer.FieldChange{{Path: "repository", New: repository}, {Path: "author", New: s.author}}}
	if s.committer != s.author {
		commit.Fields = append(commit.Fields, deployer.FieldChange{Path: "committer", New: s.committer})
	}
	signed := "no"
	if s.signed {
		signed = "yes"
	}
	commit.Fields = append(commit.Fields, deployer.FieldChange{Path: "signed", New: signed}, deployer.FieldChange{Path: "message", New: j.title})
	out = append(out, commit)
	if j.branch != "" {
		out = append(out, deployer.Change{Action: deployer.Create, Resource: "PullRequest/" + r.branch(), Fields: []deployer.FieldChange{{Path: "branch", New: branch}, {Path: "title", New: j.title}}})
	}
	for i := range out {
		c := &out[i]
		c.Resource = j.text(c.Resource)
		// Only the changed values: the lines around them may hold a secret.
		type value struct {
			Path string `json:"path"`
			Old  string `json:"old,omitempty"`
			New  string `json:"new,omitempty"`
		}
		native := struct {
			Repository string  `json:"repository"`
			Branch     string  `json:"branch"`
			Changes    []value `json:"changes"`
		}{repository, j.text(branch), nil}
		for k := range c.Fields {
			f := &c.Fields[k]
			f.Path, f.Old, f.New = j.text(f.Path), j.text(f.Old), j.text(f.New)
			native.Changes = append(native.Changes, value{f.Path, f.Old, f.New})
		}
		var err error
		if c.Native, err = json.Marshal(native); err != nil {
			return nil, nil, err
		}
	}
	return out, warnings, nil
}
