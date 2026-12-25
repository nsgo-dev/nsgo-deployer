//go:build !windows

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets a test run the command as a program of its own, which is what gets a signal.
func TestMain(m *testing.M) {
	if os.Getenv("NSD_TEST_MAIN") != "" {
		main()
	}
	os.Exit(m.Run())
}

// TestTerminalCloses: without the signal in main, the program ends at once and leaves its files and git behind.
func TestTerminalCloses(t *testing.T) {
	// The test itself may run under nohup, which a program it starts would inherit.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, nohup := range []bool{false, true} {
		asked, answer := make(chan struct{}, 10), make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked <- struct{}{}
			select {
			case <-answer:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
			case <-r.Context().Done():
			}
		}))
		dir := t.TempDir()
		for name, text := range map[string]string{
			"nsgo-deployer.yaml": "app: {name: web, image: a}\ntargets: {prod: {k8s: {context: test}}}\n",
			"kubeconfig":         "apiVersion: v1\nkind: Config\nclusters: [{name: test, cluster: {server: \"" + server.URL + "\"}}]\nusers: [{name: test, user: {}}]\ncontexts: [{name: test, context: {cluster: test, user: test, namespace: test}}]\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		args := []string{self, "status", "prod", "-f", filepath.Join(dir, "nsgo-deployer.yaml")}
		if nohup {
			args = append([]string{"sh", "-c", `trap "" HUP; exec "$0" "$@"`}, args...)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Env = append(os.Environ(), "NSD_TEST_MAIN=1", "HOME="+dir, "KUBECONFIG="+filepath.Join(dir, "kubeconfig"))
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		select {
		case <-asked:
		case err := <-ended:
			t.Fatalf("it ended before it asked: %v\n%s", err, out.String())
		}
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		if nohup {
			select {
			case err := <-ended:
				t.Fatalf("under nohup it ended: %v\n%s", err, out.String())
			case <-time.After(300 * time.Millisecond):
			}
			close(answer)
		}
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("it did not end")
		}
		want, says := 1, "hangup signal received"
		if nohup {
			want, says = 0, "web: absent"
		}
		if code := cmd.ProcessState.ExitCode(); code != want || !strings.Contains(out.String(), says) {
			t.Errorf("nohup %v: %v\n%s", nohup, cmd.ProcessState, out.String())
		}
		server.Close()
	}
}
