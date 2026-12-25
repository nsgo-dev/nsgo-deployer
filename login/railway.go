package login

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/noconsole"
)

// Where Railway answers; tests change them.
//
// Source: docs.railway.com/integrations/oauth/login-and-tokens and creating-an-app#dynamic-client-registration.
var (
	railwayOAuth = "https://backboard.railway.com/oauth"
	railwayAPI   = "https://backboard.railway.com/graphql/v2"
)

// railwayScopes ask for no more than deploying takes. On Railway's page the user picks the projects this is for.
var railwayScopes = []string{"openid", "offline_access", "project:member"}

// early is how long before its end a token is renewed, so that it lasts for the request it is used in.
const early = 2 * time.Minute

// railwayLogin is a login as it is kept. It is a secret as a whole.
type railwayLogin struct {
	Client  string    `json:"client"` // Railway's ID for this installation, which registers itself
	Access  string    `json:"access"`
	Refresh string    `json:"refresh"`
	Expiry  time.Time `json:"expiry"`
}

func (l railwayLogin) config(redirect string) *oauth2.Config {
	return &oauth2.Config{ClientID: l.Client, RedirectURL: redirect, Scopes: railwayScopes,
		Endpoint: oauth2.Endpoint{AuthURL: railwayOAuth + "/auth", TokenURL: railwayOAuth + "/token", AuthStyle: oauth2.AuthStyleInParams}}
}

func (l railwayLogin) with(t *oauth2.Token) railwayLogin {
	l.Access, l.Expiry = t.AccessToken, t.Expiry
	if t.RefreshToken != "" {
		l.Refresh = t.RefreshToken
	}
	return l
}

func (l railwayLogin) String() string {
	b, _ := json.Marshal(l) // strings and a time always marshal
	return string(b)
}

// Railway signs the user in through the browser and returns the login to keep, for [RailwayTokens]. open is called with the page to show. Railway calls the program NSGo Deployer there. before is the login kept until now, or "".
func Railway(ctx context.Context, before string, open func(page string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	back, err := listen(state)
	if err != nil {
		return "", err
	}
	defer back.close()
	var l railwayLogin
	_ = json.Unmarshal([]byte(before), &l) // one that cannot be read is replaced
	if l.Client == "" {
		if l.Client, err = registerRailway(ctx); err != nil {
			return "", fmt.Errorf("register with Railway: %w", err)
		}
	}
	conf := l.config("http://127.0.0.1:" + strconv.Itoa(back.port) + callbackPath)
	// Without prompt=consent Railway gives no refresh token and does not ask for the projects again.
	open(conf.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("prompt", "consent")))
	code, err := back.wait(ctx)
	if err != nil {
		return "", err
	}
	t, err := conf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return "", fmt.Errorf("finish the login at Railway: %w", tokenError(err))
	}
	return l.with(t).String(), nil
}

// registerRailway makes this installation known to Railway, as every client of its OAuth has to be. For a native app the port of the address is free to choose at each login.
func registerRailway(ctx context.Context) (string, error) {
	var out struct {
		ID string `json:"client_id"`
	}
	err := post(ctx, railwayOAuth+"/register", "", map[string]any{
		"client_name": "NSGo Deployer", "application_type": "native", "redirect_uris": []string{"http://127.0.0.1" + callbackPath},
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}, &out)
	if err == nil && out.ID == "" {
		err = errors.New("an answer without a client ID")
	}
	return out.ID, err
}

// tokenError leaves out the answer's body, which oauth2 puts into its messages whole.
func tokenError(err error) error {
	refused, ok := errors.AsType[*oauth2.RetrieveError](err)
	if !ok {
		return err
	}
	if refused.ErrorCode == "invalid_grant" {
		return ErrExpired
	}
	return fmt.Errorf("HTTP %d %s", refused.Response.StatusCode, refused.ErrorCode)
}

// renewing is held while a login is renewed. Railway replaces the refresh token then and takes the old one no more, so two targets with the same login must not do it at once.
var renewing sync.Mutex

