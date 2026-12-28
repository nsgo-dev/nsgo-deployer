package argocd

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	k8syaml "sigs.k8s.io/yaml"
)

const newDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// changed edits the records of live to image and returns the files after it.
func changed(t *testing.T, m memory, s source, live, image string) (*edited, error) {
	t.Helper()
	rs, err := find(t.Context(), m, s)
	if err != nil {
		t.Fatal(err)
	}
	set, err := choose(rs, live)
	if err != nil {
		t.Fatal(err)
	}
	return edit(t.Context(), m, s, ids(set), image)
}

// TestEditEntry changes a kustomization and compares every byte.
func TestEditEntry(t *testing.T) {
	const head = "resources:\n- d.yaml\n"
	for _, test := range []struct{ name, before, image, after string }{
		{"a tag", head + "images:\n  # the shop\n  - name: web   # name\n    newTag: 2.8.1 # tag\n  - name: side\n    newTag: 1.0.0\n", "web:2.9.0", head + "images:\n  # the shop\n  - name: web   # name\n    newTag: 2.9.0 # tag\n  - name: side\n    newTag: 1.0.0\n"},
		{"the quotes stay", head + "images:\n- newTag: '2.8.1'\n  name: \"web\"\n", "web:2.9.0", head + "images:\n- newTag: '2.9.0'\n  name: \"web\"\n"},
		{"flow style", head + "images: [{name: web, newTag: 2.8.1}]\n", "web:2.9.0", head + "images: [{name: web, newTag: 2.9.0}]\n"},
		{"a number gets quotes", head + "images:\n- name: web\n  newTag: 2.8.1\n", "web:1.10", head + "images:\n- name: web\n  newTag: \"1.10\"\n"},
		{"a zero first", head + "images:\n- name: web\n  newTag: 2.8.1\n", "web:0123", head + "images:\n- name: web\n  newTag: \"0123\"\n"},
		{"a word old readers take for a truth value", head + "images:\n- name: web\n  newTag: 2.8.1\n", "web:on", head + "images:\n- name: web\n  newTag: \"on\"\n"},
		{"a number with a letter", head + "images:\n- name: web\n  newTag: 2.8.1\n", "web:1e3", head + "images:\n- name: web\n  newTag: \"1e3\"\n"},
		{"a tag for a digest", head + "images:\n- digest: sha256:abc # pinned\n  name: web\n", "web:2.9.0", head + "images:\n- newTag: 2.9.0 # pinned\n  name: web\n"},
		{"a digest for a tag, in flow style", head + "images: [{name: web, newTag: 2.8.1}]\n", "web@" + newDigest, head + "images: [{name: web, digest: " + newDigest + "}]\n"},
		{"both, wanted a tag", head + "images:\n- name: web\n  newTag: 2.8.1\n  digest: sha256:abc\n- name: side\n  newTag: x\n", "web:2.9.0", head + "images:\n- name: web\n  newTag: 2.9.0\n- name: side\n  newTag: x\n"},
		{"both, wanted the tag that is there", head + "images:\n- name: web\n  digest: sha256:abc # old\n  newTag: 2.8.1", "web:2.8.1", head + "images:\n- name: web\n  newTag: 2.8.1 # old\n"},
		{"over two lines", head + "images:\n- name:\n    web\n  newTag: 2.8.1\n  digest:\n    sha256:abc\n", "web:2.9.0", head + "images:\n- name:\n    web\n  newTag: 2.9.0\n"},
		{"a new key after a name over two lines", head + "images:\n- name:\n    web\n", "web:2.9.0", head + "images:\n- name:\n    web\n  newTag: 2.9.0\n"},
		{"both, the digest on the line of the dash", head + "images:\n- digest: sha256:abc\n  name: web\n  newTag: 2.8.1\n", "web:2.9.0", head + "images:\n- newTag: 2.9.0\n  name: web\n"},
		{"both, wanted a digest", head + "images:\n- name: web\n  newTag: 2.8.1\n  digest: sha256:abc\n", "web@" + newDigest, head + "images:\n- name: web\n  digest: " + newDigest + "\n"},
		{"both, wanted both", head + "images:\n- name: web\n  newTag: 2.8.1\n  digest: sha256:abc\n", "web:2.9.0@" + newDigest, head + "images:\n- name: web\n  newTag: 2.9.0\n  digest: " + newDigest + "\n"},
		{"a digest beside the tag", head + "images:\n  - name: web\n    newTag: 2.8.1\n", "web:2.9.0@" + newDigest, head + "images:\n  - name: web\n    digest: " + newDigest + "\n    newTag: 2.9.0\n"},
		{"neither", head + "images:\n  - newName: ghcr.io/acme/web\n    name: web", "ghcr.io/acme/web:2.9.0", head + "images:\n  - newName: ghcr.io/acme/web\n    name: web\n    newTag: 2.9.0"},
		{"Windows line endings", "# \u00fcber\r\nresources:\r\n- d.yaml\r\nimages:\r\n  - name: web\r\n    newTag: 2.8.1\r\n", "web:2.9.0@" + newDigest, "# \u00fcber\r\nresources:\r\n- d.yaml\r\nimages:\r\n  - name: web\r\n    digest: " + newDigest + "\r\n    newTag: 2.9.0\r\n"},
		{"a byte order mark and letters before the value", "\ufeffimages: [{newName: web, x: \"\u00e4\u4e16\u754c\", name: web, newTag: 2.8.1}]\n" + head, "web:2.9.0", "\ufeffimages: [{newName: web, x: \"\u00e4\u4e16\u754c\", name: web, newTag: 2.9.0}]\n" + head},
		{"a byte order mark and the value further down", "\ufeff" + head + "images:\n- name: web\n  newTag: 2.8.1\n", "web:2.9.0", "\ufeff" + head + "images:\n- name: web\n  newTag: 2.9.0\n"},
		{"rare line breaks", "# a\u2028# b\u0085# c\n" + head + "images:\n- name: web\n  newTag: 2.8.1\n", "web:2.9.0", "# a\u2028# b\u0085# c\n" + head + "images:\n- name: web\n  newTag: 2.9.0\n"},
		{"after a block of text and an odd indentation", "---\nresources:\n        - d.yaml\nconfigMapGenerator:\n- name: x\n  literals:\n  - |-\n    newTag: 2.8.1\n\n    name: web\nimages:\n        -   name: web\n            newTag: 2.8.1\n...\n", "web:2.9.0", "---\nresources:\n        - d.yaml\nconfigMapGenerator:\n- name: x\n  literals:\n  - |-\n    newTag: 2.8.1\n\n    name: web\nimages:\n        -   name: web\n            newTag: 2.9.0\n...\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := memory{"apps/web/kustomization.yaml": test.before, "apps/web/d.yaml": deployment("web", "web", "web")}
			rs, err := find(t.Context(), m, kustomized)
			if err != nil {
				t.Fatal(err)
			}
			e, err := edit(t.Context(), m, kustomized, ids(rs), test.image)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(e.files["apps/web/kustomization.yaml"]); got != test.after || len(e.files) != 1 {
				t.Errorf("got  %q\nwant %q", got, test.after)
			}
			if !slices.Equal(e.touched, []string{"Deployment/web"}) {
				t.Errorf("touched %v", e.touched)
			}
			// The same image again is no change.
			m["apps/web/kustomization.yaml"] = test.after
			if e, err := edit(t.Context(), m, kustomized, ids(rs), test.image); err != nil || len(e.files)+len(e.fields)+len(e.touched) != 0 {
				t.Errorf("again: %v, %v", e, err)
			}
		})
	}
}

