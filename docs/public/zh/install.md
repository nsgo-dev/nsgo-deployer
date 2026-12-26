---
title: 安装
description: 用 Go 安装 nsgo-deploy 命令行工具，从源码运行桌面应用，以及首个版本会提供哪些安装包。
group: 使用 NSGo Deployer
order: 2
---

目前还没有发布任何版本，所以没有可以下载的文件。在那之前，命令行工具和桌面应用都要用 [Go](https://go.dev/dl/) 1.27.5 或更新版本从源码构建。

## 命令行工具

```sh
go install github.com/nsgo-dev/nsgo-deployer/cmd/nsgo-deploy@latest
nsgo-deploy version
```

Go 会把程序放在 `$(go env GOPATH)/bin`，这个目录要在 `PATH` 里。发布版本之前，`@latest` 就是 main 分支的最新提交。

这个工具不需要 `kubectl`、`docker` 或 `ssh`。只有 [Argo CD](argo-cd.md#登录) 的目标需要别的程序：`git` 2.29 或更新版本；如果通过 SSH 访问仓库，还需要 `ssh`。

## 桌面应用

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run ./apps/deployer
```

也可以构建 macOS、Windows 和 Linux 的安装包，输出到 `apps/deployer/dist/releases`：

```sh
cd apps/deployer
go tool nsgo build
```

在 Linux 上，桌面应用需要 GTK 4.14 或更新版本、Pango 和 Cairo。

## 首个版本的安装包

它们会放在 [GitHub Releases](https://github.com/nsgo-dev/nsgo-deployer/releases)，校验和在 `SHA256SUMS.txt` 里。`<arch>` 是 `arm64` 或 `amd64`。

| 平台 | 桌面应用 | 命令行工具 |
| --- | --- | --- |
| macOS | 磁盘映像（arm64、x64） | `nsgo-deploy_darwin_<arch>.tar.gz` |
| Windows | 安装程序（x64、arm64） | `nsgo-deploy_windows_<arch>.zip` |
| Linux | AppImage、Debian 和 Arch 软件包（x64、arm64） | `nsgo-deploy_linux_<arch>.tar.gz` |

Windows 安装程序不会有签名，SmartScreen 会弹出警告。

桌面应用会[自己更新](desktop-app.md#更新)，只有 0.1.0 需要手动替换一次。命令行工具不会，请下载新的压缩包。压缩包里的 `THIRD-PARTY-NOTICES.txt` 是工具所含各模块的许可证。

接下来看[快速开始](getting-started.md)。
