package argocd

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// memory is a tree. It is written as "-- path --" lines, each followed by the file. A file "-> x" is a symbolic link.
type memory map[string]string

func files(s string) memory {
	m := memory{}
	name := ""
	for line := range strings.Lines(s) {
		if rest, ok := strings.CutPrefix(line, "-- "); ok {
			name = strings.TrimSuffix(strings.TrimSpace(rest), " --")
			m[name] = ""
		} else if name != "" {
			m[name] += line
		}
	}
	return m
}

func (m memory) list(_ context.Context, dir string) ([]entry, error) {
	var out []entry
	for p, data := range m {
		if dir == "" || strings.HasPrefix(p, dir+"/") {
			e := entry{p, "100644"}
			if strings.HasPrefix(data, "-> ") {
				e.mode = "120000"
			}
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b entry) int { return strings.Compare(a.path, b.path) })
	return out, nil
}

func (m memory) read(_ context.Context, paths ...string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, p := range paths {
		data, ok := m[p]
		if !ok {
			return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
		}
		out[p] = []byte(data)
	}
	return out, nil
}

// deployment is a manifest with one container for each "name image" pair.
func deployment(name string, containers ...string) string {
	return object("Deployment", name, containers...)
}

func object(kind, name string, containers ...string) string {
	s := "apiVersion: apps/v1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n      containers:\n"
	for i := 0; i < len(containers); i += 2 {
		s += "        - name: " + containers[i] + "\n          image: " + containers[i+1] + "\n"
	}
	return s
}

const web = "ghcr.io/acme/web"

var kustomized = source{path: "apps/web", kustomize: true, application: "web", namespace: "argocd"}

