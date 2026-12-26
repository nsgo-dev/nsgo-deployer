---
title: Kubernetes
description: 用你已有的 kubeconfig 部署到集群的一个命名空间：一个 Deployment、一个 Service 和一个 Secret。
group: 平台
order: 8
---

```yaml
targets:
  staging:
    k8s: {context: staging, namespace: web}
```

命名空间必须已经存在。应用会成为一个与它同名的 Deployment；有 `port` 时加一个同名的 Service，有 `secrets` 时加一个 Secret。

同一个命名空间里的第二个目标，要写上自己的 [`name`](project-file.md#给目标单独的名字)。给已经部署过的目标换名字，会产生第二个 Deployment，旧的会继续运行。

## 登录

`nsgo-deploy` 使用 `KUBECONFIG` 里的文件，没有设置时用默认的 kubeconfig。两者都没有时，用它所在的集群，前提是目标没写 `context`。

用户或服务账户在命名空间里需要这些权限：

| 资源 | 权限 |
| --- | --- |
| Deployment、Service、Secret | 读和写 |
| ReplicaSet | 读和 patch |
| Pod 及其日志、Event | 读 |
| Job，应用写了 [`releaseCommand`](#发布命令) 时 | 读、创建、patch 和删除 |

## 设置

| 键 | 含义 |
| --- | --- |
| `context` | kubeconfig 的上下文；不写时用当前的 |
| `namespace` | 必须已经存在；不写时用上下文的 |
| `cpu` | CPU 请求，例如 `250m`。不设上限 |
| `memory` | 内存的请求和上限，例如 `256Mi` |
| `pullSecret` | 已有的镜像拉取 Secret，用于私有镜像 |
| `deploymentPatch` | 对 Deployment 的 strategic merge patch，用于[其他所有设置](#修改其他设置) |

如果副本数由自动扩缩器决定，项目文件里就不要写 `replicas`，这样会保持当前数量。

## 访问应用

在集群内部，Service 在应用的 `port` 上响应。在你的电脑上可以转发端口：

```sh
kubectl port-forward -n web service/web 8080:8080
```

需要公网地址时，请自己为这个 Service 加上 Ingress 或 Gateway 路由。

## 修改其他设置

`deploymentPatch` 会合并进 Deployment。容器按名字对应，应用的容器与应用同名：

```yaml
k8s:
  namespace: web
  deploymentPatch:
    spec:
      revisionHistoryLimit: 20
      template:
        spec:
          serviceAccountName: web
          containers:
            - name: web
              livenessProbe: {httpGet: {path: /healthz, port: 8080}}
```

它不能修改镜像、应用的变量或副本数；应用写了 [`command`](project-file.md#启动命令) 时，也不能修改 `args`。Kubernetes 里名为 `command` 的字段是入口程序，`deploymentPatch` 可以设置它。计划里，由它设置的值显示为 `[secret]`。

## 发布命令

[`releaseCommand`](project-file.md#发布命令) 在一个以应用命名的 Job 里运行，例如 `web-release-command`，结束后会被移除。它的 Pod 就是新版本的 Pod，包含 `deploymentPatch` 加上的全部内容，例如存储卷、服务账户或边车容器。不同之处是：

- 它没有探针和端口，应用的容器没有生命周期钩子，也没有 Service 和 Deployment 用来选择 Pod 的标签，也没有分散副本的规则。
- 只能由一个节点挂载的存储卷（例如 `ReadWriteOnce`）会让它无法启动，如果它被分到与正在运行的 Pod 不同的节点。这时部署会带着这个原因结束。
- 如果 NetworkPolicy 按标签 `nsgo-deployer/app` 允许应用访问数据库，它不包括在内。请同时允许 `nsgo-deployer/release-command: web`。

如果部署提示较早的命令仍在运行，而你知道它卡住了，请用 `kubectl delete job -n web web-release-command` 删除它。

## 回滚

回滚会恢复较早版本的整份 Pod 模板：镜像、启动命令、变量、端口、健康检查和其余设置。密钥用当前的值，副本数不变。

版本来自 Deployment 的 ReplicaSet。Kubernetes 保留十个旧的，除非用 `deploymentPatch` 设置了 `revisionHistoryLimit`。如果某个版本需要的密钥后来被你去掉了，它就不能恢复。

## 接管应用

`nsgo-deploy plan <target> -adopt <app>` 会显示[接管](command-line.md#接管应用)由别的工具创建的 Deployment 会改什么。同名的 Deployment 和 Service 会就地更新：

- 镜像、端口、健康检查和变量改为你的。你没有声明的都会保留：其他变量、存储卷、别的容器、标签，以及 Service 的类型。
- 写在 `secrets` 下又没有给值的变量，会沿用现有的值，并移到 Secret 里。
- 如果 Service 现在把流量发给别的 Pod，例如 StatefulSet 的 Pod，它会立即改为指向这个应用。应用就绪之前没有东西响应请求，计划会给出警告。
- 运行多个容器的 Deployment 必须有一个与应用同名的容器，或在 Pod 模板里写上注解 `kubectl.kubernetes.io/default-container`，否则不能接管。
- 原来创建它们的工具仍然能修改它们。请把它们从那个工具的文件里去掉，否则它会把自己的版本写回来。

## 它不会动的内容

- 别人在同一对象上设置的字段会保留，例如用 `kubectl` 加上的注解。
- 由别的工具创建的同名 Deployment 或 Service 会被拒绝，直到你[接管它](#接管应用)。由 Argo CD 或 Flux 管理的则始终会被拒绝。由 Argo CD 管理的应用请用 [Argo CD 目标](argo-cd.md)。
- `destroy` 删除 Deployment、Service 和应用的 Secret，命名空间会保留。
