package main

import (
	"cmp"
	"io"
	"path/filepath"
	"slices"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

// credentials is where the user supplies what the project file cannot hold. What was typed goes with the page.
type credentials struct {
	v  *view
	s  *session
	sv sessionView
}

// Render implements core.Node.
func (c credentials) Render(cx *core.Scope) core.Node {
	v, s, m := c.v, c.s, c.v.msgs
	typed := map[string]*core.Signal[string]{}
	kubeconfig, finding := core.NewSignal(cx, c.sv.path), core.NewSignal(cx, false)
	account, byToken := core.NewSignal(cx, c.sv.signIn), core.NewSignal(cx, false)
	connect := func() {
		values := map[string]string{}
		for account, sig := range typed {
			values[account] = sig.GetUntracked()
		}
		s.save(c.sv.to, values, kubeconfig.GetUntracked(), account.GetUntracked())
	}
	missing := func() bool {
		return finding.Get() || lacks(s.target.Needs, func(n need) bool {
			return c.sv.saved[n.Account] || n.Account == account.Get() || typed[n.Account] != nil && typed[n.Account].Get() != ""
		})
	}

	var platform, tokens, app []core.Node
	var logins []need
	for _, n := range s.target.Needs {
		if n.Kind == needLogin || n.Kind == needTool {
			logins = append(logins, n)
			continue
		}
		if n.Kind == needKubeconfig {
			platform = append(platform, v.kubeconfigRow(s, kubeconfig, finding))
			continue
		}
		sig := core.NewSignal(cx, "")
		typed[n.Account] = sig
		saved := c.sv.saved[n.Account]
		hint := ""
		switch {
		case saved:
			hint = m.Saved()
		case n.Kind == needAppSecret:
			hint = m.Unchanged()
		case n.Kind == needKeyFile && n.Or:
			hint = m.OrPassword()
		case n.Kind == needPassword && n.Or:
			hint = m.OrPrivateKey()
		case n.Kind == needProjectToken && n.Or:
			hint = m.OrAccountToken()
		case n.Kind == needAccountToken && n.Or:
			hint = m.OrProjectToken()
		case n.Optional:
			hint = m.Optional()
		}
		title := n.Account
		switch n.Kind {
		case needToken:
			title = m.Token()
		case needProjectToken:
			title = m.ProjectToken()
		case needAccountToken:
			title = m.AccountToken()
		case needPassword:
			title = m.Password()
		case needRegistry:
			title = m.RegistryPassword(printable.Text(n.For, ""))
		case needPassphrase:
			title = m.Passphrase()
		case needKeyFile:
			title = m.PrivateKey()
		}
		var forget []core.Node
		if saved {
			forget = []core.Node{ui.IconButton{Icon: lucide.X, Label: m.Clear(), Size: 24, OnPress: func() { s.forget(n) }, TestID: "clear-" + n.Account}}
		}
		var field core.Node
		if n.Kind == needKeyFile {
			field = v.keyFileRow(cx, title, hint, n, sig, forget...)
		} else {
			field = v.formRow(title, append([]core.Node{ui.Input{Value: sig.Get, OnChange: sig.Set, Masked: true, Placeholder: hint, Label: title, NoAutoCorrect: true, AutoCapitalize: core.AutoCapitalizeNone, TestID: "need-" + n.Account,
				OnSubmit: func(string) {
					if !core.Untracked(cx, missing) {
						connect()
					}
				}, Style: grow}}, forget...)...)
		}
		if n.Kind == needAppSecret {
			app = append(app, field)
		} else if len(logins) > 0 && n.Kind != needRegistry {
			tokens = append(tokens, field)
		} else {
			platform = append(platform, field)
		}
	}

	// The project file or the kubeconfig chose where the credentials go, so the user sees the place before typing any.
	children := []core.Node{v.heading(m.ConnectTo(s.target.Platform), printable.Text(cmp.Or(c.sv.to, s.target.Destination), ""))}
	if c.sv.moved {
		children = append(children, v.banner(lucide.TriangleAlert, core.ColorWarning, v.tints.Warn, m.DestinationChanged(), ""))
	}
	children = append(children,
		core.Show{When: v.a.noStore.Get, Then: func(*core.Scope) core.Node {
			return v.banner(lucide.TriangleAlert, core.ColorWarning, v.tints.Warn, m.NoSecretStore(), "")
		}})
	ready := func() bool { return true }
	if len(logins) > 0 {
		signedIn := func() bool {
			return slices.ContainsFunc(logins, func(n need) bool { return n.Account == account.Get() })
		}
		withToken := func() bool { return byToken.Get() || account.Get() != "" && !signedIn() }
		ready = func() bool { return account.Get() != "" || byToken.Get() }
		children = append(children, core.View{Style: core.Style{Gap: 10}, Children: []core.Node{
			signInRow{c, logins, account, signedIn, withToken, func() { byToken.Set(true) }, func(use string) {
				account.Set(use)
				if len(app) == 0 {
					connect()
				}
			}},
			core.Show{When: withToken, Then: func(*core.Scope) core.Node { return core.View{Style: core.Style{Gap: 10}, Children: tokens} }},
		}})
	}
	if len(platform) > 0 {
		children = append(children, core.View{Style: core.Style{Gap: 10}, Children: platform})
	}
	if len(app) > 0 {
		children = append(children, core.View{Style: core.Style{Gap: 10}, Children: append([]core.Node{core.Text{Content: m.AppSecrets(), Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}}}, app...)})
	}
	actions := []core.Node{core.Show{When: ready, Then: func(*core.Scope) core.Node {
		return ui.Button{Text: m.Connect(), Disabled: missing, OnPress: connect, TestID: "save-connection"}
	}}}
	if back := c.sv.back; back != nil {
		actions = append(actions, ui.Button{Text: m.Cancel(), Variant: ui.ButtonSecondary, OnPress: func() { s.show(*back) }, TestID: "cancel-connection"})
	}
	return v.page(append(children, row(8, actions...))...)
}