// An image that is only outside the Application's path, or in no entry of it, gets an entry of its own: others may use the file it is in.
func TestEditAdds(t *testing.T) {
	const base = "-- base/kustomization.yaml --\nresources: [d.yaml]\nimages:\n- {name: web, newName: acme/web, newTag: \"1\"}\n-- base/d.yaml --\n"
	for _, test := range []struct{ name, before, image, after string }{
		{"at the end", "resources:\n  - ../../base\n", "acme/web:2.9.0", "resources:\n  - ../../base\nimages:\n  - name: acme/web\n    newTag: 2.9.0\n"},
		{"without a last line ending", "resources:\n- ../../base", "acme/web:2@" + newDigest, "resources:\n- ../../base\nimages:\n- name: acme/web\n  newTag: \"2\"\n  digest: " + newDigest},
		{"before the others", "images: # versions\n  # the side car\n  - name: side\n    newTag: x\nresources: [../../base]\n", "acme/web@" + newDigest, "images: # versions\n  - name: acme/web\n    digest: " + newDigest + "\n  # the side car\n  - name: side\n    newTag: x\nresources: [../../base]\n"},
		{"in an empty list", "images:\r\nresources: [../../base]\r\n", "acme/web:2.9.0", "images:\r\n- name: acme/web\r\n  newTag: 2.9.0\r\nresources: [../../base]\r\n"},
		{"the old name does not count", "resources: [../../base]\nimages:\n- name: web\n  newTag: \"5\"\n", "acme/web:2.9.0", "resources: [../../base]\nimages:\n- name: acme/web\n  newTag: 2.9.0\n- name: web\n  newTag: \"5\"\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := files(base + deployment("web", "web", "web") + "---\n" + object("CronJob", "clean", "web", "web"))
			m["apps/web/kustomization.yaml"] = test.before
			e, err := changed(t, m, kustomized, "acme/web:1", test.image)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(e.files["apps/web/kustomization.yaml"]); got != test.after || len(e.files) != 1 {
				t.Errorf("got  %q\nwant %q", got, test.after)
			}
			if !slices.Equal(e.touched, []string{"CronJob/clean", "Deployment/web"}) {
				t.Errorf("touched %v", e.touched)
			}
		})
	}
}

