---
title: 命令行与 CI
description: nsgo-deploy 的命令、参数和退出码，以及怎样在没有终端的 CI 里部署。
group: 使用 NSGo Deployer
order: 5
---

`nsgo-deploy` 读取当前文件夹里的 `nsgo-deployer.yaml`。大多数命令后面要写目标的名字：

```sh
nsgo-deploy apply production
```

## 命令

| 命令 | 作用 |
| --- | --- |
| `plan <target>` | 显示会改什么，不做任何改动 |
| `apply <target>` | 显示计划，询问，部署并等到健康 |
| `status <target>` | 显示正在运行什么、它的地址和问题 |
| `releases <target>` | 列出版本，新的在前，当前版本标有 `*` |
| `rollback <target> [release]` | 显示计划并询问，然后回到较早的版本 |
| `logs <target>` | 打印应用的日志 |
| `destroy <target>` | 显示计划并询问，然后删除应用。在 Fly.io 和 Railway 上，别人加到应用里的内容也会一起删掉。不能用于 Argo CD |
| `targets` | 列出项目文件里的目标 |
| `version` | 打印工具的版本 |

## 参数

写在目标前面或后面都可以。

| 参数 | 用于 | 含义 |
| --- | --- | --- |
| `-f <file>` | 全部 | 使用另一个项目文件 |
| `-image <image>` | `plan`、`apply` | 部署这个镜像，而不是文件里的 |
| `-adopt <app>` | `plan`、`apply` | [接管](#接管应用)由别的工具创建的应用 |
| `-yes` | `apply`、`rollback`、`destroy` | 不询问 |
| `-follow` | `logs` | 持续打印新的日志 |
| `-since <duration>` | `logs` | 只要这段时间内的日志，例如 `10m` |

## 看懂计划

```text
update Deployment/web
  spec.replicas: 5 -> 3  (changed outside nsgo-deploy)
  spec.template.spec.containers[web].env[LOG_LEVEL].value: debug -> info
```

- `create`、`update` 和 `delete` 后面是资源，下面各行是字段和它的新旧值。
- `(changed outside nsgo-deploy)` 表示这个值在上次部署后被人改过。执行计划会改回你的值。
- `[secret]` 代替机密的值，或可能机密的值。
- `Nothing to change.` 表示平台上已经一致；对 Argo CD 则表示 Git 里已经一致。`apply` 仍会等到应用健康。

## 回滚

```sh
nsgo-deploy releases production
nsgo-deploy rollback production            # 当前版本之前最近的健康版本
nsgo-deploy rollback production <release>  # 指定的版本
```

如果最新的版本失败了，仍由旧版本提供服务，不写版本的 `rollback` 会把那个旧版本完整恢复。密钥用的始终是当前的值。其他内容恢复多少取决于平台：[Kubernetes](kubernetes.md#回滚)、[Argo CD](argo-cd.md#回滚)、[Fly.io](fly.md#回滚)、[Railway](railway.md#回滚)、[Docker 服务器](docker-server.md#回滚)。

使用 Argo CD 时，没有记录能说明较早的版本是否健康，所以要写明版本，[同步失败之后](argo-cd.md#回滚)除外。不写时，`rollback` 只列出最新的几个，不做任何改动。

## 接管应用

如果应用是由别的工具创建的，例如 `kubectl`、`fly deploy` 或 `docker run`，部署会被拒绝。想从此改用 `nsgo-deploy` 部署它，写一次它的名字：

```sh
nsgo-deploy plan production -adopt web   # 显示应用会失去什么，不做任何改动
nsgo-deploy apply production -adopt web
```

- 名字必须和应用在这个目标上的名字相同，否则命令会报错。所以留在脚本里的参数不会接管别的名字的应用。
- 请逐个字段看完计划。每一项被修改或移除的设置都会列出来，可能机密的值显示为 `[secret]`。
- 计划执行完后，它就和其他应用一样：不用再写这个参数，`rollback` 和 `destroy` 都可以用。如果执行到一半停下了，请带着这个参数再运行一次。
- `-adopt` 只能用于 `plan` 和 `apply`。`destroy` 从不删除没有先接管的应用。

保留什么、失去什么取决于平台：[Kubernetes](kubernetes.md#接管应用)、[Fly.io](fly.md#接管应用)、[Railway](railway.md#接管应用)、[Docker 服务器](docker-server.md#接管应用)。对 Argo CD，[没有什么需要接管](argo-cd.md)。

## 从 CI 部署

把平台的凭据和应用的密钥作为环境变量交给任务，再传入刚构建好的镜像：

```sh
nsgo-deploy apply production -yes -image "ghcr.io/acme/web@$DIGEST"
```

- 没有终端可以询问时，不加 `-yes`，`apply` 就不做任何改动。
- `-image` 为空会报错，所以构建步骤失败时不会部署文件里的旧镜像。
- `-image` 不修改文件。之后不带它的 `apply` 会部署文件里写的镜像。
- 对 Argo CD，任务还需要[访问 Git 仓库的权限](argo-cd.md#在-ci-里)。
- 对 Docker 服务器，要先提交它的 [`hostKey`](docker-server.md#主机密钥)。
- 同一个应用的两次部署同时进行时不会混在一起，其中一次会停下。请让 CI 逐个运行它们。

想在发布前审阅变更，可以在拉取请求的任务里运行 `nsgo-deploy plan production`。它需要同样的凭据。

## 退出码

| 退出码 | 含义 |
| --- | --- |
| 0 | 已完成，包括没有任何变更的情况 |
| 1 | 失败，或者你没有确认 |
| 2 | 命令、参数或目标写错了 |
| 3 | 变更已经做了，但还没有部署，因为它在等别的事情。只用于 Argo CD，例如拉取请求还没有合并 |

## 中途停下时

| 发生了什么 | 怎么办 |
| --- | --- |
| 计划生成后，线上状态变了 | 再运行一次，查看新的计划 |
| 你中断了 `apply` 或 `destroy` | 再运行一次。已做的变更不会撤销。在 Kubernetes 和 Railway 上，已经开始的发布会自己继续；在 Fly.io 和 Docker 服务器上，剩下的步骤要等再次运行时才会执行。使用 Argo CD 时，已经推送的提交会保留，Argo CD 会部署它 |
| 你中断了 `rollback` | 写上版本的名字再运行一次，提示信息里有这个名字 |
| 打印了 `Not deployed yet:`，退出码是 3 | 按提示处理，例如合并拉取请求。然后再运行同一条命令（`rollback` 没有写版本时，写上它打印的版本），它不会再改动什么，只等到应用健康 |
| 发布命令失败了 | 旧版本仍在运行。看提示信息里命令的最后几行输出，解决问题后再执行，它会[再次运行](project-file.md#发布命令) |
| 新版本没有变健康 | 看提示信息里的原因，然后修好应用再执行，或者回滚。在那之前运行的是什么，见[限制](limits.md#失败的版本) |
