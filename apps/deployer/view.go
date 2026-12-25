package main

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-deployer/apps/deployer/locales"
	"github.com/nsgo-dev/nsgo-deployer/deployview"
)

// view is what the window's parts share.
type view struct {
	a      *app
	msgs   locales.Messages
	colors ui.Colors
	tints  ui.Tints
}

// window is the list of projects beside the selected target.
func (a *app) window(cx *core.Scope) core.Node {
	cx.OnKeyWith(sidebarKey, core.KeyOptions{YieldsToMenu: true}, a.toggleSidebar)
	cx.OnKeyWith(openKey, core.KeyOptions{YieldsToMenu: true}, a.pick)
	cx.OnKeyWith(newKey, core.KeyOptions{YieldsToMenu: true}, a.describe)
	return core.Dynamic(func(cx *core.Scope) core.Node {
		// Everything is built again when the language changes, and only then.
		msgs := locales.For(cx)
		var node core.Node
		cx.Untrack(func() {
			v := &view{a, msgs, ui.ColorsOf(cx), ui.TintsOf(cx)}
			node = core.View{Style: ui.FillRest, Children: []core.Node{v.shell(), v.newProject(), v.quit(), v.notice()}}
		})
		return node
	})
}

func (v *view) shell() core.Node {
	a, m := v.a, v.msgs
	return ui.SidebarShell{TestID: "shell", Variant: ui.SidebarShellInset, DefaultWidth: 248,
		Open: a.sidebar.Get, OnOpenChange: a.sidebar.Set, ToggleLabel: m.ToggleSidebar(), ResizeLabel: m.ResizeSidebar(),
		Sidebar: []core.Node{
			ui.Sidebar{TestID: "projects", SectionsFunc: v.sections, Selected: a.selected.Get, OnSelect: a.choose},
		},
		// The empty main area offers the same two while there is no project.
		SidebarFooter: []core.Node{core.Show{When: func() bool { return len(a.projects.Get()) > 0 }, Then: func(*core.Scope) core.Node {
			return core.View{Style: core.Style{Direction: core.Row, Gap: 4}, Children: []core.Node{
				ui.Button{Text: m.New(), Icon: lucide.Plus, Variant: ui.ButtonGhost, OnPress: a.describe, TestID: "new-project"},
				ui.Button{Text: m.Open(), Icon: lucide.FolderOpen, Variant: ui.ButtonGhost, OnPress: a.pick, TestID: "open-project"},
			}}
		}}},
		Header: []core.Node{core.Dynamic(func(*core.Scope) core.Node {
			p, s := a.current()
			if s == nil {
				return core.View{}
			}
			return core.View{TestID: "place", Style: core.Style{Direction: core.Row, Gap: 6, Margin: core.Edges{Left: 12}}, Children: []core.Node{
				core.Text{Content: a.name(p), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}}, core.Text{Content: "/", Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: ui.ColorFaint}}, core.Text{Content: s.title(), Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}}}}
		})},
		Actions: []core.Node{core.Dynamic(func(*core.Scope) core.Node {
			_, s := a.current()
			if s == nil || len(s.target.Needs) == 0 || s.view.Get().phase != connected {
				return core.View{}
			}
			return ui.IconButton{Icon: lucide.KeyRound, Label: m.Connection(), OnPress: s.ask, TestID: "connection",
				Disabled: s.applying}
		})},
		Content: []core.Node{core.Dynamic(func(*core.Scope) core.Node {
			p, s := a.current()
			switch {
			case s != nil:
				return v.session(s)
			case p != nil && p.state.Get().read:
				return v.unreadable(p)
			case len(a.projects.Get()) == 0:
				return v.empty(m.NoProjects(),
					ui.Button{Text: m.OpenProject(), OnPress: a.pick, TestID: "empty-open"},
					ui.Button{Text: m.NewProject(), Variant: ui.ButtonSecondary, OnPress: a.describe, TestID: "empty-new"})
			case p != nil:
				return core.View{}
			}
			return v.empty(m.NoTarget())
		})},
	}
}

