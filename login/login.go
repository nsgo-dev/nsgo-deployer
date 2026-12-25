// Package login signs a person in to a platform: through the browser, as the platform's own command line tool does, or with the login that tool already has on this machine.
package login

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"time"
)

// Timeout is how long a person has to approve a login in the browser. Fly keeps one for the same time.
const Timeout = 15 * time.Minute

// ErrExpired means that a login exists but the platform does not take it any more.
var ErrExpired = errors.New("the login has expired")

// callback receives the browser on this machine when the platform sends it back, as RFC 8252 describes for native apps.
type callback struct {
	port  int
	codes chan answer
	http  *http.Server
}

type answer struct {
	code string
	err  error
}

const callbackPath = "/callback"

// listen starts to wait for a browser that brings state, which keeps other pages from finishing the login with a code of theirs.
func listen(state string) (*callback, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("wait for the browser: %w", err)
	}
	c := &callback{port: l.Addr().(*net.TCPAddr).Port, codes: make(chan answer, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		// Fly's page may bring the code with a request in the background instead of going here. The answer holds nothing secret.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		q := r.URL.Query()
		got := answer{code: q.Get("code")}
		if reason := q.Get("error"); reason != "" {
			got.err = refusal(reason, q.Get("error_description"))
		}
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 || got.code == "" && got.err == nil {
			http.Error(w, "This is not the login the app is waiting for.", http.StatusBadRequest)
			return
		}
		select {
		case c.codes <- got:
		default: // the first one counts
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "Done. You can close this tab and go back to the app.")
	})
	c.http = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go c.http.Serve(l) //nolint:errcheck // it ends with close
	return c, nil
}

func refusal(reason, detail string) error {
	if reason == "access_denied" {
		return errors.New("the login was refused in the browser")
	}
	if detail != "" {
		reason += ": " + detail
	}
	return fmt.Errorf("the platform refused the login: %s", reason)
}

func (c *callback) wait(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", errors.New("nobody approved the login in the browser in time")
		}
		return "", ctx.Err()
	case a := <-c.codes:
		return a.code, a.err
	}
}

// close lets the page that is being answered arrive first.
func (c *callback) close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if c.http.Shutdown(ctx) != nil {
		c.http.Close()
	}
}

// folders are where command line tools are installed that often only a shell has in its PATH. The first ones are not looked in on Windows, where any user could make them.
func folders() []string {
	var out []string
	if runtime.GOOS != "windows" {
		out = []string{"/opt/homebrew/bin", "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin", "/opt/homebrew/share/google-cloud-sdk/bin", "/usr/local/share/google-cloud-sdk/bin"}
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".local", "bin"), filepath.Join(home, "google-cloud-sdk", "bin"), filepath.Join(home, ".krew", "bin"))
	}
	return out
}

// ExtendPath adds the folders command line tools are installed in to the end of the process's PATH. An app that was not started from a shell has only the system's folders there, and a kubeconfig's sign-in program, and what that one starts, are looked up in it.
func ExtendPath() error {
	path := os.Getenv("PATH")
	have := filepath.SplitList(path)
	for _, dir := range folders() {
		if slices.Contains(have, dir) {
			continue
		}
		if path != "" {
			path += string(filepath.ListSeparator)
		}
		path += dir
	}
	return os.Setenv("PATH", path)
}

// program finds a command line tool, also in the folder of its own that its installer may have made.
func program(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err == nil {
		return path, nil
	}
	dirs := folders()
	if home, homeErr := os.UserHomeDir(); homeErr == nil {
		dirs = append(dirs, filepath.Join(home, "."+name, "bin"))
	}
	for _, dir := range dirs {
		if path, lookErr := exec.LookPath(filepath.Join(dir, name)); lookErr == nil {
			return path, nil
		}
	}
	return "", err
}
