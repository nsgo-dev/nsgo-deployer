package argocd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/distribution/reference"
	"go.yaml.in/yaml/v3"
	k8syaml "sigs.k8s.io/yaml"
)

// edited is what a new image changes in Git. It has no files if they name the image already.
type edited struct {
	files   map[string][]byte // whole new content by path
	fields  []field
	touched []string // "Deployment/worker": every object that changes with it
	set     []id     // the containers that have the image now
	kept    []record // those with another version of it
}

type field struct{ file, path, old, new string }

// edit makes every record of set name image. The first one is the app's own: what has the same image as that one today goes with it, and another one that is gone or has another image now is left out. Only the bytes of the image change in a file, and the result is read again before it is returned.
func edit(ctx context.Context, t tree, s source, set []id, image string) (*edited, error) {
	repository, tag, digest := split(image)
	if _, err := reference.ParseNormalizedNamed(image); err != nil {
		return nil, fmt.Errorf("image %q: %w", image, err)
	}
	if tag == "" && digest == "" {
		return nil, fmt.Errorf("image %q has neither a tag nor a digest", image)
	}
	before, err := walk(ctx, t, s, nil)
	if err != nil {
		return nil, err
	}
	e := &editor{walker: before, edits: map[string]*edits{}}
	done := map[*yaml.Node]struct{}{}
	added := map[string]bool{}
	own := set[0]
	var now []string
	for _, r := range before.records {
		if r.id == own {
			now = append(now, r.image())
		}
	}
	if len(now) == 0 {
		return nil, fmt.Errorf("%s has no image of %s at %s any more", own.file, own.doc, own.path)
	}
	normRepo := normal(repository)
	oldSet := make(map[id]struct{}, len(set))
	for _, item := range set {
		oldSet[item] = struct{}{}
	}
	set = []id{own}
	inSet := map[id]struct{}{own: {}}
	for _, r := range before.records {
		if _, exists := inSet[r.id]; exists {
			continue
		}
		img := r.image()
		same := slices.ContainsFunc(now, func(image string) bool { return sameImage(image, img) })
		_, wasOld := oldSet[r.id]
		if same || wasOld && (r.repository == repository || normal(r.repository) == normRepo) {
			set = append(set, r.id)
			inSet[r.id] = struct{}{}
		}
	}
	for _, r := range before.records {
		if _, ok := inSet[r.id]; !ok || sameImage(r.image(), image) {
			continue
		}
		if r.repository != repository && normal(r.repository) != normRepo {
			return nil, fmt.Errorf("Git names the image %s and not %s: change the image's repository in Git first, then deploy its versions from here", r.repository, repository)
		}
		switch {
		case r.at.override && r.at.file == "":
			return nil, fmt.Errorf("the Application %s/%s sets the image %s itself, so a change in Git has no effect; remove it there first", s.namespace, s.application, r.repository)
		case r.at.override:
			return nil, fmt.Errorf("%s sets the image %s, so a change elsewhere has no effect; remove it there first", r.at.file, r.repository)
		case func() bool { _, ok := done[r.at.node]; return ok }():
			continue
		case s.path != "" && !strings.HasPrefix(r.at.file, s.path+"/"):
			// Others may use this file too.
			if added[r.repository] {
				continue
			}
			added[r.repository] = true
			err = e.add(before.kusts[s.path], r.repository, tag, digest)
		case r.at.inline:
			return nil, fmt.Errorf("%s sets the image %s in a patch inside the file; use an entry under images instead", r.at.file, r.repository)
		case r.at.node.Kind == yaml.MappingNode:
			err = e.entry(r.at, tag, digest)
		default:
			err = e.set(r.at.file, r.at.path, r.at.node, join(r.repository, tag, digest))
		}
		if err != nil {
			return nil, err
		}
		done[r.at.node] = struct{}{}
	}
	return e.prove(ctx, set, image)
}

type editor struct {
	*walker
	edits  map[string]*edits
	fields []field
}

// edits are the changes to one file.
type edits struct {
	data    []byte
	eol     string
	splices []splice
	lines   []int // byte offsets of 1-based line starts, built lazily
}

type splice struct {
	from, to int
	text     string
}

