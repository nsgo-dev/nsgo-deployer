---
title: Project File
description: "Every setting of nsgo-deployer.yaml that all platforms share: the app, its command, its variables and secrets, its targets and private images."
group: Using NSGo Deployer
order: 4
---

`nsgo-deployer.yaml` describes one app and the places it is deployed to. Commit it: it holds the names of secrets, never their values.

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

An unknown key is an error, so a typo cannot drop a setting silently.

## app

| Key | Meaning |
| --- | --- |
| `name` | Required. 1 to 40 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen |
| `image` | Required. The container image; a digest is best, because a tag can move |
| `command` | The [command](#command) the container runs, in place of the image's own |
| `port` | The port the app listens on, also given to it as `PORT`. Leave it out for a worker |
| `healthPath` | An HTTP path that must answer with success before a release counts as [healthy](#health). Needs `port` |
| `env` | [Plain variables](#variables). Anyone who can read the deployment can read them |
| `secrets` | Names of [secrets](#secrets) |
| `replicas` | How many to run. Left out, it keeps the current count, or 1 at first. 0 stops the app, which Railway and Argo CD do not support |

A target for [Argo CD](argo-cd.md) uses only `name` and `image`. The manifests in Git say the rest, and a plan warns about what it leaves out.

## targets

A map from a name of your choice to one platform and its settings:

| Key | Settings |
| --- | --- |
| `k8s` | [Kubernetes](kubernetes.md#settings) |
| `argocd` | [Argo CD](argo-cd.md#settings) |
| `fly` | [Fly.io](fly.md#settings) |
| `railway` | [Railway](railway.md#settings) |
| `dockerhost` | [Docker server](docker-server.md#settings) |

A target may also have `env`, which is added to the app's and wins over it, and `command` and `replicas`, which replace the app's. Under an `argocd` target all three are an error.

## Command

One image can serve the web and run a worker. The worker says what to run instead:

```yaml
app:
  name: worker
  image: ghcr.io/acme/web:2.9.0
  command: [bundle, exec, sidekiq, -c, "5"]
```

It is a list with one argument per element, and a number needs quotes. No shell reads it, so `$NAME` and `&&` mean nothing in it. If you need them, start a shell: `command: [sh, -c, 'exec work --key "$API_KEY"']`.

- It replaces the `CMD` of the image and keeps its `ENTRYPOINT`. On [Railway](railway.md#command) it replaces both, and a plan warns about that.
- Without it the image's own command runs. If you take it out of the file, the next deploy goes back to that. A command that somebody else set on Kubernetes, Fly.io or Railway stays.
- `command: []` on a target goes back to the image's own command there, when the app has one.
- Plans show it, and anyone who can read the deployment can read it. Put a password into a [secret](#secrets) and not into the command.

## Variables

Put a name or value in quotes if YAML would not read it as text; without them it is an error.

```yaml
env:
  VERSION: "1.10"
  MODE: "0022"
  FEATURE: "yes"
  EMPTY: ""
  "N": "1"
```

A variable you take out of the file is removed by the next deploy. One that somebody else set on the platform stays.

## Secrets

The file lists the names, and `nsgo-deploy` reads each value from the environment variable of that name:

```sh
export DATABASE_URL=...
nsgo-deploy apply production
```

- One that is not set keeps the value already on the platform, so the first deploy needs them all.
- One that is set but empty is an error.
- A plan never shows a value, only `[secret]`.
- The [desktop app](desktop-app.md#connect-to-a-target) asks for the values instead of reading the environment.

[SECURITY.md](../../../SECURITY.md) says who can read a deployed secret on each platform.

## Health

A deploy ends when the new release is healthy, or fails when it does not get there.

| | With `healthPath` | Without it |
| --- | --- | --- |
| Kubernetes | A readiness probe on the path | Up for 10 seconds |
| Argo CD | The readiness probe in your manifests; see [Argo CD](argo-cd.md#how-a-deploy-runs) | The same |
| Fly.io | A health check on the path | Up for 10 seconds |
| Railway | Railway's health check on the path | Up for 75 seconds |
| Docker server | The path answers 200 to 299 | Up for 5 seconds and, with a `port`, `GET /` answers 200 to 299 |

## Private images

| Platform | How it gets the login |
| --- | --- |
| Kubernetes | [`pullSecret`](kubernetes.md#settings) names a Secret you made in the cluster |
| Argo CD | Your manifests in Git say it |
| Railway | [`registryUser`](railway.md#settings), with the password from the environment |
| Docker server | [`registry`](docker-server.md#settings), with the password from the environment |
| Fly.io | It takes none, so an image from another registry has to be public |

For Railway and a Docker server, `nsgo-deploy` reads two variables:

| Variable | Value |
| --- | --- |
| `REGISTRY_PASSWORD` | The password or token |
| `REGISTRY_SERVER` | The registry it belongs to, such as `ghcr.io`. Docker Hub when it is not set |

A password is refused for any other registry than the one you name. It passes through the Docker server, so there `DEPLOY_SSH_HOST` must be the target's `host` too. The desktop app asks for the password.
