---
title: Docker 服务器
description: 通过 SSH 部署到装有 Docker 的 Linux 服务器，不中断服务，并为你的域名申请 Let's Encrypt 证书。
group: 平台
order: 12
---

```yaml
targets:
  office:
    dockerhost:
      host: box.example.com
      user: deploy
      hostKey: "ssh-ed25519 AAAA…"
      domains: [web.example.com]
```

每个版本都在旧容器旁边启动新容器。新容器健康后，共用的 [kamal-proxy](https://github.com/basecamp/kamal-proxy) 才把流量切过去，然后旧容器才会移除。

## 服务器需要什么

- 装有 Docker 25 或更新版本的 Linux
- 以 `root` 通过 SSH 登录，或以有权使用 Docker 的用户登录，后者在那里等同于 root
- `sshd_config` 里的 `AllowTcpForwarding` 是 `yes` 或 `local`。Alpine Linux 默认是 `no`
- 应用有 `port` 时，80 和 443 端口空闲

第一个这样的应用会装好代理，删除最后一个应用时代理也会移除。

## 登录

| 变量 | 值 |
| --- | --- |
| `DEPLOY_SSH_KEY_FILE` | 私钥的路径 |
| `DEPLOY_SSH_KEY_PASSPHRASE` | 私钥加密时的口令 |
| `DEPLOY_SSH_PASSWORD` | 密码，在没有私钥或私钥不被接受时使用 |
| `DEPLOY_SSH_HOST` | 目标的 `host`。密码不会发给其他服务器 |

不使用 SSH agent 和 `~/.ssh`。

### 主机密钥

文件里还没有服务器的公钥时，连接会在发送任何内容之前停下：

```text
nsgo-deploy: the host key of box.example.com is not known: it sends SHA256:AmnTXR/neIFjuRaNhYucxC9amKTkQeGR+hk9Dx23AUo
If that is the fingerprint of your server, add this to the target's dockerhost settings:
  hostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBRxsX+UCqD9b1+wz+KUz17HV9nN0sMlxXDkMpi92Zhv"
```

把指纹与服务器本身显示的核对，然后加上这一行并提交：

```sh
ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub   # 在服务器上运行
```

## 设置

| 键 | 含义 |
| --- | --- |
| `host` | 必填。服务器的名字或地址 |
| `user` | 必填。`root`，或有权使用 Docker 的用户 |
| `port` | SSH 端口，不写时是 22 |
| `hostKey` | 服务器的公钥，见[主机密钥](#主机密钥) |
| `domains` | 要提供服务的域名，每个都会申请 Let's Encrypt 证书。DNS 要先指向这台服务器 |
| `disableTLS` | 用普通 HTTP 提供这些域名；通配符域名需要它 |
| `registry` | `{server, username}`，用于[私有镜像](project-file.md#私有镜像)；不写 `server` 时是 Docker Hub |
| `memoryMB`、`cpus` | 每个容器的上限；不写时没有上限 |
| `timeoutSeconds` | 一个版本最多用多久变健康，不写时是 60 |

## 一台服务器上的多个应用

给每个应用各自的域名。没有域名的应用会用普通 HTTP 响应其他应用都没有占用的名字，这样的应用只能有一个。所有应用在同一个 Docker 网络里，可以互相访问。

同一台服务器上的第二个目标，要写上自己的 [`name`](project-file.md#给目标单独的名字)。给已经部署过的目标换名字，会产生第二个应用，旧的会继续运行。旧应用还占着它的域名，所以在它被删除之前，用新名字部署同样的域名会被拒绝。

## 发布命令

[`releaseCommand`](project-file.md#发布命令) 在一个以应用命名的容器里运行，例如 `web.release-command`，网络和上限与应用相同，结束后会被移除。

如果部署提示较早的命令仍在运行，而你知道它卡住了，请在服务器上用 `docker rm -f web.release-command` 移除它。

## 回滚

回滚会恢复较早版本的镜像、启动命令、变量、端口和健康检查路径，最多往前五个版本。域名和上限来自现在的文件，密钥用当前的值。

## 接管应用

`nsgo-deploy plan <target> -adopt <app>` 会显示[接管](command-line.md#接管应用)用 `docker run` 或 Docker Compose 创建的容器会改什么。Docker 不能修改容器的大多数设置，所以会用新的容器代替它：

- 它的变量会移到新容器里。其余的设置，除非项目文件里写了，都会失去：发布的端口、命令、网络、标签、上限，以及写在容器里的文件。计划在 `delete Container/<app>` 下列出它们，用的是 `docker inspect` 里的名字。
- 新容器健康之后才会移除旧容器。发布了 80 或 443 端口的旧容器会挡住代理，所以带有 `port` 的应用会被拒绝，直到你不再发布这些端口。
- 带有存储卷或挂载目录的容器不能接管，因为这里的容器不保存数据。
- `docker compose up` 会把旧容器再建出来，所以请把它从 Compose 文件里去掉。

## 需要知道的

- 在这里，标签在镜像仓库里指向的镜像变了就是变更，计划会显示出来。
- `healthPath` 不能带 `?ready=1` 这样的查询。
- `replicas: 0` 时，会留下一个停止的容器来保存密钥。`docker container prune` 会把它删掉。
- 每个容器大约保留 30 MB 日志，新版本替换它时日志也随之删除。
- 由别的工具创建的同名容器会被拒绝，直到你[接管它](#接管应用)。
- 在服务器上有权使用 Docker 的人都能读到密钥。
