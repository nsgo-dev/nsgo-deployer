package railway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

// tail follows an app's logs in the background.
type tail struct {
	lines  chan string
	err    chan error // the error that ended the sequence, or nil
	cancel context.CancelFunc
}

func follow(t *testing.T, target *Target, opts deployer.LogOptions) *tail {
	ctx, cancel := context.WithCancel(testContext(t))
	out := &tail{lines: make(chan string, 1000), err: make(chan error, 1), cancel: cancel}
	opts.Follow = true
	go func() {
		var last error
		for line, err := range target.Logs(ctx, "web", opts) {
			if last = err; err == nil {
				out.lines <- line.Text
			}
		}
		out.err <- last
	}()
	return out
}

func (l *tail) want(t *testing.T, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case got := <-l.lines:
			if got != w {
				t.Fatalf("got line %q, want %q", got, w)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("line %q never came", w)
		}
	}
}

func (l *tail) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-l.err:
		if len(l.lines) > 0 {
			t.Errorf("unexpected line %q", <-l.lines)
		}
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the sequence did not end")
		return nil
	}
}

func deployed(t *testing.T, set ...func(*fake)) (f *fake, target *Target, id string) {
	f = newFake(t)
	for _, s := range set {
		s(f)
	}
	target = f.target()
	deploy(t, target, webApp())
	return f, target, f.newest().id
}

func TestLogs(t *testing.T) {
	t.Parallel()
	f, target, id := deployed(t)
	read := func(opts deployer.LogOptions) (lines []deployer.LogLine) {
		t.Helper()
		for line, err := range target.Logs(testContext(t), "web", opts) {
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		return lines
	}
	for _, text := range []string{"one\n", "two", "live key-1-MARKER"} {
		f.print(id, text)
	}
	all := read(deployer.LogOptions{})
	if len(all) != 3 || all[0].Text != "one" || all[0].Instance != id+"-0" || all[2].Text != "live [secret]" {
		t.Errorf("lines are %+v", all)
	}
	if some := read(deployer.LogOptions{Since: all[1].Time}); len(some) != 2 || some[0].Text != "two" {
		t.Errorf("lines since the second are %+v", some)
	}
	for range target.Logs(testContext(t), "api", deployer.LogOptions{Follow: true}) {
		t.Error("an app that does not exist has logs")
	}
}

// A start or pre-deploy command that somebody set in the dashboard is often an everyday word, which the app's own output has too.
func TestLogsWithCommandOfOthers(t *testing.T) {
	t.Parallel()
	f, target, id := deployed(t)
	unlock := f.lock()
	_, svc := f.find("web")
	merge(svc, map[string]any{"deploy": map[string]any{"startCommand": "serve", "preDeployCommand": []any{"requests"}}})
	unlock()
	const text = "serve: 2 requests served"
	f.print(id, text)
	var lines []string
	for line, err := range target.Logs(testContext(t), "web", deployer.LogOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line.Text)
	}
	if len(lines) != 1 || lines[0] != text {
		t.Errorf("logged %q", lines)
	}
}

func TestFollowLogs(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*fake){
		"the stream repeats old lines": func(*fake) {},
		"the stream starts empty":      func(f *fake) { f.pushNothing = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, target, id := deployed(t, set)
			f.print(id, "old")
			l := follow(t, target, deployer.LogOptions{})
			l.want(t, "old")
			eventually(t, "a subscription", func() bool { return f.count("WatchLogs") == 1 })
			f.print(id, "new")
			l.want(t, "new")

			// What is printed while the connection is down is not lost, and nothing comes twice.
			for i := range 3 {
				f.printWhileDown(id, fmt.Sprint("during ", i))
				l.want(t, fmt.Sprint("during ", i))
			}
			eventually(t, "a new stream", func() bool { return f.streams() == 1 })

			l.cancel()
			if err := l.ended(t); !errors.Is(err, context.Canceled) {
				t.Errorf("ended with %v", err)
			}
			eventually(t, "the stream closes", func() bool { return f.streams() == 0 })
		})
	}
}

// TestLineBeforeSubscription is about a line that is too late for the query and too early for the stream.
func TestLineBeforeSubscription(t *testing.T) {
	t.Parallel()
	f, target, id := deployed(t, func(f *fake) { f.pushNothing = true })
	f.print(id, "old")
	unlock := f.lock()
	f.before["Logs"] = func(*fakeEnv) {
		f.before["Logs"] = func(*fakeEnv) {
			d := f.deployment(id)
			d.logs = append(d.logs, logEntry{Timestamp: f.tick(), Message: "between"}) // not streamed
		}
	}
	unlock()
	l := follow(t, target, deployer.LogOptions{})
	l.want(t, "old", "between")
	l.cancel()
	wantError(t, l.ended(t), context.Canceled)
}

