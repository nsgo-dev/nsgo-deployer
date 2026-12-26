---
title: Argo CD
description: "Deploy an app that Argo CD manages: commit the new image to the Git repository Argo CD reads, and follow the rollout until it is healthy."
group: Platforms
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

This is for an app that Argo CD already deploys from Kustomize files or plain manifests. A deploy changes the app's image in the Git repository, and nothing else there. In the cluster it changes nothing itself: Argo CD does that. So there is nothing to take over first, whoever created the app, and `-adopt` is an error here.

The Application is found by the app's name, here `argocd/web`. [Settings](#settings) can name another one.

## How a deploy runs

`plan` reads the Application, clones the repository into a temporary folder and looks for the line that decides the image:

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

If that line is in a base that lies outside the Application's folder, the base stays as it is and the Application's own `kustomization.yaml` gets an `images` entry. If other workloads change with it, the plan names them.

`apply` then does this:

1. It commits the change and pushes it to the branch the Application follows, never by force.
2. It asks Argo CD to look at Git now.
3. It waits until Argo CD has synced the image, the new Pods are ready and the Application is healthy.

If somebody pushes another change meanwhile, the commit is made again on top of it. If somebody changed the same image, applying stops.

A tag that moved to another image is no change in Git, so give every version a tag of its own, or a digest.

## Sign in

The project file holds no credentials.