// layouts are kustomizations and what they come to.
var layouts = []struct {
	name  string
	files memory
	want  []string // object, image, what sets it
}{
	{"tag entry", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: 2.8.1\n-- apps/web/d.yaml --\n" + deployment("web", "web", web, "side", "ghcr.io/acme/side:1")),
		[]string{
			"Deployment/web ghcr.io/acme/side:1 apps/web/d.yaml Deployment/web spec.template.spec.containers[side].image",
			"Deployment/web ghcr.io/acme/web:2.8.1 apps/web/kustomization.yaml images[ghcr.io/acme/web]",
		}},
	{"digest entry drops the tag", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    digest: sha256:abc\n-- apps/web/d.yaml --\n" + deployment("web", "web", web+":1")),
		[]string{"Deployment/web ghcr.io/acme/web@sha256:abc apps/web/kustomization.yaml images[ghcr.io/acme/web]"}},
	{"tag entry drops the digest", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: \"2\"\n-- apps/web/d.yaml --\n" + deployment("web", "web", web+":1@sha256:abc")),
		[]string{"Deployment/web ghcr.io/acme/web:2 apps/web/kustomization.yaml images[ghcr.io/acme/web]"}},
	{"tag and digest", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: \"2\"\n    digest: sha256:abc\n-- apps/web/d.yaml --\n" + deployment("web", "web", web)),
		[]string{"Deployment/web ghcr.io/acme/web:2@sha256:abc apps/web/kustomization.yaml images[ghcr.io/acme/web]"}},
	{"tag suffix", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    tagSuffix: -arm\n-- apps/web/d.yaml --\n" + deployment("web", "web", web+":1@sha256:abc") + "---\napiVersion: batch/v1\nkind: CronJob\nmetadata: {name: clean}\nspec: {jobTemplate: {spec: {template: {spec: {containers: [{name: a, image: \"ghcr.io/acme/web:1\"}]}}}}}\n"),
		[]string{"CronJob/clean ghcr.io/acme/web:1-arm apps/web/kustomization.yaml images[ghcr.io/acme/web]", "Deployment/web ghcr.io/acme/web:1-arm-arm apps/web/kustomization.yaml images[ghcr.io/acme/web]"}},
	{"a registry with a port", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - name: localhost:5000/web\n    newTag: \"2\"\n-- apps/web/d.yaml --\n" + deployment("web", "web", "localhost:5000/web", "old", "localhost:5000/old:1")),
		[]string{
			"Deployment/web localhost:5000/old:1 apps/web/d.yaml Deployment/web spec.template.spec.containers[old].image",
			"Deployment/web localhost:5000/web:2 apps/web/kustomization.yaml images[localhost:5000/web]",
		}},
	{"the later of two entries wins", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - {name: web, newTag: \"1\"}\n  - {name: web, newTag: \"2\"}\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web")),
		[]string{"Deployment/web web:2 apps/web/kustomization.yaml images[web]"}},
	{"placeholder renamed in the base, tag in the overlay", files("-- apps/web/kustomization.yaml --\nresources: [../../base]\nimages:\n  - {name: placeholder, newTag: \"9\"}\n  - {name: ghcr.io/acme/web, newTag: \"2\"}\n-- base/kustomization.yml --\nresources: [d.yaml]\nimages:\n  - {name: placeholder, newName: ghcr.io/acme/web, newTag: \"1\"}\n-- base/d.yaml --\n" + deployment("web", "web", "placeholder")),
		[]string{"Deployment/web ghcr.io/acme/web:2 apps/web/kustomization.yaml images[ghcr.io/acme/web]"}},
	{"bases and imageTags", files("-- apps/web/Kustomization --\nbases: [../../base]\nimageTags:\n  - {name: web, newTag: \"2\"}\n-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web:1")),
		[]string{"Deployment/web web:2 apps/web/Kustomization imageTags[web]"}},
	{"a component runs before the entries of its parent", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\ncomponents: [../../extra]\nimages:\n  - {name: renamed, newTag: \"3\"}\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web:1") + "-- extra/kustomization.yaml --\napiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\nresources: [job.yaml]\nimages:\n  - {name: web, newName: renamed, newTag: \"2\"}\n-- extra/job.yaml --\n" + object("DaemonSet", "agent", "agent", "web:1", "log", "log:1")),
		[]string{
			"DaemonSet/agent log:1 extra/job.yaml DaemonSet/agent spec.template.spec.containers[log].image",
			"DaemonSet/agent renamed:3 apps/web/kustomization.yaml images[renamed]",
			"Deployment/web renamed:3 apps/web/kustomization.yaml images[renamed]",
		}},
	{"a patch sets the image of the base", files("-- apps/web/kustomization.yaml --\nresources: [../../base]\npatches:\n  - path: p.yaml\n-- apps/web/p.yaml --\n" + deployment("web", "web", "web:2", "added", "added:1") + "-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web:1")),
		[]string{
			"Deployment/web added:1 apps/web/p.yaml Deployment/web spec.template.spec.containers[added].image",
			"Deployment/web web:2 apps/web/p.yaml Deployment/web spec.template.spec.containers[web].image",
		}},
	{"patches by name, by target and inside the file", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml, e.yaml, f.yaml]\npatchesStrategicMerge:\n  - |-\n    apiVersion: apps/v1\n    kind: Deployment\n    metadata: {name: web}\n    spec: {template: {spec: {containers: [{name: web, image: \"web:3\"}]}}}\npatches:\n  - path: p.yaml\n    target: {kind: Deployment, name: work.*}\n-- apps/web/p.yaml --\n" + deployment("any", "web", "web:2") + "-- apps/web/d.yaml --\n" + deployment("web", "web", "web:1") + "-- apps/web/e.yaml --\n" + deployment("worker", "web", "web:1") + "-- apps/web/f.yaml --\n" + object("StatefulSet", "worker", "web", "web:1")),
		[]string{
			"Deployment/web web:3 apps/web/kustomization.yaml Deployment/web spec.template.spec.containers[web].image",
			"Deployment/worker web:2 apps/web/p.yaml Deployment/any spec.template.spec.containers[web].image",
			"StatefulSet/worker web:1 apps/web/f.yaml StatefulSet/worker spec.template.spec.containers[web].image",
		}},
	{"a patch with a target adds containers, whatever its own name is", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nnamePrefix: eu-\npatches:\n  - {path: p.yaml, target: {kind: Deployment, name: web|worker}}\n  - {path: p.yaml, target: {kind: Deployment, name: gone}}\n  - {path: q.yaml}\n-- apps/web/p.yaml --\n" + deployment("not-important", "web", "web:1", "log", "log:1") + "-- apps/web/q.yaml --\n" + deployment("web", "log", "log:2") + "-- apps/web/d.yaml --\n" + deployment("web", "side", "side:1") + "---\n" + deployment("worker", "log", "log:0") + "---\n" + deployment("api", "api", "api:1")),
		[]string{
			"Deployment/eu-api api:1 apps/web/d.yaml Deployment/api spec.template.spec.containers[api].image",
			"Deployment/eu-web log:2 apps/web/q.yaml Deployment/web spec.template.spec.containers[log].image",
			"Deployment/eu-web side:1 apps/web/d.yaml Deployment/web spec.template.spec.containers[side].image",
			"Deployment/eu-web web:1 apps/web/p.yaml Deployment/not-important spec.template.spec.containers[web].image",
			"Deployment/eu-worker log:1 apps/web/p.yaml Deployment/not-important spec.template.spec.containers[log].image",
			"Deployment/eu-worker web:1 apps/web/p.yaml Deployment/not-important spec.template.spec.containers[web].image",
		}},
	{"a patch for a base elsewhere", files("-- apps/web/kustomization.yaml --\nresources: [\"https://example.com/base.yaml\"]\npatches: [{path: p.yaml, target: {kind: Deployment}}]\n-- apps/web/p.yaml --\n" + deployment("web", "web", "web:1")),
		[]string{"Deployment/web web:1 apps/web/p.yaml Deployment/web spec.template.spec.containers[web].image"}},
	{"a patch whose objects are chosen by labels", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\npatches: [{path: p.yaml, target: {labelSelector: a=b}}]\n-- apps/web/p.yaml --\n" + deployment("any", "log", "log:1") + "-- apps/web/d.yaml --\n" + deployment("web", "web", "web:1") + "---\n" + deployment("api", "api", "api:1")),
		[]string{
			"Deployment/any log:1 apps/web/p.yaml Deployment/any spec.template.spec.containers[log].image",
			"Deployment/api api:1 apps/web/d.yaml Deployment/api spec.template.spec.containers[api].image",
			"Deployment/web web:1 apps/web/d.yaml Deployment/web spec.template.spec.containers[web].image",
		}},
	{"an entry beats a patch", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\npatches: [{path: p.yaml}]\nimages: [{name: web, newTag: \"3\"}]\n-- apps/web/p.yaml --\n" + deployment("web", "web", "web:2") + "-- apps/web/d.yaml --\n" + deployment("web", "web", "web:1")),
		[]string{"Deployment/web web:3 apps/web/kustomization.yaml images[web]"}},
	{"prefixes and suffixes", files("-- apps/web/kustomization.yaml --\nresources: [../../base]\nnamePrefix: eu-\npatches: [{path: p.yaml}]\n-- apps/web/p.yaml --\n" + deployment("web", "web", "web:2") + "-- base/kustomization.yaml --\nresources: [d.yaml]\nnameSuffix: -v1\n-- base/d.yaml --\n" + deployment("web", "web", "web:1")),
		[]string{"Deployment/eu-web-v1 web:2 apps/web/p.yaml Deployment/web spec.template.spec.containers[web].image"}},
	{"one base used twice", files("-- apps/web/kustomization.yaml --\nresources: [a, b]\n-- apps/web/a/kustomization.yaml --\nresources: [../../../base]\nnamePrefix: a-\nimages: [{name: web, newTag: \"1\"}]\n-- apps/web/b/kustomization.yaml --\nresources: [../../../base]\nnamePrefix: b-\nimages: [{name: web, newTag: \"2\"}]\n-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web")),
		[]string{
			"Deployment/a-web web:1 apps/web/a/kustomization.yaml images[web]",
			"Deployment/b-web web:2 apps/web/b/kustomization.yaml images[web]",
		}},
	{"init containers, a list and other kinds", files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages: [{name: web, newTag: \"2\"}]\n-- apps/web/d.yaml --\napiVersion: batch/v1\nkind: CronJob\nmetadata: {name: clean}\nspec: {jobTemplate: {spec: {template: {spec: {initContainers: [{name: a, image: web}], containers: [{name: a, image: busybox}]}}}}}\n---\napiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: Pod\n    metadata: {name: one}\n    spec: {containers: [{name: a, image: web}]}\n---\napiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata: {name: things.acme.example}\nspec: {containers: [{name: a, image: web}]}\n---\napiVersion: acme.example/v1\nkind: Thing\nmetadata: {name: thing}\nspec: {deep: [{containers: [{image: web}]}]}\n"),
		[]string{
			"CronJob/clean busybox apps/web/d.yaml CronJob/clean spec.jobTemplate.spec.template.spec.containers[a].image",
			"CronJob/clean web:2 apps/web/kustomization.yaml images[web]",
			"Pod/one web:2 apps/web/kustomization.yaml images[web]",
			"Thing/thing web:2 apps/web/kustomization.yaml images[web]",
		}},
}

func shownRecords(rs []record) []string {
	var out []string
	for _, r := range rs {
		file := r.at.file
		if file == "" {
			file = "Application"
		}
		out = append(out, fmt.Sprintf("%s/%s %s %s %s", r.kind, r.name, r.image(), file, r.at.path))
	}
	slices.Sort(out)
	return out
}

func equalLines(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestFind(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			rs, err := find(t.Context(), l.files, kustomized)
			if err != nil {
				t.Fatal(err)
			}
			equalLines(t, shownRecords(rs), l.want)
		})
	}
}

// A record is the same one in another commit, whatever its image is and what sets it.
func TestIdentity(t *testing.T) {
	old := files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web:1"))
	now := files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\npatches: [{path: p.yaml}]\n-- apps/web/d.yaml --\n" + deployment("web", "proxy", "proxy:1", "web", "web:1") + "-- apps/web/p.yaml --\n" + deployment("web", "web", "web:2"))
	a, err := find(t.Context(), old, kustomized)
	if err != nil {
		t.Fatal(err)
	}
	b, err := find(t.Context(), now, kustomized)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 1 || len(b) != 2 || a[0].id != b[1].id || b[1].image() != "web:2" {
		t.Errorf("got %v, then %v", a, b)
	}
	// Two containers with one name cannot be told apart by it.
	c, err := find(t.Context(), files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\n-- apps/web/d.yaml --\n"+deployment("web", "web", "web:1", "web", "web:2")), kustomized)
	if err != nil || len(c) != 2 || c[0].id == c[1].id {
		t.Errorf("got %v, %v", c, err)
	}
}

func TestFindDirectory(t *testing.T) {
	m := files("-- apps/web/a.yaml --\n" + deployment("web", "web", "web:1") + "---\n" + deployment("unused", "web", "web:1") +
		"-- apps/web/b.json --\n{\"apiVersion\": \"v1\", \"kind\": \"Pod\", \"metadata\": {\"name\": \"p\"}, \"spec\": {\"containers\": [{\"name\": \"a\", \"image\": \"web:2\"}]}}\n" +
		"-- apps/web/sub/c.yml --\n" + deployment("sub", "web", "web:3") +
		"-- apps/web/skipped.yaml --\n# +argocd:skip-file-rendering\n" + deployment("skipped", "web", "web:4") +
		"-- apps/web/notes.txt --\n: not yaml\n-- apps/website/d.yaml --\n" + deployment("other", "web", "web:5"))
	s := source{path: "apps/web", has: func(_, name string) bool { return name != "unused" }}
	for _, recurse := range []bool{false, true} {
		s.recurse = recurse
		rs, err := find(t.Context(), m, s)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"Deployment/web web:1 apps/web/a.yaml Deployment/web spec.template.spec.containers[web].image",
			"Pod/p web:2 apps/web/b.json Pod/p spec.containers[a].image",
		}
		if recurse {
			want = slices.Insert(want, 0, "Deployment/sub web:3 apps/web/sub/c.yml Deployment/sub spec.template.spec.containers[web].image")
		}
		equalLines(t, shownRecords(rs), want)
	}
	root, err := find(t.Context(), files("-- a.yaml --\n"+deployment("web", "web", "web:1")+"-- sub/b.yaml --\n"+deployment("sub", "web", "web:2")), source{})
	if err != nil || len(root) != 1 {
		t.Errorf("at the root: %v, %v", root, err)
	}
}

// Argo CD ignores what include and exclude leave out, and a file that is no YAML and does not look like a manifest.
func TestFindDirectoryIgnores(t *testing.T) {
	m := files("-- apps/web/prod/web.yaml --\n" + deployment("web", "web", "web:1") + "-- apps/web/staging/web.yaml --\n" + deployment("web", "web", "web:1") + "-- apps/web/values.tpl.yaml --\n{{ if .x }}\na: b\n{{ end }}\n-- apps/web/values.yaml --\ncontainers: [{name: web, image: \"web:1\"}]\n")
	const prod, staging = "apps/web/prod/web.yaml", "apps/web/staging/web.yaml"
	for _, test := range []struct{ name, include, exclude, file, want string }{
		{"nothing set", "", "", "", prod + " " + staging},
		{"exclude", "", "staging/**", "", prod},
		{"an asterisk matches a slash", "", "*g/*.yaml", "", prod},
		{"it is about the path in the folder", "", "apps/web/staging/*", "", prod + " " + staging},
		{"include", "{prod/*,other}", "", "", prod},
		{"both", "*/web.yaml", "prod*", "", staging},
		{"a file sets it", "", "prod/*", "directory: {exclude: \"staging/*\"}\n", prod},
		{"a file takes it away", "", "prod/*", "directory: {exclude: null}\n", prod + " " + staging},
		{"a file reads less", "", "", "directory: {recurse: false}\n", ""},
		{"a pattern nobody can read", "", "[a", "", `the pattern "[a" for the files Argo CD reads is not supported`},
	} {
		t.Run(test.name, func(t *testing.T) {
			m["apps/web/.argocd-source.yaml"] = test.file
			rs, err := find(t.Context(), m, source{path: "apps/web", recurse: true, include: test.include, exclude: test.exclude})
			var got []string
			for _, r := range rs {
				got = append(got, r.file)
			}
			if err != nil {
				got = []string{err.Error()}
			}
			if s := strings.Join(got, " "); s != test.want {
				t.Errorf("got %s, want %s", s, test.want)
			}
		})
	}
	for name, text := range map[string]string{
		"looks like a manifest": "apiVersion: v1\nkind: [\nmetadata: {}\n",
		"after an object":       "kind: Service\n---\na: [\n",
	} {
		if _, err := find(t.Context(), memory{"d.yaml": text}, source{}); err == nil || !strings.Contains(err.Error(), "d.yaml: yaml: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := find(t.Context(), memory{"d.json": "{{"}, source{}); err == nil {
		t.Error("broken JSON is ignored")
	}
}

// The expected results follow the lexer and parser of github.com/gobwas/glob v0.2.3. The last two patterns it would take, without what is missing.
func TestGlob(t *testing.T) {
	for _, test := range []struct{ pattern, yes, no string }{
		{"*.yaml", "a.yaml a/b.yaml", "a.yml"},
		{"a?c", "abc a/c", "ac abbc"},
		{"{a,b/{c,d*}}.yaml", "a.yaml b/c.yaml b/dx.yaml", "b.yaml c.yaml"},
		{"[ab].yaml", "a.yaml", "c.yaml ab.yaml"},
		{"[!a-c].yaml", "d.yaml", "b.yaml"},
		{"a.b,c}", "a.b,c}", "axb,c}"},
		{`\*\{`, "*{", "a{"},
		{"[]", "", "a"},
		{"[a-]", "", "a"},
		{"[a-cx]", "", "a"},
		{"{a", "", "a"},
		{`a\`, "", "a"},
	} {
		e, err := glob(test.pattern)
		if (err != nil) != (test.yes == "") {
			t.Errorf("%s: %v", test.pattern, err)
		}
		if err != nil {
			continue
		}
		for _, s := range strings.Fields(test.yes) {
			if !e.MatchString(s) {
				t.Errorf("%s does not match %s", test.pattern, s)
			}
		}
		for _, s := range strings.Fields(test.no) {
			if e.MatchString(s) {
				t.Errorf("%s matches %s", test.pattern, s)
			}
		}
	}
}

// The name of the Deployment in the cluster has what the Application puts around it, instead of what the kustomization says.
func TestNamesFromApplication(t *testing.T) {
	const root = "-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nnamePrefix: eu-\nnameSuffix: -v1\n-- apps/web/d.yaml --\n"
	for _, test := range []struct{ name, prefix, file, want string }{
		{"none", "", "", "eu-web-v1"},
		{"the Application", "us-", "", "us-web-v1"},
		{"a file", "us-", "kustomize: {namePrefix: jp-, nameSuffix: -v2}\n", "jp-web-v2"},
		{"a file that takes it away", "us-", "kustomize: null\n", "eu-web-v1"},
	} {
		s := kustomized
		s.prefix = test.prefix
		rs, err := find(t.Context(), files(root+deployment("web", "web", "web:1")+"-- apps/web/.argocd-source-web.yaml --\n"+test.file), s)
		if err != nil || len(rs) != 1 || rs[0].name != test.want {
			t.Errorf("%s: got %v, %v, want %s", test.name, rs, err, test.want)
		}
	}
}

func TestSameImage(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want bool
	}{
		{"nginx:1", "docker.io/library/nginx:1", true},
		{"nginx:1", "nginx:2", false},
		{"localhost:5000/web:1", "localhost:5000/web:1", true},
		{web + ":1.0:2.0", web + ":2.0", false},
		{web + "@" + newDigest + ":2.0", web + ":2.0", false},
	} {
		if got := sameImage(test.a, test.b); got != test.want {
			t.Errorf("%s and %s: %v", test.a, test.b, got)
		}
	}
}

// What Argo CD sets itself has the last word, as after "kustomize edit set image".
func TestOverrides(t *testing.T) {
	const base = "-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n  - {name: web, newName: acme/web, newTag: \"1\"}\n-- apps/web/d.yaml --\n"
	for _, test := range []struct {
		name, files string
		overrides   []string
		want        string
	}{
		{"none", "", nil, "acme/web:1 apps/web/kustomization.yaml images[web]"},
		{"the Application", "", []string{"web=acme/web:2"}, "acme/web:2 Application images[web]"},
		{"it replaces the whole entry", "", []string{"web:2"}, "web:2 Application images[web]"},
		{"an asterisk keeps a part", "", []string{"web=*:2@sha256:abc"}, "acme/web:2@sha256:abc Application images[web]"},
		{"for another image", "", []string{"side:2"}, "acme/web:1 apps/web/kustomization.yaml images[web]"},
		{"for another image, with two entries for this one", "-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages: [{name: web, newTag: \"5\"}, {name: web, newTag: \"6\"}]\n", []string{"side:2"}, "web:5 apps/web/kustomization.yaml images[web]"},
		{"a file", "-- apps/web/.argocd-source.yaml --\nkustomize: {images: [\"web=acme/web:3\"]}\n", []string{"web=acme/web:2"}, "acme/web:3 apps/web/.argocd-source.yaml images[web]"},
		{"the Application's file comes later", "-- apps/web/.argocd-source.yaml --\nkustomize: {images: [\"web=acme/web:3\"]}\n-- apps/web/.argocd-source-web.yaml --\nkustomize: {images: [\"web=acme/web:4\"]}\n", nil, "acme/web:4 apps/web/.argocd-source-web.yaml images[web]"},
		{"with its namespace", "-- apps/web/.argocd-source-argocd_web.yaml --\nkustomize: {images: [\"web=acme/web:4\"]}\n", nil, "acme/web:4 apps/web/.argocd-source-argocd_web.yaml images[web]"},
		{"a file of another Application", "-- apps/web/.argocd-source-shop.yaml --\nkustomize: {images: [\"web=acme/web:4\"]}\n", nil, "acme/web:1 apps/web/kustomization.yaml images[web]"},
		{"a file about something else", "-- apps/web/.argocd-source.yaml --\nkustomize: {namePrefix: \"\"}\n", []string{"web=acme/web:2"}, "acme/web:2 Application images[web]"},
		{"a file that takes it away", "-- apps/web/.argocd-source.yaml --\nkustomize: null\n", []string{"web=acme/web:2"}, "acme/web:1 apps/web/kustomization.yaml images[web]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := kustomized
			s.overrides = test.overrides
			m := files(base + deployment("web", "web", "web") + test.files)
			rs, err := find(t.Context(), m, s)
			if err != nil {
				t.Fatal(err)
			}
			equalLines(t, shownRecords(rs), []string{"Deployment/web " + test.want})
			if strings.Contains(test.want, " apps/web/kustomization.yaml ") {
				return
			}
			_, err = edit(t.Context(), m, s, ids(rs), rs[0].repository+":9")
			if err == nil || !strings.Contains(err.Error(), "remove it there first") {
				t.Errorf("edit: %v", err)
			}
		})
	}
}

func ids(rs []record) []id {
	var out []id
	for _, r := range rs {
		out = append(out, r.id)
	}
	return out
}

func TestFindRefuses(t *testing.T) {
	root := func(s string) string { return "-- apps/web/kustomization.yaml --\n" + s + "\n" }
	deep := ""
	for i := range maxDepth + 1 {
		deep += fmt.Sprintf("-- d%d/kustomization.yaml --\nresources: [../d%d]\n", i, i+1)
	}
	wide := "" // each level uses the next one twice
	for i := range 20 {
		wide += fmt.Sprintf("-- d%d/kustomization.yaml --\nresources: [../d%d, ../d%d]\n", i, i+1, i+1)
	}
	for _, test := range []struct{ name, files, want string }{
		{"out of the repository", root("resources: [../../../other]"), "outside the repository"},
		{"an absolute path", root("resources: [/etc/passwd]"), "outside the repository"},
		{"a patch out of the repository", root("patches: [{path: ../../../p.yaml}]"), "outside the repository"},
		{"a link to a file", root("resources: [d.yaml]") + "-- apps/web/d.yaml --\n-> ../../secret.yaml\n", "apps/web/d.yaml is a symbolic link"},
		{"a link on the way", root("resources: [../../base/web]") + "-- base --\n-> other\n", "base is a symbolic link"},
		{"a kustomization that is a link", "-- apps/web/kustomization.yaml --\n-> ../k.yaml\n", "is a symbolic link"},
		{"two kustomizations", root("resources: []") + "-- apps/web/Kustomization --\nresources: []\n", "apps/web has more than one kustomization file"},
		{"none", "-- apps/web/d.yaml --\n" + deployment("web", "web", "web"), "apps/web has no kustomization file"},
		{"a circle", root("resources: [../../base]") + "-- base/kustomization.yaml --\nresources: [../apps/web]\n", "apps/web includes itself"},
		{"too deep", root("resources: [../../d0]") + deep + fmt.Sprintf("-- d%d/kustomization.yaml --\nresources: []\n", maxDepth+1), "more than 32 directories deep"},
		{"too much work", root("resources: [../../d0]") + wide + "-- d20/kustomization.yaml --\nresources: []\n", "more than 1000 directories"},
		{"large files", root("resources: [d.yaml, e.yaml]") + "-- apps/web/d.yaml --\n#" + strings.Repeat("x", maxSize<<19) + "\n-- apps/web/e.yaml --\n#" + strings.Repeat("x", maxSize<<19) + "\n", "the manifests in apps/web are larger than 16 MiB together"},
		{"broken YAML", root("resources: [d.yaml]") + "-- apps/web/d.yaml --\na: [\n", "apps/web/d.yaml: "},
		{"too many images", root("resources: [d.yaml]") + "-- apps/web/d.yaml --\ncontainers:\n" + strings.Repeat("- image: a\n", maxRecords+1), "more than 10000 images"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := find(t.Context(), files(test.files), kustomized)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v, want %q", err, test.want)
			}
		})
	}
	many := memory{"apps/web/kustomization.yaml": "resources: []\n"}
	for i := range maxEntries {
		many[fmt.Sprintf("apps/web/%d", i)] = ""
	}
	if _, err := find(t.Context(), many, kustomized); err == nil || !strings.Contains(err.Error(), "more than 10000 files") {
		t.Errorf("many files: %v", err)
	}
	// An address elsewhere is left to the comparison with the live image.
	if rs, err := find(t.Context(), files(root("resources: [\"https://example.com/a.yaml\", \"github.com/acme/base?ref=v1\"]")), kustomized); err != nil || len(rs) != 0 {
		t.Errorf("addresses: %v, %v", rs, err)
	}
}

// counter counts how often a tree is read.
type counter struct {
	memory
	reads int
}

func (c *counter) read(ctx context.Context, paths ...string) (map[string][]byte, error) {
	c.reads++
	return c.memory.read(ctx, paths...)
}

// Every read may be a trip to a server, so files are read together.
func TestFindReadsInBatches(t *testing.T) {
	s := "-- apps/web/kustomization.yaml --\nresources: [a, b, c]\n"
	for _, d := range []string{"a", "b", "c"} {
		s += "-- apps/web/" + d + "/kustomization.yaml --\nresources: [d.yaml, e.yaml]\n-- apps/web/" + d + "/d.yaml --\n" + deployment(d, "web", "web") + "-- apps/web/" + d + "/e.yaml --\n" + deployment(d+"2", "web", "web")
	}
	c := &counter{memory: files(s)}
	if rs, err := find(t.Context(), c, kustomized); err != nil || len(rs) != 6 {
		t.Fatal(rs, err)
	}
	if c.reads != 3 {
		t.Errorf("%d reads, want 3", c.reads)
	}
}

func TestChoose(t *testing.T) {
	r := func(doc, image string) record {
		x := record{id: id{"d.yaml", doc, "image"}}
		x.repository, x.tag, x.digest = split(image)
		return x
	}
	for _, test := range []struct {
		name, live string
		in         []record
		want, err  string
	}{
		{"all with the image", "web:1", []record{r("a", "web:1"), r("b", "docker.io/library/web:1"), r("c", "side:1")}, "a b", ""},
		{"one of two versions", "web:1", []record{r("a", "web:1"), r("b", "web:2")}, "a", ""},
		{"another version", "ghcr.io/acme/web:1", []record{r("a", "ghcr.io/acme/web:2"), r("b", "side:1")}, "", "the manifests name ghcr.io/acme/web:2, and not ghcr.io/acme/web:1"},
		{"a digest more", "web:1@sha256:abc", []record{r("a", "web:1")}, "", "the manifests name web:1, and not web:1@sha256:abc"},
		{"other images", "web:1", []record{r("b", "side:1"), r("a", "acme/web:1")}, "", "the manifests name acme/web:1, side:1, and not web:1"},
		{"nothing", "web:1", nil, "", "the manifests name no image"},
		{"one file with two results", "web:1", []record{r("a", "web:1"), r("a", "web:2")}, "", "d.yaml is used more than once, with the images web:1 and web:2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := choose(test.in, test.live)
			if (err != nil || test.err != "") && fmt.Sprint(err) != test.err {
				t.Errorf("got %v, want %q", err, test.err)
			}
			var docs []string
			for _, r := range got {
				docs = append(docs, r.doc)
			}
			if strings.Join(docs, " ") != test.want {
				t.Errorf("got %v, want %s", docs, test.want)
			}
		})
	}
	var many []record
	for i := range 20 {
		many = append(many, r("a", fmt.Sprintf("web%02d:1", i)))
	}
	if _, err := choose(many, "x:1"); err == nil || !strings.Contains(err.Error(), "web07:1 and 12 more, and not x:1") {
		t.Errorf("a long list: %v", err)
	}
}
