---
title: Railway
description: 部署到 Railway：在你已有的项目和环境里建一个服务，需要时有 Railway 域名。
group: 平台
order: 11
---

```yaml
targets:
  production:
    railway: {project: 1b4e28ba-2fa1-11d2-883f-0016d3cca427, environment: production, public: true}
```

项目和环境必须已经存在。应用会成为一个与它同名的服务，只在这个环境里。

如果 staging 和 production 是两个环境，名字可以相同。同一个环境里的第二个目标，要写上自己的 [`name`](project-file.md#给目标单独的名字)。给已经部署过的目标换名字，会产生第二个服务，旧的会继续运行。

## 登录

`nsgo-deploy` 按顺序尝试：

1. `RAILWAY_TOKEN`，用于一个项目的一个环境的令牌
2. `RAILWAY_API_TOKEN`，账户的令牌
3. `railway` 命令行工具的登录，来自 `railway login`

如果项目令牌属于目标之外的项目或环境，会被拒绝。

## 设置

| 键 | 含义 |
| --- | --- |
| `project` | 必填。项目的 ID |
| `environment` | 必填。环境的名字或 ID |
| `region` | 例如 `us-west2`；不写时保持当前区域，或用 Railway 的默认区域 |
| `public` | 给应用一个 Railway 域名。需要 `port`。之后关掉它，域名仍会保留，要到 Railway 上删除 |
| `registryUser` | 镜像仓库的用户，用于[私有镜像](project-file.md#私有镜像) |

## 回滚

只有镜像会恢复，变量、密钥和设置都保持现在的样子。

镜像与当前设置相同的版本不能选，因为没有东西可改。如果服务带有镜像仓库的登录，镜像在另一个仓库里的版本也不能选。

## 暂存的变更

如果环境里有在控制台做的、等待部署的变更，部署会被拒绝，因为 Railway 可能会把它们和你的变更一起发布。请先在控制台里部署或放弃它们。

## 它不会动的内容

- 由别的工具创建的服务，或由另一份 Railway 配置管理的服务，会被拒绝。
- 从仓库里的文件读取设置的服务会被拒绝，直到你去掉这项设置。
- 部署时，别人设置的变量会保留。
- `destroy` 会删除整个服务，包括这些变量和它的全部域名。带有存储卷的服务会被拒绝。

## 限制

- `replicas: 0` 会报错：Railway 的服务至少运行一个副本。
- 它用到了一个被 Railway 标为实验性的 API。
- Railway 会把变量或密钥里的 `${{…}}` 替换为另一个变量的值。密钥里有它时，计划会给出警告。
- 能查看变量的人都能在那里读到密钥。