- **The cluster** is reached with your kubeconfig, [as for Kubernetes](kubernetes.md#sign-in).
- **The repository** is reached with your own `git`, version 2.29 or later: your SSH keys or credential helper, your name on the commit, and your signature if `commit.gpgsign` is on. Nobody can answer a question, so a key with a passphrase has to be in the SSH agent.
- **Pull requests** on github.com are opened with the login of the [`gh`](https://cli.github.com) tool.

The repository is cloned into the system's temporary folder. Settings that your Git configuration limits to a folder, with `includeIf "gitdir:…"`, do not apply there. Use `includeIf "hasconfig:remote.*.url:…"`, which needs git 2.36 or later and is ignored without a message by an older one, or the variables `GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_NAME` and `GIT_COMMITTER_EMAIL`. Your global Git hooks do not run.

### Rights in the cluster

| Resources | Rights | Without them |
| --- | --- | --- |
| Applications | `get` | Nothing works |
| Applications | `list` | The plan warns that it does not know whether other Applications read the same files |
| Applications | `patch` | The deploy waits until Argo CD looks at Git by itself, every few minutes |
| AppProjects | `get` | The plan warns that sync windows and the rule for signed commits are unknown |
| ImageUpdaters | `list` | The plan warns that an image updater may replace the version |
| Deployments, where the app runs | `get` | Nothing works |
| ReplicaSets and Pods, where the app runs | `list` | Status and releases fail, and a deploy may end with an error after its commit |
| Secrets, where the app runs | `get`, `list` | No logs, and no messages that could repeat a secret |
| Pod logs and Events, where the app runs | `get`, `list` | No logs, and the reason for a failure may be missing |

The Secrets are read only to hide their values in logs and messages.

`patch` on Applications is a strong right. Whoever has it can point an Application to other files, and Argo CD deploys them with its own rights. This tool uses it only to ask Argo CD to look at Git.

### In CI

The job needs a kubeconfig, `git` with write access to the repository, and a name for the commit:

```sh
git config --global user.name "Deploy bot"
git config --global user.email deploy-bot@example.com
nsgo-deploy apply production -yes -image "ghcr.io/acme/web@$DIGEST"
```

Exit code 3 says that the change is made and [waits for something](#when-a-deploy-fails-or-waits), such as a pull request to be merged.

## Settings

| Key | Meaning |
| --- | --- |
| `repository` | Required. The Git repository the Application deploys from, by `https` or `ssh`. It has to be the one the Application names, but may be written in another way, such as `https` where Argo CD uses `ssh` |
| `context` | The kubeconfig context; the current one when left out |
| `application` | The Application; the app's name when left out |
| `applicationNamespace` | Where the Application is; `argocd` when left out |
| `deployment` | The Deployment that runs the app; when left out, the one with the app's name, or the only one |
| `pullRequest` | `true` opens a [pull request](#pull-requests) instead of committing to the branch |

Of the app, only `name` and `image` are used. A plan warns about `env`, `secrets`, `command`, `releaseCommand`, `port`, `healthPath` and `replicas`: change those in the manifests. For a release command, add a Job there with the annotation `argocd.argoproj.io/hook: PreSync`.

Two targets for the same Deployment of one Application are refused. If one Application runs several, say `deployment` in each target. Staging and production in one cluster are two Applications, so say `application` in each target.

## Pull requests

With `pullRequest: true`, `apply` pushes a branch of its own and opens a pull request for it. It ends with `Not deployed yet:` and exit code 3. After the merge, run the same command again: it changes nothing and waits for the rollout.

On github.com this needs the `gh` tool, signed in. If the pull request of an earlier attempt is still open, the plan is empty and names it. On another host, or without `gh`, the branch is pushed and you open the pull request yourself.

If the project in Argo CD wants signed commits, the commit that the merge makes has to be signed with one of its keys.

## When a deploy fails or waits

Nothing is rolled back by itself, and the commit stays in Git.

| What happened | What the tool does | What to do |
| --- | --- | --- |
| The new Pods fail, or nothing moves for ten minutes | Ends with the reason and the last log lines | Roll back or deploy a fix |
| The sync fails | Ends with Argo CD's message. The old version usually still runs | Argo CD does not try this commit again. Roll back or deploy a fix |
| A hook after the rollout fails | Ends with Argo CD's message and says that the new version runs | Sync again in Argo CD, roll back or deploy a fix |
| Automated sync is off, or a sync window is closed or closes during the sync | Exit code 3 | Sync the Application in Argo CD, or wait for the window |
| Another sync runs and does not move for a minute | Exit code 3 | Terminate that sync in Argo CD; your commit follows |
| Argo CD does not look at Git for ten minutes | Exit code 3 | See whether Argo CD runs |

After exit code 3, run the same command again to wait for the rollout.

The Application has to be healthy in the end. If something in it was broken before the deploy already, only its Deployments decide. When you run the command again and Argo CD has begun with the change, it is not known what was broken before, so the deploy ends with an error unless the Application becomes healthy.

If Argo CD retries a failing sync without a limit, the wait ends ten minutes after the last progress. The first five retries count as progress.

## Roll back

```sh
nsgo-deploy releases production
nsgo-deploy rollback production web-6b51ae
```

Name the release: nothing in the cluster says which earlier one was healthy. Only after a failed sync, while the old version still runs, you can leave the name out: `rollback` then goes back to the release that runs, which `releases` marks with `*`, and so takes the failed version out of Git. If that ends with exit code 3, name the release when you run it again. In the desktop app, press **Roll back** beside that release.

A rollback is a new commit with the image of that release. Everything else in Git stays as it is today.

The releases are the Deployment's ReplicaSets, and Kubernetes keeps ten old ones unless the manifest sets `revisionHistoryLimit`.

## What it does not support

A plan for one of these ends with an error, before anything is changed:

- **Helm, plugins, several sources and the source hydrator.** Only Kustomize files and plain manifests from one Git repository are supported.
- **StatefulSets, DaemonSets and Argo Rollouts.** The app has to be a Deployment.
- **Other clusters.** The Application has to deploy into the cluster Argo CD runs in.
- **Images the Argo CD Image Updater manages.** It would replace the version again.
- **An Application that follows a tag or a commit** instead of a branch.
- **An image set outside the manifests,** in the Application itself or in an `.argocd-source` file.
- **An image from another repository.** Change its name in Git first, then deploy its versions from here.
- **Manifests that do not explain the image that runs,** for example because a JSON patch or a replacement sets it.

It also creates no Applications and removes none, so there is no `destroy`, and `replicas: 0` is an error.
