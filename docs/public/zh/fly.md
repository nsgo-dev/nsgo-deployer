---
title: Fly.io
description: 部署到 Fly.io：一个应用，每个副本一台 Machine，都在同一个区域，需要时有公网地址。
group: 平台
order: 10
---

```yaml
targets:
  production:
    fly: {org: acme, region: nrt, public: true}
    replicas: 3
```

首次部署会创建 Fly.io 应用。应用名是 Fly.io 所有用户共用的，别人已经占用的名字会被拒绝。每个副本是一台 Machine，依次叫 `web-1`、`web-2`。

因此 staging 和 production 要用两个名字，在两个组织里也一样。请给其中一个目标写上 [`name`](project-file.md#给目标单独的名字)：

```yaml
targets:
  production:
    fly: {org: acme, region: nrt, public: true}
  staging:
    name: web-staging
    fly: {org: acme, region: nrt, public: true}
```

给已经部署过的目标换名字，会产生第二个 Fly.io 应用，地址也不同。旧的会继续运行并产生费用，直到你删除它。

## 登录

`nsgo-deploy` 按顺序尝试：

1. `FLY_API_TOKEN`
2. `fly` 命令行工具的登录，来自 `fly auth login`

首次部署要创建应用，所以令牌必须有权在该组织里创建应用。

## 设置

| 键 | 含义 |
| --- | --- |
| `org` | 必填。组织的 slug；`personal` 是你自己的 |
| `region` | 必填。一个区域代码，例如 `nrt` |
| `cpus` | 每台 Machine 的 CPU 数；不写时保持当前数量，首次为 1 |
| `memoryMB` | 每台 Machine 的内存，256 的倍数；不写时保持当前大小，首次用 Fly.io 允许的最小值 |
| `public` | 在 `https://<name>.fly.dev` 提供应用。需要 `port` |
| `machinePatch` | 对 Machine 配置的 JSON merge patch，使用 Fly.io 的字段名，用于[其他所有设置](#修改其他设置) |

修改 `region` 会先在新区域创建 Machine，再移除旧的。

## 部署的过程

- 先创建新的 Machine，再逐台更新已有的。每一台健康后才处理下一台。
- 只有一台 Machine 的应用，更新时会中断几秒。把 `replicas` 设为 2 或更多可以避免。
- Fly.io 不会透露密钥的值，所以计划会列出每个你给了值的密钥。只有值是新的，Machine 才会重启。

## 发布命令

[`releaseCommand`](project-file.md#发布命令) 在一台单独的 Machine 上运行，例如 `web-release-command`，规格、变量和密钥与新版本相同。它没有服务、检查和存储卷，不会重启，结束后会被销毁。

- 写入密钥之后，Fly.io 才会告知它的值是不是新的。所以没有其他变更时，计划仍会列出发布命令；如果没有一个值是新的，部署就不运行它。
- 如果 `machinePatch` 设置了 `init.entrypoint`，运行的是那个程序，发布命令作为它的参数。
- 运行期间，这台 Machine 可能会出现在应用的私有 DNS 里。
- 与 `logs` 一样，它的输出只隐藏你在环境变量里设置了的密钥值，因为 Fly.io 不会返回密钥的值。

如果部署提示较早的命令仍在运行，而你知道它卡住了，请在 Fly.io 上销毁那台 Machine。

## 修改其他设置

```yaml
fly:
  org: acme
  region: nrt
  machinePatch:
    restart: {policy: on-failure}
```

它会整个替换列表：要改 `services` 里的一项，就要写出完整的列表。它不能修改镜像；应用写了 [`command`](project-file.md#启动命令) 时，也不能设置 `init.cmd` 或 `init.exec`。计划里从不显示由它设置的值。

如果 `machinePatch` 让 Machine 可以自己停止，例如用了 `autostop` 或 `schedule`，而部署时它正好停着，部署不会启动它。这时部署会成功，但并不知道这个版本能否工作；在弄清之前，`releases` 不会把它标为健康。

## 回滚

回滚会恢复较早版本的整份 Machine 配置：镜像、启动命令、变量、规格、服务和检查。密钥用当前的值，Machine 的数量不变。

版本来自 Fly.io 为每台 Machine 保留的历史。Machine 被移除后，它的历史也随之消失；镜像已从仓库里删除的版本不能恢复。

## 接管应用

`nsgo-deploy plan <target> -adopt <app>` 会显示[接管](command-line.md#接管应用)由 `fly deploy` 部署的应用会改什么：

- Machine 会逐台就地更新，换成你的镜像、变量和健康检查；打开 `public` 时还有 80 和 443 端口上的服务。其他服务都会去掉。
- 规格、存储卷和你没有声明的变量会保留，应用的密钥也会保留。
- 在别的区域的 Machine 会由新的代替，超出 `replicas` 的 Machine 会被移除，计划会列出只有那台 Machine 才有的设置。带有存储卷的不能换区域。
- 有多个进程组的应用，或 Machine 里运行多个容器的应用，不能接管。
- `fly deploy` 仍然能部署这个应用，并会换回它自己的版本，所以请不要再用它。

之后，`destroy` 会像对其他应用一样删除整个应用。

## 它不会动的内容

- 如果应用的 Machine 是别的工具（例如 `fly deploy`）创建的，会被拒绝，直到你[接管它](#接管应用)。已有的空应用可以使用。
- 接管之后，如果同一个进程组里又出现别人创建的 Machine，部署会停下，直到你用同样的方式接管它。在其他进程组里或不属于任何进程组的 Machine 不会被改动，计划会列出它们。所以，如果接管没有进程组的 Machine 时执行到一半停下了，请自己移除还没处理到的那些。
- 部署时，别人设置的密钥和变量会保留。
- `destroy` 会删除整个应用，也包括这些内容。带有存储卷、证书或别人的 Machine 的应用会被拒绝。

## 限制

- 它不支持登录镜像仓库，所以除了 Fly.io 自己的仓库，其他仓库里的镜像必须是公开的。
- 它不创建存储卷，一个应用只在一个区域运行。
- `logs` 大约能看到一周内的日志。它只隐藏你在环境变量里设置了的密钥值，因为 Fly.io 不会返回密钥的值。
