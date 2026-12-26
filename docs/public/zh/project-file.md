---
title: 项目文件
description: nsgo-deployer.yaml 里各平台共用的全部设置：应用、启动命令、变量和密钥、目标，以及私有镜像。
group: 使用 NSGo Deployer
order: 4
---

`nsgo-deployer.yaml` 描述一个应用和它要部署到的地方。请把它提交到仓库：文件里只有密钥的名字，没有值。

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
    env: {LOG_LEVEL: debug}
  office:
    dockerhost: {host: box.example.com, user: deploy, domains: [web.example.com]}
```

不认识的键会报错，所以打错字不会让某个设置悄悄失效。

## app

| 键 | 含义 |
| --- | --- |
| `name` | 必填，除非每个目标都有[自己的名字](#给目标单独的名字)。1 到 40 个小写字母、数字和连字符，以字母开头，不能以连字符结尾 |
| `image` | 必填。容器镜像；最好写摘要（digest），因为标签指向的镜像会变 |
| `command` | 容器运行的[启动命令](#启动命令)，取代镜像自带的命令 |
| `releaseCommand` | 新版本启动前[只运行一次的命令](#发布命令)，例如数据库迁移 |
| `port` | 应用监听的端口，也会通过 `PORT` 传给应用。后台任务不用写 |
| `healthPath` | 一个 HTTP 路径，它返回成功后，版本才算[健康](#健康检查)。需要 `port` |
| `env` | [普通变量](#变量)。能查看部署的人都能看到它们 |
| `secrets` | [密钥](#密钥)的名字 |
| `replicas` | 运行几个副本。不写时保持当前数量，首次为 1。0 表示停止应用，Railway 和 Argo CD 不支持 |

[Argo CD](argo-cd.md) 的目标只用 `name` 和 `image`。其余内容由 Git 里的清单决定，被略过的设置会在计划里给出警告。

## targets

从你自取的名字到一个平台及其设置的映射：

| 键 | 设置 |
| --- | --- |
| `k8s` | [Kubernetes](kubernetes.md#设置) |
| `argocd` | [Argo CD](argo-cd.md#设置) |
| `fly` | [Fly.io](fly.md#设置) |
| `railway` | [Railway](railway.md#设置) |
| `dockerhost` | [Docker 服务器](docker-server.md#设置) |

目标里还可以写 `env`，它会并入应用的变量，同名时以目标的为准；也可以写 `command`、`releaseCommand` 和 `replicas`，它们会取代应用的设置。在 `argocd` 目标下写这四项会报错。

### 给目标单独的名字

目标里的 `name` 会在那里取代应用的名字，规则相同。如果 staging 和 production 部署到同一个地方，就给 staging 一个：

```yaml
app:
  name: web
targets:
  production:
    fly: {org: acme, region: nrt}
  staging:
    name: web-staging
    fly: {org: acme, region: nrt}
```

不写的话，两个目标就是同一个应用，部署 staging 会替换掉 production。所以，有两个目标指向同一个应用的文件会被拒绝：

| 平台 | 以下各项都相同时，两个目标是同一个应用 |
| --- | --- |
| Kubernetes | 名字、`context` 和 `namespace` |
| Argo CD | `context`、`applicationNamespace`、Application 和 Deployment；没写 `application` 或 `deployment` 时，它们就是目标使用的名字 |
| Fly.io | 名字，不论组织和区域 |
| Railway | 名字、`project` 和 `environment` |
| Docker 服务器 | 名字、`host` 和 SSH `port` |

比较的只是文件里写的内容，所以同一个地方的两种写法不会被发现：不写上下文或命名空间和写出当前那个的名字、指向同一个集群的两个上下文、Railway 环境的名字和 ID，或者服务器的名字和地址。如果一个 Argo CD Application 只有一个 Deployment，没写 `deployment` 的目标不论名字都会修改它，这也不会被发现。

**给已经部署过的目标换名字，会产生第二个应用，旧的会继续运行**。修改应用自己的 `name` 也一样。请在改名之前对这个目标运行 `nsgo-deploy destroy`，或者之后在平台上删除旧应用。Argo CD 不会产生新的应用：在 `application` 和 `deployment` 没有写明时，名字只用来找到对应的 Application 和 Deployment。

## 启动命令

同一个镜像既可以提供网页服务，也可以运行后台任务。后台任务要写明改为运行什么：

```yaml
app:
  name: worker
  image: ghcr.io/acme/web:2.9.0
  command: [bundle, exec, sidekiq, -c, "5"]
