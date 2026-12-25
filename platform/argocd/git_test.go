package argocd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain also plays the programs around git: under another name this binary is ssh, git, gh, gpg or an askpass program. That needs no shell, so it works on Windows too.
func TestMain(m *testing.M) {
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "ssh":
		os.Exit(playSSH())
	case "git":
		os.Exit(playGit())
	case "gh":
		os.Exit(playGH())
	case "gpg":
		os.Exit(playGPG())
	case "askpass":
		fmt.Println(token)
		os.Exit(0)
	}
	// Nobody's own settings may matter.
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "GH_") || strings.HasPrefix(name, "SSH_") || name == "EMAIL" {
			_ = os.Unsetenv(name)
		}
	}
	// With -race a program sleeps for a second at its end, and the tests start hundreds.
	_ = os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	os.Exit(m.Run())
}

const token = "ghp_exampleTOKENexample"

// The programs are told what to do through these.
const (
	realGit   = "NSD_TEST_GIT"
	hostRoot  = "NSD_TEST_ROOT"
	logFile   = "NSD_TEST_LOG"
	faultName = "NSD_TEST_FAULT"
)

func note(line string) {
	f, err := os.OpenFile(os.Getenv(logFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}
}

func fault(name string) bool { return os.Getenv(faultName) == name }

func pass(cmd *exec.Cmd) int {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// playSSH runs the server's side of git for a repository below the root.
func playSSH() int {
	note("ssh " + strings.Join(os.Args[1:], " "))
	if fault("ssh hangs") {
		note("pid " + strconv.Itoa(os.Getpid()))
		time.Sleep(time.Minute)
		return 1
	}
	if fault("ssh stays") {
		// Like the first ssh with ControlPersist: a copy in the background keeps the error output open.
		stay := exec.Command(os.Args[0])
		stay.Env = append(os.Environ(), faultName+"=ssh hangs")
		stay.Stderr = os.Stderr
		if err := stay.Start(); err != nil {
			return 1
		}
	}
	service, path, _ := strings.Cut(os.Args[len(os.Args)-1], " ")
	cmd := exec.Command(os.Getenv(realGit), strings.TrimPrefix(service, "git-"), filepath.Join(os.Getenv(hostRoot), filepath.FromSlash(strings.Trim(path, "'"))))
	// The server has settings of its own.
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull)
	return pass(cmd)
}

// playGit is git with a fault around the push.
func playGit() int {
	cmd := exec.Command(os.Getenv(realGit), os.Args[1:]...)
	if fault("old git") && slices.Contains(os.Args, "version") {
		fmt.Println("git version 2.28.1.windows.1")
		return 0
	}
	if fault("files do not arrive") && (slices.Contains(os.Args, "--stdin") || slices.Contains(os.Args, "cat-file")) {
		fmt.Fprintln(os.Stderr, "ssh: connect to host git.example.com port 22: Operation timed out")
		return 128
	}
	if !slices.Contains(os.Args, "push") {
		return pass(cmd)
	}
	if race, err := os.Open(os.Getenv(logFile) + ".race"); err == nil {
		other := exec.Command(os.Getenv(realGit), "--git-dir="+filepath.Join(os.Getenv(hostRoot), "acme", "deploy.git"), "fast-import", "--quiet")
		other.Stdin = race
		if out, err := other.CombinedOutput(); err != nil {
			fmt.Fprintln(os.Stderr, string(out), err)
			return 1
		}
		_ = race.Close()
		_ = os.Remove(race.Name())
	}
	if fault("stops before the push") {
		note("push")
		time.Sleep(time.Minute)
	}
	if code := pass(cmd); code != 0 {
		return code
	}
	switch os.Getenv(faultName) {
	case "loses the answer":
		fmt.Fprintln(os.Stderr, "fatal: the remote end hung up unexpectedly")
	case "loses the report":
		fmt.Println("!\tx:refs/heads/main\t[remote failure] (remote failed to report status)\nDone")
	case "server goes away":
		_ = os.Rename(os.Getenv(hostRoot), os.Getenv(hostRoot)+".gone")
		fmt.Fprintln(os.Stderr, "fatal: the remote end hung up unexpectedly")
	case "stops after the push":
		note("push")
		time.Sleep(time.Minute)
	}
	return 1
}

// playGPG signs, or fails like a gpg that cannot ask for the passphrase.
func playGPG() int {
	_, _ = io.Copy(io.Discard, os.Stdin)
	if fault("gpg fails") {
		fmt.Fprintln(os.Stderr, "gpg: signing failed: Inappropriate ioctl for device")
		return 2
	}
	fmt.Fprintln(os.Stderr, "\n[GNUPG:] SIG_CREATED D 1 8 00 1700000000 0123456789ABCDEF")
	fmt.Println("-----BEGIN PGP SIGNATURE-----\n\nexample\n-----END PGP SIGNATURE-----")
	return 0
}

const deployAddress = "git@git.example.com:acme/deploy.git"

// host is a Git server that is reached through ssh.
type host struct {
	t    *testing.T
	root string // of all repositories
	bare string // acme/deploy.git
	bin  string // the played programs
	conf string // the person's git settings
	tmp  string
	log  string
}

func newHost(t *testing.T, filter bool) *host {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("these tests need git: ", err)
	}
	dir := t.TempDir()
	h := &host{t: t, root: filepath.Join(dir, "srv"), bin: filepath.Join(dir, "bin"), conf: filepath.Join(dir, ".gitconfig"), tmp: filepath.Join(dir, "tmp"), log: filepath.Join(dir, "log")}
	h.bare = filepath.Join(h.root, "acme", "deploy.git")
	for _, d := range []string{h.bin, h.tmp, h.bare} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{
		"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "GIT_CONFIG_GLOBAL": h.conf, "GIT_CONFIG_NOSYSTEM": "1",
		"TMPDIR": h.tmp, "TMP": h.tmp, "TEMP": h.tmp,
		realGit: git, hostRoot: h.root, logFile: h.log, faultName: "",
	} {
		t.Setenv(name, value)
	}
	// Whatever a test does, no clone may stay behind.
	t.Cleanup(func() {
		left, err := os.ReadDir(h.tmp)
		if err != nil || len(left) > 0 {
			t.Errorf("left behind in the temporary folder: %v %v", left, err)
		}
	})
	h.play("ssh")
	h.settings("[user]\n\tname = Ann\n\temail = ann@example.com\n[core]\n\tsshCommand = '" + h.program("ssh") + "'\n")
	h.run("init", "-q", "--bare", "--initial-branch=main", h.bare)
	h.server("config", "uploadpack.allowFilter", strconv.FormatBool(filter))
	h.push("main", map[string]string{
		"README.md":           "read me\n",
		"apps/web/k.yaml":     "newTag: 1\n",
		"apps/web/run.sh":     "+echo\n",
		"apps/web/sub/x.yaml": "x: 1\n",
		"apps/web2/k.yaml":    "newTag: 9\n",
		"apps/worker/k.yaml":  "newTag: 7\n",
	})
	return h
}

