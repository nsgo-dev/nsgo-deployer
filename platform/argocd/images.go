package argocd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.yaml.in/yaml/v3"
)

// The limits keep a repository from hanging the program or filling its memory.
const (
	maxVisits  = 1000  // directories read by Kustomize, each counted as often as it is used
	maxDepth   = 32    // directories inside each other
	maxSize    = 16    // MiB of all files together; the definitions of one operator can be 6
	maxEntries = 10000 // files below one directory
	maxRecords = 10000
)

// tree is the files of one commit.
type tree interface {
	list(ctx context.Context, dir string) ([]entry, error)                // every file below dir, any depth; empty when there is none
	read(ctx context.Context, paths ...string) (map[string][]byte, error) // a missing path is an error that satisfies errors.Is(err, fs.ErrNotExist)
}

type entry struct{ path, mode string } // mode as git writes it: 100644, 100755, 120000, 160000

// source says how Argo CD reads the files.
type source struct {
	path                   string // clean, slash-separated, "" is the root
	kustomize, recurse     bool
	include, exclude       string                       // spec.source.directory
	application, namespace string                       // for the .argocd-source files
	overrides              []string                     // spec.source.kustomize.images
	prefix, suffix         string                       // spec.source.kustomize.namePrefix and nameSuffix
	has                    func(kind, name string) bool // whether the Application manages it
}

// id says which container a record is about. It stays the same when the image changes.
type id struct{ file, doc, path string } // file, "Deployment/web", YAML path of the literal

// record is one container's image in the manifests. While a kustomization is read there is also one without a path for each object, so that a patch can add a container to it.
type record struct {
	id
	repository, tag, digest string // what Kustomize would make of it
	at                      place  // what has the last word

	kind, name string // the object, with the prefixes and suffixes Kustomize gave the name so far
	hook       bool   // Argo CD runs it during a sync and does not list it among what it manages
}

// place is what sets an image.
type place struct {
	file string // empty if the Application itself sets it
	path string // such as images[ghcr.io/acme/web]

	node     *yaml.Node // the image, or the mapping of an images entry
	override bool       // from the Application or an .argocd-source file
	inline   bool       // from a patch written into a kustomization
}

func (r record) image() string { return join(r.repository, r.tag, r.digest) }

func join(repository, tag, digest string) string {
	if tag != "" {
		repository += ":" + tag
	}
	if digest != "" {
		repository += "@" + digest
	}
	return repository
}

func split(image string) (repository, tag, digest string) {
	repository, digest, _ = strings.Cut(image, "@")
	if i := strings.LastIndexByte(repository, ':'); i > strings.LastIndexByte(repository, '/') {
		repository, tag = repository[:i], repository[i+1:]
	}
	return repository, tag, digest
}

var (
	normalRepoCache, _  = lru.New[string, string](512)
	imageNameReCache, _ = lru.New[string, *regexp.Regexp](256)
)

// normal returns the full name of a repository: nginx is docker.io/library/nginx. A name that still has a tag, as in the broken image web:1:2, is none.
func normal(repository string) string {
	if len(repository) <= 256 {
		if cached, ok := normalRepoCache.Get(repository); ok {
			return cached
		}
	}
	out := repository
	if n, err := reference.ParseNormalizedNamed(repository); err == nil && reference.IsNameOnly(n) {
		out = n.Name()
	}
	if len(repository) <= 256 {
		normalRepoCache.Add(repository, out)
	}
	return out
}

func sameImage(a, b string) bool {
	if a == b {
		return true
	}
	ar, at, ad := split(a)
	br, bt, bd := split(b)
	return at == bt && ad == bd && (ar == br || normal(ar) == normal(br))
}

// find returns the images of all containers in the files Argo CD reads. It follows the rules of Kustomize for images, names and patches that name a container. It does not know replacements, JSON patches and plugins, so a caller has to compare the result with what runs.
func find(ctx context.Context, t tree, s source) ([]record, error) {
	w, err := walk(ctx, t, s, nil)
	if err != nil {
		return nil, err
	}
	return w.records, nil
}

