---
title: Limits
description: What NSGo Deployer does not do, what happens to a release that fails, and what it refuses to touch.
group: Using NSGo Deployer
order: 7
---

## What it does not do

- **Build images.** Push one first, and name it by digest if you can. A tag that moved is seen as a change only on a Docker server.
- **Roll back by itself.** See [a release that fails](#a-release-that-fails).
- **Create volumes.** Files written in a container are gone with the next release.
- **Make an Ingress or a certificate on Kubernetes.** The Service is as far as it goes.
- **Log in to a registry for Fly.io.** It cannot deploy a private image from another registry there.
- **Stop an app on Railway or with Argo CD.** `replicas: 0` is an error there.
- **Change more than the image with Argo CD.** [What it does not support](argo-cd.md#what-it-does-not-support) there is a list of its own.

## A release that fails

`apply` ends with an error and the platform's reason. What runs until you act depends on the platform:

| Platform | Until you roll back or deploy again |
| --- | --- |
| Kubernetes | The failed release stays, and the old Pods it has not replaced yet keep serving |
| Argo CD | The commit stays in Git and the failed release in the cluster, and the old Pods it has not replaced yet keep serving. If the sync failed, the old version runs |
| Fly.io | Machines are updated one at a time, and the rest keep the old release. With a single Machine the app is down |
| Railway | The failed deployment stays. The one before it keeps serving if Railway had not switched to the new one |
| Docker server | The new containers are removed, and the old ones never stopped serving |

If the [release command](project-file.md#release-command) failed, the release never started, and the old version keeps serving on every platform. What the command did before it failed stays.

## What it refuses to touch

- **An app it did not create,** unless you [take it over](command-line.md#take-over-an-app). A target for Argo CD is the exception: it only changes apps that are there already.
- **An app that Argo CD or Flux manages,** with a Kubernetes target. They would revert the change. For Argo CD there is [a target of its own](argo-cd.md).
- **A Railway environment with staged changes.** Deploy or discard them in the dashboard first.
- **A Fly.io app with volumes or certificates, or a Railway service with a volume,** when you remove it.

## Removing an app

On Fly.io and Railway, `destroy` removes all of the app, with the secrets and variables others added, and on Railway its domains too. The plan lists them. On Kubernetes and a Docker server it removes only what it created. With Argo CD there is no `destroy`: remove the app in Git.

## APIs without a promise

- Railway marks the API that deploys use as experimental.
- Fly.io does not officially support its log API for other programs. Its logs go back about a week.
