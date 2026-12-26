package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/nsgo-dev/nsgo-deployer"
)

// fileName is what a project file is called, for the command line tool finds it by that name.
const fileName = "nsgo-deployer.yaml"

// backend reads project files and reaches the platforms they name. Its functions may block, so the app calls them away from the engine's goroutine.
type backend struct {
	// Load lists the targets of a project file. It contacts nothing and runs nothing.
	Load func(file string) ([]target, error)
	// Resolve says where a target deploys to with that kubeconfig: for Kubernetes and Argo CD the context and server that are meant now, which the project file alone may leave open. It contacts nothing, runs nothing and needs no credential.
	Resolve func(file, target, kubeconfig string) (destination string, err error)
	// Open prepares one target. When a person has to decide first it fails with a [*helperQuestion] or a [*hostKeyQuestion], and is called again with the answer in with.
	Open func(ctx context.Context, file, target string, with connection) (deployer.Target, deployer.App, error)
	// Create writes a project file with one target. It fails with an error that wraps fs.ErrExist rather than replace a file.
	Create func(file string, p newProject) error
	// Login signs the user in through the browser, which open shows a page in, and returns what to keep under account, a needLogin's. before is what was kept there until now.
	Login func(ctx context.Context, account, before string, open func(page string)) (kept string, err error)
	// Tool says whose login a needTool stands for, "" where nobody is signed in. It fails with an error that wraps [login.ErrExpired] if the platform does not take it any more.
	Tool func(ctx context.Context, account string) (who string, err error)
}

// target is one target as its project file describes it.
type target struct {
	Name     string
	Platform string // the platform's own name, such as "Fly"
	App      string
	// Destination says where it deploys to as far as the project file does, for when Resolve fails.
	Destination string
	Needs       []need
}

type needKind uint8

const (
	needLogin needKind = iota // a login through the browser
	needTool                  // the login of the platform's own command line tool on this machine, which is read each time and never kept
	needToken
	needProjectToken // Railway's token for one project
	needAccountToken // Railway's token for everything the user has there
	needPassword
	needKeyFile // the content of a private key file
	needPassphrase
	needRegistry   // the password of a registry account
	needKubeconfig // a path, which is no secret
	needAppSecret  // a value for the app itself, sent to the platform with the next deploy
)

// need is something a project file cannot hold.
type need struct {
	Kind needKind
	// Account names the credential in the secret store by the place it is sent to, such as "ssh/deploy@192.0.2.10:22/password". A project file is untrusted, so one that names another server finds nothing under that server's name and the user is asked. For needAppSecret it is the secret's name, which never has a slash.
	Account  string
	For      string // needRegistry: the user and the registry, as "acme@ghcr.io"; needTool: the tool, as "fly"
	Optional bool
	Or       bool // one of the needs with Or is enough
}

// stored reports whether a value for n goes into the secret store.
func (n need) stored() bool {
	return n.Kind != needTool && n.Kind != needKubeconfig && n.Kind != needAppSecret
}

// lacks reports whether something is missing without which the target cannot be reached.
func lacks(needs []need, has func(need) bool) bool {
	or, found := false, false
	for _, n := range needs {
		switch {
		case n.Optional:
		case n.Or:
			or, found = true, found || has(n)
		case !has(n):
			return true
		}
	}
	return or && !found
}

// signIn returns the account of the credential to use on a platform with several ways to sign in: the one chosen for the target, as long as it is there, or else the narrowest there is.
func signIn(needs []need, chosen string, has map[string]bool) string {
	var found, login, tool string
	for _, n := range needs {
		if !has[n.Account] {
			continue
		}
		switch n.Kind {
		case needToken, needProjectToken, needAccountToken:
			found = cmp.Or(found, n.Account)
		case needLogin:
			login = n.Account
		case needTool:
			tool = n.Account
		default:
			continue
		}
		if n.Account == chosen {
			return chosen
		}
	}
	return cmp.Or(found, login, tool)
}

// connection is what the user supplied for one target.
type connection struct {
	Destination string                     // what Resolve said when the rest was collected; Open refuses any other
	Secrets     map[string]deployer.Secret // by need.Account
	SignIn      string                     // the account to sign in with, see signIn
	Logins      *vault                     // where a login that is renewed goes back to
	Kubeconfig  string                     // empty is kubectl's own choice
	Helpers     map[string]bool            // the digests of the helper programs the user allowed
	HostKeys    map[string]string          // the accepted key by server
	Adopt       string                     // the app that may be taken over although something else created it, "" for none
}

// helperQuestion says that the kubeconfig signs in with a program the user has not allowed, or allowed in another form.
type helperQuestion struct {
	Destination string // the cluster the program signs in to
	Kubeconfig  string // the file that names it
	Command     string
	Args        []string
	Env         []string // NAME=value
}

func (q *helperQuestion) Error() string {
	return fmt.Sprintf("the kubeconfig runs %s, which was not allowed", q.Command)
}

// digest changes with anything the user was shown, so an edited kubeconfig asks again, and so does another cluster.
func (q *helperQuestion) digest() string {
	shown, _ := json.Marshal([]any{q.Destination, q.Kubeconfig, q.Command, q.Args, q.Env}) // strings always marshal
	sum := sha256.Sum256(shown)
	return hex.EncodeToString(sum[:])
}

// hostKeyQuestion says that a server has a key the user has not accepted. The project file may name that key, but whoever wrote the file chose the server too, so the user decides all the same.
type hostKeyQuestion struct {
	Server      string // user@host:port
	Key         string
	Fingerprint string
	Changed     bool // another key was accepted before
	Pinned      bool // the project file names another key than the server sent, so accepting this one changes nothing
}

func (q *hostKeyQuestion) Error() string {
	return fmt.Sprintf("the host key of %s is not accepted: %s", q.Server, q.Fingerprint)
}

// The platforms a new project can name.
const (
	platformFly        = "fly"
	platformKubernetes = "kubernetes"
	platformRailway    = "railway"
	platformDocker     = "docker"
	platformArgoCD     = "argocd"
)

// newProject is what the form collects. Settings are the platform's own, under the names its Config uses.
type newProject struct {
	Target   string
	Platform string
	App      deployer.App
	Settings map[string]string
}
