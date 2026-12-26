---
title: Argo CD
description: 部署由 Argo CD 管理的应用：把新镜像提交到 Argo CD 读取的 Git 仓库，并跟踪发布，直到应用健康。
group: 平台
order: 9
---

```yaml
app:
  name: web
  image: ghcr.io/acme/web:2.9.0

targets:
  production:
    argocd: {repository: git@github.com:acme/deploy.git, context: prod}
```

它用于 Argo CD 已经在部署的应用，清单可以是 Kustomize 文件或普通清单。部署只修改 Git 仓库里这个应用的镜像，别的都不动。它自己不修改集群，那是 Argo CD 的事。所以不管应用是谁创建的，都不需要先接管，`-adopt` 在这里会报错。

Application 按应用的名字查找，这里是 `argocd/web`。可以在[设置](#设置)里写另一个。

## 部署的过程

`plan` 读取 Application，把仓库克隆到临时目录，找到决定镜像的那一行：

```text
target: Argo CD application argocd/web, Kubernetes context prod at https://prod.example.com, repository github.com/acme/deploy
warning: ghcr.io/acme/web:2.9.0 is a tag, and a tag can move; use a digest to always get the same image
update File/apps/web/kustomization.yaml
  images[ghcr.io/acme/web].newTag: 2.8.1 -> 2.9.0
create Commit/main
  repository: git@github.com:acme/deploy.git
  author: Ann <ann@example.com>
  signed: no
  message: Deploy web 2.9.0
```

如果那一行在 Application 目录之外的 base 里，base 保持不变，改为在 Application 自己的 `kustomization.yaml` 里加一个 `images` 条目。如果有别的工作负载会一起改变，计划会列出它们。

`apply` 接着：

1. 提交变更，推送到 Application 跟随的分支，从不强制推送。
2. 让 Argo CD 立即查看 Git。
3. 一直等到 Argo CD 同步了镜像、新的 Pod 就绪、Application 健康。

如果这期间有人推送了别的变更，会在它之上重新提交。如果有人改了同一个镜像，就停下来。

标签改指另一个镜像，在 Git 里不算变更。所以请给每个版本一个自己的标签，或者用摘要。

## 登录

项目文件里没有凭据。

- **集群**通过你的 kubeconfig 访问，[与 Kubernetes 相同](kubernetes.md#登录)。
- **仓库**通过你自己的 `git` 访问，需要 2.29 或更新版本：用你的 SSH 密钥或凭据助手，提交上是你的名字；`commit.gpgsign` 打开时还有你的签名。过程中没有人能回答提问，所以带口令的密钥要先放进 SSH agent。
- **拉取请求**在 github.com 上用 [`gh`](https://cli.github.com) 工具的登录来创建。

仓库会克隆到系统的临时目录。Git 配置里用 `includeIf "gitdir:…"` 限定在某个目录的设置，在那里不生效。请改用 `includeIf "hasconfig:remote.*.url:…"`（需要 git 2.36 或更新版本，更旧的会忽略它而不提示），或环境变量 `GIT_AUTHOR_NAME`、`GIT_AUTHOR_EMAIL`、`GIT_COMMITTER_NAME` 和 `GIT_COMMITTER_EMAIL`。你的全局 Git 钩子不会运行。

### 集群里的权限

| 资源 | 权限 | 没有时 |
| --- | --- | --- |
| Application | `get` | 什么都做不了 |
| Application | `list` | 计划会警告：不知道有没有别的 Application 读取同样的文件 |
| Application | `patch` | 部署会等到 Argo CD 自己查看 Git，它每隔几分钟看一次 |
| AppProject | `get` | 计划会警告：不知道同步窗口和对提交签名的要求 |
| ImageUpdater | `list` | 计划会警告：镜像更新器可能会替换这个版本 |
| 应用所在处的 Deployment | `get` | 什么都做不了 |
| 应用所在处的 ReplicaSet 和 Pod | `list` | 看不了状态和版本，部署可能在提交之后以错误结束 |
| 应用所在处的 Secret | `get`、`list` | 看不了日志，可能含有密钥的消息也不会显示 |
| 应用所在处的 Pod 日志和 Event | `get`、`list` | 看不了日志，失败时可能缺少原因 |

读取 Secret 只是为了在日志和消息里隐藏它们的值。

对 Application 的 `patch` 是很大的权限。有它的人可以让 Application 指向别的文件，Argo CD 会用自己的权限去部署。这个工具只用它来让 Argo CD 查看 Git。

### 在 CI 里

任务需要 kubeconfig、对仓库有写权限的 `git`，以及提交用的名字：

```sh
git config --global user.name "Deploy bot"
git config --global user.email deploy-bot@example.com
nsgo-deploy apply production -yes -image "ghcr.io/acme/web@$DIGEST"
```

退出码 3 表示变更已经写入，但还在[等待别的事情](#部署失败或等待时)，例如等拉取请求合并。

## 设置

| 键 | 含义 |
| --- | --- |
| `repository` | 必填。Application 所用的 Git 仓库，用 `https` 或 `ssh` 访问。必须与 Application 里的是同一个，但写法可以不同，例如 Argo CD 用 `ssh`，这里用 `https` |
| `context` | kubeconfig 的上下文；不写时用当前的 |
| `application` | Application 的名字；不写时与应用同名 |
| `applicationNamespace` | Application 所在的命名空间；不写时是 `argocd` |
| `deployment` | 运行应用的 Deployment；不写时用与应用同名的，或者唯一的那个 |
| `pullRequest` | 设为 `true` 时打开[拉取请求](#拉取请求)，而不是直接提交到分支 |

应用的设置里只用到 `name` 和 `image`。写了 `env`、`secrets`、`command`、`releaseCommand`、`port`、`healthPath` 或 `replicas` 时，计划会给出警告：这些请在清单里修改。需要发布命令时，请在清单里加一个带注解 `argocd.argoproj.io/hook: PreSync` 的 Job。

两个目标指向同一个 Application 的同一个 Deployment 时会被拒绝。如果一个 Application 有多个 Deployment，请在每个目标里写上 `deployment`。同一个集群里的 staging 和 production 是两个 Application，请在每个目标里写上 `application`。

## 拉取请求

设置 `pullRequest: true` 后，`apply` 会推送一个单独的分支，并为它打开拉取请求，然后以 `Not deployed yet:` 和退出码 3 结束。合并之后再运行同样的命令：它不再修改什么，只等待发布完成。

在 github.com 上，这需要已经登录的 `gh` 工具。如果之前打开的拉取请求还没有合并，计划是空的，并给出它的地址。在别的站点，或者没有 `gh` 时，它只推送分支，拉取请求由你自己打开。

如果 Argo CD 的项目要求提交有签名，合并产生的那个提交必须用项目里的某个密钥签名。

## 部署失败或等待时

它不会自动回滚，提交会留在 Git 里。

| 发生了什么 | 工具怎么做 | 你要做什么 |
| --- | --- | --- |
| 新的 Pod 失败，或十分钟没有任何进展 | 以错误结束，给出原因和最后几行日志 | 回滚，或部署修复后的版本 |
| 同步失败 | 以错误结束，给出 Argo CD 的消息。通常旧版本仍在运行 | Argo CD 不会再试这个提交。回滚，或部署修复后的版本 |
| 发布完成之后运行的钩子失败 | 以错误结束，给出 Argo CD 的消息，并说明新版本正在运行 | 在 Argo CD 里再同步一次，回滚，或部署修复后的版本 |
| 自动同步关闭、不在同步窗口内，或窗口在同步途中关闭 | 退出码 3 | 在 Argo CD 里同步这个 Application，或等到窗口打开 |
| 另一个同步正在进行，一分钟没有进展 | 退出码 3 | 在 Argo CD 里终止那个同步，之后就轮到你的提交 |
| Argo CD 十分钟没有查看 Git | 退出码 3 | 检查 Argo CD 是否在运行 |

以退出码 3 结束后，再运行同样的命令，就会等待发布完成。

最后 Application 必须是健康的。如果它在部署之前就有别的部分出了问题，是否成功只看它的 Deployment。如果再次运行命令时 Argo CD 已经开始处理这个变更，就无法知道之前有什么问题：这时除非 Application 变为健康，否则部署以错误结束。

如果 Argo CD 不限次数地重试失败的同步，最后一次有进展之后十分钟就不再等待。前五次重试算作进展。

## 回滚

```sh
nsgo-deploy releases production
nsgo-deploy rollback production web-6b51ae
```

必须写明版本，因为集群里没有记录以前哪个版本是健康的。只有在同步失败、旧版本仍在运行时可以不写：这时 `rollback` 回到正在运行的版本，也就是 `releases` 用 `*` 标出的那个，从而把失败的版本从 Git 里撤下。如果它以退出码 3 结束，再次运行时请写明版本。在桌面应用里，按那个版本旁边的**回滚**。

回滚是一个新的提交，写回那个版本的镜像。Git 里的其他内容都保持现在的样子。

版本来自 Deployment 的 ReplicaSet。Kubernetes 保留十个旧的，除非清单里设置了 `revisionHistoryLimit`。

## 不支持的内容

遇到下面这些情况，计划会以错误结束，不会有任何改动：

- **Helm、插件、多个来源和 source hydrator**：只支持来自一个 Git 仓库的 Kustomize 文件和普通清单。
- **StatefulSet、DaemonSet 和 Argo Rollouts**：应用必须是 Deployment。
- **别的集群**：Application 必须部署到 Argo CD 所在的集群。
- **由 Argo CD Image Updater 管理的镜像**：它会把版本再换掉。
- **跟随标签或某个提交的 Application**：必须跟随分支。
- **写在清单之外的镜像**，例如写在 Application 里或 `.argocd-source` 文件里。
- **另一个仓库的镜像**：请先在 Git 里修改镜像的名字，再从这里部署它的版本。
- **清单解释不了正在运行的镜像**，例如镜像由 JSON patch 或 replacement 设置。

它不创建也不删除 Application，所以没有 `destroy`，`replicas: 0` 会报错。