func (e *editor) file(name string) *edits {
	if e.edits[name] == nil {
		data := e.files[name]
		eol := "\n"
		if bytes.Contains(data, []byte("\r\n")) {
			eol = "\r\n"
		}
		e.edits[name] = &edits{data: data, eol: eol}
	}
	return e.edits[name]
}

// Every change is made twice: in the bytes of the file and in the nodes. prove compares the two.

// set replaces a value and keeps its quotes.
func (e *editor) set(file, path string, n *yaml.Node, value string) error {
	f := e.file(file)
	from, to, err := f.find(n)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", file, n.Line, err)
	}
	quote := ""
	switch {
	case n.Style&yaml.SingleQuotedStyle != 0:
		quote = "'"
	case n.Style&yaml.DoubleQuotedStyle != 0 || !plain(value):
		quote = `"`
	}
	f.splices = append(f.splices, splice{from, to, quote + value + quote})
	e.fields = append(e.fields, field{file, path, n.Value, value})
	*n = *str(value)
	return nil
}

func str(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value, Style: yaml.DoubleQuotedStyle}
}

// plain reports whether value is a text without quotes too, for old and new readers of YAML: 1.10 and 0123 are numbers.
func plain(value string) bool {
	if isClearlyPlainYAMLString(value) {
		return true
	}
	var a, b struct{ V any }
	doc := []byte("v: " + value)
	return yaml.Unmarshal(doc, &a) == nil && a.V == value && k8syaml.Unmarshal(doc, &b) == nil && b.V == value
}

// isClearlyPlainYAMLString fast-paths common image tags, digests, and repository references that are unambiguously plain strings in both YAML 1.1 and YAML 1.2.
func isClearlyPlainYAMLString(s string) bool {
	if len(s) == 0 {
		return false
	}
	if rest, ok := strings.CutPrefix(s, "sha256:"); ok && len(rest) > 0 {
		for i := range len(rest) {
			c := rest[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	// Semver-like dotted tags (e.g. "2.9.0", "1.2.3-rc1"): >= 2 dots, starts with digit, only [A-Za-z0-9._-], no trailing dot.
	if s[0] >= '0' && s[0] <= '9' {
		dots := 0
		for i := range len(s) {
			c := s[i]
			if c == '.' {
				if i+1 == len(s) || s[i+1] == '.' {
					return false
				}
				dots++
				continue
			}
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_') {
				return false
			}
		}
		return dots >= 2
	}
	// Image/repository references starting with an ASCII letter containing '/' (e.g. "acme/web", "ghcr.io/acme/web:2.9.0").
	if (s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') {
		hasSlash := false
		for i := range len(s) {
			c := s[i]
			if c == '/' {
				hasSlash = true
				continue
			}
			if c == ':' && i+1 == len(s) {
				return false
			}
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '.' || c == '-' || c == '_' || c == ':' || c == '@') {
				return false
			}
		}
		return hasSlash
	}
	return false
}

// quoted is a value for a new line.
func quoted(value string) string {
	if plain(value) {
		return value
	}
	return `"` + value + `"`
}

// entry changes an entry of images.
func (e *editor) entry(at place, tag, digest string) error {
	n := at.node
	if k, _ := get(n, "tagSuffix"); k != nil {
		return fmt.Errorf("%s:%d: replace tagSuffix with newTag first", at.file, k.Line)
	}
	if k, v := get(n, "newName"); k != nil {
		if _, tag, digest := split(scalar(v)); tag != "" || digest != "" {
			return fmt.Errorf("%s:%d: newName has a version in it; move it to newTag or digest first", at.file, k.Line)
		}
	}
	want, value, other := "newTag", tag, "digest"
	if tag == "" {
		want, value, other = "digest", digest, "newTag"
	}
	wantKey, wantValue := get(n, want)
	otherKey, otherValue := get(n, other)
	switch {
	case tag != "" && digest != "":
		if otherKey != nil {
			if err := e.set(at.file, at.path+"."+other, otherValue, digest); err != nil {
				return err
			}
		} else if err := e.insert(at, other, digest); err != nil {
			return err
		}
	case otherKey != nil && wantKey != nil:
		// The first of the two stays, because the first line of an entry has the dash.
		if slices.Index(n.Content, otherKey) < slices.Index(n.Content, wantKey) {
			if err := e.remove(at, want); err != nil {
				return err
			}
			return e.rename(at, otherKey, otherValue, want, value)
		}
		if err := e.remove(at, other); err != nil {
			return err
		}
	case otherKey != nil:
		return e.rename(at, otherKey, otherValue, want, value)
	}
	if wantKey == nil {
		return e.insert(at, want, value)
	}
	if wantValue.Value == value {
		return nil
	}
	return e.set(at.file, at.path+"."+want, wantValue, value)
}

// rename changes a key and its value.
func (e *editor) rename(at place, key, v *yaml.Node, name, value string) error {
	f := e.file(at.file)
	from, to, err := f.find(key)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", at.file, key.Line, err)
	}
	old := field{at.file, at.path + "." + key.Value, v.Value, ""}
	if err := e.set(at.file, at.path+"."+name, v, value); err != nil {
		return err
	}
	f.splices = append(f.splices, splice{from, to, name})
	last := len(e.fields) - 1
	e.fields[last].old = ""
	e.fields = slices.Insert(e.fields, last, old)
	key.Value = name
	return nil
}

