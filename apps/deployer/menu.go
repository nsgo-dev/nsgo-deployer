package main

import (
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/desktop"
	"github.com/nsgo-dev/nsgo/updater"

	"github.com/nsgo-dev/nsgo-deployer/apps/deployer/locales"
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
	updates := updater.Status(a.cx)
	// A development build and a copy that a package manager updates have no schedule to switch off.
	scheduled := updates.Capability.Managed == updater.ManagedSelf || updates.Capability.Managed == updater.ManagedPage
	return []desktop.MenuItem{
		{Label: "NSGo Deployer", Items: []desktop.MenuItem{
			{Role: desktop.MenuAbout}, {Separator: true},
			{Label: m.CheckForUpdates(), OnSelect: func() { updater.Check(a.cx) }},
			{Label: m.CheckAutomatically(), Checkable: true, Checked: updates.AutomaticChecks, Disabled: !scheduled, OnSelect: func() { updater.SetAutomaticChecks(a.cx, !updates.AutomaticChecks) }},
			{Separator: true},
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
