package argocd

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/nsgo-dev/nsgo-deployer"
)

// refused plans version 2.9.0, which has to fail.
func (w *world) refused(t *Target) string {
	w.t.Helper()
	return w.refusedApp(t, deployer.App{Name: "web", Image: image("2.9.0")})
}

func (w *world) refusedApp(t *Target, app deployer.App) string {
	w.t.Helper()
	p, err := t.Plan(w.t.Context(), app)
	if err == nil {
		w.t.Fatalf("the plan has %v and warns %q", p.Changes, p.Warnings)
	}
	for _, secret := range []string{marker, bearer, token, "\x1b"} {
		if strings.Contains(err.Error(), secret) {
			w.t.Errorf("%q is in: %v", secret, err)
		}
	}
	return err.Error()
}

func (w *world) warned(t *Target) string {
	w.t.Helper()
	return strings.Join(w.plan(t, "2.9.0").Warnings, "\n")
}

func TestPlan(t *testing.T) {
	w := newWorld(t)
	p := w.plan(w.target(nil), "2.9.0")
	if len(p.Changes) != 2 {
		t.Fatalf("%+v", p.Changes)
	}
	file, commit := p.Changes[0], p.Changes[1]
	if file.Action != deployer.Update || file.Resource != "File/"+kustomizing || !slices.Equal(file.Fields, []deployer.FieldChange{{Path: "images[ghcr.io/acme/web].newTag", Old: "2.8.1", New: "2.9.0"}}) {
		t.Errorf("%+v", file)
	}
	want := []deployer.FieldChange{{Path: "repository", New: deployAddress}, {Path: "author", New: "Ann <ann@example.com>"}, {Path: "signed", New: "no"}, {Path: "message", New: "Deploy web 2.9.0"}}
	if commit.Action != deployer.Create || commit.Resource != "Commit/main" || !slices.Equal(commit.Fields, want) {
		t.Errorf("%+v", commit)
	}
	var native struct{ Repository, Branch string }
	for _, c := range p.Changes {
		if err := json.Unmarshal(c.Native, &native); err != nil || native.Branch != "main" || native.Repository != want[0].New {
			t.Errorf("%s: %v", c.Native, err)
		}
	}
	if want := []string{image("2.9.0") + " is a tag, and a tag can move; use a digest to always get the same image"}; !slices.Equal(p.Warnings, want) {
		t.Errorf("warns %q", p.Warnings)
	}
	if w.commits() != 0 || w.asked != 0 {
		t.Error("the plan changed something")
	}
}

func TestDigest(t *testing.T) {
	w := newWorld(t)
	p, err := w.target(nil).Plan(t.Context(), deployer.App{Name: "web", Image: web + "@" + digest})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) > 0 || p.Changes[1].Fields[3].New != "Deploy web 0123456789ab" {
		t.Errorf("%+v, warns %q", p.Changes, p.Warnings)
	}
}