```

它是一个列表，每个元素是一个参数，数字要加引号。它不经过 shell，所以 `$NAME` 和 `&&` 在里面没有特殊含义。需要它们时，请启动一个 shell：`command: [sh, -c, 'exec work --key "$API_KEY"']`。

- 它取代镜像的 `CMD`，保留 `ENTRYPOINT`。在 [Railway](railway.md#启动命令) 上两者都会被取代，计划会给出警告。
- 不写时运行镜像自带的命令。从文件里去掉后，下次部署会恢复为镜像自带的命令。别人在 Kubernetes、Fly.io 或 Railway 上设置的命令会保留。
- 应用写了命令时，在目标里写 `command: []`，那里就恢复为镜像自带的命令。
- 计划会显示它，能查看部署的人也都能看到它。密码请放进[密钥](#密钥)，不要写在命令里。

## 发布命令

新版本往往需要先修改数据库。这件事由发布命令来做：

```yaml
app:
  name: web
  image: ghcr.io/acme/web:2.9.0
  releaseCommand: [bin/rails, db:migrate]
```

产生新版本的部署会运行它一次，用的是新的镜像、变量和密钥，所在的容器不接收流量。它以退出码 0 结束之后，部署才会启动新版本。运行期间会打印它的输出。如果它失败或无法启动，部署就此停止，并给出退出码和最后几行输出，正在运行的版本保持原样。

写法与 [`command`](#启动命令) 相同：一个不经过 shell 的列表，取代镜像的 `CMD`；在目标里写 `[]`，那里就不运行它。

- **它必须可以重复运行**：每个新版本都会运行它，因为失败而重做的部署也会再运行一次。
- **旧版本必须能配合新的表结构工作**：旧版本会一直运行到被替换为止，部署失败时还会更久。请先增加列，等正在运行的版本都不再需要某一列时再删除它。
- 回滚不会运行它，也不会撤销它做过的修改。计划会给出警告。
- 没有产生新版本的部署不会运行它。只改 `replicas` 或 `releaseCommand` 不会产生新版本。[Railway](railway.md#发布命令) 会更频繁地运行它。
- 它需要多久就可以运行多久。在它运行时中断部署，命令会被停止，它的容器会被移除。
- 如果它运行时你的电脑断开了，留下的内容由下一次部署或 `destroy` 清除。仍在运行的命令不会被停止：在它结束之前，部署会拒绝开始。

如果两次部署从同一个状态开始，只有一次会运行它，另一次会停下。这不包括：两个应用或两个目标共用一个数据库、两次部署同时到达 Railway，以及 Fly.io 的服务器比平时更慢达成一致时的两次首次部署。请让 CI 依次运行部署，或使用会在数据库里加锁的迁移工具。

## 变量

如果 YAML 不会把某个名字或值当作文本，就要加引号，否则会报错。

```yaml
env:
  VERSION: "1.10"
  MODE: "0022"
  FEATURE: "yes"
  EMPTY: ""
  "N": "1"
```

从文件里去掉的变量，下次部署时会被删除。别人在平台上设置的变量会保留。

## 密钥

文件里只列名字，`nsgo-deploy` 从同名的环境变量读取值：

```sh
export DATABASE_URL=...
nsgo-deploy apply production
```

- 没有设置的密钥沿用平台上已有的值，所以首次部署要全部设置。
- 设置了但为空会报错。
- 计划里从不显示值，只显示 `[secret]`。
- [桌面应用](desktop-app.md#连接目标)不读环境变量，而是让你填写这些值。

部署后的密钥在各平台上谁能读到，见 [SECURITY.md](../../../SECURITY.md)（英文）。

## 健康检查

新版本健康后部署才算完成，没能达到则失败。

| | 有 `healthPath` | 没有 |
| --- | --- | --- |
| Kubernetes | 对该路径的就绪探针 | 持续运行 10 秒 |
| Argo CD | 你的清单里的就绪探针，见 [Argo CD](argo-cd.md#部署的过程) | 同左 |
| Fly.io | 对该路径的健康检查 | 持续运行 10 秒 |
| Railway | Railway 对该路径的健康检查 | 持续运行 75 秒 |
| Docker 服务器 | 该路径返回 200 到 299 | 持续运行 5 秒；有 `port` 时，`GET /` 还要返回 200 到 299 |

## 私有镜像

| 平台 | 登录信息从哪里来 |
| --- | --- |
| Kubernetes | [`pullSecret`](kubernetes.md#设置) 指定你在集群里建好的 Secret |
| Argo CD | 由 Git 里的清单指定 |
| Railway | [`registryUser`](railway.md#设置)，密码来自环境变量 |
| Docker 服务器 | [`registry`](docker-server.md#设置)，密码来自环境变量 |
| Fly.io | 不支持登录，所以其他仓库里的镜像必须是公开的 |

对 Railway 和 Docker 服务器，`nsgo-deploy` 读取两个变量：

| 变量 | 值 |
| --- | --- |
| `REGISTRY_PASSWORD` | 密码或令牌 |
| `REGISTRY_SERVER` | 密码所属的镜像仓库，例如 `ghcr.io`。没有设置时是 Docker Hub |

密码不会发给你指定之外的镜像仓库。它会经过 Docker 服务器，所以在那里还要把 `DEPLOY_SSH_HOST` 设为目标的 `host`。桌面应用会让你填写密码。