func TestFollowMovesToNextDeployment(t *testing.T) {
	t.Parallel()
	f, target, id := deployed(t)
	l := follow(t, target, deployer.LogOptions{})
	f.print(id, "first")
	l.want(t, "first")

	app := webApp()
	app.Secrets["API_KEY"] = secret("key-2-MARKER")
	deploy(t, target, app)
	next := f.newest().id
	f.print(next, "second key-2-MARKER")
	l.want(t, "second [secret]") // a secret that did not exist when following began

	unlock := f.lock()
	f.setStatus(f.newest(), "REMOVED")
	unlock()
	if err := l.ended(t); err != nil {
		t.Errorf("ended with %v", err)
	}
}

// TestFollowNoticesAMissedEnd is about a deployment that goes away while the connection is down, and a server that says nothing on the next one.
func TestFollowNoticesAMissedEnd(t *testing.T) {
	t.Parallel()
	f, target, id := deployed(t, func(f *fake) { f.pushNothing = true })
	l := follow(t, target, deployer.LogOptions{})
	f.print(id, "last")
	l.want(t, "last")
	unlock := f.lock()
	for c := range f.conns {
		clear(c.subs)
	}
	f.setStatus(f.newest(), "REMOVED")
	unlock()
	f.dropStreams()
	if err := l.ended(t); err != nil {
		t.Errorf("ended with %v", err)
	}
}

func TestStopReadingLogs(t *testing.T) {
	t.Parallel()
	f, target, id := deployed(t)
	f.print(id, "one")
	f.print(id, "two")
	for line, err := range target.Logs(testContext(t), "web", deployer.LogOptions{Follow: true}) {
		if err != nil || line.Text != "one" {
			t.Errorf("got %+v, %v", line, err)
		}
		break
	}
	eventually(t, "the stream closes", func() bool { return f.streams() == 0 })
}

func TestLogsGiveUp(t *testing.T) {
	t.Parallel()
	f, target, _ := deployed(t)
	unlock := f.lock()
	f.noStreams = true
	unlock()
	if err := follow(t, target, deployer.LogOptions{}).ended(t); err == nil {
		t.Error("no error although every connection failed")
	}
	unlock = f.lock()
	f.noStreams, f.refuse["WatchLogs"] = false, "Not Authorized"
	before := len(f.requests)
	unlock()
	wantError(t, follow(t, target, deployer.LogOptions{}).ended(t), nil, "Not Authorized")
	unlock = f.lock()
	defer unlock()
	if n := len(f.requests) - before; n > 10 {
		t.Errorf("a refusal was tried again: %d requests", n)
	}
}

func TestSeenLines(t *testing.T) {
	t.Parallel()
	s := newSeen()
	at := time.Now()
	line := func(i int) logEntry { return logEntry{Timestamp: at, Message: fmt.Sprint(i)} }
	for i := range 3 * maxLogLines {
		if !s.add(line(i)) {
			t.Fatalf("line %d counts as seen", i)
		}
	}
	if s.add(line(3*maxLogLines-1)) || len(s.has) != 2*maxLogLines || len(s.order) != 2*maxLogLines {
		t.Errorf("remembers %d lines", len(s.has))
	}
}

// chain returns the text of err and of every error that unwrapping leads to, which is what an error reporter sends.
func chain(err error) string {
	if err == nil {
		return ""
	}
	text := fmt.Sprintf("%v %+v %#v\n", err, err, err)
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		text += chain(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, next := range e.Unwrap() {
			text += chain(next)
		}
	}
	return text
}

// TestPrintingATarget logs a target the ways a program may do it. The target knows credentials.
func TestPrintingATarget(t *testing.T) {
	t.Parallel()
	target, err := New(Config{Token: secret("token-MARKER"), Project: "p1", Environment: "production"})
	if err != nil {
		t.Fatal(err)
	}
	target.api = target.api.withSecrets([]string{"key-1-MARKER"})
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Info("deploying", "target", target)
	fmt.Fprintf(&out, "%v|%+v|%#v|%s|%x", target, target, target, target, target)
	if got, want := out.String(), "Railway project p1, environment production"; strings.Contains(got, "MARKER") || strings.Count(got, want) != 6 {
		t.Errorf("got  %s\nwant %s 6 times and nothing else", got, want)
	}
}

