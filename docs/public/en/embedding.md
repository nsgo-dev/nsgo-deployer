---
title: Embed deployview
description: Show an app's status, plans, releases and logs in your own NSGo app with one model and one panel.
group: Go library
order: 14
---

`deployview` is the main area of the [desktop app](desktop-app.md) as an NSGo view: what runs, the plan, its progress, the releases and the logs. Bind a model to a target and an app, then place the panel:

```go
package main

import (
	"log"
	"os"

	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/deployview"
	"github.com/nsgo-dev/nsgo-deployer/platform/fly"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/ui"
)

func main() {
	target, err := fly.New(fly.Config{Token: deployer.NewSecret(os.Getenv("FLY_API_TOKEN")), Org: "acme", Region: "nrt"})
	if err != nil {
		log.Fatal(err)
	}
	app := deployer.App{Name: "web", Image: "ghcr.io/acme/web:2.9.0", Port: 8080, HealthPath: "/healthz"}

	nsgo.Run(func(cx *core.Scope) core.Node {
		model := deployview.Bind(cx, target, app)
		model.Destination = "Fly.io organization acme, region nrt" // shown beside the button that applies a plan
		return core.View{Style: ui.FillRest.Merge(core.Style{Background: core.ColorBackground}), Children: []core.Node{
			deployview.Panel{Model: model},
		}}
	}, nsgo.WindowSize(840, 620))
}
```

The panel fills its container and follows your theme. The module picks the version of [NSGo](https://github.com/nsgo-dev/nsgo) it needs.

## Try the example

[`examples/embed`](../../../examples/embed/main.go) runs without an account, on a target in memory:

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run ./examples/embed
```

That target is internal to this module; yours comes from a [platform package](library.md#pick-a-platform).

## Keep a deploy running

When the scope you bind in ends, so does every call to the target, a running apply included. That can leave a deploy half made. If the user can move between apps, bind in a scope that outlives the panel.

| Method of `Model` | Use |
| --- | --- |
| `Applying()` | Whether a plan is being applied, for example to ask before quitting |
| `Stop()` | Cancels the plan being made or applied. Its channel closes once that has ended, or at once when there is none; wait for it before your program ends, because a target may have files to delete |
| `State()` | The app's state as last read, and false before the first answer |
| `Refresh()` | Read the status and the releases again |
| `Resume(kind, release, plan)` | Follow an apply that a server went on with while your app was closed |

`Resume` is for a target of your own that hands its plans to a server. It shows `plan` as already confirmed and calls its `Apply` at once, so make it with `deployer.NewPlan` and let its function follow the running apply instead of starting one.

A target of your own has to refuse the fields of `deployer.App` that it cannot carry out, or warn about them in the plan. That matters most for `ReleaseCommand`: a release that starts without its migration may not work.

## Let the user take over an app

A deploy is refused if something else created the app. Set `TakeOver` to offer a **Take over…** button there:

```go
model.TakeOver = func(context.Context) (deployer.Target, error) {
	adopting := cfg // the fly.Config the target was made from
	adopting.Adopt = true
	return fly.New(adopting)
}
```

The button changes nothing. The model plans its app on the target you return and shows that plan, which the user applies like any other. Return a target for that purpose only: the model drops it after the apply, so that a later destroy still refuses what others made. Without `TakeOver` there is no button.

## Show the state in a list

`deployview.Dot{Model: model}` is the app's state as a small colored mark, for a list of apps beside the panel.

## Languages

The words are in English and Simplified Chinese, and follow your app's language. For another language, add the messages to your app's own catalog under the key `github.com/nsgo-dev/nsgo-deployer/deployview/locales`.
