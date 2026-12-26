package main

import (
	"slices"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

const appMenu = "NSGo Deployer"

// selfUpdating is a copy that updates itself, as one installed from a release does.
func selfUpdating() nsgotest.Option {
	return nsgotest.UpdaterState(core.UpdaterState{Managed: core.UpdaterSelf, ReadsManifest: true, AutomaticChecks: true})
}

// TestUpdatingAsksWhileApplying: an update ends in a restart, which must not cut a deploy short on its own.
func TestUpdatingAsksWhileApplying(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.targets[0].Needs = nil
	app := start(t, f, selfUpdating())
	// Restart says that the new version is in place already. The updater asks for the same restart after it installed one it downloaded.
	app.Update = func(bool) core.UpdateCheck {
		return core.UpdateCheck{App: "NSGo Deployer", Current: "0.1.0", Version: "0.2.0", Restart: true}
	}
	open(t, app, projectFile(t, "shop"))
	app.WaitFor("id:deployview", wait)
	app.Press("id:review-changes")
	app.WaitFor("id:apply", wait)
	f.live.SetStep(time.Hour)
	app.Press("id:apply")
	app.WaitFor("id:stop", wait)

	update := func() {
		t.Helper()
		app.ChooseMenu(appMenu, "Check for Updates…")
		if n := len(app.Alerts()); n != 1 {
			t.Fatalf("%d alerts, want the offer of the update", n)
		}
		app.Answer(0)
		if app.Restarts != 0 {
			t.Fatal("the update ended the app in the middle of a deploy")
		}
		app.WaitFor("id:quit-dialog", wait)
	}
	update()
	app.Press("id:keep-running")
	app.Advance(time.Second)
	if app.Restarts != 0 || app.Quits != 0 || !app.Exists("id:stop") {
		t.Fatal("the update ended the deploy though the user kept it running")
	}
	update()
	app.Press("id:quit")
	app.WaitUntil(wait, func() bool { return app.Restarts == 1 })
}

func TestAutomaticUpdateChecksCanBeSwitchedOff(t *testing.T) {
	t.Parallel()
	const label = "Check for Updates Automatically"
	item := func(app *nsgotest.App) nsgotest.MenuItem {
		t.Helper()
		for _, menu := range app.Menu {
			if i := slices.IndexFunc(menu.Items, func(m nsgotest.MenuItem) bool { return m.Label == label }); i >= 0 {
				return menu.Items[i]
			}
		}
		t.Fatalf("no menu has %q", label)
		return nsgotest.MenuItem{}
	}
	app := start(t, newFake(), selfUpdating())
	for _, want := range []bool{true, false, true} {
		if got := item(app); got.Checked != want || got.Disabled {
			t.Fatalf("checked %v, disabled %v, want checked %v", got.Checked, got.Disabled, want)
		}
		app.ChooseMenu(appMenu, label)
	}
	// A copy built from source never checks by itself.
	app = start(t, newFake(), nsgotest.UpdaterState(core.UpdaterState{Managed: core.UpdaterDevelopment, AutomaticChecks: true}))
	if got := item(app); got.Checked || !got.Disabled {
		t.Errorf("checked %v, disabled %v in a development build", got.Checked, got.Disabled)
	}
}
