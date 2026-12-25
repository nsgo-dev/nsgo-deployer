package argocd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// ghState is a folder with the open pull requests as gh lists them, and what was asked.
const ghState = "NSD_TEST_GH"

type ghPull struct {
	HeadRefName       string `json:"headRefName"`
	IsCrossRepository bool   `json:"isCrossRepository"`
	URL               string `json:"url"`
}

func playGH() int {
	in, _ := io.ReadAll(os.Stdin)
	note("gh " + strings.Join(os.Args[1:], " "))
	list := filepath.Join(os.Getenv(ghState), "list")
	b, _ := os.ReadFile(list)
	if len(b) == 0 {
		b = []byte("[]")
	}
	if fault("gh has no login") {
		fmt.Fprintln(os.Stderr, "To get started with GitHub CLI, please run:  gh auth login")
		return 4
	}
	if os.Args[2] == "list" {
		_, _ = os.Stdout.Write(b)
		return 0
	}
	if fault("gh may not create") {
		fmt.Fprintln(os.Stderr, "pull request create failed: GraphQL: Resource not accessible by personal access token (createPullRequest)")
		return 1
	}
	note("body " + string(in))
	var open []ghPull
	_ = json.Unmarshal(b, &open)
	made := ghPull{HeadRefName: os.Args[slices.Index(os.Args, "--head")+1], URL: "https://github.com/acme/deploy/pull/7"}
	b, _ = json.Marshal(append(open, made))
	_ = os.WriteFile(list, b, 0o600)
	switch os.Getenv(faultName) {
	case "gh loses the answer":
		fmt.Fprintln(os.Stderr, "Post \"https://api.github.com/graphql\": EOF")
		return 1
	case "gh stops":
		note("made")
		time.Sleep(time.Minute)
	}
	fmt.Println("https://github.com/acme/deploy/pull/7")
	return 0
}

const githubAddress = "git@github.com:acme/deploy.git"

func newGitHub(t *testing.T) *host {
	h := newHost(t, true)
	h.inPath("gh")
	t.Setenv(ghState, t.TempDir())
	return h
}

// says makes the server print a text after each push.
func (h *host) says(text string) { h.hook("post-receive", text, 0) }

// refuses makes the server turn every push down.
func (h *host) refuses(text string) { h.hook("pre-receive", text, 1) }