// Every manifest with the image changes, and nothing else in them does.
func TestEditManifests(t *testing.T) {
	const tricky = "# comment\r\nkind: Deployment\r\nmetadata: {name: web}\r\nspec:\r\n    template:\r\n        spec:\r\n            containers:\r\n            -   name: \"\u00fc\"\r\n                image:   'ghcr.io/acme/web:2.8.1'   # \u00fc\r\n                args: [ghcr.io/acme/web:2.8.1]\r\n"
	m := files("-- apps/web/z.yaml --\n" + deployment("web", "web", web+":2.8.1") + "---\n" + object("CronJob", "clean", "a", web+":2.8.1", "side", "side:1") + "-- apps/web/old.yaml --\n" + deployment("old", "web", web+":1.0.0"))
	m["apps/web/b.yaml"] = tricky
	m["apps/web/c.json"] = `{"kind": "Pod", "metadata": {"name": "p"}, "spec": {"containers": [{"image": "ghcr.io/acme/web:2.8.1"}]}}`
	m["apps/web/unused.yaml"] = deployment("unused", "web", web+":2.8.1")
	s := source{path: "apps/web", has: func(_, name string) bool { return name != "unused" }}
	e, err := changed(t, m, s, web+":2.8.1", web+":2.9.0")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"apps/web/z.yaml": strings.ReplaceAll(m["apps/web/z.yaml"], ":2.8.1", ":2.9.0"),
		"apps/web/b.yaml": strings.Replace(tricky, "'ghcr.io/acme/web:2.8.1'", "'ghcr.io/acme/web:2.9.0'", 1),
		"apps/web/c.json": strings.Replace(m["apps/web/c.json"], ":2.8.1", ":2.9.0", 1),
	}
	if len(e.files) != len(want) {
		t.Errorf("%d files", len(e.files))
	}
	for name, text := range want {
		if got := string(e.files[name]); got != text {
			t.Errorf("%s: got %q\nwant %q", name, got, text)
		}
	}
	if want := []string{"CronJob/clean", "Deployment/web", "Pod/p"}; !slices.Equal(e.touched, want) {
		t.Errorf("touched %v, want %v", e.touched, want)
	}
}

func TestEditFields(t *testing.T) {
	m := files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\nimages:\n- name: web\n  digest: sha256:abc\n- digest: sha256:abc\n  name: both\n  newTag: \"2\"\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web", "side", "side:1", "both", "both"))
	for _, test := range []struct{ live, image, want string }{
		{"web@sha256:abc", "web:2", "apps/web/kustomization.yaml images[web].digest: sha256:abc -> \napps/web/kustomization.yaml images[web].newTag:  -> 2\n"},
		{"both:2@sha256:abc", "both:3", "apps/web/kustomization.yaml images[both].newTag: 2 -> 3\napps/web/kustomization.yaml images[both].digest: sha256:abc -> \n"},
		{"side:1", "side:2", "apps/web/d.yaml Deployment/web spec.template.spec.containers[side].image: side:1 -> side:2\n"},
	} {
		e, err := changed(t, m, kustomized, test.live, test.image)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, f := range e.fields {
			got += fmt.Sprintf("%s %s: %s -> %s\n", f.file, f.path, f.old, f.new)
		}
		if got != test.want {
			t.Errorf("got %q\nwant %q", got, test.want)
		}
	}
}