// choose picks the records of the image live. The error says what was found instead.
func choose(rs []record, live string) ([]record, error) {
	var out []record
	var same, all []string // images of the same repository, and all
	liveRepo, liveTag, liveDigest := split(live)
	normLive := normal(liveRepo)
	for _, r := range rs {
		img := r.image()
		all = append(all, img)
		sameRepo := r.repository == liveRepo || normal(r.repository) == normLive
		if sameRepo {
			same = append(same, img)
			if r.tag == liveTag && r.digest == liveDigest {
				out = append(out, r)
			}
		}
	}
	switch {
	case len(all) == 0:
		return nil, errors.New("the manifests name no image")
	case len(same) == 0:
		return nil, fmt.Errorf("the manifests name %s, and not %s", some(all), live)
	case len(out) == 0:
		return nil, fmt.Errorf("the manifests name %s, and not %s", some(same), live)
	}
	outIDs := make(map[id]struct{}, len(out))
	for _, o := range out {
		outIDs[o.id] = struct{}{}
	}
	for _, r := range rs {
		if _, ok := outIDs[r.id]; ok {
			if !(r.tag == liveTag && r.digest == liveDigest && (r.repository == liveRepo || normal(r.repository) == normLive)) {
				return nil, fmt.Errorf("%s is used more than once, with the images %s and %s", r.file, live, r.image())
			}
		}
	}
	return out, nil
}

// some lists the first few of s.
func some(s []string) string {
	const most = 8
	slices.Sort(s)
	if s = slices.Compact(s); len(s) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(s[:most], ", "), len(s)-most)
	}
	return strings.Join(s, ", ")
}

// walker reads what an Application consists of.
type walker struct {
	t       tree
	s       source
	files   map[string][]byte
	docs    map[string][]*yaml.Node
	lits    map[string][]record
	lists   map[string][]entry
	kusts   map[string]*kustomization // by directory
	size    int                       // bytes read
	visits  int
	open    bool // the kustomizations also use something that is not in the tree
	records []record
}

// kustomization is what matters here of a kustomization file. Its paths are those of the tree.
type kustomization struct {
	file                  string
	root                  *yaml.Node
	resources, components []ref
	patches               []patch
	images                []change
	prefix, suffix        string
}

type ref struct {
	path string
	dir  bool
}

type patch struct {
	file       string       // empty for one written into the kustomization
	docs       []*yaml.Node // of an inline one
	target     bool
	vague      bool // the target also has conditions that are not looked at
	kind, name *regexp.Regexp
}

// change is an entry of a kustomization's images.
type change struct {
	name, newName, newTag, digest, tagSuffix string
	at                                       place
}

// walk takes the content of the files in known from there instead of from t.
func walk(ctx context.Context, t tree, s source, known map[string][]byte) (*walker, error) {
	files := make(map[string][]byte, len(known))
	for file, data := range known {
		files[file] = data
	}
	return walkOwned(ctx, t, s, files, map[string][]*yaml.Node{}, map[string][]record{}, map[string][]entry{})
}

// walkOwned runs a walk taking ownership of the provided files, docs, and lits maps.
func walkOwned(ctx context.Context, t tree, s source, files map[string][]byte, docs map[string][]*yaml.Node, lits map[string][]record, lists map[string][]entry) (*walker, error) {
	if files == nil {
		files = map[string][]byte{}
	}
	if docs == nil {
		docs = map[string][]*yaml.Node{}
	}
	if lits == nil {
		lits = map[string][]record{}
	}
	if lists == nil {
		lists = map[string][]entry{}
	} else {
		copied := make(map[string][]entry, len(lists))
		for dir, es := range lists {
			copied[dir] = es
		}
		lists = copied
	}
	w := &walker{
		t:     t,
		s:     s,
		files: files,
		docs:  docs,
		lits:  lits,
		lists: lists,
		kusts: map[string]*kustomization{},
	}
	if !s.kustomize {
		return w, w.directory(ctx)
	}
	if err := w.collect(ctx); err != nil {
		return nil, err
	}
	if err := w.override(ctx); err != nil {
		return nil, err
	}
	var err error
	w.records, err = w.visit(s.path, nil, nil)
	w.records = slices.DeleteFunc(w.records, func(r record) bool { return r.path == "" })
	return w, err
}

func (w *walker) list(ctx context.Context, dir string) ([]entry, error) {
	if es, ok := w.lists[dir]; ok {
		return es, nil
	}
	es, err := w.t.list(ctx, dir)
	if err != nil {
		return nil, err
	}
	if len(es) > maxEntries {
		return nil, fmt.Errorf("%s has more than %d files", shown(dir), maxEntries)
	}
	w.lists[dir] = es
	return es, nil
}

