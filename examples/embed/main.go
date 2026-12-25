// Command embed shows how an NSGo app embeds the deploy view: bind an app on a target, and place the panel. The target here is in memory; a real one comes from a platform package such as fly.
package main

import (
	"time"

	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo-deployer/internal/demo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/ui"
)

func main() {
	target := demo.New(deployer.App{Name: "web", Image: "ghcr.io/acme/web:2.8.1", Port: 8080, HealthPath: "/healthz", Replicas: new(3)}, time.Second)
	next := deployer.App{Name: "web", Image: "ghcr.io/acme/web:2.9.0", Env: map[string]string{"LOG_LEVEL": "info"}, Port: 8080, HealthPath: "/healthz", Replicas: new(3)}
	nsgo.Run(func(cx *core.Scope) core.Node {
		return core.View{Style: ui.FillRest.Merge(core.Style{Background: core.ColorBackground}), Children: []core.Node{
			deployview.Panel{Model: deployview.Bind(cx, target, next)},
		}}
	}, nsgo.WindowSize(840, 620))
}
