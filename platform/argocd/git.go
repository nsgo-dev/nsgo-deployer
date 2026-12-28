package argocd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-deployer/internal/noconsole"
)

const (
	// gitTime bounds one call. A helper that waits for an answer nobody can see would hang forever.
	gitTime = 2 * time.Minute
	// cloneTime is longer, because a server without partial clones sends every file.
	cloneTime = 10 * time.Minute
	// lookTime is for asking the server whether a push arrived, also after a cancel.
	lookTime = 10 * time.Second

	fileLimit = maxSize << 20

	tipRef = "refs/nsgo-deployer/tip"
)

var (
	// protocols are the only ones git may speak, whatever url.insteadOf turns the address into. Only tests add http.
	protocols = "https:ssh"
)

// address is a Git repository, in parts that are safe to hand to git and ssh.
type address struct {
	scheme string // https, ssh, or empty for user@host:path
	user   string // only for ssh
	host   string
	port   string
	path   string // starts with a slash unless scheme is empty
}

var (
	// ssh puts user and host into the commands of ssh_config, where a shell reads them. So they are an allowlist.
	safeName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	safePort = regexp.MustCompile(`^[0-9]{1,5}$`)

	fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	// Argo CD reads these as a version range and follows a tag.
	versionRange = regexp.MustCompile(`^[<>=!]|\*|^v?([0-9]+\.)*[xX](\.[0-9xX]+)*$`)
)

var errAddress = errors.New("the repository must be an https or ssh Git address, such as https://github.com/acme/deploy.git or git@github.com:acme/deploy.git")

// checkAddress never repeats s in an error, because it may hold a token.
func checkAddress(s string) (address, error) {
	a, ok := splitAddress(s)
	if !ok {
		return address{}, errAddress
	}
	switch a.scheme {
	case "https":
		if a.user != "" {
			return address{}, errors.New("the repository's address must not contain a user name, password or token: git asks its credential helper for them")
		}
		if strings.ContainsAny(a.path, "?#") {
			return address{}, errAddress
		}
	case "ssh", "":
		if a.user != "" && !safeName.MatchString(a.user) {
			return address{}, errAddress
		}
	default:
		return address{}, errAddress
	}
	if !a.plain() {
		return address{}, errAddress
	}
	return a, nil
}

// splitAddress takes any scheme and any user, so that an address from the cluster can be compared too.
func splitAddress(s string) (address, bool) {
	var a address
	server, path, ok := "", "", false
	if scheme, rest, found := strings.Cut(s, "://"); found {
		a.scheme = strings.ToLower(scheme)
		if server, path, ok = strings.Cut(rest, "/"); !ok {
			return address{}, false
		}
		a.path = "/" + path
	} else {
		// The colon inside [::1] is not the one before the path.
		skip := strings.Index(s, "]") + 1
		server, a.path, ok = strings.Cut(s[skip:], ":")
		server = s[:skip] + server
		// ext::command runs a program.
		if !ok || strings.Contains(server, "/") || strings.HasPrefix(a.path, ":") {
			return address{}, false
		}
	}
	if i := strings.LastIndex(server, "@"); i >= 0 {
		// An empty user is still one: https://@host is no address a person writes.
		a.user, server = cmp.Or(server[:i], "@"), server[i+1:]
	}
	a.host = server
	if i := strings.LastIndex(server, ":"); a.scheme != "" && i > strings.LastIndex(server, "]") {
		a.host, a.port = server[:i], server[i+1:]
		if a.port == "" {
			return address{}, false
		}
	}
	return a, strings.Trim(a.path, "/") != ""
}

// plain says whether host, port and path have nothing in them that ssh, git or a terminal could take for something else.
func (a address) plain() bool {
	host := safeName.MatchString(a.host)
	if v6, ok := strings.CutPrefix(a.host, "["); ok {
		ip, err := netip.ParseAddr(strings.TrimSuffix(v6, "]"))
		host = err == nil && ip.Zone() == ""
	}
	return host && (a.port == "" || safePort.MatchString(a.port)) &&
		!strings.HasPrefix(a.path, "-") && utf8.ValidString(a.path) && !strings.ContainsFunc(a.path, func(r rune) bool { return !unicode.IsPrint(r) })
}