// load reads files, all in one go because each read may be a trip to the server.
func (w *walker) load(ctx context.Context, files []string) error {
	files = slices.DeleteFunc(slices.Clone(files), func(f string) bool { return w.files[f] != nil })
	slices.Sort(files)
	if files = slices.Compact(files); len(files) == 0 {
		return nil
	}
	got, err := w.t.read(ctx, files...)
	if err != nil {
		return err
	}
	for _, f := range files {
		if w.size += len(got[f]); w.size > maxSize<<20 {
			return fmt.Errorf("the manifests in %s are larger than %d MiB together", shown(w.s.path), maxSize)
		}
		w.files[f] = append([]byte{}, got[f]...)
	}
	return nil
}

// parse returns the documents of a file that load has read. With an error it returns those before it.
func (w *walker) parse(file string) ([]*yaml.Node, error) {
	if docs, ok := w.docs[file]; ok {
		return docs, nil
	}
	docs, err := documents(w.files[file])
	if err != nil {
		return docs, fmt.Errorf("%s: %w", file, err)
	}
	w.docs[file] = docs
	return docs, nil
}

func documents(data []byte) ([]*yaml.Node, error) {
	var docs []*yaml.Node
	for d := yaml.NewDecoder(bytes.NewReader(data)); ; {
		var n yaml.Node
		if err := d.Decode(&n); errors.Is(err, io.EOF) {
			return docs, nil
		} else if err != nil {
			return docs, err
		}
		docs = append(docs, &n)
	}
}

// directory reads plain manifests.
func (w *walker) directory(ctx context.Context) error {
	es, err := w.list(ctx, w.s.path)
	if err != nil {
		return err
	}
	set, err := w.settings(ctx)
	if err != nil {
		return err
	}
	recurse := merged(set, "directory", "recurse", strconv.FormatBool(w.s.recurse)) == "true"
	include, err := glob(cmp.Or(merged(set, "directory", "include", w.s.include), "*"))
	if err != nil {
		return err
	}
	exclude, err := glob(merged(set, "directory", "exclude", w.s.exclude))
	if err != nil {
		return err
	}
	var files []string
	for _, e := range es {
		dir := path.Dir("/" + e.path)
		if below := strings.TrimPrefix(strings.TrimPrefix(e.path, w.s.path), "/"); exclude.MatchString(below) || !include.MatchString(below) {
			continue
		}
		if regular(e) && (recurse || dir == path.Clean("/"+w.s.path)) && slices.Contains([]string{".yaml", ".yml", ".json"}, path.Ext(e.path)) {
			files = append(files, e.path)
		}
	}
	if err := w.load(ctx, files); err != nil {
		return err
	}
	for _, f := range files {
		if bytes.Contains(w.files[f], []byte("+argocd:skip-file-rendering")) {
			continue
		}
		docs, err := w.parse(f)
		if err != nil {
			if unrelated(f, w.files[f], docs) {
				continue
			}
			return err
		}
		for _, r := range literals(f, docs) {
			if r.path == "" || r.kind == "" {
				continue // Argo CD takes only what has a kind
			}
			if w.s.has == nil || r.hook || w.s.has(r.kind, r.name) {
				w.records = append(w.records, r)
			}
		}
		if len(w.records) > maxRecords {
			return errTooMany
		}
	}
	return nil
}

var errTooMany = fmt.Errorf("the manifests have more than %d images and objects", maxRecords)

// unrelated reports whether Argo CD skips a file that is no valid YAML, such as a template (getObjsFromYAMLOrJSON in reposerver/repository/repository.go of v3.4.4). docs are the documents before the error.
func unrelated(file string, data []byte, docs []*yaml.Node) bool {
	return path.Ext(file) != ".json" && !slices.ContainsFunc(docs, func(d *yaml.Node) bool { return text(d.Content[0], "kind") != "" }) &&
		!(bytes.Contains(data, []byte("apiVersion:")) && bytes.Contains(data, []byte("kind:")) && bytes.Contains(data, []byte("metadata:")))
}

