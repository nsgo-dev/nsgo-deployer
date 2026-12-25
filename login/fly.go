package login

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"golang.org/x/oauth2"
	"sigs.k8s.io/yaml"

	"github.com/nsgo-dev/nsgo-deployer"
)

// fly-go has no address of its own for the calls of a login.
func init() { fly.SetBaseURL("https://api.fly.io") }

// Fly signs the user in through the browser. open is called with the page to show. Fly calls the program NSGo Deployer there.
//
// Source: RunWebLogin and pkceLogin in flyctl's internal/command/auth/webauth.
func Fly(ctx context.Context, open func(page string)) (deployer.Secret, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	back, err := listen(state)
	if err != nil {
		return deployer.Secret{}, err
	}
	defer back.close()
	session, err := fly.StartCLISessionContext(ctx, "NSGo Deployer", map[string]any{
		"signup": false, "target": "auth", "state": state, "redirect_port": back.port,
		"code_challenge": oauth2.S256ChallengeFromVerifier(verifier), "code_challenge_method": "S256",
	})
	if err != nil {
		return deployer.Secret{}, fmt.Errorf("start the login at Fly: %w", err)
	}
	page, err := url.Parse(session.URL)
	if err != nil || page.Scheme != "https" || !session.PKCE {
		return deployer.Secret{}, errors.New("Fly answered with a login this version does not know")
	}
	// With this Fly sends the browser back here instead of showing a code to copy.
	q := page.Query()
	q.Set("auto_redirect", "1")
	page.RawQuery = q.Encode()
	open(page.String())
	code, err := back.wait(ctx)
	if err != nil {
		return deployer.Secret{}, err
	}
	done, err := fly.RedeemCLISessionToken(ctx, session.ID, code, verifier)
	if err != nil {
		return deployer.Secret{}, fmt.Errorf("finish the login at Fly: %w", err)
	}
	if done.AccessToken == "" {
		return deployer.Secret{}, errors.New("Fly finished the login without a token")
	}
	return deployer.NewSecret(done.AccessToken), nil
}

// FlyTool returns the login of the fly command line tool on this machine. It is false if nobody is signed in there. It asks nobody whether the login still works.
//
// Source: GetConfigDirectory in flyctl's helpers and AccessTokenFileKey in its internal/config.
func FlyTool() (deployer.Secret, bool, error) {
	dir, ok := os.LookupEnv("FLY_CONFIG_DIR")
	if !ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return deployer.Secret{}, false, err
		}
		dir = filepath.Join(home, ".fly")
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.yml"))
	if errors.Is(err, fs.ErrNotExist) {
		return deployer.Secret{}, false, nil
	}
	if err != nil {
		return deployer.Secret{}, false, err
	}
	var saved struct {
		Token string `json:"access_token"`
	}
	if yaml.Unmarshal(data, &saved) != nil { // its message can quote the token
		return deployer.Secret{}, false, errors.New("the configuration of the fly tool cannot be read")
	}
	if strings.TrimSpace(saved.Token) == "" {
		return deployer.Secret{}, false, nil
	}
	return deployer.NewSecret(saved.Token), true, nil
}

// FlyUser says whose login token is, or fails with [ErrExpired]. The fly tool asks for a new login after 30 days by its own count, which says nothing about whether Fly still takes this one.
func FlyUser(ctx context.Context, token deployer.Secret) (string, error) {
	value, _ := token.Reveal()
	user, err := fly.NewClientFromOptions(fly.ClientOptions{Tokens: tokens.Parse(value), Name: "nsgo-deployer", Version: "1"}).GetCurrentUser(ctx)
	if refused, ok := errors.AsType[*fly.ApiError](err); ok && refused.Status == http.StatusUnauthorized {
		return "", ErrExpired
	}
	if err != nil {
		return "", fmt.Errorf("ask Fly whose login it is: %w", err)
	}
	return user.Email, nil
}