// Everything here is decided before git runs.
func TestRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*world)
		want   string
	}{
		"missing":         {func(w *world) { w.app.Metadata.Name = "other" }, "Application argocd/web does not exist; this target changes apps that Argo CD already manages"},
		"being deleted":   {func(w *world) { w.app.Metadata.DeletionTimestamp = new(metav1.Now()) }, "is being deleted"},
		"switched off":    {func(w *world) { w.app.Metadata.Annotations = map[string]string{skipAnnotation: "true"} }, "is switched off with the annotation argocd.argoproj.io/skip-reconcile"},
		"several sources": {func(w *world) { w.app.Spec.Sources = []appSource{w.app.Spec.Source} }, "has several sources"},
		"source hydrator": {func(w *world) { w.app.Spec.SourceHydrator = map[string]any{"drySource": map[string]any{}} }, "uses a source hydrator"},
		"helm":            {func(w *world) { w.app.Status.SourceType = "Helm" }, "uses Helm, and only Kustomize and plain manifests are supported"},
		"helm settings":   {func(w *world) { w.app.Spec.Source.Helm = map[string]any{"releaseName": "web"} }, "uses Helm"},
		"plugin":          {func(w *world) { w.app.Status.SourceType = "Plugin" }, "uses a plugin"},
		"plugin settings": {func(w *world) { w.app.Spec.Source.Plugin = map[string]any{"name": "x"} }, "uses a plugin"},
		"chart":           {func(w *world) { w.app.Spec.Source.Chart = "web" }, "deploys a chart from a registry"},
		"oci":             {func(w *world) { w.app.Spec.Source.RepoURL = "oci://ghcr.io/acme/web" }, "deploys a chart from a registry"},
		"not compared":    {func(w *world) { w.app.Status.SourceType = "" }, "was not compared with Git by Argo CD yet"},
		"unknown type":    {func(w *world) { w.app.Status.SourceType = "Next\x1b[2K" }, `is of the type "Next`},
		"another cluster": {func(w *world) { w.app.Spec.Destination.Server = "https://10.0.0.1" }, "deploys to another cluster"},
		"another name":    {func(w *world) { w.app.Spec.Destination.Server, w.app.Spec.Destination.Name = "", "prod" }, "deploys to another cluster"},
		"another repo":    {func(w *world) { w.app.Spec.Source.RepoURL = "https://bot:" + marker + "@git.example.com/acme/other" }, "argocd: repository is git.example.com/acme/deploy, but Application argocd/web deploys from git.example.com/acme/other"},
		"another host":    {func(w *world) { w.app.Spec.Source.RepoURL = "https://evil.example.com/acme/deploy" }, "deploys from evil.example.com/acme/deploy"},
		"a program":       {func(w *world) { w.app.Spec.Source.RepoURL = "ext::sh -c touch" }, "deploys from an address that is no https or ssh Git address"},
		"outside":         {func(w *world) { w.app.Spec.Source.Path = "../x" }, `reads "../x", which is outside the repository`},
		"no Deployment":   {func(w *world) { w.app.Status.Resources = nil }, "has no Deployment, and only Deployments are supported"},
		"app of apps": {func(w *world) {
			w.app.Status.Resources = []resource{{Group: "argoproj.io", Kind: "Application", Name: "x"}}
		}, "it manages other Applications: deploy one of those"},
		"two namespaces": {func(w *world) {
			w.app.Status.Resources = append(w.app.Status.Resources, resource{Group: "apps", Kind: "Deployment", Namespace: "x", Name: "web"})
		}, "has a Deployment web in more than one namespace"},
		"not there":          {func(w *world) { delete(w.deployments, "web") }, "Deployment/web is not in the cluster yet; let Argo CD sync"},
		"another image":      {func(w *world) { w.deployments["web"].Spec.Template.Spec.Containers[0].Image = "ghcr.io/other/web:1" }, "Deployment/web runs an image of ghcr.io/other/web and not of ghcr.io/acme/web: change the image's repository in Git first"},
		"image updater":      {func(w *world) { w.updaters = []map[string]any{updating("web", web)} }, "ImageUpdater argocd/updater-0 chooses the version of ghcr.io/acme/web and would replace this one"},
		"may not read":       {func(w *world) { w.forbidden = []string{"applications"} }, "applications is forbidden"},
		"no Deployment read": {func(w *world) { w.forbidden = []string{"deployments"} }, "deployments is forbidden"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			target := w.target(nil)
			tc.change(w)
			has(t, w.refused(target), tc.want)
			if strings.Contains(w.logged(), "ssh") {
				t.Error("the repository was contacted")
			}
		})
	}
}

func TestRepositoryMissing(t *testing.T) {
	w := newWorld(t)
	if got, want := w.refused(w.target(func(c *Config) { c.Repository = "" })), "argocd: repository is missing; Application argocd/web deploys from git.example.com/acme/deploy"; got != want {
		t.Errorf("got %q", got)
	}
	if strings.Contains(w.logged(), "ssh") {
		t.Error("the repository was contacted")
	}
}