// remove deletes a key, which has to have its lines for itself.
func (e *editor) remove(at place, name string) error {
	key, v := get(at.node, name)
	f := e.file(at.file)
	from, _, err := f.find(key)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", at.file, key.Line, err)
	}
	_, to, err := f.find(v)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", at.file, v.Line, err)
	}
	start, _ := f.line(from)
	_, end := f.line(to)
	if at.node.Style&yaml.FlowStyle != 0 || strings.TrimLeft(string(f.data[start:from]), " ") != "" || !blank(f.data[to:end]) {
		return errLines(at.file, key.Line)
	}
	f.splices = append(f.splices, splice{start, end, ""})
	e.fields = append(e.fields, field{at.file, at.path + "." + name, v.Value, ""})
	i := slices.Index(at.node.Content, key)
	at.node.Content = slices.Delete(at.node.Content, i, i+2)
	return nil
}

func errLines(file string, line int) error {
	return fmt.Errorf("%s:%d: put name, newTag and digest of this entry on lines of their own first", file, line)
}

// insert adds a line after the name of an entry.
func (e *editor) insert(at place, name, value string) error {
	key, v := get(at.node, "name")
	f := e.file(at.file)
	from, _, err := f.find(key)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", at.file, key.Line, err)
	}
	_, to, err := f.find(v)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", at.file, v.Line, err)
	}
	start, _ := f.line(from)
	_, end := f.line(to)
	indent := strings.Replace(string(f.data[start:from]), "-", " ", 1)
	if at.node.Style&yaml.FlowStyle != 0 || strings.TrimLeft(indent, " ") != "" || !blank(f.data[to:end]) {
		return errLines(at.file, key.Line)
	}
	f.insert(end, indent+name+": "+quoted(value))
	e.fields = append(e.fields, field{at.file, at.path + "." + name, "", value})
	at.node.Content = append(at.node.Content, str(name), str(value))
	return nil
}

// add puts a new entry in front of the others in k. There it changes no image that they set.
func (e *editor) add(k *kustomization, name, tag, digest string) error {
	f := e.file(k.file)
	if k.root.Style&yaml.FlowStyle != 0 {
		return errLines(k.file, k.root.Line)
	}
	entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{str("name"), str(name)}}
	lines := []string{"- name: " + quoted(name)}
	for _, v := range [][2]string{{"newTag", tag}, {"digest", digest}} {
		if v[1] != "" {
			entry.Content = append(entry.Content, str(v[0]), str(v[1]))
			lines = append(lines, "  "+v[0]+": "+quoted(v[1]))
			e.fields = append(e.fields, field{k.file, "images[" + name + "]." + v[0], "", v[1]})
		}
	}
	key, images := get(k.root, "images")
	if key == nil {
		// Lists are indented as the file does it.
		indent := ""
		for i := 1; i < len(k.root.Content); i += 2 {
			if v := k.root.Content[i]; v.Kind == yaml.SequenceNode && v.Style&yaml.FlowStyle == 0 {
				indent = strings.Repeat(" ", v.Column-1)
				break
			}
		}
		f.insert(len(f.data), "images:"+f.eol+indent+strings.Join(lines, f.eol+indent))
		k.root.Content = append(k.root.Content, str("images"), &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{entry}})
		return nil
	}
	_, to, err := f.find(key)
	if err != nil {
		return fmt.Errorf("%s:%d: %w", k.file, key.Line, err)
	}
	_, end := f.line(to)
	rest, colon := bytes.CutPrefix(f.data[to:end], []byte(":"))
	empty := images.Tag == "!!null"
	if !colon || !blank(rest) || !empty && (images.Kind != yaml.SequenceNode || images.Style&yaml.FlowStyle != 0) {
		return fmt.Errorf("%s:%d: put the entries of images on lines of their own first", k.file, key.Line)
	}
	indent := ""
	if !empty {
		indent = strings.Repeat(" ", images.Column-1)
	}
	f.insert(end, indent+strings.Join(lines, f.eol+indent))
	*images = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: append([]*yaml.Node{entry}, images.Content...)}
	return nil
}

