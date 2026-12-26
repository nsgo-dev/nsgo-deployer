---
title: Docker Server
description: Deploy over SSH to a Linux server with Docker, without downtime and with Let's Encrypt certificates for your domains.
group: Platforms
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

Each release gets new containers next to the old ones. Once they are healthy, a shared [kamal-proxy](https://github.com/basecamp/kamal-proxy) switches the traffic over, and only then do the old ones go.

## What the server needs

- Linux with Docker 25 or newer
- SSH as `root`, or as a user who may use Docker, which is as good as root there
- `AllowTcpForwarding yes` or `local` in `sshd_config`. Alpine Linux ships with `no`
- Ports 80 and 443 free, for an app with a `port`

The first such app sets up the proxy, and removing the last app removes it again.

## Sign in

| Variable | Value |
| --- | --- |
| `DEPLOY_SSH_KEY_FILE` | The path of a private key |
| `DEPLOY_SSH_KEY_PASSPHRASE` | Its passphrase, if it is encrypted |
| `DEPLOY_SSH_PASSWORD` | A password, used without a key or when the key is not accepted |
| `DEPLOY_SSH_HOST` | The target's `host`. A password is refused for any other server |

The SSH agent and `~/.ssh` are not used.

### Host key

Until the file has the server's key, connecting stops before anything is sent:

```text
nsgo-deploy: the host key of box.example.com is not known: it sends SHA256:AmnTXR/neIFjuRaNhYucxC9amKTkQeGR+hk9Dx23AUo
If that is the fingerprint of your server, add this to the target's dockerhost settings:
  hostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBRxsX+UCqD9b1+wz+KUz17HV9nN0sMlxXDkMpi92Zhv"
```

Compare the fingerprint with the one the server itself shows, then add the line and commit it:

```sh
ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub   # on the server
```

## Settings

| Key | Meaning |
| --- | --- |
| `host` | Required. The server's name or address |
| `user` | Required. `root`, or a user who may use Docker |
| `port` | SSH port, 22 when left out |
| `hostKey` | The server's public key, see [host key](#host-key) |
| `domains` | Host names to serve, each with a Let's Encrypt certificate. DNS must point at the server first |
| `disableTLS` | Serve the domains over plain HTTP; a wildcard needs it |
| `registry` | `{server, username}` for a [private image](project-file.md#private-images); Docker Hub when `server` is left out |
| `memoryMB`, `cpus` | Limits per container; none when left out |
| `timeoutSeconds` | How long a release may take to become healthy, 60 when left out |

## Several apps on one server

Give each app its own domains. An app without any answers every name that no other app has, over plain HTTP, and only one app can do that. All apps share a Docker network, so they can reach each other.

For a second target on the same server, give it a [`name`](project-file.md#a-name-for-a-target) of its own. Changing the name of a target that is deployed already makes a second app, and the old one keeps running. It also keeps its domains, so a deploy under the new name with the same ones is refused until the old app is gone.

## Release command

The [`releaseCommand`](project-file.md#release-command) runs in a container named after the app, such as `web.release-command`, on the same network and with the same limits. It is removed at the end.

If a deploy says that an earlier command still runs, and you know that it hangs, remove it on the server with `docker rm -f web.release-command`.

## Roll back

A rollback brings back the image, command, variables, port and health path of one of up to five earlier releases. Domains and limits come from today's file, and secrets keep today's values.

## Take over an app

`nsgo-deploy plan <target> -adopt <app>` shows what [taking over](command-line.md#take-over-an-app) a container made with `docker run` or Docker Compose would change. Docker cannot change most settings of a container, so a new one replaces it:

- Its variables move to the new container. Everything else is gone unless your project file sets it: published ports, the command, networks, labels, limits, and files written inside the container. The plan lists these under `delete Container/<app>`, by the names `docker inspect` uses.
- The old container is removed only after the new one is healthy. One that publishes port 80 or 443 is in the way of the proxy, so an app with a `port` is refused until you stop publishing it.
- A container with a volume or a mounted folder cannot be taken over, because the containers here keep no data.
- `docker compose up` would make the old one again, so take it out of the Compose file.

## Good to know

- A tag that has moved in the registry is a change here, and the plan shows it.
- `healthPath` cannot have a query such as `?ready=1`.
- With `replicas: 0`, one stopped container keeps the secrets. `docker container prune` would delete it.
- Logs keep about 30 MB per container and go with it when a new release replaces it.
- A container with the app's name that something else created is refused until you [take it over](#take-over-an-app).
- Anyone who can use Docker on the server can read the secrets.
