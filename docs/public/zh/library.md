---
title: Go 库
description: 在你自己的 Go 程序里生成计划、部署和回滚，平台与安全保证和命令行工具相同。
group: Go 库
order: 13
---

```sh
go get github.com/nsgo-dev/nsgo-deployer
```

需要 Go 1.27.5 或更新版本。目前还没有打过版本标签，所以得到的是 main 分支的最新提交，API 仍可能变化。

## 部署一个应用

创建目标，向它要一份计划，显示计划，然后执行：

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/fly"
)

func main() {
	ctx := context.Background()
	target, err := fly.New(fly.Config{
		Token:  deployer.NewSecret(os.Getenv("FLY_API_TOKEN")),
		Org:    "acme",
		Region: "nrt",
	})
	if err != nil {
		log.Fatal(err)
	}
	plan, err := target.Plan(ctx, deployer.App{
		Name:       "web",
		Image:      "ghcr.io/acme/web:2.9.0",
		Port:       8080,
		HealthPath: "/healthz",
		Secrets:    map[string]deployer.Secret{"DATABASE_URL": deployer.NewSecret(os.Getenv("DATABASE_URL"))},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, w := range plan.Warnings {
		fmt.Println("warning:", w)
	}
	for _, c := range plan.Changes {
		fmt.Println(c.Action, c.Resource)
	}
	if err := plan.Apply(ctx, func(e deployer.Event) { fmt.Println(e.Message) }); err != nil {
		log.Fatal(err)
	}
}
```

- 应用健康后 `Apply` 才返回。一份计划只能执行一次。
- 计划为空时，`Apply` 只等到应用健康。
- 零值 `deployer.Secret{}` 表示沿用平台上的值。打印 `Secret` 不会显示它的值。

## 选择平台

每个包都有 `Config`、不做任何连接的 `New`，以及实现了 `deployer.Target` 的目标。你的程序只会链接它导入的平台，不会带上界面。

| 包 | `Config` 里的必填项 |
| --- | --- |
| `platform/k8s` | 没有；它使用默认的 kubeconfig |
| `platform/argocd` | `Repository` |
| `platform/fly` | `Token`、`Org`、`Region` |
| `platform/railway` | `Token` 或 `TokenSource`、`Project`、`Environment` |
| `platform/dockerhost` | `Host`、`User`，以及 `PrivateKey` 或 `Password` |

其余字段就是各平台页面里的设置：[Kubernetes](kubernetes.md#设置)、[Argo CD](argo-cd.md#设置)、[Fly.io](fly.md#设置)、[Railway](railway.md#设置)、[Docker 服务器](docker-server.md#设置)。

## 状态、日志和回滚

```go
func rollBack(ctx context.Context, target deployer.Target) error {
	status, err := target.Status(ctx, "web")
	if err != nil {
		return err
	}
	fmt.Println(status.State, status.Ready, "of", status.Wanted)

	for line, err := range target.Logs(ctx, "web", deployer.LogOptions{Since: time.Now().Add(-10 * time.Minute)}) {
		if err != nil {
			return err
		}
		fmt.Println(line.Instance, line.Text)
	}

	releases, err := target.Releases(ctx, "web") // 新的在前
	if err != nil {
		return err
	}
	for _, r := range releases {
		if r.Current || !r.Healthy || r.NoRollback != "" {
			continue
		}
		plan, err := target.PlanRollback(ctx, "web", r.ID)
		if err != nil {
			return err
		}
		return plan.Apply(ctx, nil)
	}
	return errors.New("no healthy release to go back to")
}
```

`PlanDestroy` 以同样的方式生成删除应用的计划。使用 Argo CD 时，它返回的错误是 `errors.ErrUnsupported`。

使用 Argo CD 时，只有当前版本才可能标为 `Healthy`，因为较早的版本没有这项记录。请让人来选择版本。同步失败之后 `Status.NewerFailed` 为 true，这时要回到的就是当前版本。

## 处理失败的部署

```go
err := plan.Apply(ctx, nil)
var failed *deployer.ApplyError
if errors.As(err, &failed) {
	fmt.Println("already changed:", len(failed.Done))
}
switch {
case errors.Is(err, deployer.ErrStale):
	// 计划生成后有变化：重新生成计划并显示。
case errors.Is(err, deployer.ErrReleaseCommand):
	// App.ReleaseCommand 失败了：新版本没有启动过，旧版本仍在运行。
case errors.Is(err, deployer.ErrUnhealthy):
	// 版本没有变健康：回滚，或修好应用再部署。
case errors.Is(err, deployer.ErrPending):
	// 不是失败：变更已经做了，在等别的事情，例如合并拉取请求。只用于 Argo CD。
}
```

取消 context 会让 `Apply` 就地停下，不撤销任何变更。要继续，请重新生成计划并执行。

如果应用是由别的工具创建的，`Plan` 会返回 `deployer.ErrNotOwned`。如果这个错误同时也是 `deployer.ErrAdoptable`，在平台的 `Config` 里打开 `Adopt` 再生成计划，就会接管这个应用。如果版本不能恢复，`PlanRollback` 会返回 `deployer.ErrNoRelease`。

## 读取项目文件

`project` 包读取 [`nsgo-deployer.yaml`](project-file.md) 并打开其中的目标。它会链接所有平台。

```go
file, err := project.Load(project.FileName)
if err != nil {
	return err
}
target, app, err := file.Open("production", project.Credentials{
	FlyToken: deployer.NewSecret(os.Getenv("FLY_API_TOKEN")),
	Secret:   os.LookupEnv, // 应用自己的密钥的值
})
if err != nil {
	return err
}
plan, err := target.Plan(ctx, app)
```

项目文件可能来自别人。因此，`Credentials` 里的密码要用 `SSHHost` 或 `RegistryServer` 写明它属于哪台服务器，`Open` 不会把它发到别处。出于同样的原因，如果文件的 `secrets` 里写了你自己某个凭据的名字，请拒绝这个文件，否则 `os.LookupEnv` 会把凭据交给应用。

`Credentials.Adopt` 是允许 `Open` 准备接管的应用的名字，必须就是这个目标的应用。

### 使用命令行工具的登录

`login` 包会找到 `fly` 或 `railway` 在这台机器上已有的登录，不用再粘贴令牌：

```go
if token, ok, err := login.FlyTool(); err != nil {
	return err
} else if ok {
	creds.FlyToken = token
}
if tokens, ok, err := login.RailwayTool(); err != nil {
	return err
} else if ok {
	creds.RailwayTokenSource = tokens
}
```

`login.FlyUser` 和 `login.RailwayUser` 返回令牌属于谁；如果平台不再接受它，会返回 `login.ErrExpired`。`login.Fly` 和 `login.Railway` 则通过浏览器登录。

不是从终端启动的程序，例如桌面应用或服务，可能找不到 `railway` 工具，也找不到 kubeconfig 用来登录的程序。请在启动时调用 `login.ExtendPath`。

## 只有 Go 才有的设置

项目文件不能设置 `Config` 的这些字段：

| 字段 | 包 | 含义 |
| --- | --- | --- |
| `Adopt` | 除 `argocd` 外的全部 | [接管](command-line.md#接管应用)由别的工具创建的应用。这样的目标只用于一次部署：在 Fly.io 上，它还可以删除这个应用 |
| `Kubeconfig`、`AllowExec` | `k8s`、`argocd` | 另一个 kubeconfig，以及是否允许它运行登录程序 |
| `REST` | `k8s`、`argocd` | 你自己的集群连接 |
| `ProjectToken` | `railway` | 说明 `Token` 是项目令牌 |
| `TokenSource` | `railway` | 每次请求前给出账户令牌，用于会过期的令牌 |
| `Transport` | `fly`、`railway` | 你自己的 `http.RoundTripper` |

没有 `HostKey` 时，`dockerhost` 的目标会返回 `*dockerhost.HostKeyError`，其中有公钥和指纹，供人核对。

其余内容见 [API 参考](https://pkg.go.dev/github.com/nsgo-dev/nsgo-deployer)（英文）。