// glob turns a pattern of directory.include or exclude into an expression. Argo CD uses github.com/gobwas/glob without separators, so an asterisk also matches slashes. A pattern that it cannot read, or takes only by accident such as {a, is an error here.
func glob(pattern string) (*regexp.Regexp, error) {
	var out strings.Builder
	in, open := []rune(pattern), 0
	for i := 0; i < len(in); i++ {
		switch c := in[i]; {
		case c == '*':
			out.WriteString(".*")
		case c == '?':
			out.WriteString(".")
		case c == '{':
			open++
			out.WriteString("(?:")
		case c == ',' && open > 0:
			out.WriteString("|")
		case c == '}' && open > 0:
			open--
			out.WriteString(")")
		case c == '[':
			n := slices.Index(in[i:], ']')
			if n < 0 {
				return nil, errPattern(pattern)
			}
			chars, not := strings.CutPrefix(string(in[i+1:i+n]), "!")
			set := []rune(chars)
			between := len(set) > 1 && set[1] == '-'
			if len(set) == 0 || between && len(set) != 3 || slices.Contains(set, '\\') {
				return nil, errPattern(pattern)
			}
			out.WriteString("[")
			if not {
				out.WriteString("^")
			}
			for k, r := range set {
				if between && k == 1 {
					out.WriteString("-")
				} else {
					fmt.Fprintf(&out, `\x{%x}`, r)
				}
			}
			out.WriteString("]")
			i += n
		default:
			if c == '\\' {
				if i++; i == len(in) {
					return nil, errPattern(pattern)
				}
			}
			out.WriteString(regexp.QuoteMeta(string(in[i])))
		}
	}
	e, err := regexp.Compile("(?s)^(?:" + out.String() + ")$")
	if err != nil {
		return nil, errPattern(pattern)
	}
	return e, nil
}

func errPattern(pattern string) error {
	return fmt.Errorf("the pattern %q for the files Argo CD reads is not supported", pattern)
}

func regular(e entry) bool { return strings.HasPrefix(e.mode, "100") }

// collect reads every file that the kustomizations name, one level of directories at a time.
func (w *walker) collect(ctx context.Context) error {
	for dirs := []string{w.s.path}; len(dirs) > 0; {
		var files []string
		for _, dir := range dirs {
			k := &kustomization{}
			es, err := w.list(ctx, dir)
			if err != nil {
				return err
			}
			for _, e := range es {
				if name, ok := strings.CutPrefix(e.path, dir); !ok || !slices.Contains([]string{"kustomization.yaml", "kustomization.yml", "Kustomization"}, strings.TrimPrefix(name, "/")) {
					continue
				}
				if !regular(e) {
					return fmt.Errorf("%s is a symbolic link", e.path)
				}
				if k.file != "" {
					return fmt.Errorf("%s has more than one kustomization file", shown(dir))
				}
				k.file = e.path
			}
			if k.file == "" {
				return fmt.Errorf("%s has no kustomization file", shown(dir))
			}
			files = append(files, k.file)
			if w.kusts[dir] = k; len(w.kusts) > maxVisits {
				return errVisits
			}
		}
		if err := w.load(ctx, files); err != nil {
			return err
		}
		files = nil
		var next []string
		for _, dir := range dirs {
			k := w.kusts[dir]
			if err := w.kustomization(ctx, dir, k); err != nil {
				return err
			}
			for _, r := range slices.Concat(k.resources, k.components) {
				switch {
				case !r.dir:
					files = append(files, r.path)
				case w.kusts[r.path] == nil && !slices.Contains(next, r.path):
					next = append(next, r.path)
				}
			}
			for _, p := range k.patches {
				if p.file != "" {
					files = append(files, p.file)
				}
			}
		}
		if err := w.load(ctx, files); err != nil {
			return err
		}
		dirs = next
	}
	return nil
}

var errVisits = fmt.Errorf("the kustomization uses more than %d directories", maxVisits)

func (w *walker) kustomization(ctx context.Context, dir string, k *kustomization) error {
	docs, err := w.parse(k.file)
	if err != nil {
		return err
	}
	if len(docs) == 0 || docs[0].Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s is not a kustomization", k.file)
	}
	k.root = docs[0].Content[0]
	k.prefix, k.suffix = text(k.root, "namePrefix"), text(k.root, "nameSuffix")
	for _, key := range []string{"resources", "bases"} {
		for _, n := range elements(k.root, key) {
			r, err := w.look(ctx, dir, n.Value)
			if err != nil {
				return fmt.Errorf("%s: %w", k.file, err)
			}
			if r.path != "" || r.dir {
				k.resources = append(k.resources, r)
			} else {
				w.open = true
			}
		}
	}
	for _, n := range elements(k.root, "components") {
		r, err := w.look(ctx, dir, n.Value)
		if err != nil {
			return fmt.Errorf("%s: %w", k.file, err)
		}
		if r.dir {
			k.components = append(k.components, r)
		} else {
			w.open = true
		}
	}
	for _, key := range []string{"generators", "helmCharts", "helmChartInflationGenerator"} {
		w.open = w.open || len(elements(k.root, key)) > 0
	}
	for _, n := range elements(k.root, "patchesStrategicMerge") {
		if err := w.patch(ctx, dir, k, n.Value, n.Value, nil); err != nil {
			return err
		}
	}
	for _, n := range elements(k.root, "patches") {
		_, target := get(n, "target")
		if err := w.patch(ctx, dir, k, text(n, "path"), text(n, "patch"), target); err != nil {
			return err
		}
	}
	for _, key := range []string{"images", "imageTags"} {
		for _, n := range elements(k.root, key) {
			c := change{name: text(n, "name"), newName: text(n, "newName"), newTag: text(n, "newTag"), digest: text(n, "digest"), tagSuffix: text(n, "tagSuffix")}
			c.at = place{file: k.file, path: key + "[" + c.name + "]", node: n}
			k.images = append(k.images, c)
		}
	}
	return nil
}