func (a address) String() string {
	server := a.host
	if a.user != "" {
		server = a.user + "@" + server
	}
	if a.scheme == "" {
		return server + ":" + a.path
	}
	if a.port != "" {
		server += ":" + a.port
	}
	return a.scheme + "://" + server + a.path
}

// name is the repository without user, port and scheme: github.com/acme/deploy.
func (a address) name() string {
	return strings.ToLower(a.host) + "/" + strings.TrimSuffix(strings.Trim(a.path, "/"), ".git")
}

// same reports whether repoURL, as the cluster has it, is this repository. User, port and scheme may differ: a person may use https where Argo CD uses ssh.
func (a address) same(repoURL string) bool {
	b, ok := splitAddress(repoURL)
	return ok && a.name() == b.name()
}

// repositoryName is what a person may see of an address from the cluster: neither a token nor anything that moves the cursor. It is empty when repoURL is not a Git address.
func repositoryName(repoURL string) string {
	a, ok := splitAddress(repoURL)
	if !ok || !a.plain() {
		return ""
	}
	a.path, _, _ = strings.Cut(a.path, "?")
	return a.name()
}

// checkBranch turns an Application's targetRevision into a branch name; "" is the default branch.
func checkBranch(revision string) (string, error) {
	if b, ok := strings.CutPrefix(revision, "refs/heads/"); ok && b != "" {
		return b, nil
	}
	switch {
	case revision == "HEAD":
		return "", nil
	case strings.HasPrefix(revision, "refs/tags/"), versionRange.MatchString(revision):
		return "", fmt.Errorf("the Application follows the version %q, not a branch, so a commit would change nothing", revision)
	case fullSHA.MatchString(strings.ToLower(revision)):
		return "", fmt.Errorf("the Application stays at commit %s and follows no branch, so a commit would change nothing", revision)
	}
	return revision, nil
}

// repo is a clone without a work tree in a folder of its own. It holds the newest commit and reads files from the server when they are needed.
type repo struct {
	address address
	dir     string
	env     []string
	name    string          // the branch
	have    map[string]bool // commits and files that are here; asking git would make it fetch a missing commit with its whole history
}

// openRepo clones the branch, as targetRevision names it; "" is the default branch. Git gets its credentials, ssh settings, identity and signing key from the person's own setup.
func openRepo(ctx context.Context, repository, branch string) (_ *repo, err error) {
	a, err := checkAddress(repository)
	if err != nil {
		return nil, err
	}
	if branch, err = checkBranch(branch); err != nil {
		return nil, err
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, errors.New("this target needs git, which is not installed or not in PATH")
	}
	r := &repo{address: a, have: map[string]bool{}}
	if r.dir, err = os.MkdirTemp("", "nsgo-deployer-git-"); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = r.close()
		}
	}()
	if err := os.Mkdir(filepath.Join(r.dir, "hooks"), 0o700); err != nil {
		return nil, err
	}
	r.env = append(cleanEnv(), "GIT_ALLOW_PROTOCOL="+protocols, "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1", "LC_ALL=C")
	if err := r.checkVersion(ctx); err != nil {
		return nil, err
	}
	if err := r.setSSH(ctx); err != nil {
		return nil, err
	}
	if err := r.stopHooks(ctx); err != nil {
		return nil, err
	}
	if r.name, err = r.findBranch(ctx, branch); err != nil {
		return nil, err
	}
	// Not --origin, which git before 2.39 refuses together with --bare.
	if _, err := r.git(ctx, "", "-c", "clone.defaultRemoteName=origin", "clone", "-q", "--bare", "--template=", "--depth=1", "--single-branch", "--no-tags", "--filter=blob:none", "--branch="+r.name, "--", a.String(), r.gitDir()); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *repo) gitDir() string { return filepath.Join(r.dir, "repo") }

// close removes the clone. Programs that a cancel has just killed may still hold or write files for a moment.
func (r *repo) close() error {
	err := os.RemoveAll(r.dir)
	for i := 0; err != nil && i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		err = os.RemoveAll(r.dir)
	}
	return err
}

