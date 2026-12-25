<h1 align="center">NSGo Deployer</h1>

<p align="center">
  <a href="../../README.md">English</a> |
  <strong>简体中文</strong>
</p>

<p align="center">
  把容器镜像部署到 Kubernetes、Fly.io、Railway 或一台普通的 Docker 服务器，每一处变更都先看清楚再执行。它是一个 Go 库、一个命令行工具、一个桌面应用，也是可以嵌进你自己的 <a href="https://github.com/nsgo-dev/nsgo">NSGo</a> 应用的面板。
</p>

<p align="center">
  <img src="https://sugi.moe/3f41a6fad4094a65.png" width="860" alt="应用正在显示一次部署的计划：镜像、一个被外部改过的副本数，以及两个变量">
</p>

- **所有平台同一套计划。** 部署、回滚、删除都先给出计划：涉及哪些资源、新旧值和警告。你确认之前什么都不会改。
- **没有状态文件。** 部署过什么都记录在平台上，换一台机器也能接着部署；部署失败后，重新生成计划就能继续。
- **不猜。** 计划生成后，如果有人部署过这个应用或改过它的设置，执行会停下来。不是它创建的应用，它不会接管。
- **不需要服务端，也不用装 agent。** 它直接调用各平台自己的 API，Docker 服务器则通过 SSH 连接。

## 支持的平台