// Only git can tell these.
func TestRefusalsFromGit(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*world)
		want   string
	}{
		"a tag": {func(w *world) {
			w.server("tag", "v1", "main")
			w.app.Spec.Source.TargetRevision = "v1"
		}, "v1"},
		"a commit":  {func(w *world) { w.app.Spec.Source.TargetRevision = w.tip("main") }, ""},
		"a range":   {func(w *world) { w.app.Spec.Source.TargetRevision = "1.*" }, "1.*"},
		"no folder": {func(w *world) { w.app.Spec.Source.Path = "apps/gone" }, "reads apps/gone, which is not on branch main"},
		"override in the Application": {func(w *world) {
			w.app.Spec.Source.Kustomize.Images = []string{image("2.8.1")}
		}, "the Application argocd/web sets the image ghcr.io/acme/web itself"},
		"override file": {func(w *world) {
			w.push("main", map[string]string{"apps/web/.argocd-source-web.yaml": "kustomize:\n  images: [" + image("2.8.1") + "]\n"})
		}, ".argocd-source-web.yaml"},
		"the files do not explain it": {func(w *world) {
			w.deployments["web"].Spec.Template.Spec.Containers[0].Image = image("7")
		}, "Deployment/web runs " + image("7") + ", and the files of Application argocd/web do not explain that"},
		"signed commits": {func(w *world) {
			w.project["signatureKeys"] = []any{map[string]any{"keyID": "0123456789ABCDEF"}}
		}, "project default wants signed commits, and yours are not signed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			target := w.target(nil)
			tc.change(w)
			has(t, w.refused(target), tc.want)
		})
	}
}

func TestSignedProject(t *testing.T) {
	w := newWorld(t)
	w.settings("[commit]\n\tgpgsign = true\n[user]\n\tsigningkey = 0123456789ABCDEF\n[gpg]\n\tprogram = " + w.play("gpg") + "\n")
	w.project["signatureKeys"] = []any{map[string]any{"keyID": "0123456789ABCDEF"}}
	p := w.plan(w.target(nil), "2.9.0")
	if got := p.Changes[1].Fields[2]; got.New != "yes" {
		t.Errorf("signed: %s", got.New)
	}
}

// The unsigned commit stays on a branch of its own, and a merge on the server can be signed there.
func TestSignedProjectByPullRequest(t *testing.T) {
	w := newWorld(t)
	w.project["signatureKeys"] = []any{map[string]any{"keyID": "4AEE18F83AFDEB23"}}
	p := w.plan(w.target(func(c *Config) { c.PullRequest = true }), "2.9.0")
	has(t, strings.Join(p.Warnings, "\n"), "only if the commit that the merge makes is signed")
}

func updating(pattern string, images ...string) map[string]any {
	var all []any
	for _, i := range images {
		all = append(all, map[string]any{"alias": "x", "imageName": i})
	}
	return map[string]any{"applicationRefs": []any{map[string]any{"namePattern": pattern, "images": all}}}
}

func TestImageUpdater(t *testing.T) {
	labelled := func(value string) map[string]any {
		u := updating("*", web)
		u["applicationRefs"].([]any)[0].(map[string]any)["labelSelectors"] = map[string]any{"matchLabels": map[string]any{"team": value}}
		return u
	}
	noted := map[string]any{"applicationRefs": []any{map[string]any{"namePattern": "web", "useAnnotations": true}}}
	for name, tc := range map[string]struct {
		updaters   []map[string]any
		annotation string
		none       bool // the resource type does not exist
		refused    bool
	}{
		"by name":                          {updaters: []map[string]any{updating("web", web)}, refused: true},
		"by pattern":                       {updaters: []map[string]any{updating("w*", web)}, refused: true},
		"with a constraint":                {updaters: []map[string]any{updating("web", web+":~1.2")}, refused: true},
		"another name":                     {updaters: []map[string]any{updating("api", web)}},
		"another image":                    {updaters: []map[string]any{updating("web", "ghcr.io/acme/api", "ghcr.io/acme/web-extra")}},
		"by label":                         {updaters: []map[string]any{labelled("a")}, refused: true},
		"another label":                    {updaters: []map[string]any{labelled("b")}},
		"by annotation":                    {updaters: []map[string]any{noted}, annotation: "api=ghcr.io/acme/api, web=" + web + ":~1.2", refused: true},
		"another image in the annotation":  {updaters: []map[string]any{noted}, annotation: "web=ghcr.io/acme/api"},
		"an annotation that nobody reads":  {annotation: web},
		"an annotation of the old updater": {annotation: web + ":~1.2", none: true, refused: true},
		"no updater":                       {none: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.updaters, w.noUpdaters = tc.updaters, tc.none
			w.app.Metadata.Labels = map[string]string{"team": "a"}
			if tc.annotation != "" {
				w.app.Metadata.Annotations = map[string]string{updaterAnnotation: tc.annotation}
			}
			target := w.target(nil)
			if tc.refused {
				has(t, w.refused(target), "would replace this one; take the image out there first")
			} else if text := w.warned(target); strings.Contains(text, "updater") {
				t.Error(text)
			}
		})
	}
}

