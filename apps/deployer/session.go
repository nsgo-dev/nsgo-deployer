package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/core"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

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

// model is what is connected, also while the credentials cover it, or nil; the caller follows it.
func (s *session) model() *deployview.Model {
	v := s.view.Get()
	for v.back != nil {
		v = *v.back
	}
	return v.model
}

// applying reports whether a plan is being applied; the caller follows it.
func (s *session) applying() bool {
	m := s.model()
	return m != nil && m.Applying()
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
	holding := a.holding() // the store has refused a credential already, so that it does not answer keeps nobody from the ones in memory
	go func() {
		saved := tools
		for account := range with.Secrets {
			saved[account] = true
		}
		noStore := false
		for _, n := range look {
			value, ok, err := store.Get(n.Account)
			switch {
			case errors.Is(err, core.ErrSecretsUnavailable), err != nil && holding:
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
		cx.Post(func() { a.noStore.Set(noStore || a.holding()) })
		with.SignIn = signIn(s.target.Needs, chosen, saved)
		if moved || lacks(s.target.Needs, func(n need) bool { return saved[n.Account] }) {
			cx.Post(func() {
				s.show(sessionView{phase: asking, to: to, path: path, saved: saved, signIn: with.SignIn, moved: moved})
			})
			return
		}
		t, about, err := a.backend.Open(ctx, s.p.file, s.target.Name, with)
		cx.Post(func() { s.opened(t, about, with, err) })
	}()
}

func (s *session) opened(t deployer.Target, about deployer.App, with connection, err error) {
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
		with.Adopt = about.Name
		model.TakeOver = func(ctx context.Context) (deployer.Target, error) {
			t, _, err := s.a.backend.Open(ctx, s.p.file, s.target.Name, with)
			return t, err
		}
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
			// A store that does not answer reads as nothing saved.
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
			err := store.Set(n.Account, v)
			a.cx.Post(func() {
				if err == nil {
					// One held since the store was away would win over the one just saved.
					delete(a.memory, s.memoryKey(to, n))
					return
				}
				// Whatever the reason, such as a key too long for the store, what the user supplied is good until the app quits.
				a.memory[s.memoryKey(to, n)] = deployer.NewSecret(v)
				a.refused()
			})
		}
		cx.Post(s.connect)
	}()
}
