---
title: Command Line & CI
description: The commands and flags of nsgo-deploy, its exit codes, and how to deploy from CI without a terminal.
group: Using NSGo Deployer
order: 5
---

`nsgo-deploy` reads `nsgo-deployer.yaml` in the current folder. Most commands take the name of a target:

```sh
nsgo-deploy apply production
```

## Commands

| Command | What it does |
| --- | --- |
| `plan <target>` | Shows what would change, and changes nothing |
| `apply <target>` | Shows the plan, asks, deploys and waits until healthy |
| `status <target>` | Shows what is running, its addresses and its problems |
| `releases <target>` | Lists the releases, newest first, with `*` at the current one |
| `rollback <target> [release]` | Goes back to an earlier release, after a plan and a question |
| `logs <target>` | Prints the app's logs |
| `destroy <target>` | Removes the app, after a plan and a question. On Fly.io and Railway that includes what others added to it. Not possible with Argo CD |
| `targets` | Lists the targets in the project file |
| `version` | Prints the version of the tool |

## Flags

They may stand before or after the target.

| Flag | For | Meaning |
| --- | --- | --- |
| `-f <file>` | All | Another project file |
| `-image <image>` | `plan`, `apply` | Deploy this image instead of the one in the file |
| `-adopt <app>` | `plan`, `apply` | [Take over an app](#take-over-an-app) that something else created |
| `-yes` | `apply`, `rollback`, `destroy` | Do not ask |
| `-follow` | `logs` | Keep printing new lines |
| `-since <duration>` | `logs` | Only lines newer than this, such as `10m` |

## Read a plan

```text
update Deployment/web
  spec.replicas: 5 -> 3  (changed outside nsgo-deploy)
  spec.template.spec.containers[web].env[LOG_LEVEL].value: debug -> info
```

- `create`, `update` and `delete` name a resource; the lines below it are fields with the old and the new value.
- `(changed outside nsgo-deploy)` marks a value that somebody changed since the last deploy. Applying the plan puts yours back.
- `[secret]` hides a value that is secret or may be.
- `Nothing to change.` means the platform already matches, or with Argo CD that Git does. `apply` still waits until the app is healthy.

## Roll back

```sh
nsgo-deploy releases production
nsgo-deploy rollback production            # the last healthy release before the current one
nsgo-deploy rollback production <release>  # this one
```

If the newest release failed and an older one still serves, `rollback` without a name brings that one back in full. Secrets keep today's values. What else goes back depends on the platform: [Kubernetes](kubernetes.md#roll-back), [Argo CD](argo-cd.md#roll-back), [Fly.io](fly.md#roll-back), [Railway](railway.md#roll-back), [Docker server](docker-server.md#roll-back).

With Argo CD nobody knows which earlier release was healthy, so there you name one, except [after a failed sync](argo-cd.md#roll-back). Without a name, `rollback` lists the newest ones and changes nothing.

## Take over an app

A deploy is refused if something else created the app, such as `kubectl`, `fly deploy` or `docker run`. To deploy it from now on with `nsgo-deploy`, name it once:

```sh
nsgo-deploy plan production -adopt web   # shows what the app would lose, and changes nothing
nsgo-deploy apply production -adopt web
```

- The name has to be the one the app has on that target. Otherwise the command ends with an error, so a flag left in a script never takes over an app of another name.
- Read the plan field by field. It names every setting that is changed or removed. Values that may be secret show as `[secret]`.
- Once the plan is applied, the app is like any other: leave the flag out, and `rollback` and `destroy` work. If the apply stopped half way, run it again with the flag.
- `-adopt` works only with `plan` and `apply`. `destroy` never removes an app that was not taken over first.

What stays and what goes depends on the platform: [Kubernetes](kubernetes.md#take-over-an-app), [Fly.io](fly.md#take-over-an-app), [Railway](railway.md#take-over-an-app), [Docker server](docker-server.md#take-over-an-app). With Argo CD there is [nothing to take over](argo-cd.md).

## Deploy from CI

Give the job the platform's credentials and the app's secrets as environment variables, then pass the image it has just built:

```sh
nsgo-deploy apply production -yes -image "ghcr.io/acme/web@$DIGEST"
```

- Without a terminal to ask in, `apply` changes nothing unless you pass `-yes`.
- An empty `-image` is an error, so a failed build step cannot deploy the older image in the file.
- `-image` does not change the file. A later `apply` without it deploys the image the file names.
- For Argo CD, the job also needs [access to the Git repository](argo-cd.md#in-ci).
- For a Docker server, commit its [`hostKey`](docker-server.md#host-key) first.
- Two deploys of one app at the same time do not mix: one of them stops. Let your CI run them one after another.

To review changes before they ship, run `nsgo-deploy plan production` in the pull request's job. It needs the same credentials.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Done; also when there was nothing to change |
| 1 | It failed, or you did not confirm |
| 2 | A wrong command, flag or argument |
| 3 | The change is made but not deployed yet, because it waits for something else. Only with Argo CD, for example until a pull request is merged |

## When it stops half way

| What happened | What to do |
| --- | --- |
| The live state changed since the plan was made | Run the command again to see the new plan |
| You interrupted `apply` or `destroy` | Run it again. Nothing is undone. On Kubernetes and Railway a rollout that started goes on by itself; on Fly.io and a Docker server the remaining steps wait for the next run. With Argo CD a commit that was pushed stays, and Argo CD deploys it |
| You interrupted `rollback` | Run it again with the release's name, which the message prints |
| It printed `Not deployed yet:` and ended with 3 | Do what the message says, such as merging the pull request. Then run the same command again, after `rollback` without a release with the name it printed: it changes nothing more and waits until the app is healthy |
| The release command failed | The old version still runs. Read the command's last lines in the message, fix the cause and apply again, which [runs it again](project-file.md#release-command) |
| The new release did not become healthy | Read the reason in the message, then fix the app and apply, or roll back. [Limits](limits.md#a-release-that-fails) says what runs until then |
