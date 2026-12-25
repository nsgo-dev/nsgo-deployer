package main

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"

	"github.com/nsgo-dev/nsgo-deployer"
)

// app is what the window shows. Its methods belong to the engine's goroutine.
type app struct {
	cx       *core.Scope
	backend  backend
	secrets  *vault
	projects *core.Signal[[]*project]
	selected *core.Signal[string]       // a session's id, or a project's
	noStore  *core.Signal[bool]         // the system does not keep every credential, so some are only in memory
	unsaved  *core.Signal[bool]         // that turned out when one was saved, and the user has not read it yet
	notice   *core.Signal[string]       // what went wrong outside a target, until it is read
	form     *core.Signal[*projectForm] // the new project being described
	quit     *core.Signal[func(bool)]   // answers a quit that waits for the user
	sidebar  *core.Signal[bool]

	kept        kept
	keptStored  *core.Persisted[kept]
	filesStored *core.Persisted[[]string]
	lastStored  *core.Persisted[string]
	// memory holds what must not be written anywhere: the values of the apps' own secrets, by session and name, and every credential the system does not keep.
	memory map[string]deployer.Secret
}

// kept is what the user answered in earlier runs. None of it is secret.
type kept struct {
	Kubeconfigs map[string]string `json:"kubeconfigs,omitempty"` // a path by session.place, one for each target
	Helpers     map[string]bool   `json:"helpers,omitempty"`     // the digests of the allowed programs
	HostKeys    map[string]string `json:"hostKeys,omitempty"`    // the accepted key by server, as user@host:port
	SignIns     map[string]string `json:"signIns,omitempty"`     // the account of the credential to sign in with, by session.place
}

func newApp(cx *core.Scope, b backend, secrets secretStore) *app {
	a := &app{
		cx: cx, backend: b, secrets: &vault{secretStore: secrets, held: map[string]string{}}, memory: map[string]deployer.Secret{},
		keptStored:  core.NewPersisted(cx, "answers", kept{}, core.PersistOptions{}),
		filesStored: core.NewPersisted[[]string](cx, "projects", nil, core.PersistOptions{}),
		lastStored:  core.NewPersisted(cx, "selected", "", core.PersistOptions{}),
		projects:    core.NewSignalFunc[[]*project](cx, nil, nil),
		noStore:     core.NewSignal(cx, false),
		unsaved:     core.NewSignal(cx, false),
		notice:      core.NewSignal(cx, ""),
		form:        core.NewSignal[*projectForm](cx, nil),
		quit:        core.NewSignalFunc[func(bool)](cx, nil, nil),
		sidebar:     core.NewSignal(cx, true),
	}
	a.secrets.refused = func() { cx.Post(a.refused) }
	a.kept = a.keptStored.GetUntracked()
	if a.kept.Helpers = maps.Clone(a.kept.Helpers); a.kept.Helpers == nil {
		a.kept.Helpers = map[string]bool{}
	}
	for _, m := range []*map[string]string{&a.kept.Kubeconfigs, &a.kept.HostKeys, &a.kept.SignIns} {
		if *m = maps.Clone(*m); *m == nil {
			*m = map[string]string{}
		}
	}
	a.selected = core.NewSignal(cx, a.lastStored.GetUntracked())
	var list []*project
	for _, file := range a.filesStored.GetUntracked() {
		list = append(list, a.newProject(file))
	}
	a.projects.Set(list)
	a.reloadChanged()
	// The user edits project files elsewhere, so coming back to the app is when they may have changed.
	cx.Effect(func() {
		if cx.Env().Lifecycle() == core.LifecycleActive {
			cx.Untrack(a.reloadChanged)
		}
	})
	return a
}

// keep saves what the user answered. A save that fails costs the answer only at the next launch.
func (a *app) keep() { _ = a.keptStored.Set(a.kept) }

// refused notes that the store did not take a credential, which is held in memory instead. The user is told, unless it was known before.
func (a *app) refused() {
	if !a.noStore.GetUntracked() {
		a.noStore.Set(true)
		a.unsaved.Set(true)
	}
}