func TestWarnings(t *testing.T) {
	other := func(name, path, branch string) application {
		var a application
		a.Metadata = metav1.ObjectMeta{Name: name, Namespace: "argocd", UID: "uid-other"}
		a.Spec.Source = appSource{RepoURL: "ssh://git@git.example.com/acme/deploy.git", Path: path, TargetRevision: branch}
		return a
	}
	several := other("several", "", "")
	several.Spec.Sources = []appSource{{RepoURL: "https://git.example.com/acme/values", Path: "apps/web"}, {RepoURL: "https://git.example.com/acme/deploy", Path: "apps", TargetRevision: "HEAD"}}
	several.Spec.Source = appSource{}
	for name, tc := range map[string]struct {
		change func(*world)
		want   string // empty: no warning but the one about the tag
	}{
		"nothing special":      {func(w *world) {}, ""},
		"updaters not allowed": {func(w *world) { w.forbidden = []string{"imageupdaters"} }, "whether an image updater chooses the version of ghcr.io/acme/web could not be checked"},
		"list not allowed":     {func(w *world) { w.forbidden = []string{"LIST applications"} }, "whether other Applications read the same files could not be checked"},
		"project not allowed":  {func(w *world) { w.forbidden = []string{"appprojects"} }, "project default could not be read"},
		"sync windows":         {func(w *world) { w.project["syncWindows"] = []any{map[string]any{"kind": "deny"}} }, "project default has sync windows, so Argo CD may sync this later"},
		"broken before":        {func(w *world) { w.app.Status.Health.Status = "Missing" }, "is already Missing, so whether this deploy is healthy is decided by Deployment/web alone"},
		"without a status":     {func(w *world) { w.app.Status.Health.Status = "" }, "is already without a health status"},
		"same folder":          {func(w *world) { w.others = []application{other("web-eu", "apps/web", "main")} }, "other Applications read the same folder and may change too: argocd/web-eu"},
		"folder below":         {func(w *world) { w.others = []application{other("deep", "apps/web/sub", "HEAD")} }, "may change too: argocd/deep"},
		"one of its sources":   {func(w *world) { w.others = []application{several} }, "may change too: argocd/several"},
		"another folder":       {func(w *world) { w.others = []application{other("api", "apps/web2", "main")} }, ""},
		"another branch":       {func(w *world) { w.others = []application{other("web-eu", "apps/web", "next")} }, ""},
		"commit cannot be read": {func(w *world) {
			w.app.Status.Resources[0].Status = "OutOfSync"
			w.app.Status.OperationState.SyncResult.Revision = strings.Repeat("a", 40)
			w.app.Status.History = nil
			w.push("main", map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.8.2")})
		}, "commit aaaaaaa could not be read from the server, so it is not proven"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			target := w.target(nil)
			tc.change(w)
			text := w.warned(target)
			if tc.want != "" {
				has(t, text, tc.want)
			} else if strings.Contains(text, "\n") {
				t.Error(text)
			}
		})
	}
}