func (h *host) program(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.ToSlash(filepath.Join(h.bin, name))
}

// play makes a program that this binary plays.
func (h *host) play(name string) string {
	h.t.Helper()
	self, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	to := h.program(name)
	if os.Link(self, to) != nil {
		b, err := os.ReadFile(self)
		if err == nil {
			err = os.WriteFile(to, b, 0o755)
		}
		if err != nil {
			h.t.Fatal(err)
		}
	}
	return to
}

// inPath plays a program that is found by its name.
func (h *host) inPath(name string) {
	h.t.Helper()
	h.play(name)
	h.t.Setenv("PATH", h.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (h *host) settings(text string) {
	h.t.Helper()
	f, err := os.OpenFile(h.conf, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.WriteString(text)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) run(args ...string) string {
	h.t.Helper()
	return h.feed("", args...)
}

func (h *host) feed(in string, args ...string) string {
	h.t.Helper()
	cmd := exec.Command(os.Getenv(realGit), args...)
	cmd.Stdin = strings.NewReader(in)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// server runs git in the server's repository.
func (h *host) server(args ...string) string {
	h.t.Helper()
	return h.run(append([]string{"--git-dir=" + h.bare}, args...)...)
}

// push is a commit by somebody else, on the server. Content that starts with + is a program, with > a symbolic link, with @ a submodule.
func (h *host) push(branch string, files map[string]string) string {
	h.t.Helper()
	h.feed(h.stream(branch, files), "--git-dir="+h.bare, "fast-import", "--quiet")
	return h.tip(branch)
}

// faster makes somebody else push this just before the next push arrives.
func (h *host) faster(files map[string]string) {
	h.t.Helper()
	if err := os.WriteFile(h.log+".race", []byte(h.stream("main", files)), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) stream(branch string, files map[string]string) string {
	h.t.Helper()
	var in strings.Builder
	fmt.Fprintf(&in, "commit refs/heads/%s\ncommitter Bot <bot@example.com> 1700000000 +0000\ndata 4\nbot\n\n", branch)
	if strings.Contains("\n"+h.server("for-each-ref", "--format=%(refname:short)")+"\n", "\n"+branch+"\n") {
		fmt.Fprintf(&in, "from refs/heads/%s^0\n", branch)
	}
	for path, content := range files {
		switch content[:min(1, len(content))] {
		case "@":
			fmt.Fprintf(&in, "M 160000 %s %s\n", content[1:], path)
			continue
		case "+":
			fmt.Fprintf(&in, "M 100755 inline %s\n", path)
		case ">":
			fmt.Fprintf(&in, "M 120000 inline %s\n", path)
			content = content[1:]
		default:
			fmt.Fprintf(&in, "M 100644 inline %s\n", path)
		}
		fmt.Fprintf(&in, "data %d\n%s\n", len(content), content)
	}
	return in.String()
}

func (h *host) tip(branch string) string {
	h.t.Helper()
	return h.server("rev-parse", "refs/heads/"+branch)
}

// file is a file on the server, byte for byte.
func (h *host) file(branch, path string) string {
	h.t.Helper()
	out, err := exec.Command(os.Getenv(realGit), "--git-dir="+h.bare, "cat-file", "blob", "refs/heads/"+branch+":"+path).Output()
	if err != nil {
		h.t.Fatal(err)
	}
	return string(out)
}

func (h *host) logged() string {
	b, _ := os.ReadFile(h.log)
	return string(b)
}

func (h *host) open(address, branch string) *repo {
	h.t.Helper()
	r, err := openRepo(h.t.Context(), address, branch)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		if err := r.close(); err != nil {
			h.t.Error(err)
		}
	})
	return r
}

// newVersion commits a new version of the web app on the newest commit.
func newVersion(t *testing.T, r *repo, version string) string {
	t.Helper()
	tip, err := r.tip(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	commit, err := r.commit(t.Context(), tip, map[string][]byte{"apps/web/k.yaml": []byte("newTag: " + version + "\n")}, "Deploy web "+version)
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

// notHere counts the files that the clone knows about but has not fetched.
func notHere(t *testing.T, r *repo) int {
	t.Helper()
	cmd := exec.Command(os.Getenv(realGit), "--git-dir="+r.gitDir(), "rev-list", "--objects", "--missing=print", "--all")
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count("\n"+string(out), "\n?")
}

func TestCloneCommitPush(t *testing.T) {
	for _, filter := range []bool{true, false} {
		t.Run(fmt.Sprintf("filter=%v", filter), func(t *testing.T) {
			h := newHost(t, filter)
			h.settings("[core]\n\tautocrlf = true\n")
			before := h.push("main", map[string]string{"apps/web/k.yaml": "# ü\r\nnewTag: 1\r\nlast", ".gitattributes": "*.yaml text eol=lf\n"})
			r := h.open(deployAddress, "")
			if r.branch() != "main" {
				t.Fatalf("the default branch is %q", r.branch())
			}
			tip, err := r.tip(t.Context())
			if err != nil || tip != before {
				t.Fatalf("tip is %s, want %s: %v", tip, before, err)
			}
			at, err := r.at(t.Context(), tip)
			if err != nil {
				t.Fatal(err)
			}
			got, err := at.read(t.Context(), "apps/web/k.yaml", "apps/web/run.sh", "README.md", "README.md")
			if err != nil || len(got) != 3 || string(got["apps/web/k.yaml"]) != "# ü\r\nnewTag: 1\r\nlast" || string(got["README.md"]) != "read me\n" {
				t.Fatalf("read %q: %v", got, err)
			}
			if filter && notHere(t, r) == 0 {
				t.Error("the clone has every file, so this test does not test a partial one")
			}

			commit, err := r.commit(t.Context(), tip, map[string][]byte{"apps/web/k.yaml": []byte("# ü\r\nnewTag: 2\r\nlast"), "apps/web/run.sh": []byte("+echo 2\n")}, "Deploy web 2\n\nImage: ü")
			if err != nil {
				t.Fatal(err)
			}
			mine, err := r.at(t.Context(), commit)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := mine.read(t.Context(), "apps/web/k.yaml"); err != nil || !strings.Contains(string(got["apps/web/k.yaml"]), "newTag: 2") {
				t.Errorf("the new commit has %q: %v", got, err)
			}
			if err := r.push(t.Context(), commit, "main"); err != nil {
				t.Fatal(err)
			}
			if h.tip("main") != commit || h.server("rev-parse", commit+"^") != before {
				t.Error("the commit is not on top of the branch")
			}
			if got := h.file("main", "apps/web/k.yaml"); got != "# ü\r\nnewTag: 2\r\nlast" {
				t.Errorf("the server has %q", got)
			}
			if got := h.server("diff-tree", "-r", "--name-status", before, commit); got != "M\tapps/web/k.yaml\nM\tapps/web/run.sh" {
				t.Errorf("the commit changes %q", got)
			}
			if got := h.server("ls-tree", commit, "apps/web/run.sh"); !strings.HasPrefix(got, "100755 ") {
				t.Errorf("the program is now %q", got)
			}
			if got := h.server("log", "-1", "--format=%an <%ae>|%cn|%B", commit); got != "Ann <ann@example.com>|Ann|Deploy web 2\n\nImage: ü" {
				t.Errorf("the commit says %q", got)
			}
			h.server("fsck", "--strict")
			if filter && notHere(t, r) == 0 {
				t.Error("the push fetched the whole repository")
			}
		})
	}
}

func TestTree(t *testing.T) {
	h := newHost(t, true)
	old := h.tip("main")
	h.push("main", map[string]string{
		"apps/web/link.yaml": ">../worker/k.yaml",
		"apps/web/module":    "@0123456789012345678901234567890123456789",
		"apps/web/big.yaml":  strings.Repeat("a", fileLimit+1),
		"apps/web/full.yaml": strings.Repeat("a", fileLimit),
		"apps/web/k.yaml":    "newTag: 2\n",
		"apps/web/empty":     "",
	})
	r := h.open(deployAddress, "main")
	tip, err := r.tip(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	at, err := r.at(t.Context(), tip)
	if err != nil {
		t.Fatal(err)
	}
	list, err := at.list(t.Context(), "apps/web")
	want := []entry{{"apps/web/big.yaml", "100644"}, {"apps/web/empty", "100644"}, {"apps/web/full.yaml", "100644"}, {"apps/web/k.yaml", "100644"}, {"apps/web/link.yaml", "120000"}, {"apps/web/module", "160000"}, {"apps/web/run.sh", "100755"}, {"apps/web/sub/x.yaml", "100644"}}
	if err != nil || !slices.Equal(list, want) {
		t.Errorf("listed %v: %v", list, err)
	}
	if all, err := at.list(t.Context(), ""); err != nil || len(all) != len(want)+3 {
		t.Errorf("the root lists %v: %v", all, err)
	}
	if none, err := at.list(t.Context(), "apps/none"); err != nil || len(none) != 0 {
		t.Errorf("a missing folder lists %v: %v", none, err)
	}
	if got, err := at.read(t.Context(), "apps/web/empty", "apps/web/full.yaml"); err != nil || len(got) != 2 || len(got["apps/web/empty"]) != 0 || len(got["apps/web/full.yaml"]) != fileLimit {
		t.Errorf("read %d files: %v", len(got), err)
	}
	if got, err := at.read(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("read %v: %v", got, err)
	}
	for path, text := range map[string]string{
		"apps/web/none.yaml":        "not exist",
		"apps/web":                  "not exist",
		"apps/web/link.yaml":        "symbolic link",
		"apps/web/module":           "not a regular file",
		"apps/web/big.yaml":         "larger than 16 MiB",
		"../outside":                "not a path in the repository",
		"apps/web/../web2/k.yaml":   "not a path in the repository",
		":(glob)apps/**/k.yaml":     "not exist",
		"apps/web/[k].yaml":         "not exist",
		"/etc/hosts":                "not a path in the repository",
		"apps/web/link.yaml/k.yaml": "not exist",
	} {
		_, err := at.read(t.Context(), "README.md", path)
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("reading %s: %v, want %q", path, err, text)
		}
		if missing := text == "not exist"; errors.Is(err, fs.ErrNotExist) != missing {
			t.Errorf("reading %s: %v is ErrNotExist: %v", path, err, !missing)
		}
		if _, err := r.commit(t.Context(), tip, map[string][]byte{path: nil}, "x"); err == nil && path != "apps/web/big.yaml" {
			t.Errorf("a commit wrote to %s", path)
		}
	}
	if _, err := at.list(t.Context(), "../x"); err == nil {
		t.Error("listed a folder outside the repository")
	}

	before, err := r.at(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := before.read(t.Context(), "apps/web/k.yaml"); err != nil || string(got["apps/web/k.yaml"]) != "newTag: 1\n" {
		t.Errorf("the earlier commit has %q: %v", got, err)
	}
	if _, err := r.at(t.Context(), "0123456789012345678901234567890123456789"); err == nil {
		t.Error("found a commit that does not exist")
	}
	if _, err := r.at(t.Context(), "--upload-pack=x"); err == nil {
		t.Error("took an option for a commit")
	}
}

func TestTooManyFiles(t *testing.T) {
	h := newHost(t, true)
	files := map[string]string{}
	for i := range maxEntries + 1 {
		files[fmt.Sprintf("many/%d", i)] = "x"
	}
	h.push("main", files)
	r := h.open(deployAddress, "")
	tip, err := r.tip(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	at, err := r.at(t.Context(), tip)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := at.list(t.Context(), "many"); err == nil || !strings.Contains(err.Error(), "many has 10001 files") {
		t.Error(err)
	}
	if _, err := at.list(t.Context(), "apps"); err != nil {
		t.Error(err)
	}
}

// TestReadConnectsOnce: git alone would connect once for each file.
func TestReadConnectsOnce(t *testing.T) {
	h := newHost(t, true)
	r := h.open(deployAddress, "")
	tip, err := r.tip(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	at, err := r.at(t.Context(), tip)
	if err != nil {
		t.Fatal(err)
	}
	before := strings.Count(h.logged(), "ssh ")
	for range 2 {
		if _, err := at.read(t.Context(), "README.md", "apps/web/k.yaml", "apps/web2/k.yaml", "apps/worker/k.yaml"); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(h.logged(), "ssh ") - before; n != 1 {
		t.Errorf("connected %d times", n)
	}
}

func TestPushAfterAnotherCommit(t *testing.T) {
	h := newHost(t, true)
	r := h.open(deployAddress, "main")
	commit := newVersion(t, r, "2")
	bot := h.push("main", map[string]string{"apps/worker/k.yaml": "newTag: 8\n"})
	err := r.push(t.Context(), commit, "main")
	var unknown *unknownPush
	if err == nil || errors.As(err, &unknown) || !strings.Contains(err.Error(), "main did not take the commit: [rejected]") || strings.Contains(err.Error(), "pullRequest") || strings.Contains(err.Error(), "hint:") {
		t.Fatal(err)
	}
	if h.tip("main") != bot {
		t.Fatal("the bot's commit is gone")
	}
	if err := r.push(t.Context(), newVersion(t, r, "2"), "main"); err != nil {
		t.Fatal(err)
	}
	if h.file("main", "apps/worker/k.yaml") != "newTag: 8\n" || h.file("main", "apps/web/k.yaml") != "newTag: 2\n" {
		t.Error("one of the two changes is lost")
	}
}

func TestPushFaults(t *testing.T) {
	for _, c := range []struct {
		fault            string
		cancel           bool
		arrived, unknown bool
	}{
		{fault: "loses the answer", arrived: true},
		{fault: "loses the report", arrived: true},
		{fault: "server goes away", unknown: true},
		{fault: "stops after the push", cancel: true, arrived: true},
		{fault: "stops before the push", cancel: true, unknown: true},
	} {
		t.Run(c.fault, func(t *testing.T) {
			h := newHost(t, true)
			h.inPath("git")
			t.Setenv(faultName, c.fault)
			r := h.open(deployAddress, "main")
			before := h.tip("main")
			commit := newVersion(t, r, "2")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.cancel {
				go func() {
					for !strings.Contains(h.logged(), "push\n") && t.Context().Err() == nil {
						time.Sleep(20 * time.Millisecond)
					}
					cancel()
				}()
			}
			err := r.push(ctx, commit, "main")
			var unknown *unknownPush
			if errors.As(err, &unknown) != c.unknown || (err == nil) != c.arrived {
				t.Fatalf("push: %v", err)
			}
			if c.unknown && !strings.HasPrefix(err.Error(), "commit "+commit[:7]+" may be on main; do the same again to find out") {
				t.Error(err)
			}
			if c.unknown && errors.Is(err, context.Canceled) {
				t.Errorf("%v is a plain cancel, whose text a program leaves out", err)
			}
			if c.fault == "server goes away" {
				return
			}
			want := before
			if c.arrived {
				want = commit
			}
			if h.tip("main") != want {
				t.Error("the server has another commit than push says")
			}
		})
	}
}

func TestPushCancelledBefore(t *testing.T) {
	h := newHost(t, true)
	r := h.open(deployAddress, "main")
	commit := newVersion(t, r, "2")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var unknown *unknownPush
	if err := r.push(ctx, commit, "main"); !errors.Is(err, context.Canceled) || errors.As(err, &unknown) {
		t.Errorf("%v: nothing was sent", err)
	}
}

func TestServerRefuses(t *testing.T) {
	h := newHost(t, true)
	h.refuses("no deploys on Friday, see https://user:" + token + "@wiki.example.com/x and https://" + token + "@wiki.example.com/y")
	r := h.open(deployAddress, "main")
	err := r.push(t.Context(), newVersion(t, r, "2"), "main")
	var unknown *unknownPush
	if err == nil || errors.As(err, &unknown) {
		t.Fatal(err)
	}
	for _, text := range []string{"no deploys on Friday", "pre-receive hook declined", "https://wiki.example.com/y", "If the branch is protected, set pullRequest: true"} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("%q is missing in %v", text, err)
		}
	}
	if strings.Contains(err.Error(), token) {
		t.Error("the token is in the error")
	}
}

func TestGlobalHooksDoNotRun(t *testing.T) {
	h := newHost(t, true)
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.settings("[core]\n\thooksPath = " + filepath.ToSlash(hooks) + "\n")
	r := h.open(deployAddress, "main")
	if err := r.push(t.Context(), newVersion(t, r, "2"), "main"); err != nil {
		t.Error(err)
	}
}

// gitHas skips the rest of a test when git is older than 2.minor.
func gitHas(t *testing.T, minor int) {
	t.Helper()
	out, err := exec.Command(os.Getenv(realGit), "version").Output()
	v := gitVersion.FindStringSubmatch(string(out))
	if err != nil || v == nil {
		t.Fatalf("git version: %q, %v", out, err)
	}
	if n, _ := strconv.Atoi(v[2]); v[1] == "2" && n < minor {
		t.Skipf("git is %s, and this needs 2.%d", v[0], minor)
	}
}

// TestConfiguredHooksDoNotRun: core.hooksPath says nothing about these.
func TestConfiguredHooksDoNotRun(t *testing.T) {
	h := newHost(t, true)
	marker := filepath.Join(t.TempDir(), "ran")
	h.settings("[hook \"scan\"]\n\tevent = pre-push\n\tcommand = exit 1\n[hook \"a=b.c D\"]\n\tevent = pre-push\n\tevent = reference-transaction\n\tcommand = echo >'" + filepath.ToSlash(marker) + "'\n")
	for name, value := range map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "user.name", "GIT_CONFIG_VALUE_0": "CI"} {
		t.Setenv(name, value)
	}
	r := h.open(deployAddress, "main")
	gitHas(t, 31) // which reads settings from these variables
	for _, name := range []string{"scan", "a=b.c D"} {
		if on, err := r.config(t.Context(), "--type=bool", "hook."+name+".enabled"); err != nil || on != "false" {
			t.Errorf("hook %s is enabled: %q %v", name, on, err)
		}
	}
	if who, err := r.author(t.Context()); err != nil || who.author != "CI <ann@example.com>" {
		t.Errorf("the settings of the environment are gone: %+v %v", who, err)
	}
	if err := r.push(t.Context(), newVersion(t, r, "2"), "main"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook ran")
	}
	gitHas(t, 54) // so that a pass says that git was told nothing it does not know
}

func TestRemoteName(t *testing.T) {
	h := newHost(t, true)
	h.settings("[clone]\n\tdefaultRemoteName = upstream\n")
	r := h.open(deployAddress, "main")
	if err := r.push(t.Context(), newVersion(t, r, "2"), "main"); err != nil {
		t.Error(err)
	}
}

func TestSigning(t *testing.T) {
	h := newHost(t, true)
	h.settings("[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = " + h.play("gpg") + "\n")
	r := h.open(deployAddress, "main")
	if who, err := r.author(t.Context()); err != nil || !who.signed {
		t.Errorf("%+v: %v", who, err)
	}
	commit := newVersion(t, r, "2")
	if err := r.push(t.Context(), commit, "main"); err != nil {
		t.Fatal(err)
	}
	if got := h.server("cat-file", "commit", commit); !strings.Contains(got, "\ngpgsig -----BEGIN PGP SIGNATURE-----") {
		t.Errorf("the commit is not signed: %s", got)
	}

	t.Setenv(faultName, "gpg fails")
	r = h.open(deployAddress, "main")
	id, err := r.commit(t.Context(), commit, map[string][]byte{"apps/web/k.yaml": []byte("newTag: 3\n")}, "x")
	if err == nil || id != "" || !strings.Contains(err.Error(), "needs an agent") {
		t.Errorf("made %q: %v", id, err)
	}
	gitHas(t, 43) // older ones may keep the words of gpg to themselves
	if !strings.Contains(err.Error(), "Inappropriate ioctl for device") {
		t.Error(err)
	}
}

func TestAuthor(t *testing.T) {
	h := newHost(t, true)
	r := h.open(deployAddress, "main")
	if who, err := r.author(t.Context()); err != nil || who != (signer{"Ann <ann@example.com>", "Ann <ann@example.com>", false}) {
		t.Errorf("%+v: %v", who, err)
	}
	t.Setenv("GIT_COMMITTER_NAME", "CI")
	r = h.open(deployAddress, "main")
	if who, err := r.author(t.Context()); err != nil || who != (signer{"Ann <ann@example.com>", "CI <ann@example.com>", false}) {
		t.Errorf("%+v: %v", who, err)
	}
}

func TestNoIdentity(t *testing.T) {
	h := newHost(t, true)
	if err := os.WriteFile(h.conf, []byte("[core]\n\tsshCommand = '"+h.program("ssh")+"'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Git would take this one, or one made from the name of the computer.
	t.Setenv("EMAIL", "guess@example.com")
	r := h.open(deployAddress, "main")
	if who, err := r.author(t.Context()); err == nil || !strings.Contains(err.Error(), "set user.name and user.email") {
		t.Errorf("%+v: %v", who, err)
	}
}

// TestSettingsForOneRepository: rules by folder cannot match a temporary clone, so rules by address have to.
func TestSettingsForOneRepository(t *testing.T) {
	h := newHost(t, true)
	work := filepath.ToSlash(filepath.Join(t.TempDir(), "work"))
	if err := os.WriteFile(work, []byte("[user]\n\temail = ann@acme.example\n[core]\n\tsshCommand = '"+h.program("ssh")+"' -oUser=work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.settings("[includeIf \"hasconfig:remote.*.url:git@git.example.com:acme/**\"]\n\tpath = " + work + "\n")
	gitHas(t, 36)
	r := h.open(deployAddress, "main")
	if who, err := r.author(t.Context()); err != nil || who.author != "Ann <ann@acme.example>" {
		t.Errorf("%+v: %v", who, err)
	}
	for line := range strings.Lines(h.logged()) {
		if !strings.Contains(line, "-oUser=work") {
			t.Errorf("another ssh command was used: %s", line)
		}
	}
}

// TestAccountForOneRepository: the server knows only the account that a rule by address chooses, and is asked before there is a clone.
func TestAccountForOneRepository(t *testing.T) {
	h := newHost(t, true)
	gitHas(t, 36)
	backend := h.overHTTP()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if user, _, _ := req.BasicAuth(); user != "work" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, req)
	}))
	defer server.Close()
	address := h.allowHTTP(server.URL, "")
	account := func(name string) string { return "[credential \"" + server.URL + "\"]\n\tusername = " + name + "\n" }
	work := filepath.ToSlash(filepath.Join(t.TempDir(), "work"))
	if err := os.WriteFile(work, []byte(account("work")), 0o600); err != nil {
		t.Fatal(err)
	}
	h.settings(account("private") + "[includeIf \"hasconfig:remote.*.url:https://git.example.com/acme/**\"]\n\tpath = " + work + "\n")
	t.Setenv("GIT_ASKPASS", h.play("askpass"))
	r := h.open(address, "main")
	if err := r.push(t.Context(), newVersion(t, r, "2"), "main"); err != nil {
		t.Error(err)
	}
}

func TestSSHOptions(t *testing.T) {
	const options = "-oBatchMode=yes -oForwardAgent=no"
	h := newHost(t, true)
	calls := func() string {
		t.Helper()
		_ = os.Remove(h.log)
		h.open("ssh://deploy@git.example.com/acme/deploy.git", "main")
		return h.logged()
	}
	if log := calls(); strings.Count(log, "ssh ") != strings.Count(log, options+" ") || !strings.Contains(log, " deploy@git.example.com git-upload-pack '/acme/deploy.git'") {
		t.Errorf("ssh was called with %s", log)
	}
	t.Setenv("GIT_SSH_COMMAND", "'"+h.program("ssh")+"' -i deploy_key")
	if log := calls(); !strings.Contains(log, "ssh -i deploy_key "+options) {
		t.Errorf("not the command of the environment: %s", log)
	}
	// Another program would not know the options.
	h.settings("[ssh]\n\tvariant = simple\n")
	if log := calls(); strings.Contains(log, "BatchMode") {
		t.Errorf("the options went to another program: %s", log)
	}
}

func TestBranch(t *testing.T) {
	h := newHost(t, true)
	h.push("release", map[string]string{"x": "1"})
	h.push("1.2", map[string]string{"x": "1"})
	h.push("both", map[string]string{"x": "1"})
	h.server("tag", "both", "main")
	h.server("tag", "v1.0.0", "main")
	for revision, want := range map[string]string{"": "main", "HEAD": "main", "main": "main", "release": "release", "refs/heads/release": "release", "1.2": "1.2"} {
		if r := h.open(deployAddress, revision); r.branch() != want {
			t.Errorf("%q is %q, want %q", revision, r.branch(), want)
		}
	}
	for revision, text := range map[string]string{
		"none":                 `git.example.com/acme/deploy has no branch "none"`,
		"both":                 "both a branch and a tag",
		"v1.0.0":               "is a tag of",
		"refs/tags/v1.0.0":     "version",
		"refs/heads/":          "has no branch",
		h.tip("main"):          "stays at commit",
		"1.x":                  "version",
		"v1.2.x":               "version",
		"*":                    "version",
		"1.*":                  "version",
		">=1.0.0":              "version",
		"!=1.0.0":              "version",
		"--upload-pack=touch":  "has no branch",
		"refs/heads/ma\nin":    "has no branch",
		"refs/heads/r[e]lease": "has no branch",
	} {
		_, err := openRepo(t.Context(), deployAddress, revision)
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("%q: %v, want %q", revision, err, text)
		}
	}
}

func TestNoGit(t *testing.T) {
	h := newHost(t, true)
	h.inPath("git")
	t.Setenv(faultName, "old git")
	if _, err := openRepo(t.Context(), deployAddress, ""); err == nil || err.Error() != "git 2.29 or later is needed, found 2.28.1" {
		t.Error(err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := openRepo(t.Context(), deployAddress, ""); err == nil || err.Error() != "this target needs git, which is not installed or not in PATH" {
		t.Error(err)
	}
}

func TestAddress(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/acme/deploy.git":         "",
		"https://git.example.com:8443/a/b/c":         "",
		"HTTPS://github.com/acme/deploy":             "https://github.com/acme/deploy",
		"git@github.com:acme/deploy.git":             "",
		"github-work:acme/deploy.git":                "",
		"git@my_alias:acme/deploy.git":               "",
		"git@[2001:db8::1]:acme/deploy.git":          "",
		"ssh://git@github.com/acme/deploy.git":       "",
		"ssh://git@git.example.com:2222/acme/d.git":  "",
		"ssh://[2001:db8::1]:2222/acme/deploy.git":   "",
		"https://git.example.com/Größe/my deploy":    "",
		"git@ssh.dev.azure.com:v3/acme/web/deploy":   "",
		"ssh://git@git.example.com/~ann/deploy.git/": "",
	} {
		a, err := checkAddress(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if want == "" {
			want = in
		}
		if a.String() != want {
			t.Errorf("%s became %s", in, a)
		}
	}
	for _, in := range []string{
		"", "deploy", "/srv/deploy.git", "./deploy.git", "../a:b", "file:///srv/deploy.git", "http://github.com/acme/deploy.git", "git://github.com/acme/deploy.git",
		"ext::sh -c touch% /tmp/x", "ext::sh:x", "fd::17/x", "--upload-pack=touch x:y", "-oProxyCommand=x:acme/deploy", "ssh://-oProxyCommand=x/acme/deploy", "git@-x:acme/deploy", "-x@github.com:acme/deploy",
		"git@`touch x`.example.com:a/b", "git@$(touch${IFS}x).example.com:a/b", "git@a;b:a/b", "git@a'b:a/b", "git@a\"b:a/b", "git@a|b:a/b", "git@a&b:a/b", "git@a%hb:a/b", "git@a b:a/b", "git@a\\b:a/b",
		"`x`@github.com:a/b", "$(x)@github.com:a/b", "a;b@github.com:a/b", "a'b@github.com:a/b", "a b@github.com:a/b", "ssh://`x`@github.com/a/b", "ssh://git@$(x)/a/b", "ssh://git@github.com:22`x`/a/b", "ssh://git@github.com:/a/b",
		"git@[::1%`x`]:a/b", "git@[x]:a/b", "git@[::1:a/b", "ssh://git:" + token + "@github.com/a/b", "https://" + token + "@github.com/a/b", "https://ann:" + token + "@github.com/a/b", "https://@github.com/a/b",
		"https://github.com/a/b?token=" + token, "https://github.com/a/b#" + token, "https://github.com", "https://github.com/", "https:///a/b", "git@github.com:", "git@github.com:-x", "https://github.com/a\nb", "git@github.com:a\x1b[2Jb", "git@github.com\n:a/b", "https://git\u200b.example.com/a",
		"https://github.com/a/\u202eb", "https://github.com/a/\xff",
	} {
		a, err := checkAddress(in)
		if err == nil {
			t.Errorf("%q is taken as %s", in, a)
		} else if strings.Contains(err.Error(), token) {
			t.Errorf("the error for %q repeats the token", in)
		}
		// Nothing of it may reach git either.
		if _, err := openRepo(t.Context(), in, ""); err == nil {
			t.Errorf("%q was opened", in)
		}
	}
}

func TestSameRepository(t *testing.T) {
	a, err := checkAddress("https://github.com/acme/deploy.git")
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]bool{
		"git@github.com:acme/deploy.git": true, "git@GitHub.com:/acme/deploy": true, "ssh://git@github.com:22/acme/deploy/": true, "https://ann@github.com/acme/deploy.git/": true, "https://github.com/acme/deploy": true, "http://github.com/acme/deploy": true,
		"https://github.com/acme/deploy2": false, "https://github.com/other/deploy": false, "https://github.com.example.com/acme/deploy": false, "https://github.com@example.com/acme/deploy": false, "https://example.com/github.com/acme/deploy": false, "git@example.com:acme/deploy": false, "": false, "acme/deploy": false,
	} {
		if a.same(in) != want {
			t.Errorf("%s is the same: %v", in, !want)
		}
	}
	for in, want := range map[string]string{
		"git@github.com:acme/deploy.git": "github.com/acme/deploy", "https://ann:" + token + "@GitHub.com/acme/deploy": "github.com/acme/deploy", "https://github.com/acme/deploy?x=" + token: "github.com/acme/deploy", "git@github.com:a\x1b[2J": "", "oci": "",
	} {
		if got := repositoryName(in); got != want {
			t.Errorf("%q is shown as %q", in, got)
		}
	}
}

// allowHTTP lets a test use a server without a certificate. The address stays an https one, and url.insteadOf leads to the server.
func (h *host) allowHTTP(server, user string) string {
	h.t.Helper()
	old := protocols
	protocols += ":http"
	h.t.Cleanup(func() { protocols = old })
	h.settings("[url \"" + strings.Replace(server, "://", "://"+user, 1) + "/\"]\n\tinsteadOf = https://git.example.com/\n")
	return "https://git.example.com/acme/deploy.git"
}

func (h *host) overHTTP() http.Handler {
	h.server("config", "http.receivepack", "true")
	return &cgi.Handler{Path: os.Getenv(realGit), Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + h.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}, InheritEnv: []string{"PATH", "HOME", "GIT_CONFIG_NOSYSTEM"}, Stderr: io.Discard}
}

// TestRedirect: a server that is honest while the plan is made could send the push, with the person's login, to another repository.
func TestRedirect(t *testing.T) {
	h := newHost(t, true)
	var asked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()
	var all atomic.Bool
	backend := h.overHTTP()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, password, _ := req.BasicAuth(); password != token {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if all.Load() || strings.Contains(req.URL.String(), "receive-pack") {
			http.Redirect(w, req, other.URL+req.URL.String(), http.StatusMovedPermanently)
			return
		}
		backend.ServeHTTP(w, req)
	}))
	defer server.Close()
	address := h.allowHTTP(server.URL, "")
	t.Setenv("GIT_ASKPASS", h.play("askpass"))
	r := h.open(address, "main")
	before := h.tip("main")
	err := r.push(t.Context(), newVersion(t, r, "2"), "main")
	if err == nil || !strings.Contains(err.Error(), "name that one as the repository") {
		t.Error(err)
	}
	all.Store(true)
	if _, err := openRepo(t.Context(), address, "main"); err == nil || !strings.Contains(err.Error(), "name that one as the repository") {
		t.Error(err)
	}
	if n := asked.Load(); n > 0 || h.tip("main") != before {
		t.Errorf("git went to the other server %d times", n)
	}
}

func TestPushOverHTTP(t *testing.T) {
	h := newHost(t, true)
	server := httptest.NewServer(h.overHTTP())
	defer server.Close()
	r := h.open(h.allowHTTP(server.URL, ""), "main")
	commit := newVersion(t, r, "2")
	if err := r.push(t.Context(), commit, "main"); err != nil {
		t.Fatal(err)
	}
	if h.tip("main") != commit {
		t.Error("the commit did not arrive")
	}
}

// TestTokenInAddress: url.insteadOf may put a token before the host, with no colon that would give it away.
func TestTokenInAddress(t *testing.T) {
	for _, user := range []string{token + "@", "ann:" + token + "@", "ann:p@" + token + "@"} {
		h := newHost(t, true)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		address := h.allowHTTP(server.URL, user)
		_, err := openRepo(t.Context(), address, "main")
		server.Close()
		if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%v", err)
		}
	}
}

// TestProtocols: nothing but https and ssh runs, whatever the settings make of the address.
func TestProtocols(t *testing.T) {
	h := newHost(t, true)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("git spoke http") }))
	defer server.Close()
	marker := filepath.Join(t.TempDir(), "ran")
	h.settings("[url \"ext::touch " + filepath.ToSlash(marker) + " \"]\n\tinsteadOf = https://ext.example.com/\n")
	h.settings("[url \"" + server.URL + "/\"]\n\tinsteadOf = https://http.example.com/\n")
	h.settings("[url \"" + filepath.ToSlash(h.root) + "/\"]\n\tinsteadOf = https://file.example.com/\n")
	h.settings("[protocol]\n\tallow = always\n")
	for _, name := range []string{"ext", "http", "file"} {
		if _, err := openRepo(t.Context(), "https://"+name+".example.com/acme/deploy.git", ""); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a command ran")
	}
}

