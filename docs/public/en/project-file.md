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
| `name` | Required, unless every target has [its own](#a-name-for-a-target). 1 to 40 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen |
| `image` | Required. The container image; a digest is best, because a tag can move |
| `command` | The [command](#command) the container runs, in place of the image's own |
| `releaseCommand` | A [command that runs once](#release-command) before a new release starts, such as a database migration |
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

A target may also have `env`, which is added to the app's and wins over it, and `command`, `releaseCommand` and `replicas`, which replace the app's. Under an `argocd` target all four are an error.

### A name for a target

`name` in a target takes the place of the app's name there, by the same rules. Give one to staging if it goes to the same place as production:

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

Without it both targets would be one app, and a deploy to staging would replace production. A file with two targets for one app is therefore refused:

| Platform | Two targets are the same app if they have the same |
| --- | --- |
| Kubernetes | Name, `context` and `namespace` |
| Argo CD | `context`, `applicationNamespace`, Application and Deployment. The last two go by the name if `application` or `deployment` is left out |
| Fly.io | Name, in any organization or region |
| Railway | Name, `project` and `environment` |
| Docker server | Name, `host` and SSH `port` |

Only what the file says is compared, so the same place written in two ways is not noticed: a context or namespace left out and the current one by its name, two contexts for one cluster, a Railway environment by its name and by its ID, or a server by its name and by its address. Nor is it noticed that an Argo CD Application has only one Deployment, which a target without `deployment` then changes, whatever its name.

**A new name for a target that is deployed already makes a second app, and the old one keeps running.** The same goes for the app's own `name`. Run `nsgo-deploy destroy` for the target before you change the name, or remove the old app on the platform afterwards. With Argo CD nothing new is made: the name only says which Application and Deployment to look for, where `application` and `deployment` do not.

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

## Release command

A new version often needs a change in the database first. The release command makes it:

```yaml
app:
  name: web
  image: ghcr.io/acme/web:2.9.0
  releaseCommand: [bin/rails, db:migrate]
```

A deploy that makes a new release runs it once, with the new image, variables and secrets, in a container that gets no traffic. Only when it has ended with exit code 0 does the deploy start the new version. Its output is printed while it runs. If it fails or cannot start, the deploy stops with the exit code and the last lines, and the version that runs is left as it is.

It is written like [`command`](#command): a list that no shell reads, in place of the image's `CMD`, and `[]` on a target takes it away there.

- **It must be safe to repeat.** Every new release runs it, and so does a deploy that you repeat because something failed.
- **The old version has to work with the new schema.** It keeps running until it is replaced, and for longer if the deploy fails. Add columns first, and remove one only when no version that runs needs it.
- A rollback does not run it and does not undo what it did. The plan warns about that.
- A deploy without a new release does not run it. Changing only `replicas` or `releaseCommand` makes none. [Railway](railway.md#release-command) runs it more often.
- It may take as long as it needs. If you interrupt the deploy while it runs, the command is stopped and its container removed.
- If your computer went away while it ran, the next deploy removes what is left, or `destroy` does. A command that still runs is not stopped: a deploy refuses to start until it has ended.

If two deploys start from the same state, one runs the command and the other stops. That does not cover two apps or targets that share a database, two deploys that reach Railway at the same moment, or two first deploys to Fly.io if its servers take longer than usual to agree. Let your CI run deploys one after another, or use a migration tool that takes a lock in the database.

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