// TestNoSecretEscapes puts MARKER into every secret there is, makes Railway repeat all of them wherever it can, and searches everything the package says.
func TestNoSecretEscapes(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.echo = true
	f.refs = map[string]string{"${{db.URL}}": "postgres://u:db-MARKER@db"}
	target := f.target(func(c *Config) {
		c.Public, c.RegistryServer, c.RegistryUser, c.RegistryPass = true, "ghcr.io", "acme", secret("pass-MARKER")
	})
	var said []string
	say := func(what string, v any) { said = append(said, fmt.Sprintf("%s: %+v %#v %s", what, v, v, asJSON(v))) }
	sayError := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: no error", what)
			return
		}
		// Every error behind it too: unwrapping must not bring a value back.
		said = append(said, what+": "+chain(err))
	}
	try := func(what string, app deployer.App, fails bool) {
		t.Helper()
		p, err := target.Plan(testContext(t), app)
		if err == nil {
			say(what, p.Changes)
			say(what, p.Warnings)
			err = p.Apply(testContext(t), func(e deployer.Event) { say(what, e) })
		}
		if fails {
			sayError(what, err)
		} else if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	app := webApp()
	app.Env["DB"] = "${{db.URL}}"
	app.Secrets["PEM"] = secret("-----BEGIN KEY-----\nline-one-MARKER\nline-two-MARKER\n")
	for _, op := range []string{"Environments", "Snapshot", "PreviewChangeSet", "ApplyChangeSet"} {
		f.refuse[op] = "Problem with"
		try("refused "+op, app, true)
		delete(f.refuse, op)
	}
	f.applyLimit = 1
	try("first", app, true)
	try("again", app, false)
	unlock := f.lock()
	_, svc := f.find("web")
	svc["variables"].(map[string]any)["THEIRS"] = map[string]any{"value": "theirs-MARKER"}
	unlock()
	app.Env["MODE"] = "test"
	app.Secrets["API_KEY"], app.Secrets["PEM"] = secret("key-2-MARKER"), deployer.Secret{}
	f.applyLimit = 1
	try("partly", app, true)
	f.script = []string{"DEPLOYING", "CRASHED"}
	try("crashing", app, true)

	s, err := target.Status(testContext(t), "web")
	if err != nil || len(s.Problems) == 0 {
		t.Errorf("status is %+v, %v", s, err)
	}
	say("status", s)
	releases, err := target.Releases(testContext(t), "web")
	if err != nil || len(releases) == 0 {
		t.Errorf("releases are %v, %v", releases, err)
	}
	say("releases", releases)
	unlock = f.lock()
	last := f.envs[prod].deployments[len(f.envs[prod].deployments)-1]
	unlock()
	f.print(last.id, "line-one-MARKER")
	n := 0
	for _, follow := range []bool{false, true} {
		for line, err := range target.Logs(testContext(t), "web", deployer.LogOptions{Follow: follow}) {
			if err != nil {
				t.Fatal(err)
			}
			say("log", line)
			n++
		}
	}
	if n < 4 {
		t.Errorf("only %d log lines were searched", n)
	}
	f.refuse["Deployment"] = "Problem with"
	_, err = target.PlanRollback(testContext(t), "web", releases[len(releases)-1].ID)
	sayError("rollback", err)
	delete(f.refuse, "Deployment")
	rollback, err := target.PlanRollback(testContext(t), "web", releases[len(releases)-1].ID)
	if err != nil {
		t.Fatal(err)
	}
	say("rollback", rollback.Changes)
	say("rollback", rollback.Warnings)
	destroy, err := target.PlanDestroy(testContext(t), "web")
	if err != nil {
		t.Fatal(err)
	}
	say("destroy", destroy.Changes)
	say("destroy", destroy.Warnings)
	f.refuse["DeleteService"] = "Problem with"
	sayError("destroy", destroy.Apply(testContext(t), func(e deployer.Event) { say("destroy", e) }))

	for _, text := range said {
		if strings.Contains(text, "MARKER") {
			t.Errorf("a secret escapes in %s", text)
		}
	}
	if all := strings.Join(said, "\n"); !strings.Contains(all, "[secret]") || !strings.Contains(all, "volume quota reached") || !strings.Contains(all, "panic: no database") {
		t.Error("the search did not see what it should have")
	}
}

// A decoder's message can quote the value it did not expect.
func TestUnexpectedAnswer(t *testing.T) {
	t.Parallel()
	c := newClient(Config{}, "token")
	var answer gqlResponse
	if err := json.Unmarshal([]byte(`{"data":{"environment":{"config":{"services":{"s":{"variables":{"PIN":{"value":987654321}}}}}}}}`), &answer); err != nil {
		t.Fatal(err)
	}
	err := answer.decode(c.red, new(snapshot))
	wantError(t, err, nil, "unexpected form")
	if strings.Contains(err.Error(), "987654321") {
		t.Errorf("the value is in %q", err)
	}
	wantError(t, gqlResponse{}.decode(c.red, new(snapshot)), nil, "without data")
}

// A redirect would take the token to another host.
func TestRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()
	asked := 0
	target, err := New(Config{Token: secret("token"), ProjectToken: true, Project: "p", Environment: "e", Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		asked++
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"https://example.com/"}}, Body: http.NoBody, Request: r}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	_, err = target.Status(testContext(t), "web")
	wantError(t, err, nil, "HTTP 307")
	if asked != 1 {
		t.Errorf("%d requests", asked)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

func TestConcurrentUse(t *testing.T) {
	t.Parallel()
	_, target, _ := deployed(t)
	results := make(chan error)
	for range 8 {
		go func() {
			_, err := target.Status(testContext(t), "web")
			results <- err
		}()
	}
	for range 8 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}