// sections are the projects with their targets; what they read keeps them up to date.
func (v *view) sections() []ui.SidebarSection {
	var out []ui.SidebarSection
	for _, p := range v.a.projects.Get() {
		st, name := p.state.Get(), v.a.name(p)
		section := ui.SidebarSection{Title: name, Actions: core.Func(func(cx *core.Scope) core.Node { return v.projectMenu(cx, p, name) }), TestID: "project-" + name}
		if st.err != nil {
			section.Items = append(section.Items, ui.SidebarItem{ID: p.id(), Text: v.msgs.Unreadable(), Icon: lucide.TriangleAlert, IconTint: v.colors.Danger, TestID: "unreadable-" + name})
		} else if st.read && len(st.sessions) == 0 {
			section.Note = core.Text{Content: v.msgs.NoTargets(), Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
		}
		for _, s := range st.sessions {
			section.Items = append(section.Items, ui.SidebarItem{ID: s.id(), Text: s.title(), Leading: v.mark(s.id()), TestID: "target-" + s.target.Name, Trailing: v.platform(s.id())})
		}
		out = append(out, section)
	}
	return out
}

// mark is the state of a target in the list: its app's where it is connected, else whether it waits for the user. It goes by id, as the list keeps a row while the session behind it is replaced.
func (v *view) mark(id string) core.Node {
	return core.View{Style: core.Style{Width: core.Pt(16), AlignItems: core.AlignCenter}, Children: []core.Node{core.Dynamic(func(*core.Scope) core.Node {
		_, s := v.a.find(id)
		if s == nil {
			return core.View{}
		}
		sv := s.view.Get()
		if sv.model != nil {
			return deployview.Dot{Model: sv.model}
		}
		tint := v.colors.Faint
		switch sv.phase {
		case asking, askHelper, askHostKey, refused:
			tint = v.colors.Warn
		case broken:
			tint = v.colors.Danger
		}
		return core.View{Style: core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: ui.RadiusFull, BorderWidth: 1.5}, StyleFunc: func() core.Style { return core.Style{BorderColor: tint()} }}
	})}}
}

// platform is where a target runs, in the list. It goes by id for the same reason as mark.
func (v *view) platform(id string) core.Node {
	return core.Dynamic(func(*core.Scope) core.Node {
		_, s := v.a.find(id)
		if s == nil {
			return core.View{}
		}
		return core.Text{Content: s.target.Platform, Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
	})
}

func (v *view) projectMenu(cx *core.Scope, p *project, name string) core.Node {
	open := core.NewSignal(cx, false)
	a, m := v.a, v.msgs
	return ui.Menu{Open: open.Get, OnOpenChange: func(on bool, _ base.Reason) { open.Set(on) }, Label: m.ProjectActions(name), TestID: "menu-" + name, Align: core.AlignEnd,
		Trigger: ui.Button{Icon: lucide.Ellipsis, Variant: ui.ButtonGhost, Size: ui.SizeSmall},
		Children: []core.Node{
			ui.MenuItem{Text: m.OpenInEditor(), Icon: lucide.SquarePen, OnSelect: func() { a.edit(p) }, TestID: "edit"},
			ui.MenuItem{Text: m.ShowInFolder(), Icon: lucide.Folder, OnSelect: func() { a.reveal(p) }, TestID: "reveal"},
			ui.MenuItem{Text: m.Reload(), Icon: lucide.RefreshCw, OnSelect: func() { a.read(p, true) }, TestID: "reload"},
			ui.MenuSeparator{},
			ui.MenuItem{Text: m.RemoveProject(), Icon: lucide.X, OnSelect: func() { a.remove(p) }, Disabled: func() bool { return a.applying(p) }, TestID: "remove"},
		}}
}

// empty fills the main area when there is nothing to show in it.
func (v *view) empty(title string, actions ...core.Node) core.Node {
	return core.View{Style: ui.FillRest.Merge(core.Style{AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter, Gap: 16, Padding: core.All(24)}), Children: []core.Node{
		core.Text{Content: title, Style: core.Style{FontSize: 15, FontWeight: ui.Medium, Color: core.ColorTextMuted}},
		row(8, actions...),
	}}
}

func (v *view) quit() core.Node {
	answer := func(quit bool) {
		if done := v.a.quit.GetUntracked(); done != nil {
			v.a.quit.Set(nil)
			if quit {
				quitAfter(v.a.stop(), done)
			} else {
				done(false)
			}
		}
	}
	return ui.AlertDialog{Open: func() bool { return v.a.quit.Get() != nil }, OnOpenChange: func(open bool, _ base.Reason) {
		if !open {
			answer(false)
		}
	}, Title: v.msgs.QuitTitle(), Description: v.msgs.QuitDetail(), TestID: "quit-dialog", Actions: []ui.AlertAction{
		{Text: v.msgs.Quit(), Variant: ui.ButtonDanger, OnPress: func() { answer(true) }, TestID: "quit"},
		{Text: v.msgs.KeepRunning(), Role: core.AlertCancel, Default: true, OnPress: func() { answer(false) }, TestID: "keep-running"},
	}}
}

func (v *view) notice() core.Node {
	read := func() { v.a.notice.Set("") }
	return ui.AlertDialog{Open: func() bool { return v.a.notice.Get() != "" }, OnOpenChange: func(open bool, _ base.Reason) {
		if !open {
			read()
		}
	}, Title: v.msgs.PickFailed(), DescriptionFunc: v.a.notice.Get, TestID: "notice", Actions: []ui.AlertAction{{Text: v.msgs.Ok(), Default: true, Role: core.AlertCancel, OnPress: read, TestID: "notice-ok"}}}
}

func row(gap core.Points, children ...core.Node) core.Node {
	return core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: gap}, Children: children}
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