// patch adds a patch that is in the file name or, if there is no such file, in body.
func (w *walker) patch(ctx context.Context, dir string, k *kustomization, name, body string, target *yaml.Node) error {
	p := patch{target: target != nil}
	if target != nil {
		// Whether a selector for labels or annotations fits is not looked at. If it matters, the images do not add up to what runs.
		var err error
		p.vague = text(target, "labelSelector") != "" || text(target, "annotationSelector") != "" || text(target, "namespace") != ""
		if p.kind, err = whole(text(target, "kind")); err == nil {
			p.name, err = whole(text(target, "name"))
		}
		if err != nil {
			return fmt.Errorf("%s: the target of a patch: %w", k.file, err)
		}
	}
	if name != "" && !strings.Contains(name, "\n") {
		r, err := w.look(ctx, dir, name)
		if err != nil {
			return fmt.Errorf("%s: %w", k.file, err)
		}
		if p.file = r.path; p.file != "" && !r.dir {
			k.patches = append(k.patches, p)
			return nil
		}
	}
	p.file = ""
	var err error
	if p.docs, err = documents([]byte(body)); err != nil {
		return fmt.Errorf("%s: a patch: %w", k.file, err)
	}
	k.patches = append(k.patches, p)
	return nil
}

// whole matches like the selectors of Kustomize. An empty expression matches everything.
func whole(expression string) (*regexp.Regexp, error) {
	if expression == "" {
		expression = ".*"
	}
	return regexp.Compile("^(?:" + expression + ")$")
}

// look finds out what a kustomization in dir means by name. The result is empty if it is not in the tree: then it is an address elsewhere.
func (w *walker) look(ctx context.Context, dir, name string) (ref, error) {
	p := path.Join(dir, name)
	if path.IsAbs(name) || p == ".." || strings.HasPrefix(p, "../") {
		return ref{}, fmt.Errorf("%s is outside the repository", name)
	}
	if p == "." {
		p = ""
	}
	for at := p; ; at = parent(at) {
		es, err := w.list(ctx, at)
		if err != nil {
			return ref{}, err
		}
		if at == p && len(es) > 0 {
			return ref{p, true}, nil
		}
		for _, e := range es {
			if e.path == p && regular(e) {
				return ref{p, false}, nil
			}
			if !regular(e) && (e.path == p || strings.HasPrefix(p, e.path+"/")) {
				return ref{}, fmt.Errorf("%s is a symbolic link or a submodule", e.path)
			}
		}
		if len(es) > 0 || at == "" {
			return ref{}, nil
		}
	}
}

func parent(p string) string {
	if p = path.Dir(p); p == "." {
		return ""
	}
	return p
}

// shown names a directory for a person.
func shown(dir string) string {
	if dir == "" {
		return "the root of the repository"
	}
	return dir
}

// visit returns the records of a kustomization in the order Kustomize works. in has those of the parent if dir is a component.
func (w *walker) visit(dir string, in []record, above []string) ([]record, error) {
	if slices.Contains(above, dir) {
		return nil, fmt.Errorf("the kustomization in %s includes itself", shown(dir))
	}
	if above = append(above, dir); len(above) > maxDepth {
		return nil, fmt.Errorf("%s is more than %d directories deep in the kustomization", shown(dir), maxDepth)
	}
	if w.visits++; w.visits > maxVisits {
		return nil, errVisits
	}
	k, rs := w.kusts[dir], in
	for _, r := range k.resources {
		var more []record
		if r.dir {
			var err error
			if more, err = w.visit(r.path, nil, above); err != nil {
				return nil, err
			}
		} else {
			if cached, ok := w.lits[r.path]; ok {
				more = cached
			} else {
				docs, err := w.parse(r.path)
				if err != nil {
					return nil, err
				}
				more = literals(r.path, docs)
				w.lits[r.path] = more
			}
		}
		if rs = append(rs, more...); len(rs) > maxRecords {
			return nil, errTooMany
		}
	}
	for _, c := range k.components {
		var err error
		if rs, err = w.visit(c.path, rs, above); err != nil {
			return nil, err
		}
	}
	for _, p := range k.patches {
		docs := p.docs
		if p.file != "" {
			var err error
			if docs, err = w.parse(p.file); err != nil {
				return nil, err
			}
		}
		if rs = p.apply(rs, k.file, docs, w.open); len(rs) > maxRecords {
			return nil, errTooMany
		}
	}
	for i := range rs {
		rs[i].name = k.prefix + rs[i].name + k.suffix
	}
	for _, c := range k.images {
		if err := c.apply(rs); err != nil {
			return nil, err
		}
	}
	return rs, nil
}

