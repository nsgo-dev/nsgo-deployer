package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo-deployer/internal/login"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// session is the main area for a target: its app once it is connected, and until then what the connection waits for.
func (v *view) session(s *session) core.Node {
	return core.Dynamic(func(*core.Scope) core.Node {
		m, sv := v.msgs, s.view.Get()
		again := func(text string) core.Node { return ui.Button{Text: text, OnPress: s.connect, TestID: "connect"} }
		change := func() core.Node {
			if len(s.target.Needs) == 0 {
				return core.View{}
			}
			return ui.Button{Text: m.Connection(), Variant: ui.ButtonSecondary, OnPress: s.ask, TestID: "change-connection"}
		}
		switch sv.phase {
		case connected:
			return core.View{Style: ui.FillRest, Children: []core.Node{v.changed(s), deployview.Panel{Model: sv.model}}}
		case connecting:
			text := m.Connecting(s.target.Platform)
			return v.page(row(10, ui.Spinner{Size: 16, Tint: v.colors.Muted, Label: text}, core.Text{Content: text, Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}}))
		case asking:
			return credentials{v, s, sv}
		case askHelper:
			return v.askHelper(s, sv.helper)
		case askHostKey:
			return hostKeyPage{v, s, sv.hostKey}
		case refused:
			title := m.HelperDenied()
			if sv.hostKey != nil {
				title = m.HostKeyRefused()
			}
			return v.page(v.banner(lucide.TriangleAlert, core.ColorWarning, v.tints.Warn, title, ""), row(8, again(m.TryAgain()), change()))
		case broken:
			title := m.ConnectFailed()
			if errors.As(sv.err, new(storeError)) {
				title = m.StoreFailed()
			}
			return v.page(v.banner(lucide.CircleX, core.ColorDanger, v.tints.Danger, title, printable.Text(sv.err.Error(), "\n\t")), row(8, again(m.TryAgain()), change()))
		}
		return core.View{}
	})
}

// changed offers to read the project file again where it was written while a plan was being applied, as what is on screen goes by the old one.
func (v *view) changed(s *session) core.Node {
	return core.Show{When: s.stale.Get, Then: func(*core.Scope) core.Node {
		return core.View{TestID: "file-changed", Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 12, Padding: core.Symmetric(8, 24)}, StyleFunc: func() core.Style { return core.Style{Background: v.tints.Warn()} }, Children: []core.Node{
			core.Text{Content: v.msgs.FileChanged(), Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}},
			core.View{Style: core.Style{FlexGrow: 1}},
			ui.Button{Text: v.msgs.Reload(), Variant: ui.ButtonSecondary, Size: ui.SizeSmall, Disabled: s.applying, OnPress: func() { v.a.read(s.p, true) }, TestID: "reload-changed"},
		}}
	}}
}

// unreadable is a project whose file gives no targets, with the reason.
func (v *view) unreadable(p *project) core.Node {
	err, title := p.state.Get().err, v.msgs.ProjectBroken()
	if err == nil {
		return v.empty(v.msgs.NoTargets(), ui.Button{Text: v.msgs.OpenInEditor(), OnPress: func() { v.a.edit(p) }})
	}
	actions := []core.Node{ui.Button{Text: v.msgs.OpenInEditor(), OnPress: func() { v.a.edit(p) }, TestID: "edit-broken"}}
	if errors.Is(err, fs.ErrNotExist) {
		title, actions = v.msgs.ProjectMissing(), nil
	}
	actions = append(actions,
		ui.Button{Text: v.msgs.Reload(), Variant: ui.ButtonSecondary, OnPress: func() { v.a.read(p, true) }, TestID: "reload-broken"},
		ui.Button{Text: v.msgs.RemoveProject(), Variant: ui.ButtonSecondary, OnPress: func() { v.a.remove(p) }, TestID: "remove-broken"})
	return v.page(v.banner(lucide.CircleX, core.ColorDanger, v.tints.Danger, title, printable.Text(err.Error(), "\n\t")), row(8, actions...))
}

// page is a column of a readable width at the top of the main area.
func (v *view) page(children ...core.Node) core.Node {
	return core.Scroll{Style: ui.FillRest, Children: []core.Node{
		core.View{Style: core.Style{AlignItems: core.AlignCenter, Padding: core.Edges{Top: 48, Bottom: 32, Left: 24, Right: 24}}, Children: []core.Node{
			core.View{Style: core.Style{Width: core.Pct(100), MaxWidth: core.Pt(520), Gap: 20}, Children: children},
		}},
	}}
}