| | 会创建 | 回滚恢复 | 需要 |
| --- | --- | --- | --- |
| **Kubernetes** | 一个 Deployment；有端口时加一个 Service，有密钥时加一个 Secret | 整份 Pod 模板，来自 ReplicaSet | kubeconfig 和已有的命名空间 |
| **Fly.io** | 一个应用，每个副本一台 Machine，都在同一个区域；需要时分配公网地址 | 整份 Machine 配置，来自 Machine 的历史版本 | 登录或令牌 |
| **Railway** | 在已有的项目和环境里建一个服务；需要时生成 Railway 域名 | 只有镜像 | 登录或令牌 |
| **Docker 服务器** | 若干容器，前面是共用的 [kamal-proxy](https://github.com/basecamp/kamal-proxy)，为你列出的域名申请 Let's Encrypt 证书 | 镜像、变量、端口和健康检查路径，最多往前五个版本 | 装有 Docker 25 或更新版本的 Linux；以 root 或有权使用 Docker 的用户通过 SSH 登录；80 和 443 端口空闲 |

回滚不会恢复旧的密钥值，用的始终是当前的值。从 Fly.io 或 Railway 删除应用会删掉它的全部内容，包括别人加上的密钥、变量和域名。

## 命令行

从[最新版本](https://github.com/nsgo-dev/nsgo-deployer/releases/latest)下载，或者用 Go 安装：

```sh
go install github.com/nsgo-dev/nsgo-deployer/cmd/nsgo-deploy@latest
```

在 `nsgo-deployer.yaml` 里写明应用和部署目标，并把文件提交到仓库。文件里只有密钥的名字，没有值。

```yaml
app:
  name: web
  image: ghcr.io/acme/web:2.9.0
  port: 8080
  healthPath: /healthz
  env:
    LOG_LEVEL: info
  secrets: [DATABASE_URL]

targets:
  production:
    fly: {org: acme, region: nrt, public: true}
    replicas: 3
  staging:
    k8s: {context: staging, namespace: web}
  office:
    dockerhost: {host: box.example.com, user: deploy, domains: [web.example.com]}
```

```sh
export DATABASE_URL=...          # 没有设置的密钥沿用平台上已有的值
nsgo-deploy plan production      # 只看会改什么
nsgo-deploy apply production     # 先看，再确认，然后部署并等到健康
nsgo-deploy logs production -follow
nsgo-deploy rollback production  # 回到当前版本之前的健康版本，也可以指定版本
```

其余命令是 `status`、`releases`、`destroy`、`targets` 和 `version`。CI 里没有人确认，`apply` 要加 `-yes`；`-image` 可以指定刚构建好的镜像。文件的全部设置见[单独的说明（英文）](../project-file.md)。

### 登录

| 目标 | 凭据，按尝试的先后顺序 |
| --- | --- |
| Kubernetes | `KUBECONFIG`；没有设置时用默认的 kubeconfig。两者都没有时，用它所在的集群，前提是目标没写 `context` |
| Fly.io | `FLY_API_TOKEN`，然后是 `fly` 命令行工具的登录 |
| Railway | `RAILWAY_TOKEN`（单个项目）、`RAILWAY_API_TOKEN`（整个账户），然后是 `railway` 命令行工具的登录 |
| Docker 服务器 | `DEPLOY_SSH_KEY_FILE`，私钥加密时再加 `DEPLOY_SSH_KEY_PASSPHRASE`；然后是 `DEPLOY_SSH_PASSWORD`，同时要把 `DEPLOY_SSH_HOST` 设为目标的 `host`。不使用 SSH agent 和 `~/.ssh` |

文件里还没有 Docker 服务器的公钥时，连接会停下来，并打印指纹和公钥。核对指纹后，把公钥写进该目标的 `dockerhost`，键名是 `hostKey`。

私有镜像还需要[镜像仓库的登录（英文）](../project-file.md#private-images)。

## 桌面应用

支持 macOS、Windows 和 Linux，界面有英文和简体中文。[最新版本](https://github.com/nsgo-dev/nsgo-deployer/releases/latest)里有磁盘映像、Windows 安装程序，以及 AppImage、Debian 和 Arch 软件包。Windows 安装程序还没有签名，SmartScreen 会弹出警告。

从源码运行：

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run ./apps/deployer
```

在 Linux 上需要 GTK 4.14 或更新版本、Pango 和 Cairo。

它打开的是同样的项目文件，也可以用表单新建一个。Fly.io 和 Railway 可以在浏览器里登录，可以直接用它们的命令行工具已有的登录，也可以用令牌。这些凭据保存在系统的密钥存储里。桌面应用不读环境变量：首次部署前，请在“连接”里填写应用自己的 `secrets` 的值，它们在退出后就会丢弃。

没有账户也想看看的话，运行 `go run -tags demo ./apps/deployer`，再在一个空文件夹里新建项目。不管填什么，它都会显示虚构的目标，并部署到内存里。

## 作为库使用

```sh
go get github.com/nsgo-dev/nsgo-deployer
```

```go
target, err := fly.New(fly.Config{Token: deployer.NewSecret(token), Org: "acme", Region: "nrt"})
if err != nil {
	return err
}
plan, err := target.Plan(ctx, deployer.App{
	Name:       "web",
	Image:      "ghcr.io/acme/web:2.9.0",
	Port:       8080,
	HealthPath: "/healthz",
	Secrets:    map[string]deployer.Secret{"DATABASE_URL": deployer.NewSecret(databaseURL)},
})
if err != nil {
	return err
}
for _, c := range plan.Changes {
	fmt.Println(c.Action, c.Resource)
}
return plan.Apply(ctx, func(e deployer.Event) { fmt.Println(e.Message) })
```

`platform/k8s`、`platform/railway` 和 `platform/dockerhost` 的目标都实现了同一个 `deployer.Target` 接口，它还有 `Status`、`Releases`、`Logs`、`PlanRollback` 和 `PlanDestroy`。你的程序只会链接它导入的平台，不会带上界面。`project` 包负责读取 `nsgo-deployer.yaml` 并打开其中的目标。

## 嵌进你自己的 NSGo 应用

`deployview` 就是桌面应用的主区域，可以当作一个视图来用：运行状态、计划、进度、历史版本和日志，样式跟随你的主题。

```go
model := deployview.Bind(cx, target, app)
model.Destination = "Fly.io organization acme, region nrt" // 显示在执行计划的按钮旁边

deployview.Panel{Model: model}
```

[`examples/embed`](../../examples/embed/main.go) 是一个完整的示例应用，用 `go run ./examples/embed` 运行。它的目标在内存里，只供本模块内部使用；你的应用请用平台包里的目标。

## 它不做的事

- 不构建镜像。请先推送镜像，最好用摘要（digest）指定：除了 Docker 服务器，标签指向的镜像变了不会被当作变更。
- 不会自动回滚。没能变健康的版本会报告为失败。在 Docker 服务器上，它会被移除，旧版本继续服务。在其他平台上，它会留在那里，直到你回滚或重新部署；只有一台 Fly.io Machine 的应用在此期间不可用。
- 在 Kubernetes 上不创建 Ingress，也不签发证书。
- 在 Fly.io 上不能提供镜像仓库的登录，所以部署不了其他仓库里的私有镜像。
- 不创建存储卷：写在容器里的文件，下次发布后就没有了。
- 在 Railway 上用到了一个被 Railway 标为实验性的 API。

## 参与贡献

构建和测试的方法见 [CONTRIBUTING.md](../../CONTRIBUTING.md)（英文）。安全漏洞请按 [SECURITY.md](../../SECURITY.md)（英文）的说明报告。

## 许可证

[Apache-2.0](../../LICENSE)。本项目不是 Fly.io、Railway、Docker 或 Kubernetes 项目制作或认可的，它们的名称和标志归各自所有。
