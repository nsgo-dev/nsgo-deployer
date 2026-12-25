package main

import (
	"github.com/nsgo-dev/nsgo-deployer/cmd/nsgo-deployer/locales"
	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/desktop"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// The shortcuts: Command on a Mac, Control elsewhere.
const (
	openKey    = "mod+o"
	newKey     = "mod+n"
	reloadKey  = "mod+r"
	sidebarKey = "mod+b"
)

// menu is the application menu: a Mac's menu bar, and the window's on Windows and Linux. It follows the language and what is selected.
func (a *app) menu() []desktop.MenuItem {
	m := locales.For(a.cx)
	p, _ := a.current()
	return []desktop.MenuItem{
		{Label: "NSGo Deployer", Items: []desktop.MenuItem{
			{Role: desktop.MenuAbout}, {Separator: true},
			{Role: desktop.MenuHide}, {Role: desktop.MenuHideOthers}, {Role: desktop.MenuShowAll}, {Separator: true},
			{Role: desktop.MenuQuit},
		}},
		{Label: m.MenuFile(), Items: []desktop.MenuItem{
			{Label: m.NewProject(), Shortcut: newKey, OnSelect: a.describe},
			{Label: m.OpenProject(), Shortcut: openKey, OnSelect: a.pick},
			{Separator: true},
			{Label: m.Reload(), Shortcut: reloadKey, Disabled: p == nil, OnSelect: func() { a.read(p, true) }},
			{Label: m.OpenInEditor(), Disabled: p == nil, OnSelect: func() { a.edit(p) }},
			{Label: m.ShowInFolder(), Disabled: p == nil, OnSelect: func() { a.reveal(p) }},
			{Separator: true},
			{Role: desktop.MenuClose},
		}},
		{Label: m.MenuEdit(), Items: []desktop.MenuItem{
			{Role: desktop.MenuUndo}, {Role: desktop.MenuRedo}, {Separator: true},
			{Role: desktop.MenuCut}, {Role: desktop.MenuCopy}, {Role: desktop.MenuPaste}, {Role: desktop.MenuSelectAll},
		}},
		{Label: m.MenuView(), Items: []desktop.MenuItem{
			{Label: m.ShowSidebar(), Shortcut: sidebarKey, Checkable: true, Checked: a.sidebar.Get(), OnSelect: a.toggleSidebar},
		}},
		{Label: m.MenuWindow(), Items: []desktop.MenuItem{
			{Role: desktop.MenuMinimize}, {Role: desktop.MenuZoom}, {Role: desktop.MenuToggleFullScreen},
		}},
	}
}

func (a *app) toggleSidebar() { a.sidebar.Set(!a.sidebar.GetUntracked()) }

// pick lets the user choose project files.
func (a *app) pick() {
	m := locales.For(a.cx)
	a.cx.PickFiles(core.PickFilesOptions{Multiple: true, Types: []string{".yaml", ".yml"}, TypesName: m.YamlFiles(), Title: m.PickProject()}, func(files []core.File, err error) {
		if err != nil {
			a.notice.Set(err.Error())
			return
		}
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
		}
		if len(paths) > 0 {
			a.add(paths...)
		}
	})
}

// edit opens the project file in the user's editor. Where no program opens such files, showing it lets the user pick one.
func (a *app) edit(p *project) {
	a.cx.OpenFile(core.SharedFile{Path: p.file}, func(opened bool, err error) {
		switch {
		case err != nil:
			a.notice.Set(err.Error())
		case !opened:
			a.reveal(p)
		}
	})
}

func (a *app) reveal(p *project) {
	desktop.RevealFile(a.cx, p.file, func(err error) {
		if err != nil {
			a.notice.Set(err.Error())
		}
	})
}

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
				core.Text{Content: p.name(), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}}, core.Text{Content: "/", Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: ui.ColorFaint}}, core.Text{Content: s.title(), Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}}}}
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
		st := p.state.Get()
		section := ui.SidebarSection{Title: p.name(), Actions: core.Func(func(cx *core.Scope) core.Node { return v.projectMenu(cx, p) }), TestID: "project-" + p.name()}
		if st.err != nil {
			section.Items = append(section.Items, ui.SidebarItem{ID: p.id(), Text: v.msgs.Unreadable(), Icon: lucide.TriangleAlert, IconTint: v.colors.Danger, TestID: "unreadable-" + p.name()})
		} else if st.read && len(st.sessions) == 0 {
			section.Note = core.Text{Content: v.msgs.NoTargets(), Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
		}
		for _, s := range st.sessions {
			section.Items = append(section.Items, ui.SidebarItem{ID: s.id(), Text: s.title(), Leading: v.mark(s.id()), TestID: "target-" + s.target.Name,
				Trailing: core.Text{Content: s.target.Platform, Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}})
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

func (v *view) projectMenu(cx *core.Scope, p *project) core.Node {
	open := core.NewSignal(cx, false)
	a, m := v.a, v.msgs
	return ui.Menu{Open: open.Get, OnOpenChange: func(on bool, _ base.Reason) { open.Set(on) }, Label: m.ProjectActions(p.name()), TestID: "menu-" + p.name(), Align: core.AlignEnd,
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
			done(quit)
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