func TestEnvironment(t *testing.T) {
	h := newHost(t, true)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	for name, value := range map[string]string{"GIT_DIR": elsewhere, "GIT_WORK_TREE": elsewhere, "GIT_INDEX_FILE": elsewhere, "GIT_OBJECT_DIRECTORY": elsewhere, "GIT_ICASE_PATHSPECS": "1"} {
		t.Setenv(name, value)
	}
	t.Setenv("GIT_TRACE", "1")
	t.Setenv("GIT_TRACE_CURL", "1")
	r := h.open(deployAddress, "main")
	if err := r.push(t.Context(), newVersion(t, r, "2"), "main"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(elsewhere); err == nil {
		t.Error("git wrote elsewhere")
	}
	if _, err := openRepo(t.Context(), "git@git.example.com:acme/none.git", ""); err == nil || strings.Contains(err.Error(), "trace") || strings.Contains(err.Error(), "run_command") {
		t.Error(err)
	}
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY"} {
		_ = os.Unsetenv(name)
	}
	if got := h.file("main", "apps/web/k.yaml"); got != "newTag: 2\n" {
		t.Errorf("the server has %q", got)
	}
}

// TestCancelClone also needs the programs that git started to end, or they would go on with their work.
func TestCancelClone(t *testing.T) {
	h := newHost(t, true)
	t.Setenv(faultName, "ssh hangs")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pid := 0
	go func() {
		for pid == 0 && t.Context().Err() == nil {
			_, rest, _ := strings.Cut(h.logged(), "pid ")
			if line, _, ok := strings.Cut(rest, "\n"); ok {
				pid, _ = strconv.Atoi(line)
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	if _, err := openRepo(ctx, deployAddress, "main"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for start := time.Now(); alive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 20*time.Second {
			t.Fatal("ssh is still running")
		}
	}
}

// TestSSHStays: the connection that ssh keeps for the next call is no failure, and git must not wait for its end.
func TestSSHStays(t *testing.T) {
	h := newHost(t, true)
	t.Setenv(faultName, "ssh stays")
	start := time.Now()
	h.open(deployAddress, "main")
	if time.Since(start) > 50*time.Second {
		t.Error("git waited for the ssh in the background")
	}
	for pid := range strings.SplitSeq(h.logged(), "pid ") {
		if line, _, ok := strings.Cut(pid, "\n"); ok {
			if id, err := strconv.Atoi(line); err == nil {
				if p, err := os.FindProcess(id); err == nil {
					_ = p.Kill()
				}
			}
		}
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"a\r\nb\x1b[31mc\td\u202e":                "a\n\nb[31mc d",
		"'https://" + token + "@github.com': x@y": "'https://github.com': x@y",
		"HTTP://a:b@c/d https://e/f@g":            "HTTP://c/d https://e/f@g",
		"Could not resolve host: " + token + "@c": "Could not resolve host: c",
		"Could not resolve proxy: a@b@c":          "Could not resolve proxy: c",
		"Failed to connect to a@c port 443":       "Failed to connect to c port 443",
	} {
		if got := clean(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}
