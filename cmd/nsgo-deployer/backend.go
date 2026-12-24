package main

import (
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
	// Open prepares one target. When a person has to decide first it fails with a [*helperQuestion] or a [*hostKeyQuestion], and is called again with the answer in with.
	Open func(ctx context.Context, file, target string, with connection) (deployer.Target, deployer.App, error)
	// Create writes a project file with one target. It fails with an error that wraps fs.ErrExist rather than replace a file.
	Create func(file string, p newProject) error
}

// target is one target as its project file describes it.
type target struct {
	Name     string
	Platform string // the platform's own name, such as "Fly"
	App      string
	Needs    []need
}

type needKind uint8

const (
	needToken needKind = iota
	needPassword
	needKeyFile // the content of a private key file
	needPassphrase
	needKubeconfig // a path, which is no secret
	needAppSecret  // a value for the app itself, sent to the platform with the next deploy
)

// need is something a project file cannot hold.
type need struct {
	Kind needKind
	// Account names the credential in the secret store, such as "fly/personal", so targets that sign in alike share it. For needAppSecret it is the secret's name.
	Account  string
	Optional bool
}

// connection is what the user supplied for one target.
type connection struct {
	Secrets    map[string]deployer.Secret // by need.Account
	Kubeconfig string                     // empty is kubectl's own choice
	Helper     string                     // the digest of the helper program the user allowed
	HostKeys   map[string]string          // the accepted key by host
}

// helperQuestion says that the kubeconfig signs in with a program the user has not allowed, or allowed in another form.
type helperQuestion struct {
	Command string
	Args    []string
	Env     []string // NAME=value
}

func (q *helperQuestion) Error() string {
	return fmt.Sprintf("the kubeconfig runs %s, which was not allowed", q.Command)
}

// digest changes with anything the user was shown, so an edited kubeconfig asks again.
func (q *helperQuestion) digest() string {
	shown, _ := json.Marshal([]any{q.Command, q.Args, q.Env}) // strings always marshal
	sum := sha256.Sum256(shown)
	return hex.EncodeToString(sum[:])
}

// hostKeyQuestion says that a server sent a key the user has not accepted.
type hostKeyQuestion struct {
	Host        string
	Key         string
	Fingerprint string
	Changed     bool // another key was accepted before
}

func (q *hostKeyQuestion) Error() string {
	return fmt.Sprintf("the host key of %s is not accepted: %s", q.Host, q.Fingerprint)
}

// The platforms a new project can name.
const (
	platformFly        = "fly"
	platformKubernetes = "kubernetes"
	platformDocker     = "docker"
)

// newProject is what the form collects. Settings are the platform's own, under the names its Config uses.
type newProject struct {
	Target   string
	Platform string
	App      deployer.App
	Settings map[string]string
}