func (v *view) heading(title, detail string) core.Node {
	children := []core.Node{core.Text{Content: title, Role: core.RoleHeader, TestID: "page-title", Style: ui.TypeHeading.Merge(core.Style{LetterSpacing: -0.4, Color: core.ColorText})}}
	if detail != "" {
		children = append(children, core.Text{Content: detail, Style: ui.TypeBody.Merge(core.Style{Color: core.ColorTextMuted})})
	}
	return core.View{Style: core.Style{Gap: 6}, Children: children}
}

func (v *view) banner(icon func() *core.SVG, tint core.Color, fill func() core.Color, title, detail string) core.Node {
	text := []core.Node{core.Text{Content: title, Style: ui.TypeLabel.Merge(core.Style{Color: core.ColorText})}}
	if detail != "" {
		text = append(text, core.Text{Content: detail, Style: ui.TypeBody.Merge(core.Style{Color: core.ColorText}), Selectable: core.SelectableOn})
	}
	return core.View{TestID: "message", Role: core.RoleStatus, Style: core.Style{Direction: core.Row, Gap: 10, Padding: core.Symmetric(10, 12), CornerRadius: 8}, StyleFunc: func() core.Style { return core.Style{Background: fill()} }, Children: []core.Node{
		core.View{Style: core.Style{Padding: core.Edges{Top: 1}}, Children: []core.Node{core.Icon{SVG: icon(), Style: core.Style{Width: core.Pt(16), Height: core.Pt(16), Color: tint}}}},
		core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Gap: 2}, Children: text},
	}}
}

// exact is a table of technical values, each shown in full.
func (v *view) exact(rows ...[2]string) core.Node {
	var children []core.Node
	for i, r := range rows {
		border := core.Edges{Top: 1}
		if i == 0 {
			border = core.Edges{}
		}
		children = append(children, core.View{Style: core.Style{Direction: core.Row, Gap: 12, Padding: core.Symmetric(10, 12), Borders: border}, StyleFunc: func() core.Style { return core.Style{BorderColor: v.colors.Line()} }, Children: []core.Node{
			core.Text{Content: r[0], Style: ui.TypeBody.Merge(core.Style{Width: core.Pt(92), FlexShrink: core.NoShrink, Color: core.ColorTextMuted})},
			core.Text{Content: r[1], Selectable: core.SelectableOn, Style: ui.TypeCode.Merge(grow).Merge(core.Style{Color: core.ColorText})},
		}})
	}
	return core.View{StyleFunc: func() core.Style {
		return core.Style{Background: v.colors.Inset(), CornerRadius: 8, BorderWidth: 1, BorderColor: v.colors.Border()}
	}, Children: children}
}

// lines shows each value on a line of its own. One with a character that would not show, or that would rearrange the line, is quoted.
func lines(values []string, none string) string {
	if len(values) == 0 {
		return none
	}
	out := make([]string, len(values))
	for i, s := range values {
		if out[i] = s; s == "" || strings.ContainsFunc(s, func(r rune) bool { return !strconv.IsPrint(r) }) {
			out[i] = strconv.Quote(s)
		}
	}
	return strings.Join(out, "\n")
}

// askHelper shows all of the program a kubeconfig wants to run before it may.
func (v *view) askHelper(s *session, q *helperQuestion) core.Node {
	m := v.msgs
	return v.page(v.heading(m.HelperTitle(), m.HelperDetail()),
		v.exact([2]string{m.HelperFor(), lines([]string{q.Destination}, "")}, [2]string{m.Kubeconfig(), lines([]string{q.Kubeconfig}, "")}, [2]string{m.HelperCommand(), lines([]string{q.Command}, "")}, [2]string{m.HelperArgs(), lines(q.Args, m.None())}, [2]string{m.HelperEnv(), lines(q.Env, m.None())}),
		row(8,
			ui.Button{Text: m.HelperAllow(), OnPress: func() { s.allow(q) }, TestID: "allow"},
			ui.Button{Text: m.HelperDeny(), Variant: ui.ButtonSecondary, OnPress: func() { s.show(sessionView{phase: refused, helper: q}) }, TestID: "deny"}))
}

