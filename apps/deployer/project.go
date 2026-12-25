package main

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"

	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

// project is a file in the list.
type project struct {
	file    string
	state   *core.Signal[projectState]
	stamp   string // when the file last read was written
	reading bool
}

type projectState struct {
	read     bool
	err      error
	sessions []*session
}

// name is what p is called in the list: its folder, as every project file has the same name, with as much of the path before it as other projects make necessary. The caller follows the list.
func (a *app) name(p *project) string {
	folders := func(p *project) []string { return strings.Split(filepath.ToSlash(filepath.Dir(p.file)), "/") }
	last := func(path []string, n int) string { return strings.Join(path[max(0, len(path)-n):], "/") }
	path, n := folders(p), 1
	for _, q := range a.projects.Get() {
		other := folders(q)
		for !slices.Equal(other, path) && last(other, n) == last(path, n) {
			n++
		}
	}
	return printable.Text(cmp.Or(last(path, n), "/"), "")
}

// id is what selects the project itself, which its row offers when the file cannot be read.
func (p *project) id() string { return p.file }

func (a *app) newProject(file string) *project {
	p := &project{file: file}
	a.cx.Run(func() { p.state = core.NewSignalFunc(a.cx, projectState{}, nil) })
	return p
}

// stamp tells one version of a file from the next, "missing" for one that cannot be looked at.
func stamp(file string) string {
	info, err := os.Stat(file)
	if err != nil {
		return "missing"
	}
	return info.ModTime().Format(time.RFC3339Nano)
}

// reloadChanged reads the project files that were written since they were last read.
func (a *app) reloadChanged() {
	for _, p := range a.projects.GetUntracked() {
		a.read(p, false)
	}
}

// read reads p's file, unless it is as it was and always is false, and connects anew where a connection was open, as its settings may have changed.
func (a *app) read(p *project, always bool) {
	if p.reading {
		return
	}
	p.reading = true
	was := p.stamp
	go func() {
		now := stamp(p.file)
		if now == was && !always {
			a.cx.Post(func() { p.reading = false })
			return
		}
		targets, err := a.backend.Load(p.file)
		a.cx.Post(func() {
			p.reading, p.stamp = false, now
			a.loaded(p, targets, err)
		})
	}()
}

func (a *app) loaded(p *project, targets []target, err error) {
	old := p.state.GetUntracked().sessions
	var sessions []*session
	busy := map[string]*session{}
	for _, s := range old {
		if core.Untracked(a.cx, s.applying) {
			s.stale.Set(true)
			busy[s.target.Name] = s
			continue
		}
		s.close()
	}
	for _, t := range targets {
		if s := busy[t.Name]; s != nil {
			sessions = append(sessions, s)
			delete(busy, t.Name)
			continue
		}
		s := &session{a: a, p: p, target: t}
		a.cx.Run(func() {
			s.view = core.NewSignalFunc(a.cx, sessionView{}, nil)
			s.stale = core.NewSignal(a.cx, false)
		})
		sessions = append(sessions, s)
	}
	// One that left the file while it is being changed stays until that is over.
	for _, s := range old {
		if busy[s.target.Name] == s {
			sessions = append(sessions, s)
		}
	}
	p.state.Set(projectState{read: true, err: err, sessions: sessions})
	// A selected target that left the file gives way to its project.
	if id := a.selected.GetUntracked(); strings.HasPrefix(id, p.file+"\n") && !slices.ContainsFunc(sessions, func(s *session) bool { return s.id() == id }) {
		a.setSelected(p.id())
	}
	a.follow()
}
