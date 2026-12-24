// Command nsgo-deployer is the desktop app: it lists project files, connects to the targets they name and shows each with package deployview.
package main

import (
	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/desktop"
)

func main() {
	nsgo.Run(func(cx *core.Scope) { run(cx, platforms(), cx.Secrets()) }, nsgo.WindowSize(1040, 700), nsgo.WindowConstraints(core.WindowConstraints{MinWidth: 720, MinHeight: 480}))
}

// run starts the app in the app's own scope, with the credentials in secrets.
func run(cx *core.Scope, b backend, secrets core.Secrets) {
	cx.SetTheme(theme())
	a := newApp(cx, b, secrets)
	desktop.OnOpenFiles(cx, func(paths []string) { a.add(paths...) })
	// Quitting would stop an apply half way, so the user is asked first unless the system insists.
	desktop.OnQuitRequest(cx, func(q *desktop.QuitRequest) {
		if q.Forced() || !core.Untracked(cx, func() bool { return a.applying(a.projects.Get()...) }) {
			return
		}
		a.quit.Set(q.Defer())
	})
	cx.Effect(func() { desktop.SetApplicationMenu(cx, a.menu()) })
	frame := core.NewPersisted(cx, "window.frame", core.WindowFrame{}, core.PersistOptions{})
	desktop.SetMainWindowFrame(cx, frame.GetUntracked())
	nsgo.SetMainView(cx, func(cx *core.Scope) core.Node {
		cx.Effect(func() {
			if f := desktop.Frame(cx); f.Width > 0 {
				_ = frame.Set(f)
			}
		})
		return a.window(cx)
	})
}