// holding reports whether a credential is only in memory. An app's secret is not one: its key starts with a session's place, which has lines.
func (a *app) holding() bool {
	for key := range a.memory {
		if !strings.Contains(key, "\n") {
			return true
		}
	}
	return a.secrets.holding()
}

// add puts files in the list, reads them and selects the last one.
func (a *app) add(files ...string) {
	list := slices.Clone(a.projects.GetUntracked())
	for _, file := range files {
		if abs, err := filepath.Abs(file); err == nil {
			file = abs
		}
		if !slices.ContainsFunc(list, func(p *project) bool { return p.file == file }) {
			list = append(list, a.newProject(file))
		}
		a.setSelected(file)
	}
	a.setProjects(list)
	a.reloadChanged()
	a.follow()
}

func (a *app) setProjects(list []*project) {
	a.projects.Set(list)
	files := make([]string, len(list))
	for i, p := range list {
		files[i] = p.file
	}
	_ = a.filesStored.Set(files)
}

// remove takes a project off the list; its file stays.
func (a *app) remove(p *project) {
	for _, s := range p.state.GetUntracked().sessions {
		s.close()
	}
	list := slices.DeleteFunc(slices.Clone(a.projects.GetUntracked()), func(q *project) bool { return q == p })
	a.setProjects(list)
	if file, _, _ := strings.Cut(a.selected.GetUntracked(), "\n"); file == p.file {
		a.setSelected("")
	}
}

func (a *app) setSelected(id string) {
	a.selected.Set(id)
	_ = a.lastStored.Set(id)
}

// choose selects a row and connects to its target.
func (a *app) choose(id string) {
	a.setSelected(id)
	a.follow()
}

// follow connects to the selected target. A selected project that turned out readable gives way to its first target.
func (a *app) follow() {
	id := a.selected.GetUntracked()
	for _, p := range a.projects.GetUntracked() {
		st := p.state.GetUntracked()
		if id == p.id() && len(st.sessions) > 0 {
			id = st.sessions[0].id()
			a.setSelected(id)
		}
	}
	a.cx.Untrack(func() {
		if _, s := a.current(); s != nil && s.view.Get().phase == closed {
			s.connect()
		}
	})
}

// current is the selected project and target; the caller follows both.
func (a *app) current() (*project, *session) { return a.find(a.selected.Get()) }

// find is the project and target a row stands for; the caller follows the list. The target is missing where the row is a project's, and both are where it is gone.
func (a *app) find(id string) (*project, *session) {
	for _, p := range a.projects.Get() {
		if p.id() == id {
			return p, nil
		}
		for _, s := range p.state.Get().sessions {
			if s.id() == id {
				return p, s
			}
		}
	}
	return nil, nil
}

// applying reports whether any target is being changed; the caller follows it.
func (a *app) applying(projects ...*project) bool {
	for _, p := range projects {
		if slices.ContainsFunc(p.state.Get().sessions, (*session).applying) {
			return true
		}
	}
	return false
}

// quitTime is how long quitting waits for the plans to stop. After a cancelled push, git asks the server for up to ten seconds whether it arrived.
const quitTime = 15 * time.Second

// stop cancels every plan being made or applied, and returns what closes once each has ended.
func (a *app) stop() (ended []<-chan struct{}) {
	a.cx.Untrack(func() {
		for _, p := range a.projects.Get() {
			for _, s := range p.state.Get().sessions {
				if m := s.model(); m != nil {
					c := m.Stop()
					select {
					case <-c: // nothing to wait for
					default:
						ended = append(ended, c)
					}
				}
			}
		}
	})
	return ended
}

func waitFor(ctx context.Context, ended []<-chan struct{}) {
	for _, c := range ended {
		select {
		case <-c:
		case <-ctx.Done():
			return
		}
	}
}

// quitAfter agrees to a quit once the plans that were stopped have ended, so that no program of theirs goes on and none of their files stay.
func quitAfter(ended []<-chan struct{}, answer func(quit bool)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), quitTime)
		defer cancel()
		waitFor(ctx, ended)
		answer(true)
	}()
}