// hostKeyPage shows a server's fingerprint to compare with the real one. A key that changed takes more than a press, as it may be the sign of another server in between.
type hostKeyPage struct {
	v *view
	s *session
	q *hostKeyQuestion
}

// Render implements core.Node.
func (h hostKeyPage) Render(cx *core.Scope) core.Node {
	v, s, q, m := h.v, h.s, h.q, h.v.msgs
	server := printable.Text(q.Server, "")
	refuse := ui.Button{Text: m.HostKeyRefuse(), Variant: ui.ButtonSecondary, OnPress: func() { s.show(sessionView{phase: refused, hostKey: q}) }, TestID: "refuse"}
	fingerprint := v.exact([2]string{m.Host(), server}, [2]string{m.Fingerprint(), printable.Text(q.Fingerprint, "")})
	if !q.Changed {
		return v.page(v.heading(m.HostKeyTitle(), m.HostKeyDetail()), fingerprint,
			row(8, ui.Button{Text: m.HostKeyAccept(), OnPress: func() { s.accept(q) }, TestID: "accept"}, refuse))
	}
	warning := func(detail string) core.Node {
		return v.banner(lucide.TriangleAlert, core.ColorDanger, v.tints.Danger, m.HostKeyChangedTitle(server), detail)
	}
	if q.Pinned {
		return v.page(warning(m.HostKeyPinnedDetail()), fingerprint,
			row(8, ui.Button{Text: m.OpenInEditor(), Variant: ui.ButtonSecondary, OnPress: func() { v.a.edit(s.p) }, TestID: "edit-host-key"}, refuse))
	}
	typed := core.NewSignal(cx, "")
	ask := m.HostKeyType(server)
	return v.page(warning(m.HostKeyChangedDetail()), fingerprint,
		ui.Input{Value: typed.Get, OnChange: typed.Set, Placeholder: ask, Label: ask, NoAutoCorrect: true, AutoCapitalize: core.AutoCapitalizeNone, TestID: "confirm-server"},
		row(8, refuse, ui.Button{Text: m.HostKeyAccept(), Variant: ui.ButtonDanger, Disabled: func() bool { return typed.Get() != server }, OnPress: func() { s.accept(q) }, TestID: "accept"}))
}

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

// signInRow offers the ways to sign in without a token, or shows the one that is used.
type signInRow struct {
	c         credentials
	needs     []need
	account   *core.Signal[string]
	signedIn  func() bool
	withToken func() bool
	useToken  func()
	use       func(account string) // takes a login that is there
}