func (h *host) hook(name, text string, code int) {
	h.t.Helper()
	hooks := filepath.Join(h.bare, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, name), fmt.Appendf(nil, "#!/bin/sh\ncat >&2 <<'END'\n%s\nEND\nexit %d\n", text, code), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestPullBranch(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	name := pullBranch("web", "apps/web", "web", "ghcr.io/acme/web:2.9.0", base)
	if !regexp.MustCompile(`^nsgo-deployer/web-[0-9a-f]{6}-2\.9\.0-89abcde$`).MatchString(name) {
		t.Error(name)
	}
	seen := map[string]bool{name: true}
	for _, other := range []string{
		pullBranch("shop", "apps/web", "web", "ghcr.io/acme/web:2.9.0", base),
		pullBranch("web", "apps/shop", "web", "ghcr.io/acme/web:2.9.0", base),
		pullBranch("web", "apps/web", "worker", "ghcr.io/acme/web:2.9.0", base),
		pullBranch("web", "apps/web", "web", "ghcr.io/acme/web:2.9.1", base),
		pullBranch("web", "apps/web", "web", "ghcr.io/acme/web:2.9.0", "0"+base[1:]),
		pullBranch("web", "apps/web", "web", "ghcr.io/acme/web:2.9.0@"+digest, base),
		pullBranch("web", "apps/web", "web", "ghcr.io/acme/web:a..b...c", base),
	} {
		if seen[other] || strings.Contains(other, "..") {
			t.Errorf("%s is not a branch of its own", other)
		}
		seen[other] = true
	}
	if name := pullBranch("web", "apps/web", "web", "ghcr.io/acme/web@"+digest, base); !strings.HasSuffix(name, "-0123456789ab-89abcde") {
		t.Error(name)
	}
}

func TestPullRequest(t *testing.T) {
	h := newGitHub(t)
	t.Setenv("GH_HOST", "ghe.example.com")
	t.Setenv("GH_REPO", "other/repo")
	r := h.open(githubAddress, "main")
	branch := "nsgo-deployer/web-0a1b2c-2-1234567"
	if url, err := r.findPull(t.Context(), branch); url != "" || err != nil {
		t.Fatalf("found %q: %v", url, err)
	}
	before, commit := h.tip("main"), newVersion(t, r, "2")
	got, err := r.openPull(t.Context(), commit, branch, "Deploy web 2", "Image: 2\n")
	if err != nil || !got.made || got.text != "pull request https://github.com/acme/deploy/pull/7 waits to be merged" {
		t.Fatalf("%+v: %v", got, err)
	}
	if h.tip(branch) != commit || h.tip("main") != before {
		t.Error("the commit is not on the branch alone")
	}
	log := h.logged()
	for _, text := range []string{
		"gh pr list --repo github.com/acme/deploy --base main --state open",
		"gh pr create --repo github.com/acme/deploy --head " + branch + " --base main --title Deploy web 2 --body-file -\n",
		"body Image: 2\n",
	} {
		if !strings.Contains(log, text) {
			t.Errorf("%q is missing in %s", text, log)
		}
	}
	// A later attempt starts from a newer commit.
	if url, err := r.findPull(t.Context(), "nsgo-deployer/web-0a1b2c-2-7654321"); url != "https://github.com/acme/deploy/pull/7" || err != nil {
		t.Errorf("found %q: %v", url, err)
	}
}

func TestFindPull(t *testing.T) {
	h := newGitHub(t)
	r := h.open(githubAddress, "main")
	for head, want := range map[string]bool{
		"nsgo-deployer/web-0a1b2c-2.9.0-1234567":         true,
		"nsgo-deployer/web-0a1b2c-2.9.0-1234567-2":       true,
		"nsgo-deployer/web-0a1b2c-2.9.0-rc1-1234567":     false,
		"nsgo-deployer/web-0a1b2c-2.9.0-7654321-1234567": false,
		"nsgo-deployer/web-0a1b2c-2.9.01-1234567":        false,
		"nsgo-deployer/web-ffffff-2.9.0-1234567":         false,
		"feature":                                        false,
	} {
		for _, fork := range []bool{false, true} {
			b, err := json.Marshal([]ghPull{{"other", false, "https://github.com/acme/deploy/pull/1"}, {head, fork, "https://github.com/acme/deploy/pull/2"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(os.Getenv(ghState), "list"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			url, err := r.findPull(t.Context(), "nsgo-deployer/web-0a1b2c-2.9.0-89abcde")
			if found := url == "https://github.com/acme/deploy/pull/2"; err != nil || found != (want && !fork) {
				t.Errorf("%s, fork %v: found %q: %v", head, fork, url, err)
			}
		}
	}
	t.Setenv(faultName, "gh has no login")
	if url, err := r.findPull(t.Context(), "nsgo-deployer/web-0a1b2c-2.9.0-89abcde"); url != "" || err == nil || !strings.Contains(err.Error(), "gh auth login") {
		t.Errorf("found %q: %v", url, err)
	}
}

func TestPullRequestFails(t *testing.T) {
	const branch = "nsgo-deployer/web-0a1b2c-2-1234567"
	h := newGitHub(t)
	h.says("Create a pull request on GitHub by visiting:\n     https://github.com/acme/deploy/pull/new/" + branch)
	r := h.open(githubAddress, "main")
	first := newVersion(t, r, "2")
	t.Setenv(faultName, "gh may not create")
	got, err := r.openPull(t.Context(), first, branch, "Deploy web 2", "")
	if err != nil || got.made {
		t.Fatalf("%+v: %v", got, err)
	}
	for _, text := range []string{"branch " + branch + " is pushed, but its pull request could not be created: ", "Resource not accessible", "; open it: https://github.com/acme/deploy/pull/new/" + branch} {
		if !strings.Contains(got.text, text) {
			t.Errorf("%q is missing in %q", text, got.text)
		}
	}

	// The next run makes the same change again, at another time, and only the pull request is missing.
	t.Setenv(faultName, "")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	r = h.open(githubAddress, "main")
	second := newVersion(t, r, "2")
	if first == second {
		t.Fatal("both commits are the same, so this test tests nothing")
	}
	got, err = r.openPull(t.Context(), second, branch, "Deploy web 2", "")
	if err != nil || !got.made || h.tip(branch) != first {
		t.Errorf("%+v: %v", got, err)
	}
}

func TestPullBranchWithOtherContent(t *testing.T) {
	const branch = "nsgo-deployer/web-0a1b2c-2-1234567"
	h := newGitHub(t)
	h.server("branch", branch, "main")
	h.push(branch, map[string]string{"apps/web/k.yaml": "newTag: 5\n"})
	theirs := h.tip(branch)
	r := h.open(githubAddress, "main")
	commit := newVersion(t, r, "2")
	got, err := r.openPull(t.Context(), commit, branch, "Deploy web 2", "")
	if err != nil || !got.made || h.tip(branch) != theirs || h.tip(branch+"-2") != commit {
		t.Errorf("%+v: %v", got, err)
	}
	if !strings.Contains(h.logged(), "--head "+branch+"-2 ") {
		t.Error("the pull request is for the other branch")
	}
}

func TestPullAnswerLost(t *testing.T) {
	for _, name := range []string{"gh loses the answer", "gh stops"} {
		t.Run(name, func(t *testing.T) {
			h := newGitHub(t)
			r := h.open(githubAddress, "main")
			commit := newVersion(t, r, "2")
			t.Setenv(faultName, name)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				for !strings.Contains(h.logged(), "made\n") && ctx.Err() == nil {
					time.Sleep(20 * time.Millisecond)
				}
				cancel()
			}()
			got, err := r.openPull(ctx, commit, "nsgo-deployer/web-0a1b2c-2-1234567", "Deploy web 2", "")
			if err != nil || !got.made || !strings.Contains(got.text, "pull/7") {
				t.Errorf("%+v: %v", got, err)
			}
		})
	}
}

func TestPullOnAnotherHost(t *testing.T) {
	h := newGitHub(t)
	r := h.open(deployAddress, "main")
	commit := newVersion(t, r, "2")
	const page = "https://git.example.com/acme/deploy/-/merge_requests/new?merge_request%5Bsource_branch%5D=nsgo-deployer%2FBRANCH"
	const none = "; open a pull request for it"
	for i, c := range []struct{ text, want string }{
		{"To create a merge request, visit:\n  " + page, "; open its pull request: " + page},
		{"see https://git.example.com/security\n" + page, "; open its pull request: " + page},
		{"visit https://evil.example.org/new/nsgo-deployer/BRANCH", none},
		{"visit https://git.example.com@evil.example.org/new/nsgo-deployer/BRANCH", none},
		{"visit https://git.example.com:443@evil.example.org/new/nsgo-deployer/BRANCH", none},
		{"see https://git.example.com/security", none},
		{"welcome", none},
	} {
		name := fmt.Sprintf("web-0a1b2c-2-123456%d", i)
		branch := "nsgo-deployer/" + name
		h.says(strings.ReplaceAll(c.text, "BRANCH", name))
		if url, err := r.findPull(t.Context(), branch); url != "" || err != nil {
			t.Errorf("found %q: %v", url, err)
		}
		got, err := r.openPull(t.Context(), commit, branch, "Deploy web 2", "")
		if want := "branch " + branch + " is pushed" + strings.ReplaceAll(c.want, "BRANCH", name); err != nil || got.made || got.text != want {
			t.Errorf("%q: %+v: %v", c.text, got, err)
		}
		if h.tip(branch) != commit {
			t.Error("the commit did not arrive")
		}
	}
	if strings.Contains(h.logged(), "gh ") {
		t.Error("gh was asked about a repository that is not on GitHub")
	}
}

func TestPullWithoutGH(t *testing.T) {
	a, err := checkAddress(githubAddress)
	if err != nil {
		t.Fatal(err)
	}
	r := &repo{address: a}
	t.Setenv("PATH", t.TempDir())
	if name := r.github(); name != "" {
		t.Error(name)
	}
	if url, err := r.findPull(t.Context(), "nsgo-deployer/web-0a1b2c-2-1234567"); url != "" || err != nil {
		t.Errorf("found %q: %v", url, err)
	}
}

// TestPullAfterAnotherCommit: when the branch has moved on since it was read, git no longer sees that the server has the parent, and would fetch and send the whole repository.
func TestPullAfterAnotherCommit(t *testing.T) {
	h := newGitHub(t)
	r := h.open(githubAddress, "main")
	commit := newVersion(t, r, "2")
	h.push("main", map[string]string{"apps/worker/k.yaml": "newTag: 8\n"})
	if got, err := r.openPull(t.Context(), commit, "nsgo-deployer/web-0a1b2c-2-1234567", "Deploy web 2", ""); err != nil || !got.made {
		t.Fatalf("%+v: %v", got, err)
	}
	gitHas(t, 32) // for push.negotiate
	if notHere(t, r) == 0 {
		t.Error("the push fetched the whole repository")
	}
}
