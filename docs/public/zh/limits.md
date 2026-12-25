---
title: 限制
description: NSGo Deployer 不做什么，失败的版本会怎样，以及它拒绝改动哪些内容。
group: 使用 NSGo Deployer
order: 7
---

## 它不做的事

- **构建镜像**：请先推送镜像，最好用摘要（digest）指定。只有在 Docker 服务器上，标签指向的镜像变了才会被当作变更。
- **自动回滚**：见[失败的版本](#失败的版本)。
- **创建存储卷**：写在容器里的文件，下次发布后就没有了。
- **在 Kubernetes 上创建 Ingress 或签发证书**：它只做到 Service 为止。
- **为 Fly.io 登录镜像仓库**：在那里部署不了其他仓库里的私有镜像。
- **在 Railway 上或通过 Argo CD 停止应用**：`replicas: 0` 在那里会报错。
- **通过 Argo CD 修改镜像以外的内容**：那里还有自己的[不支持的内容](argo-cd.md#不支持的内容)。

## 失败的版本

`apply` 会以错误结束，并给出平台的原因。在你处理之前运行的是什么，取决于平台：

| 平台 | 在你回滚或重新部署之前 |
| --- | --- |
| Kubernetes | 失败的版本留在那里，还没被替换的旧 Pod 继续服务 |
| Argo CD | 提交留在 Git 里，失败的版本留在集群里，还没被替换的旧 Pod 继续服务。如果是同步失败，运行的仍是旧版本 |
| Fly.io | Machine 逐台更新，其余的仍是旧版本。只有一台 Machine 时，应用不可用 |
| Railway | 失败的部署留在那里。如果 Railway 还没有切换到新部署，前一个会继续服务 |
| Docker 服务器 | 新容器会被移除，旧容器一直在服务 |

## 它拒绝改动的内容

- **不是它创建的应用**：没有接管应用的命令，只有 [Go 库](library.md#只有-go-才有的设置)能做到。Argo CD 的目标是例外：它只修改已经存在的应用。
- **用 Kubernetes 目标部署由 Argo CD 或 Flux 管理的应用**：它们会把变更改回去。Argo CD 有[专门的目标](argo-cd.md)。
- **有暂存变更的 Railway 环境**：请先在控制台里部署或放弃这些变更。
- **删除带有存储卷或证书的 Fly.io 应用，或带有存储卷的 Railway 服务**。

## 删除应用

在 Fly.io 和 Railway 上，`destroy` 会删掉应用的全部内容，包括别人加上的密钥和变量，在 Railway 上还包括域名。计划里会列出它们。在 Kubernetes 和 Docker 服务器上，只删除它自己创建的内容。Argo CD 没有 `destroy`，请在 Git 里删除应用。

## 没有承诺的 API

- 部署用到的 Railway API 被 Railway 标为实验性的。
- Fly.io 没有正式支持其他程序使用它的日志 API。那里的日志大约保留一周。