// Render implements core.Node.
func (r signInRow) Render(cx *core.Scope) core.Node {
	v, s, m := r.c.v, r.c.s, r.c.v.msgs
	muted := ui.TypeBody.Merge(core.Style{Color: core.ColorTextMuted})
	waiting, failed := core.NewSignal(cx, false), core.NewSignal(cx, "")
	cancel := func() {}
	owners, expired := map[string]*core.Signal[string]{}, map[string]*core.Signal[bool]{}
	ctx := cx.Context()
	for _, n := range r.needs {
		if n.Kind != needTool {
			continue
		}
		owner, old := core.NewSignal(cx, ""), core.NewSignal(cx, false)
		owners[n.Account], expired[n.Account] = owner, old
		go func() {
			who, err := v.a.backend.Tool(ctx, n.Account)
			cx.Post(func() {
				owner.Set(printable.Text(who, ""))
				old.Set(errors.Is(err, login.ErrExpired))
			})
		}()
	}
	browser := func(n need) {
		var attempt context.Context
		attempt, cancel = context.WithCancel(ctx)
		waiting.Set(true)
		failed.Set("")
		go func() {
			err := s.login(attempt, n, func(page string) {
				cx.Post(func() {
					cx.OpenURL(page, func(opened bool) {
						if !opened {
							failed.Set(m.BrowserFailed())
							cancel()
							waiting.Set(false)
						}
					})
				})
			})
			cx.Post(func() {
				if attempt.Err() != nil {
					return // cancelled, and another attempt may be waiting now
				}
				cancel()
				waiting.Set(false)
				if err != nil {
					failed.Set(printable.Text(err.Error(), "\n\t"))
					return
				}
				r.use(n.Account)
			})
		}()
	}

	var offers, hints []core.Node
	for _, n := range r.needs {
		if n.Kind == needLogin {
			variant := ui.ButtonPrimary
			if r.c.sv.signIn != "" {
				variant = ui.ButtonSecondary
			}
			offers = append(offers, row(8, ui.Button{Text: m.SignInBrowser(), Variant: variant, OnPress: func() { browser(n) }, TestID: "sign-in-" + n.Account}))
			continue
		}
		offers = append(offers, core.Show{When: func() bool { return owners[n.Account].Get() != "" }, Then: func(*core.Scope) core.Node {
			return row(10, ui.Button{Text: m.SignInTool(n.For), Variant: ui.ButtonSecondary, OnPress: func() { r.use(n.Account) }, TestID: "sign-in-" + n.Account},
				core.Text{ContentFunc: owners[n.Account].Get, MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, Style: muted.Merge(grow)})
		}})
		hints = append(hints, core.Show{When: expired[n.Account].Get, Then: func(*core.Scope) core.Node {
			return core.Text{Content: m.ToolExpired(n.For), Style: muted, TestID: "expired-" + n.Account}
		}})
	}
	hints = append(hints, core.Show{When: func() bool { return !r.withToken() }, Then: func(*core.Scope) core.Node {
		// Its label lines up with the rows above, as nothing shows where the button starts.
		return row(8, ui.Button{Text: m.UseToken(), Variant: ui.ButtonGhost, OnPress: r.useToken, TestID: "use-token", Style: core.Style{Margin: core.Edges{Left: -14}}})
	}})
	return core.Dynamic(func(*core.Scope) core.Node {
		if waiting.Get() {
			return row(10, ui.Spinner{Size: 16, Tint: v.colors.Muted, Label: m.SignInWaiting()}, core.Text{Content: m.SignInWaiting(), Style: muted.Merge(grow)},
				ui.Button{Text: m.Cancel(), Variant: ui.ButtonSecondary, OnPress: func() { cancel(); waiting.Set(false) }, TestID: "cancel-sign-in"})
		}
		if !r.signedIn() {
			children := append(slices.Clone(offers), hints...)
			if why := failed.Get(); why != "" {
				children = slices.Insert(children, 0, v.banner(lucide.CircleX, core.ColorDanger, v.tints.Danger, m.SignInFailed(), why))
			}
			return core.View{Style: core.Style{Gap: 10}, Children: children}
		}
		i := slices.IndexFunc(r.needs, func(n need) bool { return n.Account == r.account.Get() })
		n := r.needs[i]
		text, leave := m.SignedIn, func() { s.forget(n) }
		if n.Kind == needTool {
			text = func() string {
				if who := owners[n.Account].Get(); who != "" {
					return m.ToolLogin(n.For) + " · " + who
				}
				return m.ToolLogin(n.For)
			}
			if !r.c.sv.saved[n.Account] {
				leave = func() { r.account.Set("") } // it was only chosen on this page
			}
		}
		return core.View{Style: core.Style{Gap: 10}, Children: append([]core.Node{v.formRow(m.SignIn(),
			core.Text{ContentFunc: text, MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, TestID: "signed-in", Style: ui.TypeBody.Merge(grow).Merge(core.Style{Color: core.ColorText})},
			ui.IconButton{Icon: lucide.X, Label: m.Clear(), Size: 24, OnPress: leave, TestID: "clear-" + n.Account})}, hints...)}
	})
}

// grow lets a child take the rest of a row.
var grow = core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)}

// formRow is a label beside its control.
func (v *view) formRow(title string, controls ...core.Node) core.Node {
	label := core.Text{Content: title, Style: ui.TypeBody.Merge(core.Style{Width: core.Pt(132), FlexShrink: core.NoShrink, Color: core.ColorTextMuted})}
	return row(12, append([]core.Node{label}, controls...)...)
}

// chosen is what a row whose value comes from a dialog shows in place of a field: the value, or a hint while there is none.
func (v *view) chosen(value func() string, hint, testID string) core.Node {
	return core.Text{ContentFunc: func() string { return cmp.Or(value(), hint) }, MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, TestID: testID, Style: ui.TypeBody.Merge(grow), StyleFunc: func() core.Style {
		if value() == "" {
			return core.Style{Color: v.colors.Faint()}
		}
		return core.Style{Color: v.colors.Text()}
	}}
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