// What the app block says for other targets is not deployed here.
func TestOnlyTheImage(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	app := deployer.App{Name: "web", Image: image("2.9.0"), Env: map[string]string{"A": marker}, Command: []string{"serve", marker}, ReleaseCommand: []string{"migrate", marker}, Port: 80, HealthPath: "/", Replicas: new(2)}
	p, err := target.Plan(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	if want := "only the image is deployed here: env, command, releaseCommand, port, healthPath, replicas of this app come from its manifests in Git"; p.Warnings[0] != want {
		t.Errorf("warns %q", p.Warnings)
	}
	if strings.Contains(strings.Join(p.Warnings, ""), marker) {
		t.Error("a value is in the warnings")
	}
	app.Replicas = new(0)
	if _, err := target.Plan(t.Context(), app); !errors.Is(err, errors.ErrUnsupported) {
		t.Error(err)
	}
	has(t, w.refusedApp(target, deployer.App{Name: "web", Image: web}), "has neither a tag nor a digest")
	has(t, w.refusedApp(target, deployer.App{Name: "Web", Image: image("1")}), "")
}

func TestWhichDeployment(t *testing.T) {
	w := newWorld(t)
	w.app.Status.Resources[0].Name = "server"
	w.deployments["server"] = w.deployments["web"]
	delete(w.deployments, "web")
	w.deployments["server"].Name = "server"
	w.push("main", map[string]string{"apps/web/web.yaml": deployment("server", "web", web)})
	w.app.Status.Sync.Revision = w.tip("main")
	if p := w.plan(w.target(nil), "2.9.0"); p.Empty() {
		t.Error("the only Deployment is not used")
	}

	w.app.Status.Resources = append(w.app.Status.Resources, resource{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "jobs"})
	has(t, w.refused(w.target(nil)), "has several Deployments: jobs, server; name the one that runs this app in the target's deployment setting")
	if p := w.plan(w.target(func(c *Config) { c.Deployment = "server" }), "2.9.0"); p.Empty() {
		t.Error("the Deployment of the setting is not used")
	}
	has(t, w.refused(w.target(func(c *Config) { c.Deployment = "gone" })), `has no Deployment "gone"; it has jobs, server`)
}

// Git was changed and that did not get into the cluster. The commit that runs is found in what Argo CD remembers.
func TestNotSyncedBefore(t *testing.T) {
	for name, hide := range map[string]func(*world, string){
		"last sync": func(w *world, running string) {
			w.app.Status.OperationState.SyncResult.Revision = running
			w.app.Status.History = nil
		},
		"history": func(w *world, running string) {
			w.app.Status.OperationState.SyncResult.Revision = ""
			for range 2 { // of other apps' changes on the branch
				w.applied(running)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			running := w.tip("main")
			next := strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.8.2")
			hide(w, running)
			w.app.Status.Sync.Revision = w.push("main", map[string]string{kustomizing: next})
			w.app.Status.Resources[0].Status = "OutOfSync"
			p := w.plan(w.target(nil), "2.9.0")
			if got := p.Changes[0].Fields[0]; got.Old != "2.8.2" || got.New != "2.9.0" {
				t.Errorf("%+v", got)
			}
			if len(p.Warnings) != 1 {
				t.Errorf("warns %q", p.Warnings)
			}
		})
	}
}

// failedSync is an Application of plain manifests. The cluster runs before, and the sync of after failed.
func failedSync(t *testing.T, before, after map[string]string) *world {
	w := newWorld(t)
	w.app.Status.SourceType = "Directory"
	w.applied(w.push("main", before))
	bad := w.push("main", after)
	w.app.Status.OperationState.Phase = "Failed"
	w.app.Status.OperationState.SyncResult.Revision = bad
	w.app.Status.Sync.Revision = bad
	w.app.Status.Resources[0].Status = "OutOfSync"
	return w
}

func changedFiles(p *deployer.Plan) string {
	var out []string
	for _, c := range p.Changes {
		if file, ok := strings.CutPrefix(c.Resource, "File/apps/web/"); ok {
			out = append(out, file)
		}
	}
	return strings.Join(out, " ")
}

// The commit that failed may have brought more workloads. They must not stay at its version.
func TestFixAfterFailedSync(t *testing.T) {
	hook := strings.Replace(object("Job", "migrate", "a", image("2.9.0")), "metadata:\n", "metadata:\n  annotations: {argocd.argoproj.io/hook: PreSync}\n", 1)
	before := map[string]string{"apps/web/web.yaml": deployment("web", "web", image("2.8.1")), "apps/web/old.yaml": deployment("old", "old", image("1.0.0"))}
	for name, tc := range map[string]struct {
		more, files, warning string
		unseen               bool // Argo CD has not compared that commit
	}{
		"a hook":                   {hook, "more.yaml web.yaml", "Job/migrate use the same image and change too; whether Job/migrate works with it is not checked", false},
		"a Deployment not seen":    {deployment("worker", "worker", image("2.9.0")), "more.yaml web.yaml", "Deployment/worker use the same image and change too", true},
		"one with another version": {deployment("worker", "worker", image("2.7.0")), "web.yaml", "these keep the version Git has for them: Deployment/worker (" + image("2.7.0") + ")", true},
	} {
		t.Run(name, func(t *testing.T) {
			w := failedSync(t, before, map[string]string{"apps/web/web.yaml": deployment("web", "web", image("2.9.0")), "apps/web/more.yaml": tc.more})
			w.app.Status.Resources = append(w.app.Status.Resources, resource{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "old", Status: "Synced"})
			if tc.unseen {
				w.app.Status.Sync.Revision = w.app.Status.History[0].Revision
			}
			for _, tag := range []string{"2.9.1", "2.8.1"} { // a fix, and back
				p := w.plan(w.target(func(c *Config) { c.PullRequest = true }), tag)
				if got := changedFiles(p); got != tc.files {
					t.Errorf("%s: changes %s, want %s", tag, got, tc.files)
				}
				text := strings.Join(p.Warnings, "\n")
				has(t, text, tc.warning)
				if strings.Contains(text, "Deployment/old") {
					t.Errorf("%s: %s", tag, text)
				}
				// Applying it finds the same.
				if err := p.Apply(t.Context(), func(deployer.Event) {}); !errors.Is(err, deployer.ErrPending) {
					t.Fatal(err)
				}
				branch := strings.TrimPrefix(p.Changes[len(p.Changes)-2].Resource, "Commit/")
				for file := range strings.FieldsSeq(tc.files) {
					has(t, w.host.file(branch, "apps/web/"+file), image(tag))
				}
			}
		})
	}
}

func TestRollbackAfterWorkerRemoved(t *testing.T) {
	w := failedSync(t,
		map[string]string{"apps/web/web.yaml": deployment("web", "web", image("2.8.1")), "apps/web/worker.yaml": deployment("worker", "worker", image("2.8.1"))},
		map[string]string{"apps/web/web.yaml": deployment("web", "web", image("2.9.0")), "apps/web/worker.yaml": ""})
	w.app.Status.Resources = append(w.app.Status.Resources, resource{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "worker", Status: "OutOfSync"}) // to be pruned
	if got := changedFiles(w.plan(w.target(nil), "2.8.1")); got != "web.yaml" {
		t.Errorf("changes %s", got)
	}
}

// The commit nobody has synced yet gave the other workload an image of its own, which says nothing about this app.
func TestWorkerGotItsOwnImage(t *testing.T) {
	start := func(t *testing.T) *world {
		w := newWorld(t)
		files := func(tag, worker string) map[string]string {
			return map[string]string{kustomizing: "resources: [web.yaml, worker.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: " + tag + "\n", "apps/web/worker.yaml": deployment("worker", "worker", worker)}
		}
		w.applied(w.push("main", files("2.8.1", web)))
		bad := w.push("main", files("2.9.0", "ghcr.io/acme/worker:1.0"))
		w.app.Status.OperationState.Phase, w.app.Status.OperationState.SyncResult.Revision, w.app.Status.Sync.Revision = "Failed", bad, bad
		w.app.Status.Resources[0].Status = "OutOfSync"
		return w
	}
	t.Run("automated sync is off", func(t *testing.T) {
		w := start(t)
		w.automate(false)
		target := w.target(nil)
		for range 2 {
			w.deployTag(target, "2.9.1").fails(t, deployer.ErrPending, "automated sync is off")
		}
	})
	t.Run("another commit follows", func(t *testing.T) {
		w := start(t)
		w.slow = 3
		target := w.target(nil)
		p := w.plan(target, "2.9.1")
		w.step = func() {
			w.step = nil
			w.push("main", map[string]string{"README.md": "more"})
		}
		w.carry(t.Context(), p, "2.9.1").works(t)
	})
}

func TestDirectorySettings(t *testing.T) {
	w := newWorld(t)
	w.app.Status.SourceType = "Directory"
	w.app.Spec.Source.Directory.Recurse, w.app.Spec.Source.Directory.Exclude = true, "staging/**"
	w.app.Status.Sync.Revision = w.push("main", map[string]string{
		"apps/web/web.yaml":         "",
		"apps/web/prod/web.yaml":    deployment("web", "web", image("2.8.1")),
		"apps/web/staging/web.yaml": deployment("web", "web", image("2.8.1")),
	})
	if got := changedFiles(w.plan(w.target(nil), "2.9.0")); got != "prod/web.yaml" {
		t.Errorf("changes %s", got)
	}
}

func TestNamePrefixOfApplication(t *testing.T) {
	w := newWorld(t)
	w.app.Spec.Source.Kustomize.NamePrefix, w.app.Spec.Source.Kustomize.NameSuffix = "eu-", "-v1"
	w.app.Status.Resources[0].Name = "eu-web-v1"
	w.deployments["eu-web-v1"] = w.deployments["web"]
	w.deployments["eu-web-v1"].Name = "eu-web-v1"
	if got := changedFiles(w.plan(w.target(nil), "2.9.0")); got != "kustomization.yaml" {
		t.Errorf("changes %s", got)
	}
}

// The default branch is what Argo CD follows if no revision is named.
func TestDefaultBranch(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	for _, revision := range []string{"", "HEAD"} {
		w.app.Spec.Source.TargetRevision = revision
		if p := w.plan(target, "2.9.0"); p.Changes[1].Resource != "Commit/main" {
			t.Errorf("%q: %s", revision, p.Changes[1].Resource)
		}
	}
	p := w.plan(target, "2.9.0")
	w.push("next", map[string]string{kustomizing: w.host.file("main", kustomizing)})
	w.server("symbolic-ref", "HEAD", "refs/heads/next")
	w.carry(t.Context(), p, "2.9.0").fails(t, deployer.ErrStale, "the default branch is next now and was main")
}

// Names of files, branches and people come from the repository and may hold anything.
func TestControlCharacters(t *testing.T) {
	w := newWorld(t)
	w.settings("[user]\n\tname = \"Ann \x1b[2K\"\n")
	w.push("main", map[string]string{
		kustomizing:                            "resources: [w\u202eb]\n",
		"apps/web/w\u202eb/kustomization.yaml": "resources: [web.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: 2.8.1\n",
		"apps/web/w\u202eb/web.yaml":           deployment("web", "web", web),
	})
	w.app.Status.Sync.Revision = w.tip("main")
	w.app.Status.OperationState.Message = marker + "\x1b[2K"
	w.deployTag(w.target(nil), "2.9.0").works(t, `File/apps/web/w`) // it also looks for such characters
}

func TestSecretsNotReadable(t *testing.T) {
	w := newWorld(t)
	w.forbidden = []string{"secrets"}
	w.syncFails[image("2.9.0")] = 1
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "a message that is not shown, because it may repeat a secret and the Secrets could not be read")
}

// Only then is an empty plan one that still has something to wait for.
func TestNotRunning(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	if p := w.plan(target, "2.9.0"); p.NotRunning {
		t.Error("a plan with changes")
	}
	if p := w.plan(target, "2.8.1"); !p.Empty() || p.NotRunning {
		t.Errorf("it runs: %v %v", p.Changes, p.NotRunning)
	}
	w.push("main", map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.9.0")})
	if p := w.plan(target, "2.9.0"); !p.Empty() || !p.NotRunning {
		t.Errorf("only Git has it: %v %v", p.Changes, p.NotRunning)
	}
}
