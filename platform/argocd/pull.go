package argocd

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/distribution/reference"
)

var (
	dots    = regexp.MustCompile(`\.\.+`)
	link    = regexp.MustCompile(`https://\S+`)
	attempt = regexp.MustCompile(`^[0-9a-f]{7}(-[2-9])?$`)
	ghName  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// pullBranch names the branch of a pull request. Another target gets another branch, and so does a later attempt, because an old branch may have been merged long ago.
func pullBranch(application, path, deployment, image, base string) string {
	version := "latest"
	if ref, err := reference.ParseNormalizedNamed(image); err == nil {
		if d, ok := ref.(reference.Digested); ok {
			// Two images can have one tag, but not one digest.
			hex := d.Digest().Encoded()
			version = hex[:min(12, len(hex))]
		} else if t, ok := ref.(reference.Tagged); ok {
			// Git allows no two dots in a row.
			version = dots.ReplaceAllString(t.Tag(), ".")
		}
	}
	target := sha256.Sum256([]byte(path + "\x00" + deployment))
	return fmt.Sprintf("nsgo-deployer/%s-%x-%s-%s", application, target[:3], version, short(base))
}

// github is the repository as gh names it; "" for another host, and when gh is not installed.
func (r *repo) github() string {
	name := strings.TrimSuffix(strings.Trim(r.address.path, "/"), ".git")
	if !strings.EqualFold(r.address.host, "github.com") || !ghName.MatchString(name) {
		return ""
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return ""
	}
	// With the host, so that GH_HOST cannot lead somewhere else.
	return "github.com/" + name
}

func (r *repo) gh(ctx context.Context, in string, args ...string) (string, error) {
	env := slices.DeleteFunc(cleanEnv(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"GH_DEBUG", "DEBUG", "GH_REPO", "GH_FORCE_TTY", "CLICOLOR_FORCE"}, name)
	})
	// gh looks at the repository of the current folder. This one is the right one.
	env = append(env, "GIT_DIR="+r.gitDir(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1")
	out, _, err := r.run(ctx, "gh", env, in, args...)
	return out, err
}

// findPull looks for an open pull request of an earlier attempt at the same change; branch is the name this attempt would have. It gives "" also when it cannot look: only github.com with gh is known.
func (r *repo) findPull(ctx context.Context, branch string) (string, error) {
	repository := r.github()
	if repository == "" {
		return "", nil
	}
	out, err := r.gh(ctx, "", "pr", "list", "--repo", repository, "--base", r.name, "--state", "open", "--limit", "1000", "--json", "headRefName,isCrossRepository,url")
	if err != nil {
		return "", err
	}
	var open []struct {
		HeadRefName       string
		IsCrossRepository bool
		URL               string
	}
	if err := json.Unmarshal([]byte(out), &open); err != nil {
		return "", fmt.Errorf("gh pr list: %w", err)
	}
	same := branch[:strings.LastIndex(branch, "-")+1]
	for _, p := range open {
		// Anybody can name a branch like this in a fork.
		if rest, ok := strings.CutPrefix(p.HeadRefName, same); ok && attempt.MatchString(rest) && !p.IsCrossRepository {
			return pullURL(p.URL), nil
		}
	}
	return "", nil
}

// pullURL is s if it is a page of github.com.
func pullURL(s string) string {
	if s = strings.TrimSpace(s); strings.HasPrefix(s, "https://github.com/") && s == clean(s) {
		return s
	}
	return ""
}

// pull is a change that waits for a person.
type pull struct {
	made bool   // the pull request exists; otherwise only its branch does
	text string // what is there and what is left to do, such as "pull request https://... waits to be merged"
}

// openPull pushes the commit as branch and opens a pull request for it. After an error of the push there is neither; when only the pull request could not be made, pull says so.
func (r *repo) openPull(ctx context.Context, commit, branch, title, body string) (pull, error) {
	branch, said, err := r.pushNew(ctx, commit, branch)
	if err != nil {
		return pull{}, err
	}
	page := r.pageFor(said, branch)
	repository := r.github()
	if repository == "" {
		if page == "" {
			return pull{text: fmt.Sprintf("branch %s is pushed; open a pull request for it", branch)}, nil
		}
		return pull{text: fmt.Sprintf("branch %s is pushed; open its pull request: %s", branch, page)}, nil
	}
	out, err := r.gh(ctx, body, "pr", "create", "--repo", repository, "--head", branch, "--base", r.name, "--title", title, "--body-file", "-")
	made := ""
	if err == nil {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		made = cmp.Or(pullURL(lines[len(lines)-1]), "of branch "+branch)
	} else {
		// Only the answer may be lost.
		look, cancel := context.WithTimeout(context.WithoutCancel(ctx), lookTime)
		defer cancel()
		made, _ = r.findPull(look, branch)
	}
	if made != "" {
		return pull{made: true, text: fmt.Sprintf("pull request %s waits to be merged", made)}, nil
	}
	text := fmt.Sprintf("branch %s is pushed, but its pull request could not be created: %v", branch, err)
	if page != "" {
		text += "; open it: " + page
	}
	return pull{text: text}, nil
}

// pushNew pushes the commit as a new branch. A branch with the same content, left by an attempt that got no further, is used again; one with other content is left alone and the new one gets a number.
func (r *repo) pushNew(ctx context.Context, commit, branch string) (name, said string, err error) {
	heads, err := r.heads(ctx, branch+"*")
	if err != nil {
		return "", "", err
	}
	name = branch
	for i := 2; ; i++ {
		there := heads[name]
		if there == "" {
			said, err := r.send(ctx, commit, name)
			return name, said, err
		}
		equal, err := r.sameFiles(ctx, there, commit)
		if err != nil {
			return "", "", err
		}
		if equal {
			return name, "", nil
		}
		if i > 9 {
			return "", "", fmt.Errorf("branches %s to %s exist with other content; delete them first", branch, name)
		}
		name = fmt.Sprintf("%s-%d", branch, i)
	}
}

func (r *repo) sameFiles(ctx context.Context, a, b string) (bool, error) {
	if _, err := r.at(ctx, a); err != nil {
		return false, err
	}
	out, err := r.git(ctx, "", "rev-parse", a+"^{tree}", b+"^{tree}")
	if err != nil {
		return false, err
	}
	trees := strings.Fields(out)
	if len(trees) != 2 {
		return false, errors.New("git rev-parse gave an unexpected answer")
	}
	return trees[0] == trees[1], nil
}

// pageFor finds the page where a pull request for the branch can be opened, which many servers print after a push. The text is the server's, so a link to any other host is not passed on.
func (r *repo) pageFor(said, branch string) string {
	for line := range strings.Lines(said) {
		text, ok := strings.CutPrefix(line, "remote:")
		if !ok {
			continue
		}
		for _, s := range link.FindAllString(text, -1) {
			u, err := url.Parse(s)
			if err != nil || u.User != nil || !strings.EqualFold(u.Hostname(), strings.Trim(r.address.host, "[]")) {
				continue
			}
			// GitHub also links to security reports here.
			if all, err := url.QueryUnescape(s); err == nil && strings.Contains(all, branch) {
				return s
			}
		}
	}
	return ""
}