// apply sets the image of the containers that the patch names. An object without that container gets it. open says that rs may lack objects.
func (p patch) apply(rs []record, kustomization string, docs []*yaml.Node, open bool) []record {
	file := p.file
	if file == "" {
		file = kustomization
	}
	for _, l := range literals(file, docs) {
		if l.path == "" {
			continue
		}
		l.at.inline = p.file == ""
		var objects []record
		found := map[[2]string]bool{}
		for i := range rs {
			r := &rs[i]
			_, original, _ := strings.Cut(r.doc, "/")
			fits := r.kind == l.kind && (r.name == l.name || original == l.name)
			if p.target {
				fits = p.kind.MatchString(r.kind) && (p.name.MatchString(r.name) || p.name.MatchString(original))
			}
			switch {
			case !fits:
			case r.path == "":
				objects = append(objects, *r)
			case r.path == l.path:
				r.repository, r.tag, r.digest, r.at = l.repository, l.tag, l.digest, l.at
				found[[2]string{r.doc, r.name}] = true
			}
		}
		if len(objects) == 0 || p.vague && len(objects) > 1 {
			// Which objects get it is not known, so it stays with the name in the patch. A target that fits nothing changes nothing.
			if len(found) == 0 && (!p.target || open || len(objects) > 0) {
				rs = append(rs, l)
			}
			continue
		}
		for _, o := range objects {
			if !found[[2]string{o.doc, o.name}] {
				l.doc, l.kind, l.name = o.doc, o.kind, o.name // the name in a patch with a target means nothing
				rs = append(rs, l)
			}
		}
	}
	return rs
}

func compileImageName(pattern string) (*regexp.Regexp, error) {
	if len(pattern) <= 256 {
		if re, ok := imageNameReCache.Get(pattern); ok {
			return re, nil
		}
	}
	re, err := regexp.Compile("^" + pattern + "(:[a-zA-Z0-9_.{}-]*)?(@sha256:[a-zA-Z0-9_.{}-]*)?$")
	if err != nil {
		return nil, err
	}
	if len(pattern) <= 256 {
		imageNameReCache.Add(pattern, re)
	}
	return re, nil
}

// apply does what the image transformer of Kustomize does, down to reading the name as a regular expression.
func (c change) apply(rs []record) error {
	name, err := compileImageName(c.name)
	if err != nil {
		return fmt.Errorf("%s: %s: %w", c.at.file, c.at.path, err)
	}
	newNameHasSep := strings.ContainsAny(c.newName, ":@")
	for i := range rs {
		r := &rs[i]
		c.set(r, name, newNameHasSep)
		// Kustomize goes over the usual fields twice, so they get a suffix twice.
		if isUsual(r.path) {
			c.set(r, name, newNameHasSep)
		}
	}
	return nil
}

func (c change) set(r *record, name *regexp.Regexp, newNameHasSep bool) {
	if !name.MatchString(r.image()) {
		return
	}
	if c.newName != "" {
		r.repository = c.newName
	}
	switch {
	case c.newTag != "" || c.digest != "":
		r.tag, r.digest = c.newTag, c.digest
	case c.tagSuffix != "":
		r.tag, r.digest = r.tag+c.tagSuffix, ""
	}
	if newNameHasSep {
		r.repository, r.tag, r.digest = split(r.image()) // newName may have a tag
	}
	r.at = c.at
}

// isUsual matches ^(items\[\d+\]\.)?spec\.(template\.spec\.)?(containers|initContainers)\[.
func isUsual(path string) bool {
	if rest, ok := strings.CutPrefix(path, "items["); ok {
		idx, after, ok := strings.Cut(rest, "].")
		if !ok || len(idx) == 0 || strings.TrimLeft(idx, "0123456789") != "" {
			return false
		}
		path = after
	}
	rest, ok := strings.CutPrefix(path, "spec.")
	if !ok {
		return false
	}
	if after, ok := strings.CutPrefix(rest, "template.spec."); ok {
		rest = after
	}
	return strings.HasPrefix(rest, "containers[") || strings.HasPrefix(rest, "initContainers[")
}

