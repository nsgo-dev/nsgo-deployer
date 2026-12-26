---
title: Introduction
description: Deploy a container image to Kubernetes, Fly.io, Railway or a plain Docker server, and see every change before it is made.
group: Using NSGo Deployer
order: 1
---

NSGo Deployer puts a container image you have already pushed onto Kubernetes, Fly.io, Railway or a Linux server with Docker. You describe the app once in `nsgo-deployer.yaml`, look at the plan, and apply it. An app that Argo CD already deploys is changed in the Git repository Argo CD reads.

```sh
nsgo-deploy plan production      # show what would change
nsgo-deploy apply production     # show it, ask, deploy, wait until healthy
nsgo-deploy rollback production  # go back to the last healthy release before this one
```

No version is released yet. [Install](install.md) says how to get it today.

## How it works

- **Plan first.** A deploy, a rollback and a removal each start as a list of resources with their old and new values. Nothing changes until you apply it.
- **State stays on the platform.** There is no state file, so any machine can plan the next deploy. After a failed or interrupted one, plan again to continue.
- **It stops rather than guess.** If the app changed on the platform after the plan was made, applying stops. An app that something else created is refused until you [take it over](command-line.md#take-over-an-app).
- **Nothing to install on the platform.** It calls each platform's own API, and reaches a Docker server over SSH. For Argo CD it uses your own `git`.

## Ways to use it

| | For |
| --- | --- |
| [Command line tool](command-line.md) | Terminals and CI |
| [Desktop app](desktop-app.md) | The same project files in a window, on macOS, Windows and Linux |
| [Go library](library.md) | Deploying from your own program |
| [`deployview`](embedding.md) | The app's main area as a view in your own [NSGo](https://github.com/nsgo-dev/nsgo) app |

## Where to start

1. [Install](install.md) the command line tool or the app.
2. [Getting Started](getting-started.md) deploys a small public image, updates it and rolls it back.
3. [Project File](project-file.md) lists every setting of the app and its targets.
4. The page of your platform has its credentials and settings: [Kubernetes](kubernetes.md), [Argo CD](argo-cd.md), [Fly.io](fly.md), [Railway](railway.md) or [Docker server](docker-server.md).
5. [Limits](limits.md) says what it does not do.

## License

NSGo Deployer is open source under the [Apache License 2.0](../../../LICENSE). It is not made or endorsed by Fly.io, Railway, Docker, or the Kubernetes and Argo projects; their names and marks are their own.
