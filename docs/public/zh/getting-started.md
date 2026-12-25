---
title: 快速开始
description: 用一个项目文件和几条命令，部署一个小的公开镜像，更新它，回滚，再删除。
group: 使用 NSGo Deployer
order: 3
---

这里部署的是 [`traefik/whoami`](https://hub.docker.com/r/traefik/whoami)，一个公开镜像，它会返回每个请求的详细信息。你需要[命令行工具](install.md)，以及四种平台之一的账户、集群或服务器。

## 描述应用

在一个空文件夹里，把下面的内容保存为 `nsgo-deployer.yaml`：

```yaml
app:
  name: hello
  image: docker.io/traefik/whoami:v1.10.4
  port: 80
  healthPath: /health

targets:
  production:
    k8s: {namespace: default}
```

用其他平台时，替换最后一行：

| 平台 | 最后一行 | 登录方式 |
| --- | --- | --- |
| [Kubernetes](kubernetes.md#登录) | `k8s: {namespace: default}` | 你的 kubeconfig |
| [Fly.io](fly.md#登录) | `fly: {org: personal, region: nrt, public: true}` | `fly auth login` 或 `FLY_API_TOKEN` |
| [Railway](railway.md#登录) | `railway: {project: <项目 ID>, environment: production, public: true}` | `railway login` 或 `RAILWAY_TOKEN` |
| [Docker 服务器](docker-server.md#登录) | `dockerhost: {host: box.example.com, user: root}` | `DEPLOY_SSH_KEY_FILE` |

- Fly.io 的应用名是所有用户共用的，在那里请另取一个名字，不要用 `hello`。
- 第一次连接 Docker 服务器时会停下来，并打印要写进文件的[主机密钥](docker-server.md#主机密钥)。

## 查看计划

```sh
nsgo-deploy plan production
```

它列出将要创建的内容，不做任何改动。在 Kubernetes 上的输出（有删减）：

```text
target: Kubernetes context my-cluster at https://127.0.0.1:6443, namespace default
warning: image docker.io/traefik/whoami:v1.10.4 is a tag, which can move; pin it by digest so that every release and rollback runs what you tested
create Service/hello
  …
create Deployment/hello
  …
  spec.template.spec.containers[hello].image: docker.io/traefik/whoami:v1.10.4
  spec.template.spec.containers[hello].readinessProbe.httpGet.path: /health
```

留意 `target:` 这一行，它写明会部署到哪里。

## 执行

```sh
nsgo-deploy apply production
```

它再次显示计划，询问 `Apply these changes? [y/N]`，然后执行变更并等到应用健康。之后可以查看应用：

```sh
nsgo-deploy status production
nsgo-deploy logs production -follow
```

应用有公网地址时，`status` 会打印出来。在 Kubernetes 上要转发一个端口，再打开 `http://localhost:8080`：

```sh
kubectl port-forward service/hello 8080:80
```

## 更新和回滚

把文件里的镜像改为 `docker.io/traefik/whoami:v1.11.0`，再执行一次。这次的计划只有不同的部分：

```text
update Deployment/hello
  spec.template.metadata.annotations.nsgo-deployer/release: 20261225-130820-mr85zt -> 20261225-130821-2b4wsr
  spec.template.spec.containers[hello].image: docker.io/traefik/whoami:v1.10.4 -> docker.io/traefik/whoami:v1.11.0
```

回到前一个版本，同样先显示计划再确认：

```sh
nsgo-deploy rollback production
```

`releases` 列出可以回到哪些版本。文件里写的仍是 v1.11.0，所以下一次 `apply` 又会部署它。

## 删除

```sh
nsgo-deploy destroy production
```

接下来，参照[项目文件](project-file.md)为你自己的应用写一份，或者[从 CI 部署](command-line.md#从-ci-部署)。