// The app's own container decides what the image is today. What came since then with the same image goes with it, and what left is no obstacle.
func TestEditSince(t *testing.T) {
	const root = "-- apps/web/kustomization.yaml --\nresources: [web.yaml, worker.yaml]\n"
	then := files(root + "-- apps/web/web.yaml --\n" + deployment("web", "web", "web:1") + "-- apps/web/worker.yaml --\n" + deployment("worker", "worker", "web:1"))
	rs, err := find(t.Context(), then, kustomized)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, worker, more, touched, kept string }{
		{"one more", deployment("worker", "worker", "web:2"), object("Job", "migrate", "a", "web:2"), "Deployment/web Deployment/worker Job/migrate", ""},
		{"one is gone", "", "", "Deployment/web", ""},
		{"one is in another file", "", deployment("worker", "worker", "web:2"), "Deployment/web Deployment/worker", ""},
		{"one is in another file, with another version", "", deployment("worker", "worker", "web:1"), "Deployment/web", "Deployment/worker web:1"},
		{"one has another image", deployment("worker", "worker", "worker:7"), "", "Deployment/web", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := files("-- apps/web/kustomization.yaml --\nresources: [web.yaml, worker.yaml, more.yaml]\n-- apps/web/web.yaml --\n" + deployment("web", "web", "web:2"))
			now["apps/web/worker.yaml"], now["apps/web/more.yaml"] = test.worker, test.more
			for _, image := range []string{"web:3", "web:2"} { // Git names web:2 already, so then nothing changes
				e, err := edit(t.Context(), now, kustomized, ids(rs), image)
				if err != nil {
					t.Fatal(err)
				}
				var kept []string
				for _, r := range e.kept {
					kept = append(kept, r.kind+"/"+r.name+" "+r.image())
				}
				touched := test.touched
				if image == "web:2" {
					touched = ""
				}
				if got := strings.Join(e.touched, " "); got != touched || strings.Join(kept, " ") != test.kept {
					t.Errorf("%s: touched %s, want %s, kept %v, want %s", image, got, touched, kept, test.kept)
				}
			}
		})
	}
}

