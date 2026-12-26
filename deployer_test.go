package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretNeverPrints(t *testing.T) {
	const marker = "hunter2-marker"
	app := App{Name: "web", Image: "nginx", Secrets: map[string]Secret{"KEY": NewSecret(marker)}}
	var log strings.Builder
	slog.New(slog.NewTextHandler(&log, nil)).Info("deploy", "secret", app.Secrets["KEY"], "app", app)
	js, err := json.Marshal(map[string]any{"app": app, "secret": app.Secrets["KEY"]})
	if err != nil {
		t.Fatal(err)
	}
	out := log.String() + string(js)
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		out += fmt.Sprintf(verb, app) + fmt.Sprintf(verb, app.Secrets["KEY"])
	}
	if strings.Contains(out, marker) || strings.Contains(out, fmt.Sprintf("%x", marker)) {
		t.Fatalf("secret leaked: %s", out)
	}
	if v, ok := app.Secrets["KEY"].Reveal(); !ok || v != marker {
		t.Fatalf("Reveal = %q, %v", v, ok)
	}
	if _, ok := (Secret{}).Reveal(); ok {
		t.Fatal("the zero secret has a value")
	}
}

func TestValidate(t *testing.T) {
	ok := App{Name: "web", Image: "nginx", Port: 80, HealthPath: "/", Secrets: map[string]Secret{"KEEP": {}}}
	for _, command := range [][]string{nil, {}, {"serve", "", "a b\n"}} {
		ok.Command, ok.ReleaseCommand = command, command
		if err := ok.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for want, edit := range map[string]func(*App){
		"app name":     func(a *App) { a.Name = "Web_1" },
		"40 lowercase": func(a *App) { a.Name = strings.Repeat("a", 41) },
		"image":        func(a *App) { a.Image = "" },
		"out of range": func(a *App) { a.Port = 70000 },
		"needs a port": func(a *App) { a.Port = 0 },
		"start with /": func(a *App) { a.HealthPath = "up" },
		"negative":     func(a *App) { a.Replicas = new(-1) },
		"the command starts with an empty argument":         func(a *App) { a.Command = []string{"", "serve"} },
		"argument 2 of the command":                         func(a *App) { a.Command = []string{"serve", "a\x00b"} },
		"the release command starts with an empty argument": func(a *App) { a.ReleaseCommand = []string{"", "migrate"} },
		"argument 2 of the release command":                 func(a *App) { a.ReleaseCommand = []string{"migrate", "a\x00b"} },
		"env name":                                          func(a *App) { a.Env = map[string]string{"A-B": ""} },
		"both an env":                                       func(a *App) { a.Env = map[string]string{"KEEP": "x"} },
		"secret X is em":                                    func(a *App) { a.Secrets = map[string]Secret{"X": NewSecret("")} },
	} {
		a := ok
		edit(&a)
		if err := a.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

func TestRuntimeEnv(t *testing.T) {
	env := map[string]string{"A": "1"}
	if got := (App{Env: env, Port: 80}).RuntimeEnv(); got["PORT"] != "80" || got["A"] != "1" {
		t.Errorf("got %v", got)
	}
	if len(env) != 1 {
		t.Error("RuntimeEnv changed the caller's map")
	}
	if got := (App{Env: map[string]string{"PORT": "9"}, Port: 80}).RuntimeEnv(); got["PORT"] != "9" {
		t.Errorf("an explicit PORT was replaced: %v", got)
	}
	if got := (App{Secrets: map[string]Secret{"PORT": {}}, Port: 80}).RuntimeEnv(); len(got) != 0 {
		t.Errorf("a secret PORT was shadowed: %v", got)
	}
}

// TestApplyReportsWhatIsLeft takes one of two finished changes back, as a target does that cleans up after a failed release.
func TestApplyReportsWhatIsLeft(t *testing.T) {
	p := NewPlan([]Change{{Action: Create, Resource: "A/x"}, {Action: Create, Resource: "B/x"}}, nil,
		func(_ context.Context, emit func(Event)) error {
			emit(Event{Change: 0, Done: true})
			emit(Event{Change: 1, Done: true})
			emit(Event{Change: 1, Undone: true})
			return ErrUnhealthy
		})
	err := p.Apply(t.Context(), nil)
	var failed *ApplyError
	if !errors.As(err, &failed) || len(failed.Done) != 1 || failed.Done[0].Resource != "A/x" || strings.Contains(err.Error(), "B/x") {
		t.Errorf("got %v", err)
	}
}

func TestApplyReportsWhatWasDone(t *testing.T) {
	p := NewPlan([]Change{{Action: Create, Resource: "A/x"}, {Action: Update, Resource: "B/x"}}, nil,
		func(_ context.Context, emit func(Event)) error {
			emit(Event{Change: 0, Done: true})
			emit(Event{Change: 1})
			return ErrStale
		})
	var events int
	err := p.Apply(t.Context(), func(e Event) {
		if e.Time.IsZero() {
			t.Error("event without a time")
		}
		events++
	})
	var failed *ApplyError
	if !errors.As(err, &failed) || !errors.Is(err, ErrStale) || len(failed.Done) != 1 || failed.Done[0].Resource != "A/x" {
		t.Fatalf("got %v", err)
	}
	if events != 2 || !strings.Contains(err.Error(), "create A/x") {
		t.Errorf("%d events, error %q", events, err)
	}
	if err := p.Apply(t.Context(), nil); !errors.Is(err, ErrPlanUsed) {
		t.Errorf("second Apply = %v", err)
	}
}
