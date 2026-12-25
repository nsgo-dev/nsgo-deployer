package main

import (
	"errors"
	"io/fs"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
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
			return core.View{Style: ui.FillRest, Children: []core.Node{v.changed(s), v.unsaved(), deployview.Panel{Model: sv.model}}}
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
		return v.strip("file-changed", v.msgs.FileChanged(), ui.Button{Text: v.msgs.Reload(), Disabled: s.applying, OnPress: func() { v.a.read(s.p, true) }, TestID: "reload-changed"})
	}}
}

// unsaved says that a credential was not saved, where the page it was typed on has closed already. It goes by itself once the store has taken every one.
func (v *view) unsaved() core.Node {
	return core.Show{When: func() bool { return v.a.unsaved.Get() && v.a.noStore.Get() }, Then: func(*core.Scope) core.Node {
		return v.strip("unsaved", v.msgs.NoSecretStore(), ui.Button{Text: v.msgs.Ok(), OnPress: func() { v.a.unsaved.Set(false) }, TestID: "unsaved-ok"})
	}}
}

// strip is a line across the top of a connected target.
func (v *view) strip(testID, text string, button ui.Button) core.Node {
	button.Variant, button.Size = ui.ButtonSecondary, ui.SizeSmall
	return core.View{TestID: testID, Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 12, Padding: core.Symmetric(8, 24)}, StyleFunc: func() core.Style { return core.Style{Background: v.tints.Warn()} }, Children: []core.Node{
		core.Text{Content: text, Style: grow.Merge(core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText})},
		button,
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