// Outside the Application's folder a patch in the file is left alone like everything else.
func TestEditInlinePatchOutside(t *testing.T) {
	m := files("-- apps/web/kustomization.yaml --\nresources: [../../base]\n-- base/kustomization.yaml --\nresources: [d.yaml]\npatches:\n- patch: |-\n    kind: Deployment\n    metadata: {name: web}\n    spec: {template: {spec: {containers: [{name: web, image: \"web:1\"}]}}}\n-- base/d.yaml --\n" + deployment("web", "web", "web"))
	e, err := changed(t, m, kustomized, "web:1", "web:2")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(e.files["apps/web/kustomization.yaml"]), "resources: [../../base]\nimages:\n- name: web\n  newTag: \"2\"\n"; got != want || len(e.files) != 1 {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Kustomize takes newName as it is, so a tag in it is one in the image.
func TestEditVersionInName(t *testing.T) {
	const entry = "resources: [d.yaml]\nimages:\n- name: app\n  newName: ghcr.io/acme/web:1.0\n"
	m := memory{"apps/web/kustomization.yaml": entry, "apps/web/d.yaml": deployment("web", "web", "app")}
	if e, err := changed(t, m, kustomized, web+":1.0", web+":2.0"); err == nil || !strings.Contains(err.Error(), "apps/web/kustomization.yaml:4: newName has a version in it; move it to newTag or digest first") {
		t.Errorf("got %v, %v", e, err)
	}
	// From outside its folder an entry for the whole name puts it right.
	m = memory{"apps/web/kustomization.yaml": "resources: [../../base]\n", "base/kustomization.yaml": entry, "base/d.yaml": m["apps/web/d.yaml"]}
	e, err := changed(t, m, kustomized, web+":1.0", web+":2.0")
	if err != nil {
		t.Fatal(err)
	}
	for file, data := range e.files {
		m[file] = string(data)
	}
	if rs, err := find(t.Context(), m, kustomized); err != nil || rs[0].image() != web+":2.0" {
		t.Errorf("got %v, %v", rs, err)
	}
}

// Argo CD takes the last of two equal keys. Which one a person means is not guessed, but the reason is said.
func TestEditDuplicateKey(t *testing.T) {
	m := memory{"apps/web/d.yaml": deployment("web", "web", "web:1") + "---\nkind: ConfigMap\nmetadata:\n  name: x\n  labels:\n    a: b\n    a: b\n"}
	if e, err := changed(t, m, source{path: "apps/web"}, "web:1", "web:2"); err == nil || !strings.Contains(err.Error(), `apps/web/d.yaml could not be changed safely; change it by hand: line 17: mapping key "a" already defined at line 16`) {
		t.Errorf("got %v, %v", e, err)
	}
}

// The records are those chosen at a commit that explains the live image. At another one they may have any version.
func TestEditByIdentity(t *testing.T) {
	const live = "ghcr.io/acme/app:web-2.8"
	at := func(tag string) memory {
		return files("-- apps/web/kustomization.yaml --\nresources: [d.yaml]\n-- apps/web/d.yaml --\n" + deployment("web", "web", "ghcr.io/acme/app:"+tag) + "---\n" + deployment("worker", "worker", "ghcr.io/acme/app:worker-2.7"))
	}
	rs, err := find(t.Context(), at("web-2.8"), kustomized)
	if err != nil {
		t.Fatal(err)
	}
	set, err := choose(rs, live)
	if err != nil {
		t.Fatal(err)
	}
	// A sync of 2.9 failed, so the branch is ahead of the cluster.
	e, err := edit(t.Context(), at("web-2.9"), kustomized, ids(set), live)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(e.files["apps/web/d.yaml"]), at("web-2.8")["apps/web/d.yaml"]; got != want {
		t.Errorf("got %s", got)
	}
	if !slices.Equal(e.touched, []string{"Deployment/web"}) {
		t.Errorf("touched %v", e.touched)
	}
	m := at("web-2.9")
	m["apps/web/d.yaml"] = deployment("shop", "web", "ghcr.io/acme/app:web-2.9")
	if _, err := edit(t.Context(), m, kustomized, ids(set), live); err == nil || !strings.Contains(err.Error(), "apps/web/d.yaml has no image of Deployment/web") {
		t.Errorf("renamed: %v", err)
	}
}

// A hook changes with the others although it is not among the resources of the Application. Leaving out a migration would be the worst thing to do.
func TestEditHooks(t *testing.T) {
	hook := strings.Replace(object("Job", "migrate", "web", "web:1"), "metadata:\n", "metadata:\n  annotations: {argocd.argoproj.io/hook: PreSync}\n", 1)
	m := files("-- apps/web/kustomization.yaml --\nresources: [d.yaml, job.yaml]\nnamePrefix: eu-\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web:1") + "-- apps/web/job.yaml --\n" + hook)
	s := kustomized
	s.has = func(kind, name string) bool { return kind == "Deployment" && name == "eu-web" }
	want := "Deployment/eu-web Job/eu-migrate"
	for range 2 {
		e, err := changed(t, m, s, "web:1", "web:2")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(e.touched, " "); got != want || len(e.files) != 2 {
			t.Errorf("touched %s, want %s, in %d files", got, want, len(e.files))
		}
		// The same as plain manifests.
		delete(m, "apps/web/kustomization.yaml")
		s = source{path: "apps/web", has: func(kind, name string) bool { return kind == "Deployment" && name == "web" }}
		want = "Deployment/web Job/migrate"
	}
}

func TestEditRefuses(t *testing.T) {
	const hand = "has to be changed by hand"
	root := func(images string) string {
		return "-- apps/web/kustomization.yaml --\nresources: [d.yaml]\n" + images + "\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web")
	}
	manifest := func(image string) string {
		return "-- apps/web/kustomization.yaml --\nresources: [d.yaml]\n-- apps/web/d.yaml --\nkind: Deployment\nmetadata: {name: web}\nx: &i web:1\nspec:\n  containers:\n  - image: " + image + "\n"
	}
	for _, test := range []struct{ name, files, image, want string }{
		{"another repository", root("images: [{name: web, newTag: v1}]"), "acme/web:2", "change the image's repository in Git first, then deploy its versions from here"},
		{"no version", root("images: [{name: web, newTag: v1}]"), "web", "neither a tag nor a digest"},
		{"no image", root("images: [{name: web, newTag: v1}]"), "Web:1 2", "invalid reference format"},
		{"a tag suffix", root("images:\n- name: web\n  tagSuffix: -arm"), "web:2", "apps/web/kustomization.yaml:4: replace tagSuffix with newTag first"},
		{"a key to add in flow style", root("images: [{name: web, newName: web}]"), "web:2", "apps/web/kustomization.yaml:2: put name, newTag and digest of this entry on lines of their own first"},
		{"a key to remove in flow style", root("images: [{name: web, newTag: v1, digest: \"sha256:abc\"}]"), "web:2", "on lines of their own first"},
		{"an anchor", manifest("&a web:1"), "web:2", "apps/web/d.yaml:6: this is not written as plain text or in simple quotes, so it " + hand},
		{"an alias", manifest("*i"), "web:2", hand},
		{"a tag", manifest("!!str web:1"), "web:2", hand},
		{"a block", manifest("|-\n      web:1"), "web:2", hand},
		{"an escape", manifest("\"web\\x3a1\""), "web:2", hand},
		{"an inline patch", "-- apps/web/kustomization.yaml --\nresources: [d.yaml]\npatches:\n- patch: |-\n    kind: Deployment\n    metadata: {name: web}\n    spec: {template: {spec: {containers: [{name: web, image: \"web:1\"}]}}}\n-- apps/web/d.yaml --\n" + deployment("web", "web", "web"), "web:2", "in a patch inside the file"},
		{"a new entry that changes another version", "-- apps/web/kustomization.yaml --\nresources: [d.yaml, ../../base]\n-- apps/web/d.yaml --\n" + deployment("worker", "web", "web:7") + "-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web:1"), "web:2", "this would also change Deployment/worker, which has another version, web:7"},
		{"a new entry in flow style", "-- apps/web/kustomization.yaml --\n{resources: [../../base]}\n-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web:1"), "web:2", "on lines of their own first"},
		{"a new entry in a list in flow style", "-- apps/web/kustomization.yaml --\nresources: [../../base]\nimages: []\n-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web:1"), "web:2", "apps/web/kustomization.yaml:2: put the entries of images on lines of their own first"},
		{"a second document after the kustomization", "-- apps/web/kustomization.yaml --\nresources: [../../base]\n---\na: b\n-- base/kustomization.yaml --\nresources: [d.yaml]\n-- base/d.yaml --\n" + deployment("web", "web", "web:1"), "web:2", "apps/web/kustomization.yaml could not be changed safely; change it by hand"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := files(test.files)
			rs, err := find(t.Context(), m, kustomized)
			if err != nil {
				t.Fatal(err)
			}
			rs = slices.DeleteFunc(rs, func(r record) bool { return r.name != "web" })
			e, err := edit(t.Context(), m, kustomized, ids(rs), test.image)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v, %v, want %q", e, err, test.want)
			}
		})
	}
}