// RailwayTokens returns a function that gives the access token of a kept login, which lasts an hour, and renews it in time. load and save reach the place where the login is kept.
func RailwayTokens(load func() (string, error), save func(string) error) func(context.Context) (deployer.Secret, error) {
	var mu sync.Mutex
	var l railwayLogin
	fresh := func() bool { return l.Access != "" && time.Until(l.Expiry) > early }
	return func(ctx context.Context) (deployer.Secret, error) {
		mu.Lock()
		defer mu.Unlock()
		if fresh() {
			return deployer.NewSecret(l.Access), nil
		}
		renewing.Lock()
		defer renewing.Unlock()
		// Another target may have renewed it already.
		kept, err := load()
		if err != nil {
			return deployer.Secret{}, err
		}
		l = railwayLogin{}
		if json.Unmarshal([]byte(kept), &l) != nil {
			return deployer.Secret{}, errors.New("the kept Railway login cannot be read; sign in again")
		}
		if fresh() {
			return deployer.NewSecret(l.Access), nil
		}
		// Cancelling the request that needs the token must not lose the new refresh token on its way here.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		t, err := l.config("").TokenSource(ctx, &oauth2.Token{RefreshToken: l.Refresh}).Token()
		if err != nil {
			return deployer.Secret{}, fmt.Errorf("renew the Railway login: %w", tokenError(err))
		}
		l = l.with(t)
		if err := save(l.String()); err != nil {
			return deployer.Secret{}, fmt.Errorf("keep the renewed Railway login: %w", err)
		}
		return deployer.NewSecret(l.Access), nil
	}
}

// railwayTool is what the railway command line tool keeps.
//
// Source: RailwayUser in its src/config.rs.
type railwayTool struct {
	User struct {
		Token   string `json:"token"` // from versions before OAuth
		Access  string `json:"accessToken"`
		Expires int64  `json:"tokenExpiresAt"`
	} `json:"user"`
}

func readRailwayTool() (t railwayTool, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return t, err
	}
	data, err := os.ReadFile(filepath.Join(home, ".railway", "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err == nil && json.Unmarshal(data, &t) != nil {
		err = errors.New("the configuration of the railway tool cannot be read")
	}
	return t, err
}

// RailwayTool returns a function that gives the token of the railway command line tool on this machine. It is false if nobody is signed in there. When the token has run out the tool itself renews it: a refresh token works once, so using the tool's would sign the user out there.
func RailwayTool() (tokens func(context.Context) (deployer.Secret, error), ok bool, err error) {
	t, err := readRailwayTool()
	if err != nil || t.User.Token == "" && t.User.Access == "" {
		return nil, false, err
	}
	var mu sync.Mutex
	return func(ctx context.Context) (deployer.Secret, error) {
		mu.Lock()
		defer mu.Unlock()
		token := func() string {
			switch {
			case t.User.Access == "":
				return t.User.Token
			case time.Until(time.Unix(t.User.Expires, 0)) > early/2:
				return t.User.Access
			}
			return ""
		}
		if v := token(); v != "" {
			return deployer.NewSecret(v), nil
		}
		if t, err = readRailwayTool(); err != nil {
			return deployer.Secret{}, err
		}
		if v := token(); v != "" {
			return deployer.NewSecret(v), nil
		}
		path, err := program("railway")
		if err != nil {
			return deployer.Secret{}, fmt.Errorf("the login of the railway tool has to be renewed: %w", err)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, path, "whoami")
		noconsole.Set(cmd)
		_ = cmd.Run() // what it left in its file says whether it worked
		if t, err = readRailwayTool(); err != nil {
			return deployer.Secret{}, err
		}
		if v := token(); v != "" {
			return deployer.NewSecret(v), nil
		}
		return deployer.Secret{}, fmt.Errorf("railway tool: %w", ErrExpired)
	}, true, nil
}

// RailwayUser says whose login token is, or fails with [ErrExpired].
func RailwayUser(ctx context.Context, token deployer.Secret) (string, error) {
	value, _ := token.Reveal()
	var out struct {
		Data struct {
			Me *struct{ Email string }
		}
		Errors []struct{ Message string }
	}
	if err := post(ctx, railwayAPI, value, map[string]any{"query": "query { me { email } }"}, &out); err != nil {
		return "", fmt.Errorf("ask Railway whose login it is: %w", err)
	}
	if out.Data.Me == nil {
		// Railway answers a token it does not know with "Not Authorized" and HTTP 200.
		return "", ErrExpired
	}
	return out.Data.Me.Email, nil
}

func post(ctx context.Context, url, token string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "nsgo-deployer")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrExpired
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out) != nil {
		return errors.New("an answer in an unexpected form")
	}
	return nil
}
