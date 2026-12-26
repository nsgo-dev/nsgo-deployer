---
title: 介绍
description: 把容器镜像部署到 Kubernetes、Fly.io、Railway 或一台普通的 Docker 服务器，每一处变更都先看清楚再执行。
group: 使用 NSGo Deployer
order: 1
---

NSGo Deployer 把你已经推送好的容器镜像部署到 Kubernetes、Fly.io、Railway 或一台装有 Docker 的 Linux 服务器。在 `nsgo-deployer.yaml` 里把应用描述一次，查看计划，然后执行。已经由 Argo CD 部署的应用，则在 Argo CD 读取的 Git 仓库里修改。

```sh
nsgo-deploy plan production      # 只看会改什么
nsgo-deploy apply production     # 先看，再确认，然后部署并等到健康
nsgo-deploy rollback production  # 回到当前版本之前最近的健康版本
```

目前还没有发布任何版本，现在怎样得到它见[安装](install.md)。

## 工作方式

- **先出计划**：部署、回滚和删除都先列出涉及的资源和新旧值。你确认之前什么都不会改。
- **状态留在平台上**：没有状态文件，换一台机器也能接着部署。部署失败或中断后，重新生成计划就能继续。
- **宁可停下，也不猜**：计划生成后，如果平台上的应用变了，执行会停下来。由别的工具创建的应用会被拒绝，除非你[接管它](command-line.md#接管应用)。
- **平台上不用装任何东西**：它直接调用各平台自己的 API，Docker 服务器则通过 SSH 连接。对 Argo CD，它使用你自己的 `git`。

## 几种用法

| | 适合 |
| --- | --- |
| [命令行工具](command-line.md) | 终端和 CI |
| [桌面应用](desktop-app.md) | 在窗口里使用同样的项目文件，支持 macOS、Windows 和 Linux |
| [Go 库](library.md) | 在你自己的程序里部署 |
| [`deployview`](embedding.md) | 把桌面应用的主区域作为视图放进你自己的 [NSGo](https://github.com/nsgo-dev/nsgo) 应用 |

## 从哪里开始

1. [安装](install.md)命令行工具或桌面应用。
2. [快速开始](getting-started.md)部署一个小的公开镜像，更新它，再回滚。
3. [项目文件](project-file.md)列出应用和目标的全部设置。
4. 各平台的凭据和设置在它们自己的页面：[Kubernetes](kubernetes.md)、[Argo CD](argo-cd.md)、[Fly.io](fly.md)、[Railway](railway.md)、[Docker 服务器](docker-server.md)。
5. [限制](limits.md)说明它不做什么。

## 许可证

NSGo Deployer 以 [Apache License 2.0](../../../LICENSE) 开源。本项目不是 Fly.io、Railway、Docker、Kubernetes 项目或 Argo 项目制作或认可的，它们的名称和标志归各自所有。