func TestArgocdParityHelpers(t *testing.T) {
	usualRe := regexp.MustCompile(`^(items\[\d+\]\.)?spec\.(template\.spec\.)?(containers|initContainers)\[`)
	paths := []string{
		"spec.containers[web].image",
		"spec.initContainers[0].image",
		"spec.template.spec.containers[web].image",
		"spec.template.spec.initContainers[migrate].image",
		"items[0].spec.template.spec.containers[web].image",
		"items[12].spec.containers[a].image",
		"items[].spec.containers[a].image",
		"spec.jobTemplate.spec.template.spec.containers[a].image",
		"containers[web].image",
	}
	for _, p := range paths {
		if got, want := isUsual(p), usualRe.MatchString(p); got != want {
			t.Errorf("isUsual(%q) = %v, want %v", p, got, want)
		}
	}
	plainCases := []string{
		"2.9.0", "1.2.3-rc1", "0.0.1", "1.10", "0123", "2", "1e3",
		"on", "off", "yes", "no", "true", "false", "null", "~", "2026-12-27",
		"sha256:0123456789abcdef", "sha256:abc", "sha256:", "sha256:xyz",
		"acme/web", "ghcr.io/acme/web:2.9.0", "ghcr.io/acme/web@sha256:abc", "acme/web:", "acme/web: 1",
		"1:20", "1.2.", "1..2", "v1.2.3",
	}
	for _, v := range plainCases {
		var a, b struct{ V any }
		doc := []byte("v: " + v)
		want := yaml.Unmarshal(doc, &a) == nil && a.V == v && k8syaml.Unmarshal(doc, &b) == nil && b.V == v
		if got := plain(v); got != want {
			t.Errorf("plain(%q) = %v, want %v", v, got, want)
		}
	}
}
