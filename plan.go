package deployer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Plan is a set of changes nobody has made yet. It holds secret values, so it lives in memory only, and it can be applied once.
type Plan struct {
	Changes  []Change // empty: nothing to change
	Warnings []string
	// NotRunning says that nothing is left to change and yet the release does not run: it was changed before, where another program picks it up. Only a target that knows this sets it.
	NotRunning bool

	run  func(ctx context.Context, emit func(Event)) error
	used atomic.Bool
}

// NewPlan is for Target implementations. run makes the changes in order, emits an Event with Done set after each one, and then waits until the app is healthy, or returns an error that wraps [ErrPending] when the change waits for something else first. If it takes a change back because the deploy failed, it emits an Event with Undone set. An error that is context.Canceled is taken to mean only that ctx was cancelled, and its text may not be shown; one with something to say must not be it.
func NewPlan(changes []Change, warnings []string, run func(ctx context.Context, emit func(Event)) error) *Plan {
	return &Plan{Changes: changes, Warnings: warnings, run: run}
}

// Empty reports whether there is nothing to change.
func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

// Apply makes the changes and waits for the release to be healthy. With an empty plan it only waits. emit may be nil; it is never called concurrently.
//
// Cancelling ctx stops Apply where it is and undoes nothing. On Kubernetes and Railway a rollout that the platform has already started goes on by itself. On Fly.io and on a Docker server each step is made from here, so the rest is not made: the other Machines keep the old release, and the traffic is not switched to the new containers. With Argo CD a commit that was pushed stays, and Argo CD deploys it by itself. In every case, plan and apply again to complete the deploy and to wait for it. That plan may have changes.
//
// If anything fails, the error is an [*ApplyError] listing the changes that were made and not undone. One that is [ErrPending] is no failure: the changes are made and wait for something else before they run.
func (p *Plan) Apply(ctx context.Context, emit func(Event)) error {
	if !p.used.CompareAndSwap(false, true) {
		return ErrPlanUsed
	}
	var (
		mu   sync.Mutex
		done = make([]bool, len(p.Changes))
	)
	err := p.run(ctx, func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		if (e.Done || e.Undone) && e.Change >= 0 && e.Change < len(done) {
			done[e.Change] = !e.Undone
		}
		if e.Time.IsZero() {
			e.Time = time.Now()
		}
		if emit != nil {
			emit(e)
		}
	})
	if err == nil {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	failed := &ApplyError{Err: err}
	for i, ok := range done {
		if ok {
			failed.Done = append(failed.Done, p.Changes[i])
		}
	}
	return failed
}

// Action is what a Change does.
type Action string

const (
	Create Action = "create"
	Update Action = "update"
	Delete Action = "delete"
)

// Change is one resource a plan touches.
type Change struct {
	Action   Action
	Resource string // native name, such as "Deployment/web"
	Fields   []FieldChange
	Native   json.RawMessage // the object sent to the platform, with secrets masked
}

// FieldChange is one field that differs. Values that may be secret are masked. An empty Old or New means that the field is not there; one that holds an empty string reads "", with the quotes.
type FieldChange struct {
	Path, Old, New string
	Drift          bool // the live value was changed outside this library
}

// Event is progress during Apply.
type Event struct {
	Time    time.Time
	Change  int // index into Plan.Changes, or -1 for what belongs to no change, such as pulling the image or waiting for health
	Done    bool
	Undone  bool // the change was done and has been taken back, because the deploy failed
	Message string
}

// ApplyError wraps the cause of a failed Apply and lists the changes that were made and not undone.
type ApplyError struct {
	Done []Change
	Err  error
}

func (e *ApplyError) Error() string {
	if len(e.Done) == 0 {
		return e.Err.Error()
	}
	names := make([]string, len(e.Done))
	for i, c := range e.Done {
		names[i] = string(c.Action) + " " + c.Resource
	}
	return fmt.Sprintf("%v (already done: %s)", e.Err, strings.Join(names, ", "))
}

func (e *ApplyError) Unwrap() error { return e.Err }