// insert adds lines at the start of a line or at the end of the file.
func (f *edits) insert(at int, lines string) {
	if at == len(f.data) && !bytes.HasSuffix(f.data, []byte("\n")) {
		f.splices = append(f.splices, splice{at, at, f.eol + lines})
		return
	}
	f.splices = append(f.splices, splice{at, at, lines + f.eol})
}

// line returns the start of the line that at is in and the start of the next one.
func (f *edits) line(at int) (start, end int) {
	start = bytes.LastIndexByte(f.data[:at], '\n') + 1
	if i := bytes.IndexByte(f.data[at:], '\n'); i >= 0 {
		return start, at + i + 1
	}
	return start, len(f.data)
}

// blank reports whether nothing but a comment is left on a line.
func blank(rest []byte) bool {
	trimmed := bytes.TrimSpace(rest)
	return len(trimmed) == 0 || trimmed[0] == '#' && len(trimmed) < len(bytes.TrimRight(rest, " \t\r\n"))
}

// find returns where a scalar is in the file. It fails for everything that is not written out there: an alias, a value with an anchor or a tag, a block, an escape.
func (f *edits) find(n *yaml.Node) (from, to int, err error) {
	raw := n.Value
	switch n.Style {
	case 0:
	case yaml.SingleQuotedStyle:
		raw = "'" + raw + "'"
	case yaml.DoubleQuotedStyle:
		raw = `"` + raw + `"`
	default:
		return 0, 0, errWritten
	}
	from = f.offset(n.Line, n.Column)
	if n.Kind != yaml.ScalarNode || raw == "" || !bytes.HasPrefix(f.data[from:], []byte(raw)) {
		return 0, 0, errWritten
	}
	return from, from + len(raw), nil
}

var errWritten = errors.New("this is not written as plain text or in simple quotes, so it has to be changed by hand")

func (f *edits) indexLines() {
	if f.lines != nil {
		return
	}
	data := f.data
	at := 0
	if bytes.HasPrefix(data, []byte("\ufeff")) {
		at = len("\ufeff")
	}
	lines := make([]int, 1, bytes.Count(data, []byte{'\n'})+2)
	lines[0] = at
	for at < len(data) {
		b := data[at]
		if b < utf8.RuneSelf {
			if b == '\n' {
				at++
				lines = append(lines, at)
				continue
			}
			if b == '\r' {
				if at+1 < len(data) && data[at+1] == '\n' {
					at += 2
				} else {
					at++
				}
				lines = append(lines, at)
				continue
			}
			at++
			continue
		}
		r, n := utf8.DecodeRune(data[at:])
		at += n
		if r == '\u0085' || r == '\u2028' || r == '\u2029' {
			lines = append(lines, at)
		}
	}
	f.lines = lines
}

// offset turns a position of the YAML package into one in the bytes. Columns count characters, and lines end where YAML 1.1 says so.
func (f *edits) offset(line, column int) int {
	f.indexLines()
	if line < 1 {
		line = 1
	}
	if line > len(f.lines) {
		return len(f.data)
	}
	at := f.lines[line-1]
	data := f.data
	for at < len(data) && column > 1 {
		b := data[at]
		if b < utf8.RuneSelf {
			if b == '\r' && at+1 < len(data) && data[at+1] == '\n' {
				at += 2
			} else {
				at++
			}
		} else {
			_, n := utf8.DecodeRune(data[at:])
			at += n
		}
		column--
	}
	return at
}