func (r *repo) branch() string { return r.name }

// cleanEnv is the environment without what would point git at another repository, or make it print what it does. GIT_CONFIG_COUNT and its like stay: CI passes credentials that way.
func cleanEnv() []string {
	drop := []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_SHALLOW_FILE", "GIT_PREFIX", "GIT_QUARANTINE_PATH", "GIT_GRAFT_FILE", "GIT_REPLACE_REF_BASE", "GIT_CONFIG",
		"GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS", "GIT_CURL_VERBOSE",
	}
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name) || strings.HasPrefix(name, "GIT_TRACE")
	})
}

var gitVersion = regexp.MustCompile(`([0-9]+)\.([0-9]+)(\.[0-9]+)*`)

func (r *repo) checkVersion(ctx context.Context) error {
	out, err := r.git(ctx, "", "version")
	if err != nil {
		return err
	}
	v := gitVersion.FindStringSubmatch(out)
	if v == nil {
		return fmt.Errorf("git 2.29 or later is needed, found %q", clean(out))
	}
	major, _ := strconv.Atoi(v[1])
	minor, _ := strconv.Atoi(v[2])
	if major < 2 || major == 2 && minor < 29 {
		return fmt.Errorf("git 2.29 or later is needed, found %s", v[0])
	}
	return nil
}

// setSSH adds two options to the person's own ssh command: no questions, and no agent for the server to use.
func (r *repo) setSSH(ctx context.Context) error {
	variant, err := r.config(ctx, "ssh.variant")
	if err != nil {
		return err
	}
	command := os.Getenv("GIT_SSH_COMMAND")
	if command == "" {
		if command, err = r.config(ctx, "core.sshCommand"); err != nil {
			return err
		}
	}
	// Another program than OpenSSH may not know the options.
	if variant != "" || strings.Contains(strings.ToLower(command), "plink") || os.Getenv("GIT_SSH_VARIANT") != "" || command == "" && os.Getenv("GIT_SSH") != "" {
		return nil
	}
	r.env = append(r.env, "GIT_SSH_COMMAND="+cmp.Or(command, "ssh")+" -oBatchMode=yes -oForwardAgent=no")
	return nil
}

// stopHooks turns off the hooks that Git's configuration defines. Git 2.54 and later run them besides those in a folder. This goes through the environment, because git -c cannot name a hook that has an equals sign in its name.
func (r *repo) stopHooks(ctx context.Context) error {
	hooks, err := r.config(ctx, "--name-only", "--get-regexp", `^hook\..*\.event$`)
	if err != nil {
		return err
	}
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	for hook := range strings.Lines(hooks) {
		r.env = append(r.env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s.enabled", n, strings.TrimSuffix(strings.TrimSpace(hook), ".event")), fmt.Sprintf("GIT_CONFIG_VALUE_%d=false", n))
		n++
	}
	r.env = append(r.env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n))
	return nil
}

// willBe says which repository the clone will be, for includeIf "hasconfig:remote.*.url:..." in calls before there is one.
func (r *repo) willBe() []string {
	return []string{"-c", "remote.origin.url=" + r.address.String()}
}