// setting is an .argocd-source file. Each is merged into the source of the Application.
type setting struct {
	file string
	root *yaml.Node
}

func (w *walker) settings(ctx context.Context) ([]setting, error) {
	files := []string{".argocd-source.yaml", ".argocd-source-" + w.s.application + ".yaml", ".argocd-source-" + w.s.namespace + "_" + w.s.application + ".yaml"}
	for i := range files {
		files[i] = path.Join(w.s.path, files[i])
	}
	es, err := w.list(ctx, w.s.path)
	if err != nil {
		return nil, err
	}
	files = slices.DeleteFunc(files, func(f string) bool { return !slices.ContainsFunc(es, func(e entry) bool { return e.path == f }) })
	if err := w.load(ctx, files); err != nil {
		return nil, err
	}
	var out []setting
	for _, f := range files {
		docs, err := w.parse(f)
		if err != nil {
			return nil, err
		}
		if len(docs) > 0 {
			out = append(out, setting{f, docs[0].Content[0]})
		}
	}
	return out, nil
}

// merged returns what a value of the Application is after the files.
func merged(files []setting, tool, key, value string) string {
	for _, f := range files {
		k, all := get(f.root, tool)
		if k == nil {
			continue
		}
		if k, v := get(all, key); k != nil || all.Tag == "!!null" {
			value = scalar(v)
		}
	}
	return value
}

// override puts what the Application or an .argocd-source file sets into the root kustomization, as Argo CD does with "kustomize edit set".
func (w *walker) override(ctx context.Context) error {
	files, err := w.settings(ctx)
	if err != nil {
		return err
	}
	k := w.kusts[w.s.path]
	k.prefix = cmp.Or(merged(files, "kustomize", "namePrefix", w.s.prefix), k.prefix)
	k.suffix = cmp.Or(merged(files, "kustomize", "nameSuffix", w.s.suffix), k.suffix)
	images, at := w.s.overrides, place{override: true}
	for _, f := range files {
		// A list replaces the one before.
		k, kustomize := get(f.root, "kustomize")
		if k == nil {
			continue
		}
		key, _ := get(kustomize, "images")
		if key == nil && kustomize.Tag != "!!null" {
			continue
		}
		images, at.file = nil, f.file
		for _, n := range elements(kustomize, "images") {
			images = append(images, n.Value)
		}
	}
	if len(images) == 0 {
		return nil
	}
	set := map[string]change{}
	for _, image := range images {
		name, value, renamed := strings.Cut(image, "=")
		if !renamed {
			name, value = "", image
		}
		c := change{name: name, at: at}
		c.newName, c.newTag, c.digest = split(value)
		if !renamed {
			c.name, c.newName = c.newName, ""
		}
		c.at.path = "images[" + c.name + "]"
		set[c.name] = c
	}
	for _, old := range k.images {
		c, ok := set[old.name]
		if !ok {
			set[old.name] = old
			continue
		}
		if !c.at.override {
			continue // of two entries with one name this command keeps the first
		}
		// An asterisk keeps what the file says.
		for _, f := range [][2]*string{{&c.newName, &old.newName}, {&c.newTag, &old.newTag}, {&c.digest, &old.digest}} {
			if *f[0] == "*" {
				*f[0] = *f[1]
			}
		}
		set[old.name] = c
	}
	k.images = nil
	for _, c := range set {
		for _, f := range []*string{&c.newName, &c.newTag, &c.digest} {
			if *f == "*" {
				*f = ""
			}
		}
		k.images = append(k.images, c)
	}
	slices.SortFunc(k.images, func(a, b change) int { return strings.Compare(a.name, b.name) })
	return nil
}

// literals returns the objects in a file and their images, wherever a list of containers is.
func literals(file string, docs []*yaml.Node) []record {
	var out []record
	var object func(n *yaml.Node, at string)
	object = func(n *yaml.Node, at string) {
		kind := text(n, "kind")
		if kind == "CustomResourceDefinition" {
			return
		}
		if items := elements(n, "items"); strings.HasSuffix(kind, "List") && items != nil {
			for i, item := range items {
				object(item, fmt.Sprintf("%sitems[%d].", at, i))
			}
			return
		}
		_, metadata := get(n, "metadata")
		name := text(metadata, "name")
		_, annotations := get(metadata, "annotations")
		hook := text(annotations, "argocd.argoproj.io/hook") != "" || text(annotations, "helm.sh/hook") != ""
		if kind != "" && name != "" {
			out = append(out, record{id: id{file: file, doc: kind + "/" + name}, kind: kind, name: name})
		}
		var pathBuf [128]byte
		buf := append(pathBuf[:0], at...)
		containers(n, buf, func(p string, image *yaml.Node) {
			r := record{id: id{file, kind + "/" + name, p}, kind: kind, name: name, hook: hook, at: place{file: file, path: kind + "/" + name + " " + p, node: image}}
			r.repository, r.tag, r.digest = split(scalar(image))
			out = append(out, r)
		})
	}
	for _, d := range docs {
		object(d.Content[0], "")
	}
	return out
}

