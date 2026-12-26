---
title: 嵌入 deployview
description: 用一个模型和一个面板，在你自己的 NSGo 应用里显示应用的状态、计划、版本和日志。
group: Go 库
order: 14
---

`deployview` 就是[桌面应用](desktop-app.md)的主区域，可以当作一个 NSGo 视图来用：运行状态、计划、进度、版本和日志。把模型绑定到目标和应用，再放上面板：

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
		model.Destination = "Fly.io organization acme, region nrt" // 显示在执行计划的按钮旁边
		return core.View{Style: ui.FillRest.Merge(core.Style{Background: core.ColorBackground}), Children: []core.Node{
			deployview.Panel{Model: model},
		}}
	}, nsgo.WindowSize(840, 620))
}
```

面板会填满它的容器，并跟随你的主题。模块会选定它需要的 [NSGo](https://github.com/nsgo-dev/nsgo) 版本。

## 运行示例

[`examples/embed`](../../../examples/embed/main.go) 不需要账户，它的目标在内存里：

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run ./examples/embed
```

这个目标只供本模块内部使用；你的应用请用[平台包](library.md#选择平台)里的目标。

## 让部署继续运行

绑定所在的 scope 结束时，对目标的所有调用也会取消，包括正在执行的计划，部署可能因此只完成一半。如果用户可以在应用之间切换，请绑定在比面板存在更久的 scope 里。

| `Model` 的方法 | 用途 |
| --- | --- |
| `Applying()` | 是否正在执行计划，例如用来在退出前询问 |
| `Stop()` | 取消正在生成或执行的计划。返回的 channel 在它结束后关闭，没有计划时立即关闭；程序结束前请等它，因为目标可能还有文件要删除 |
| `State()` | 最近读到的应用状态；得到第一次结果之前返回 false |
| `Refresh()` | 重新读取状态和版本 |
| `Resume(kind, release, plan)` | 接着显示一次部署，它在你的应用关闭期间由服务器继续执行 |

`Resume` 适用于你自己写的、把计划交给服务器执行的目标。它把 `plan` 当作已经确认过的计划显示，并立即调用它的 `Apply`，所以请用 `deployer.NewPlan` 创建这个计划，让其中的函数去跟踪正在进行的部署，而不是重新开始一次。

你自己写的目标遇到 `deployer.App` 里它做不到的字段时，必须拒绝，或在计划里给出警告。`ReleaseCommand` 尤其重要：没有先做迁移就启动的版本可能无法工作。

## 让用户接管应用

如果应用是由别的工具创建的，部署会被拒绝。设置 `TakeOver`，那里就会出现**接管…**按钮：

```go
model.TakeOver = func(context.Context) (deployer.Target, error) {
	adopting := cfg // 创建 target 时用的 fly.Config
	adopting.Adopt = true
	return fly.New(adopting)
}
```

按钮本身不做任何改动。模型会在你返回的目标上为它的应用生成计划并显示出来，用户像执行其他计划一样执行它。请专门为此返回一个目标：执行之后模型就不再用它，所以之后的销毁仍会拒绝别人创建的内容。不设置 `TakeOver` 就没有这个按钮。

## 在列表里显示状态

`deployview.Dot{Model: model}` 用一个彩色小标记显示应用的状态，适合放在面板旁边的应用列表里。

## 语言

界面有英文和简体中文，跟随你的应用的语言。需要其他语言时，把消息加进你自己应用的语言目录，键是 `github.com/nsgo-dev/nsgo-deployer/deployview/locales`。