// config reads a setting of the person's; "" when it is not set.
func (r *repo) config(ctx context.Context, args ...string) (string, error) {
	args = append([]string{"config"}, args...)
	if _, err := os.Stat(r.gitDir()); err != nil {
		args = append(r.willBe(), args...)
	}
	out, err := r.git(ctx, "", args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return strings.TrimSpace(out), err
}

// findBranch asks the server for the branch, because Argo CD may take a tag of the same name instead.
func (r *repo) findBranch(ctx context.Context, branch string) (string, error) {
	args := append(r.willBe(), "ls-remote", "--symref", "--", r.address.String(), "HEAD")
	if branch != "" {
		args = append(args, "refs/heads/"+branch, "refs/tags/"+branch)
	}
	out, err := r.git(ctx, "", args...)
	if err != nil {
		return "", err
	}
	isBranch, isTag := false, false
	for line := range strings.Lines(out) {
		value, name, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if head, ok := strings.CutPrefix(value, "ref: refs/heads/"); ok && name == "HEAD" && branch == "" {
			return head, nil
		}
		isBranch = isBranch || name == "refs/heads/"+branch
		isTag = isTag || name == "refs/tags/"+branch
	}
	switch {
	case branch == "":
		return "", fmt.Errorf("%s has no default branch", r.address.name())
	case isBranch && isTag:
		return "", fmt.Errorf("%q is both a branch and a tag of %s, and Argo CD may follow either", branch, r.address.name())
	case isTag:
		return "", fmt.Errorf("the Application follows %q, which is a tag of %s and not a branch, so a commit would change nothing", branch, r.address.name())
	case !isBranch:
		return "", fmt.Errorf("%s has no branch %q", r.address.name(), branch)
	}
	return branch, nil
}

// tip asks the server for the newest commit of the branch.
func (r *repo) tip(ctx context.Context) (string, error) {
	if err := r.fetch(ctx, "+refs/heads/"+r.name+":"+tipRef); err != nil {
		return "", err
	}
	out, err := r.git(ctx, "", "rev-parse", "--verify", tipRef)
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(out)
	r.have[commit] = true
	return commit, nil
}

// fetch gets one commit without its history and without its files.
func (r *repo) fetch(ctx context.Context, what string) error {
	_, err := r.git(ctx, "", "fetch", "-q", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--depth=1", "--filter=blob:none", "origin", what)
	return err
}

// at is the files of a commit. A server may refuse to send one that is not the tip of a branch.
func (r *repo) at(ctx context.Context, commit string) (tree, error) {
	if !fullSHA.MatchString(commit) {
		return nil, fmt.Errorf("%q is not a commit", commit)
	}
	if !r.have[commit] {
		if err := r.fetch(ctx, commit); err != nil {
			return nil, err
		}
		r.have[commit] = true
	}
	return commitTree{r, commit}, nil
}

type commitTree struct {
	r      *repo
	commit string
}

func (t commitTree) list(ctx context.Context, dir string) ([]entry, error) {
	args := []string{"ls-tree", "-r", "-z", "--full-tree", t.commit}
	if dir != "" {
		if !fs.ValidPath(dir) {
			return nil, fmt.Errorf("%q is not a path in the repository", dir)
		}
		args = append(args, "--", dir+"/")
	}
	out, err := t.r.git(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	if n := strings.Count(out, "\x00"); n > maxEntries {
		return nil, fmt.Errorf("%s has %d files; more than %d are not read", cmp.Or(dir, "the repository"), n, maxEntries)
	}
	var all []entry
	for _, f := range parseTree(out) {
		all = append(all, entry{path: f.path, mode: f.mode})
	}
	return all, nil
}

func (t commitTree) read(ctx context.Context, paths ...string) (map[string][]byte, error) {
	found, err := t.files(ctx, paths)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, f := range found {
		ids = append(ids, f.id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return map[string][]byte{}, nil
	}
	sizes, err := t.r.blobs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, f := range found {
		if sizes[f.id] > fileLimit {
			return nil, fmt.Errorf("%s is larger than %d MiB", f.path, fileLimit>>20)
		}
	}
	out, err := t.r.git(ctx, strings.Join(ids, "\n")+"\n", "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	content := map[string]string{}
	for _, id := range ids {
		// Each file is a line with its size, the content, and a newline.
		_, rest, ok := strings.Cut(out, "\n")
		if !ok || len(rest) <= sizes[id] {
			return nil, errors.New("git cat-file gave an answer that is too short")
		}
		content[id], out = rest[:sizes[id]], rest[sizes[id]+1:]
	}
	files := map[string][]byte{}
	for _, f := range found {
		files[f.path] = []byte(content[f.id])
	}
	return files, nil
}

type treeFile struct{ path, mode, id string }

// parseTree reads the output of git ls-tree -z: "<mode> <type> <id>\t<path>".
func parseTree(out string) []treeFile {
	out = strings.TrimSuffix(out, "\x00")
	if out == "" {
		return nil
	}
	all := make([]treeFile, 0, strings.Count(out, "\x00")+1)
	for line := range strings.SplitSeq(out, "\x00") {
		head, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		mode, rest, ok1 := strings.Cut(head, " ")
		if ok1 && mode != "" {
			if typ, id, ok2 := strings.Cut(rest, " "); ok2 && typ != "" && id != "" && strings.IndexByte(id, ' ') < 0 {
				all = append(all, treeFile{path: path, mode: mode, id: id})
				continue
			}
		}
		if f := strings.Fields(head); len(f) == 3 {
			all = append(all, treeFile{path: path, mode: f[0], id: f[2]})
		}
	}
	return all
}

// files finds the regular files at paths. A symbolic link is refused, so that nothing outside the listed files is read or changed through one.
func (t commitTree) files(ctx context.Context, paths []string) ([]treeFile, error) {
	paths = slices.Compact(slices.Sorted(slices.Values(paths)))
	found := map[string]treeFile{}
	// In parts, because Windows limits the length of a command line.
	for part := range slices.Chunk(paths, 50) {
		for _, p := range part {
			if !fs.ValidPath(p) || p == "." {
				return nil, fmt.Errorf("%q is not a path in the repository", p)
			}
		}
		out, err := t.r.git(ctx, "", append([]string{"ls-tree", "-z", "--full-tree", t.commit, "--"}, part...)...)
		if err != nil {
			return nil, err
		}
		for _, f := range parseTree(out) {
			found[f.path] = f
		}
	}
	var all []treeFile
	for _, p := range paths {
		f, ok := found[p]
		switch {
		case !ok, f.mode == "040000":
			return nil, &fs.PathError{Op: "read", Path: p, Err: fs.ErrNotExist}
		case f.mode == "120000":
			return nil, fmt.Errorf("%s is a symbolic link, which is not followed", p)
		case f.mode != "100644" && f.mode != "100755":
			return nil, fmt.Errorf("%s is not a regular file", p)
		}
		all = append(all, f)
	}
	return all, nil
}

var errUnsent = errors.New("the server did not send all files")

// lost reports whether err means that files could not be fetched, as when the connection breaks. It then says nothing about what is in them.
func lost(err error) bool {
	_, failed := errors.AsType[*toolError](err)
	return failed || errors.Is(err, errUnsent) || errors.Is(err, context.DeadlineExceeded)
}

// blobs makes sure that the files are here, and gives their sizes. It gets them together; left alone, git connects once for each.
func (r *repo) blobs(ctx context.Context, ids []string) (map[string]int, error) {
	missing := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return r.have[id] })
	var fetchErr error
	if len(missing) > 0 {
		_, fetchErr = r.git(ctx, strings.Join(missing, "\n")+"\n", "-c", "fetch.negotiationAlgorithm=noop", "fetch", "-q", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--filter=blob:none", "--stdin", "origin")
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	// A server may refuse such a request. Then git gets the files one by one here, or has them already because the server knows no partial clones.
	out, err := r.git(ctx, strings.Join(ids, "\n")+"\n", "cat-file", "--batch-check")
	if err != nil {
		return nil, cmp.Or(fetchErr, err)
	}
	sizes := map[string]int{}
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) == 3 && f[1] == "blob" {
			sizes[f[0]], _ = strconv.Atoi(f[2])
			r.have[f[0]] = true
		}
	}
	if len(sizes) < len(ids) {
		return nil, cmp.Or(fetchErr, errUnsent)
	}
	return sizes, nil
}

// signer is who a commit is from, as "Ann <ann@example.com>".
type signer struct {
	author, committer string
	signed            bool
}

func (r *repo) author(ctx context.Context) (signer, error) {
	var s signer
	for name, to := range map[string]*string{"GIT_AUTHOR_IDENT": &s.author, "GIT_COMMITTER_IDENT": &s.committer} {
		out, err := r.git(ctx, "", "var", name)
		if ctx.Err() != nil {
			return signer{}, ctx.Err()
		}
		if err != nil {
			return signer{}, errors.New("git does not know who makes the commit; set user.name and user.email with git config --global")
		}
		// The time follows the address.
		*to = clean(out[:strings.LastIndex(out, ">")+1])
	}
	var err error
	s.signed, err = r.signs(ctx)
	return s, err
}

// signs reports whether the person signs every commit. git commit-tree does not look at that setting.
func (r *repo) signs(ctx context.Context) (bool, error) {
	v, err := r.config(ctx, "--type=bool", "commit.gpgsign")
	return v == "true", err
}

// commit makes a commit on parent with new content for files that exist there. Nothing is checked out, so no filter, line ending or symbolic link can change what is written.
func (r *repo) commit(ctx context.Context, parent string, files map[string][]byte, message string) (string, error) {
	t, err := r.at(ctx, parent)
	if err != nil {
		return "", err
	}
	old, err := t.(commitTree).files(ctx, slices.Collect(maps.Keys(files)))
	if err != nil {
		return "", err
	}
	if len(old) == 0 {
		return "", errors.New("the commit would change no file")
	}
	// The index is made from a list, because git 2.38 and older fetch every file of a commit to read it into the index.
	everything, err := r.git(ctx, "", "ls-tree", "-r", "-z", "--full-tree", parent)
	if err != nil {
		return "", err
	}
	var index strings.Builder
	index.WriteString(everything)
	for _, f := range old {
		id, err := r.git(ctx, string(files[f.path]), "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", err
		}
		id = strings.TrimSpace(id)
		r.have[id] = true
		fmt.Fprintf(&index, "%s %s\t%s\x00", f.mode, id, f.path)
	}
	if _, err := r.git(ctx, "", "read-tree", "--empty"); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, index.String(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	// The other files are not here, and need not be.
	top, err := r.git(ctx, "", "write-tree", "--missing-ok")
	if err != nil {
		return "", err
	}
	args := []string{"-c", "i18n.commitEncoding=UTF-8", "commit-tree", strings.TrimSpace(top), "-p", parent, "-F", "-"}
	signed, err := r.signs(ctx)
	if err != nil {
		return "", err
	}
	if signed {
		args = append(args, "-S")
	}
	out, err := r.git(ctx, strings.TrimRight(message, "\n")+"\n", args...)
	if err != nil {
		if signed && ctx.Err() == nil {
			err = fmt.Errorf("the commit could not be signed, as commit.gpgsign asks; without a terminal the signing program needs an agent or a window to ask for the passphrase: %w", err)
		}
		return "", err
	}
	commit := strings.TrimSpace(out)
	r.have[commit] = true
	return commit, nil
}

// unknownPush means that nobody can say whether the commit is on the branch. It does not unwrap to its cause: whoever leaves out the text of a plain cancellation has to show this one.
type unknownPush struct {
	commit, branch string
	err            error
}

func (e *unknownPush) Error() string {
	return fmt.Sprintf("commit %s may be on %s; do the same again to find out: %v", short(e.commit), e.branch, e.err)
}

// push puts the commit on the branch, never by force. It succeeds also when only the answer was lost. After an error that is no *unknownPush, look at the tip again: somebody may have pushed in the meantime.
func (r *repo) push(ctx context.Context, commit, branch string) error {
	_, err := r.send(ctx, commit, branch)
	return err
}

// send is push. It also gives what the server said.
func (r *repo) send(ctx context.Context, commit, branch string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	args := []string{"push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no", "origin", commit + ":refs/heads/" + branch}
	if branch != r.name {
		// Without this, git takes the parent for unknown to the server once somebody has pushed, and sends the whole repository.
		args = append([]string{"-c", "push.negotiate=true"}, args...)
	}
	out, said, err := r.run(ctx, "git", r.env, "", r.args(args...)...)
	if err == nil {
		return said, nil
	}
	for line := range strings.Lines(out) {
		// "!" is the server's or git's refusal, with the reason in the third column.
		if f := strings.Split(strings.TrimSpace(line), "\t"); len(f) == 3 && f[0] == "!" {
			if strings.HasPrefix(f[2], "[remote failure]") {
				// The server's report did not arrive; the commit may have.
				break
			}
			err = fmt.Errorf("%s did not take the commit: %s: %w", branch, clean(f[2]), err)
			if branch == r.name && strings.HasPrefix(f[2], "[remote rejected]") {
				err = fmt.Errorf("%w. If the branch is protected, set pullRequest: true", err)
			}
			return said, err
		}
	}
	look, cancel := context.WithTimeout(context.WithoutCancel(ctx), lookTime)
	defer cancel()
	heads, lookErr := r.heads(look, branch)
	switch {
	case lookErr == nil && heads[branch] == commit:
		return said, nil
	case lookErr != nil, ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded):
		// A push that was cut off may still be at work on the server.
		return said, &unknownPush{commit, branch, err}
	}
	return said, err
}

// heads asks the server for branches; the pattern may end in *.
func (r *repo) heads(ctx context.Context, pattern string) (map[string]string, error) {
	out, err := r.git(ctx, "", "ls-remote", "origin", "refs/heads/"+pattern)
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for line := range strings.Lines(out) {
		id, name, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if b, ok := strings.CutPrefix(name, "refs/heads/"); ok {
			heads[b] = id
		}
	}
	return heads, nil
}

func short(commit string) string { return commit[:min(7, len(commit))] }

// args puts the settings that hold for every call before the command.
func (r *repo) args(args ...string) []string {
	return append([]string{
		"--git-dir=" + r.gitDir(),
		// A hook of the person's would run in a folder without files.
		"-c", "core.hooksPath=" + filepath.Join(r.dir, "hooks"),
		// Otherwise git makes up a name from the computer's.
		"-c", "user.useConfigOnly=true",
		// A redirect could move the push, and the credentials, to another repository than the plan shows.
		"-c", "http.followRedirects=false",
		"-c", "protocol.version=2",
		// Work in the background would outlive the folder.
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
	}, args...)
}

func (r *repo) git(ctx context.Context, in string, args ...string) (string, error) {
	out, _, err := r.run(ctx, "git", r.env, in, r.args(args...)...)
	return out, err
}

// run gives the output as it is, and the messages without secrets.
func (r *repo) run(ctx context.Context, program string, env []string, in string, args ...string) (out, said string, err error) {
	limit := gitTime
	if slices.Contains(args, "clone") {
		limit = cloneTime
	}
	timed, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(timed, program, args...)
	noconsole.Set(cmd)
	killTree(cmd)
	cmd.Env = env
	if in != "" {
		cmd.Stdin = strings.NewReader(in)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	out, said = stdout.String(), clean(stderr.String())
	switch {
	// An ssh that stays for the next connection keeps the pipes open. The command itself has succeeded.
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return out, said, nil
	case ctx.Err() != nil:
		return out, said, ctx.Err()
	case timed.Err() != nil:
		return out, said, fmt.Errorf("%s gave no answer within %v: %w", program, limit, timed.Err())
	}
	return out, said, fmt.Errorf("%s: %w", program, &toolError{said: said, err: err})
}

// toolError is what a program printed before it failed.
type toolError struct {
	said string
	err  error
}

var redirected = regexp.MustCompile(`returned error: 30[1278]`)

func (e *toolError) Error() string {
	var lines []string
	for line := range strings.Lines(e.said) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "hint:") && !strings.HasPrefix(line, "warning:") {
			lines = append(lines, line)
		}
	}
	text := strings.Join(lines, "; ")
	if redirected.MatchString(text) {
		text += "; the server sends to another address: name that one as the repository"
	}
	return cmp.Or(text, e.err.Error())
}

func (e *toolError) Unwrap() error { return e.err }

// userinfo matches up to the last @ before the path. A token often stands there without a colon. The libcurl of RHEL 9 ends the login at the first @, so what follows an @ in a password is a part of the host in its messages.
var userinfo = regexp.MustCompile(`(?i)(https?://|\b(?:resolve (?:host|proxy)|connect to):? )[^/\s]*@`)

// clean takes logins out of the addresses in a message, which url.insteadOf may have put there, and everything that moves the cursor of a terminal.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\r':
			return '\n'
		case r == '\t':
			return ' '
		case r != '\n' && !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(userinfo.ReplaceAllString(s, "$1"))
}