// hasContainerKey reports whether n contains any sequence mapped under "containers" or "initContainers".
func hasContainerKey(n *yaml.Node) bool {
	switch n.Kind {
	case yaml.SequenceNode:
		for _, e := range n.Content {
			if (e.Kind == yaml.MappingNode || e.Kind == yaml.SequenceNode) && hasContainerKey(e) {
				return true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			v := n.Content[i+1]
			if v.Kind == yaml.SequenceNode {
				if key := n.Content[i].Value; key == "containers" || key == "initContainers" {
					return true
				}
				if hasContainerKey(v) {
					return true
				}
			} else if v.Kind == yaml.MappingNode && hasContainerKey(v) {
				return true
			}
		}
	}
	return false
}

// containers calls found for the image of every element of a list named containers or initContainers.
func containers(n *yaml.Node, at []byte, found func(path string, image *yaml.Node)) {
	switch n.Kind {
	case yaml.SequenceNode:
		var names []string
		prev := len(at)
		for i, e := range n.Content {
			if (e.Kind == yaml.MappingNode || e.Kind == yaml.SequenceNode) && hasContainerKey(e) {
				if names == nil {
					names = indexes(n)
				}
				at = append(at, names[i]...)
				containers(e, at, found)
				at = at[:prev]
			}
		}
	case yaml.MappingNode:
		prev := len(at)
		for i := 0; i+1 < len(n.Content); i += 2 {
			v := n.Content[i+1]
			if v.Kind != yaml.MappingNode && v.Kind != yaml.SequenceNode {
				continue
			}
			key := n.Content[i].Value
			isContainerList := v.Kind == yaml.SequenceNode && (key == "containers" || key == "initContainers")
			if prev > 0 && at[prev-1] != '.' {
				at = append(at, '.')
			}
			at = append(at, key...)
			if isContainerList {
				names := indexes(v)
				base := len(at)
				for j, e := range v.Content {
					if (e.Kind == yaml.MappingNode || e.Kind == yaml.SequenceNode) && hasContainerKey(e) {
						at = append(at, names[j]...)
						containers(e, at, found)
						at = at[:base]
					}
				}
				for j, e := range v.Content {
					if _, image := get(e, "image"); scalar(image) != "" {
						at = append(at, names[j]...)
						at = append(at, ".image"...)
						found(string(at), image)
						at = at[:base]
					}
				}
				at = at[:prev]
				continue
			}
			containers(v, at, found)
			at = at[:prev]
		}
	}
}

// indexes names each element of a list by its name if no other one has it, so that the path stays the same when one is added before it.
func indexes(list *yaml.Node) []string {
	n := len(list.Content)
	if n == 0 {
		return nil
	}
	if n == 1 {
		if name := text(list.Content[0], "name"); name != "" {
			return []string{"[" + name + "]"}
		}
		return []string{"[0]"}
	}
	raw := make([]string, n)
	count := make(map[string]int, n)
	for i, e := range list.Content {
		name := text(e, "name")
		raw[i] = name
		count[name]++
	}
	out := make([]string, n)
	for i, name := range raw {
		if name != "" && count[name] == 1 {
			out[i] = "[" + name + "]"
		} else {
			out[i] = "[" + strconv.Itoa(i) + "]"
		}
	}
	return out
}

// get returns a key of a mapping and its value, or nil.
func get(n *yaml.Node, key string) (k, v *yaml.Node) {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i], n.Content[i+1]
		}
	}
	return nil, nil
}

func elements(n *yaml.Node, key string) []*yaml.Node {
	if _, v := get(n, key); v != nil && v.Kind == yaml.SequenceNode {
		return v.Content
	}
	return nil
}

func text(n *yaml.Node, key string) string {
	_, v := get(n, key)
	return scalar(v)
}

func scalar(n *yaml.Node) string {
	if n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return ""
	}
	return n.Value
}
