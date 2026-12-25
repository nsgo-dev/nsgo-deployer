// Command deployer is the desktop app: it lists project files, connects to the targets they name and shows each with package deployview.
package main

import (
	"context"
	"runtime"

	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/desktop"

	"github.com/nsgo-dev/nsgo-deployer/login"
)

func main() {
	_ = login.ExtendPath() // without it only the programs that sign in to a cluster are not found, which is said then
	nsgo.Run(func(cx *core.Scope) { run(cx, platforms(), openStore(cx)) }, nsgo.WindowSize(1040, 700), nsgo.WindowConstraints(core.WindowConstraints{MinWidth: 720, MinHeight: 480}))
}

// run starts the app in the app's own scope, with the credentials in secrets.
func run(cx *core.Scope, b backend, secrets secretStore) {
	cx.SetTheme(theme())
	a := newApp(cx, b, secrets)
	desktop.OnOpenFiles(cx, func(paths []string) { a.add(paths...) })
	// Quitting would stop an apply half way, so the user is asked first unless the system insists.
	desktop.OnQuitRequest(cx, func(q *desktop.QuitRequest) {
		if q.Forced() {
			return
		}
		if core.Untracked(cx, func() bool { return a.applying(a.projects.Get()...) }) {
			a.quit.Set(q.Defer())
		} else if ended := a.stop(); len(ended) > 0 {
			quitAfter(ended, q.Defer())
		}
	})
	// A quit that cannot be held up leaves a moment to stop.
	cx.OnQuit(func(ctx context.Context) { waitFor(ctx, a.stop()) })
	// A Mac's menu bar belongs to the app. Elsewhere a menu belongs to a window, and so do its shortcuts.
	setMenu := func(cx *core.Scope) {
		cx.Effect(func() { desktop.SetApplicationMenu(cx, a.menu()) })
	}
	if runtime.GOOS == "darwin" {
		setMenu(cx)
	}
	frame := core.NewPersisted(cx, "window.frame", core.WindowFrame{}, core.PersistOptions{})
	maximized := core.NewPersisted(cx, "window.maximized", false, core.PersistOptions{})
	desktop.SetMainWindowFrame(cx, frame.GetUntracked())
	desktop.SetMainWindowMaximized(cx, maximized.GetUntracked())
	nsgo.SetMainView(cx, func(cx *core.Scope) core.Node {
		if runtime.GOOS != "darwin" {
			setMenu(cx)
		}
		cx.Effect(func() {
			// Neither state says how the window is otherwise.
			if desktop.FullScreen(cx) || desktop.Minimized(cx) {
				return
			}
			on := desktop.Maximized(cx)
			_ = maximized.Set(on)
			// A maximized window's frame is the screen's; the one to return to is kept.
			if f := desktop.Frame(cx); f.Width > 0 && !on {
				_ = frame.Set(f)
			}
		})
		return a.window(cx)
	})
}