func (f *edits) apply() []byte {
	slices.SortStableFunc(f.splices, func(a, b splice) int { return cmp.Or(a.from-b.from, a.to-b.to) })
	size := len(f.data)
	for _, s := range f.splices {
		size += len(s.text) - (s.to - s.from)
	}
	out := make([]byte, 0, max(size, 0))
	at := 0
	for _, s := range f.splices {
		out = append(append(out, f.data[at:s.from]...), s.text...)
		at = s.to
	}
	return append(out, f.data[at:]...)
}

// prove reads the changed files again. They must say what the changed nodes say, and give the image to all of set and to nothing that had another one.
func (e *editor) prove(ctx context.Context, set []id, image string) (*edited, error) {
	out := &edited{files: map[string][]byte{}, set: set}
	repository, _, _ := split(image)
	normRepo := normal(repository)
	inSet := make(map[id]struct{}, len(set))
	for _, item := range set {
		inSet[item] = struct{}{}
	}
	keep := func(r record) {
		if _, ok := inSet[r.id]; !ok && (r.repository == repository || normal(r.repository) == normRepo) && !sameImage(r.image(), image) {
			out.kept = append(out.kept, r)
		}
	}
	known := make(map[string][]byte, len(e.files))
	for file, data := range e.files {
		known[file] = data
	}
	for file, f := range e.edits {
		data := f.apply()
		docs, err := documents(data)
		if err == nil {
			err = equal(docs, e.docs[file])
		}
		if err != nil {
			return nil, fmt.Errorf("%s could not be changed safely; change it by hand: %w", file, err)
		}
		out.files[file], known[file] = data, data
	}
	if len(out.files) == 0 {
		for _, r := range e.records {
			keep(r)
		}
		return out, nil
	}
	out.fields = combine(e.fields)
	after, err := walk(ctx, e.t, e.s, known)
	if err != nil {
		return nil, err
	}
	if len(after.records) != len(e.records) {
		return nil, errors.New("the manifests could not be changed safely; change them by hand")
	}
	var olds []string
	for _, r := range e.records {
		if _, ok := inSet[r.id]; ok {
			olds = append(olds, r.image())
		}
	}
	for i, r := range after.records {
		old := e.records[i]
		_, wanted := inSet[r.id]
		object := r.kind + "/" + r.name
		rImg := r.image()
		if wanted && !sameImage(rImg, image) {
			return nil, fmt.Errorf("%s would still have the image %s after this change; change it by hand", object, rImg)
		}
		oldImg := old.image()
		if rImg == oldImg {
			keep(r)
			continue
		}
		if !wanted && !slices.ContainsFunc(olds, func(o string) bool { return sameImage(o, oldImg) }) {
			return nil, fmt.Errorf("this would also change %s, which has another version, %s; give it a version of its own in Git first", object, oldImg)
		}
		out.touched = append(out.touched, object)
	}
	slices.Sort(out.touched)
	out.touched = slices.Compact(out.touched)
	return out, nil
}

// combine makes one field of a key that was removed from one line and written to another.
func combine(fields []field) []field {
	var out []field
	for _, f := range fields {
		i := slices.IndexFunc(out, func(o field) bool { return o.file == f.file && o.path == f.path })
		if i < 0 {
			out = append(out, f)
			continue
		}
		out[i].old, out[i].new = cmp.Or(out[i].old, f.old), cmp.Or(out[i].new, f.new)
	}
	return slices.DeleteFunc(out, func(f field) bool { return f.old == f.new })
}

// equal returns an error if the documents of a file do not mean what want does.
func equal(docs, want []*yaml.Node) error {
	another := errors.New("the result would be another one")
	if len(docs) != len(want) {
		return another
	}
	for i := range docs {
		var x, y any
		err := docs[i].Decode(&x)
		if t, ok := errors.AsType[*yaml.TypeError](err); ok {
			return errors.New(strings.Join(t.Errors, ", ")) // such as a key that is there twice
		}
		if err != nil || want[i].Decode(&y) != nil || !reflect.DeepEqual(x, y) {
			return another
		}
	}
	return nil
}