func (v *view) kubeconfigRow(s *session, path *core.Signal[string], finding *core.Signal[bool]) core.Node {
	m := v.msgs
	return v.formRow(m.Kubeconfig(),
		v.chosen(func() string { return printable.Text(path.Get(), "") }, m.KubeconfigDefault(), "kubeconfig"),
		core.Show{When: func() bool { return path.Get() != "" }, Then: func(*core.Scope) core.Node {
			return ui.IconButton{Icon: lucide.X, Label: m.Clear(), Size: 24, OnPress: func() { s.choose("", path, finding) }, TestID: "clear-kubeconfig"}
		}},
		ui.Button{Text: m.Choose(), Variant: ui.ButtonSecondary, TestID: "choose-kubeconfig", OnPress: func() {
			v.a.cx.PickFiles(core.PickFilesOptions{Title: m.Kubeconfig()}, func(files []core.File, err error) {
				if err != nil {
					v.a.notice.Set(printable.Text(err.Error(), "\n\t"))
				} else if len(files) > 0 {
					s.choose(files[0].Path, path, finding)
				}
			})
		}})
}

// maxKeyFile is far more than any private key, so a file picked by mistake is not read whole.
const maxKeyFile = 64 << 10

// keyFileRow takes a private key from a file, whose name is all it shows.
func (v *view) keyFileRow(cx *core.Scope, title, hint string, n need, content *core.Signal[string], forget ...core.Node) core.Node {
	name := core.NewSignal(cx, "")
	return v.formRow(title, append(append([]core.Node{v.chosen(name.Get, hint, "need-"+n.Account)}, forget...),
		ui.Button{Text: v.msgs.Choose(), Variant: ui.ButtonSecondary, TestID: "choose-" + n.Account, OnPress: func() {
			v.a.cx.PickFiles(core.PickFilesOptions{Title: title}, func(files []core.File, err error) {
				if err != nil {
					v.a.notice.Set(printable.Text(err.Error(), "\n\t"))
					return
				}
				if len(files) == 0 {
					return
				}
				file := files[0]
				go func() {
					key, err := readKey(file)
					cx.Post(func() {
						if err != nil {
							v.a.notice.Set(printable.Text(err.Error(), "\n\t"))
							return
						}
						content.Set(key)
						name.Set(printable.Text(filepath.Base(file.Path), ""))
					})
				}()
			})
		}})...)
}

func readKey(file core.File) (string, error) {
	r, err := file.Open()
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, maxKeyFile))
	return string(b), err
}
