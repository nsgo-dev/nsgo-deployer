package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo/core"
)

// secretStore is where credentials are kept: the system's, as core.Secrets reaches it. Its functions may wait for the user to unlock it, so they are called away from the engine's goroutine.
type secretStore interface {
	Get(account string) (value string, ok bool, err error)
	Set(account, value string) error
	Delete(account string) error
}

// vault is the secret store, except that a login stays in memory where the system keeps no secrets. A login changes as it is renewed, away from the engine's goroutine, so it cannot be in app.memory.
type vault struct {
	secretStore
	mu   sync.Mutex
	held map[string]string
}

func (v *vault) Get(account string) (string, bool, error) {
	v.mu.Lock()
	value, ok := v.held[account]
	v.mu.Unlock()
	if ok {
		return value, true, nil
	}
	return v.secretStore.Get(account)
}

func (v *vault) Delete(account string) error {
	v.mu.Lock()
	delete(v.held, account)
	v.mu.Unlock()
	return v.secretStore.Delete(account)
}

// keep saves a login.
func (v *vault) keep(account, value string) error {
	err := v.Set(account, value)
	if !errors.Is(err, core.ErrSecretsUnavailable) {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.held[account] = value
	return nil
}

// app is what the window shows. Its methods belong to the engine's goroutine.
type app struct {
	cx       *core.Scope
	backend  backend
	secrets  *vault
	projects *core.Signal[[]*project]
	selected *core.Signal[string]       // a session's id, or a project's
	noStore  *core.Signal[bool]         // the system keeps no secrets
	notice   *core.Signal[string]       // what went wrong outside a target, until it is read
	form     *core.Signal[*projectForm] // the new project being described
	quit     *core.Signal[func(bool)]   // answers a quit that waits for the user
	sidebar  *core.Signal[bool]

	kept        kept
	keptStored  *core.Persisted[kept]
	filesStored *core.Persisted[[]string]
	lastStored  *core.Persisted[string]
	// memory holds what must not be written anywhere: the values of the apps' own secrets, by session and name, and every credential where the system keeps no secrets.
	memory map[string]deployer.Secret
}

// kept is what the user answered in earlier runs. None of it is secret.
type kept struct {
	Kubeconfigs map[string]string `json:"kubeconfigs,omitempty"` // a path by session.place, one for each target
	Helpers     map[string]bool   `json:"helpers,omitempty"`     // the digests of the allowed programs
	HostKeys    map[string]string `json:"hostKeys,omitempty"`    // the accepted key by server, as user@host:port
	SignIns     map[string]string `json:"signIns,omitempty"`     // the account of the credential to sign in with, by session.place
}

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

// name is the folder's, as every project file has the same one.
func (p *project) name() string { return printable.Text(filepath.Base(filepath.Dir(p.file)), "") }

// id is what selects the project itself, which its row offers when the file cannot be read.
func (p *project) id() string { return p.file }

type phase uint8

const (
	closed     phase = iota
	asking           // the credentials are on screen to be changed
	connecting       // the platform has not answered yet
	askHelper
	askHostKey
	refused // the user said no to a question
	broken
	connected
)

// session is one target and its connection, which lasts while the user looks at other targets, so that a running apply goes on.
type session struct {
	a      *app
	p      *project
	target target
	to     string      // the destination the connection was made for, "" while it is not known
	cx     *core.Scope // ends with the connection
	view   *core.Signal[sessionView]
	stale  *core.Signal[bool] // the project file changed while a plan was being applied
}

// sessionView is what a session shows. Only the fields of its phase are set.
type sessionView struct {
	phase   phase
	to      string          // asking: the destination the answers are for, "" while it is not known
	path    string          // asking: the kubeconfig that destination was found with
	saved   map[string]bool // asking: the credentials there already, by account
	signIn  string          // asking: the one of them to sign in with, see the function signIn
	moved   bool            // asking: the target deploys somewhere else than when the user answered
	back    *sessionView    // what the credentials cover, and cancelling returns to
	err     error           // refused and broken
	helper  *helperQuestion
	hostKey *hostKeyQuestion
	model   *deployview.Model
}

// title is the target's name as it is safe to show.
func (s *session) title() string { return printable.Text(s.target.Name, "") }

func (s *session) id() string { return s.p.file + "\n" + s.target.Name }

// place is what this project's own answers are kept under: a kubeconfig, and the values of the app's secrets. It has the destination in it, so that the target starts without them once it deploys somewhere else, whether the project file or the kubeconfig sends it there.
func (s *session) place(to string) string { return s.id() + "\n" + to }

// kubeconfig is the file the user chose for this target, for whatever destination it had then, or "" for kubectl's own choice.
func (s *session) kubeconfig() string {
	for key, path := range s.a.kept.Kubeconfigs {
		if strings.HasPrefix(key, s.id()+"\n") {
			return path
		}
	}
	return ""
}

// elsewhere lists what the user supplied for this target while it deployed to another place than to: keys of the app's memory and of the kept kubeconfigs.
func (s *session) elsewhere(to string) (memory, kubeconfigs []string) {
	for key := range s.a.memory {
		if strings.HasPrefix(key, s.id()+"\n") && !strings.HasPrefix(key, s.place(to)+"\n") {
			memory = append(memory, key)
		}
	}
	for key := range s.a.kept.Kubeconfigs {
		if strings.HasPrefix(key, s.id()+"\n") && key != s.place(to) {
			kubeconfigs = append(kubeconfigs, key)
		}
	}
	return memory, kubeconfigs
}

func (s *session) show(v sessionView) { s.view.Set(v) }

// applying reports whether a plan is being applied; the caller follows it.
func (s *session) applying() bool {
	v := s.view.Get()
	for v.back != nil {
		v = *v.back
	}
	return v.model != nil && v.model.Applying()
}

func newApp(cx *core.Scope, b backend, secrets secretStore) *app {
	a := &app{
		cx: cx, backend: b, secrets: &vault{secretStore: secrets, held: map[string]string{}}, memory: map[string]deployer.Secret{},
		keptStored:  core.NewPersisted(cx, "answers", kept{}, core.PersistOptions{}),
		filesStored: core.NewPersisted[[]string](cx, "projects", nil, core.PersistOptions{}),
		lastStored:  core.NewPersisted(cx, "selected", "", core.PersistOptions{}),
		projects:    core.NewSignalFunc[[]*project](cx, nil, nil),
		noStore:     core.NewSignal(cx, false),
		notice:      core.NewSignal(cx, ""),
		form:        core.NewSignal[*projectForm](cx, nil),
		quit:        core.NewSignalFunc[func(bool)](cx, nil, nil),
		sidebar:     core.NewSignal(cx, true),
	}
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

func (a *app) newProject(file string) *project {
	p := &project{file: file}
	a.cx.Run(func() { p.state = core.NewSignalFunc(a.cx, projectState{}, nil) })
	return p
}

// keep saves what the user answered. A save that fails costs the answer only at the next launch.
func (a *app) keep() { _ = a.keptStored.Set(a.kept) }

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

// close ends the connection, which cancels everything it started.
func (s *session) close() {
	if s.cx != nil {
		s.cx.Dispose()
		s.cx = nil
	}
	s.to = ""
	s.show(sessionView{})
}

// memoryKey is where a value of n for the destination to is held while the app runs. A credential is shared by the targets that send it to the same place, an app's secret is not.
func (s *session) memoryKey(to string, n need) string {
	if n.Kind == needAppSecret {
		return s.place(to) + "\n" + n.Account
	}
	return n.Account
}

// connect finds out where the target deploys to now and goes on with what the user supplied for that place.
func (s *session) connect() {
	a := s.a
	s.close()
	a.cx.Run(func() { s.cx = a.cx.Child() })
	s.show(sessionView{phase: connecting})
	cx, path := s.cx, s.kubeconfig()
	go func() {
		to, err := a.backend.Resolve(s.p.file, s.target.Name, path)
		cx.Post(func() {
			if err != nil {
				s.show(sessionView{phase: broken, err: err})
				return
			}
			s.to = to
			s.open(path)
		})
	}()
}

// open collects what the target needs, asks for what is missing, and opens it.
func (s *session) open(path string) {
	a, to := s.a, s.to
	var ctx context.Context
	s.cx.Run(func() { ctx = s.cx.Context() })
	memory, kubeconfigs := s.elsewhere(to)
	moved := len(memory)+len(kubeconfigs) > 0
	tools, chosen := s.tools(), a.kept.SignIns[s.place(to)]
	with := connection{Destination: to, Logins: a.secrets, Secrets: map[string]deployer.Secret{}, Kubeconfig: path, Helpers: maps.Clone(a.kept.Helpers), HostKeys: maps.Clone(a.kept.HostKeys)}
	var look []need
	for _, n := range s.target.Needs {
		if v, ok := a.memory[s.memoryKey(to, n)]; ok {
			with.Secrets[n.Account] = v
		} else if n.stored() {
			look = append(look, n)
		}
	}
	cx, store := s.cx, a.secrets
	go func() {
		saved := tools
		for account := range with.Secrets {
			saved[account] = true
		}
		noStore := false
		for _, n := range look {
			value, ok, err := store.Get(n.Account)
			switch {
			case errors.Is(err, core.ErrSecretsUnavailable):
				noStore = true
			case err != nil:
				cx.Post(func() { s.show(sessionView{phase: broken, err: storeError{err}}) })
				return
			}
			if ok {
				with.Secrets[n.Account] = deployer.NewSecret(value)
				saved[n.Account] = true
			}
		}
		cx.Post(func() { a.noStore.Set(noStore) })
		with.SignIn = signIn(s.target.Needs, chosen, saved)
		if moved || lacks(s.target.Needs, func(n need) bool { return saved[n.Account] }) {
			cx.Post(func() {
				s.show(sessionView{phase: asking, to: to, path: path, saved: saved, signIn: with.SignIn, moved: moved})
			})
			return
		}
		t, about, err := a.backend.Open(ctx, s.p.file, s.target.Name, with)
		cx.Post(func() { s.opened(t, about, err) })
	}()
}

// storeError is a failure of the system's secret store rather than of the platform.
type storeError struct{ error }

func (s *session) opened(t deployer.Target, about deployer.App, err error) {
	var helper *helperQuestion
	var hostKey *hostKeyQuestion
	switch {
	case errors.As(err, &helper):
		s.show(sessionView{phase: askHelper, helper: helper})
	case errors.As(err, &hostKey):
		s.show(sessionView{phase: askHostKey, hostKey: hostKey})
	case err != nil:
		s.show(sessionView{phase: broken, err: err})
	default:
		model := deployview.Bind(s.cx, t, about)
		model.Destination = s.to
		s.show(sessionView{phase: connected, model: model})
	}
}

// allow remembers the helper program on screen as allowed and goes on.
func (s *session) allow(q *helperQuestion) {
	s.a.kept.Helpers[q.digest()] = true
	s.a.keep()
	s.connect()
}

// accept remembers the host key on screen and goes on.
func (s *session) accept(q *hostKeyQuestion) {
	s.a.kept.HostKeys[q.Server] = q.Key
	s.a.keep()
	s.connect()
}

// ask shows the credentials to change them. The connection stays until they are saved.
func (s *session) ask() {
	store, memory := s.a.secrets, s.tools()
	for _, n := range s.target.Needs {
		if _, ok := s.a.memory[s.memoryKey(s.to, n)]; ok {
			memory[n.Account] = true
		}
	}
	if s.cx == nil {
		s.a.cx.Run(func() { s.cx = s.a.cx.Child() })
	}
	cx := s.cx
	go func() {
		for _, n := range s.target.Needs {
			if !n.stored() || memory[n.Account] {
				continue
			}
			// A store that does not answer reads as nothing saved; saving then says why.
			if _, ok, err := store.Get(n.Account); err == nil && ok {
				memory[n.Account] = true
			}
		}
		cx.Post(func() {
			// The store can take long to answer, and the user may have gone on: the credentials must not cover a plan being applied, as saving them ends the connection.
			back := s.view.GetUntracked()
			if back.phase == asking || core.Untracked(cx, s.applying) {
				return
			}
			s.show(sessionView{phase: asking, to: s.to, path: s.kubeconfig(), saved: memory, signIn: signIn(s.target.Needs, s.a.kept.SignIns[s.place(s.to)], memory), back: &back})
		})
	}()
}

// tools are the command line tools whose login the user chose for any target. One target is enough, as the login is the same for all of them.
func (s *session) tools() map[string]bool {
	out := map[string]bool{}
	for _, account := range s.a.kept.SignIns {
		if slices.ContainsFunc(s.target.Needs, func(n need) bool { return n.Kind == needTool && n.Account == account }) {
			out[account] = true
		}
	}
	return out
}

// login signs in through the browser and keeps the login. It blocks; open shows a page.
func (s *session) login(ctx context.Context, n need, open func(page string)) error {
	before, _, _ := s.a.secrets.Get(n.Account) // without it the login is only a new one
	value, err := s.a.backend.Login(ctx, n.Account, before, open)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return err
	}
	return s.a.secrets.keep(n.Account, value)
}

// forget deletes a saved credential.
func (s *session) forget(n need) {
	v := s.view.GetUntracked()
	delete(s.a.memory, s.memoryKey(v.to, n))
	v.saved = maps.Clone(v.saved)
	delete(v.saved, n.Account)
	if n.Kind == needTool {
		maps.DeleteFunc(s.a.kept.SignIns, func(_, account string) bool { return account == n.Account })
		s.a.keep()
	}
	v.signIn = signIn(s.target.Needs, s.a.kept.SignIns[s.place(v.to)], v.saved)
	s.show(v)
	if !n.stored() {
		return
	}
	cx, store := s.cx, s.a.secrets
	go func() {
		if err := store.Delete(n.Account); err != nil && !errors.Is(err, core.ErrSecretsUnavailable) {
			cx.Post(func() { s.show(sessionView{phase: broken, err: storeError{err}}) })
		}
	}()
}

// choose takes path as the kubeconfig on the credentials' page. Where it leads to the same place as before, only shown changes; anywhere else the page starts again, as what was typed was meant for the other place. finding is true until that is known.
func (s *session) choose(path string, shown *core.Signal[string], finding *core.Signal[bool]) {
	a, cx := s.a, s.cx
	finding.Set(true)
	go func() {
		to, err := a.backend.Resolve(s.p.file, s.target.Name, path)
		cx.Post(func() {
			finding.Set(false)
			v := s.view.GetUntracked()
			switch {
			case v.phase != asking:
			case err != nil:
				a.notice.Set(printable.Text(err.Error(), "\n\t"))
			case to == v.to:
				shown.Set(path)
			default:
				v.to, v.path, v.moved, v.saved = to, path, false, maps.Clone(v.saved)
				for _, n := range s.target.Needs {
					if n.Kind == needAppSecret {
						_, v.saved[n.Account] = a.memory[s.memoryKey(to, n)]
					}
				}
				s.show(v)
			}
		})
	}()
}

// save keeps what the user typed for the destination on screen, by account, and connects with it, signing in with what was typed or else with the account signIn. Fields left empty keep what was there for that destination; what belonged to another one goes.
func (s *session) save(to string, typed map[string]string, kubeconfig, signIn string) {
	a := s.a
	if core.Untracked(a.cx, s.applying) {
		return
	}
	memory, kubeconfigs := s.elsewhere(to)
	for _, key := range memory {
		delete(a.memory, key)
	}
	for _, key := range kubeconfigs {
		delete(a.kept.Kubeconfigs, key)
	}
	if kubeconfig == "" {
		delete(a.kept.Kubeconfigs, s.place(to))
	} else {
		a.kept.Kubeconfigs[s.place(to)] = kubeconfig
	}
	for _, n := range slices.Backward(s.target.Needs) {
		if typed[n.Account] != "" && (n.Kind == needToken || n.Kind == needProjectToken || n.Kind == needAccountToken) {
			signIn = n.Account // the first counts, which is the narrowest
		}
	}
	maps.DeleteFunc(a.kept.SignIns, func(key, _ string) bool { return strings.HasPrefix(key, s.id()+"\n") })
	if signIn != "" {
		a.kept.SignIns[s.place(to)] = signIn
	}
	a.keep()
	cx, store := s.cx, a.secrets
	s.show(sessionView{phase: connecting, back: s.view.GetUntracked().back})
	values := map[need]string{}
	for _, n := range s.target.Needs {
		if v := typed[n.Account]; v == "" {
			continue
		} else if n.Kind == needAppSecret {
			a.memory[s.memoryKey(to, n)] = deployer.NewSecret(v)
		} else {
			values[n] = v
		}
	}
	go func() {
		for n, v := range values {
			switch err := store.Set(n.Account, v); {
			case err == nil:
				// One held since the store was away would win over the one just saved.
				a.cx.Post(func() { delete(a.memory, s.memoryKey(to, n)) })
			case errors.Is(err, core.ErrSecretsUnavailable):
				a.cx.Post(func() { a.memory[s.memoryKey(to, n)] = deployer.NewSecret(v) })
			default:
				cx.Post(func() { s.show(sessionView{phase: broken, err: storeError{err}}) })
				return
			}
		}
		cx.Post(s.connect)
	}()
}
