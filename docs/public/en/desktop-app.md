---
title: Desktop App
description: Open a project, sign in to its platforms, review and apply a plan, and read releases and logs in the NSGo Deployer app.
group: Using NSGo Deployer
order: 6
---

The app opens the same `nsgo-deployer.yaml` files as the command line tool and shows each target with its state, releases and logs. It is in English and Simplified Chinese. [Install](install.md#desktop-app) says how to run it.

![The app showing the plan of a deploy: the image, a replica count changed outside, and two variables](../../images/screenshot-en.png)

## Open or make a project

- **Open Project…** adds one or more existing project files to the list.
- **New Project…** writes a file with one app and one target from a form. For settings the form does not have, such as variables and secrets, choose **Open in Editor** and see [Project File](project-file.md).

The app reads a changed file again when you come back to its window. **Remove from List** leaves the file where it is.

## Connect to a target

Select a target. The app connects, or asks first if it has no credentials for it:

| Platform | What you give |
| --- | --- |
| Kubernetes | Nothing, or another kubeconfig than kubectl's default |
| Argo CD | The same as for Kubernetes. The repository is reached with your own [`git`](argo-cd.md#sign-in) |
| Fly.io | A login in the browser, the `fly` tool's login, or an access token |
| Railway | A login in the browser, the `railway` tool's login, a project token, or an account token |
| Docker server | A private key and its passphrase, or a password |

- Type the app's own secrets under **Secrets for the next deploy**. An empty field keeps the value on the platform, so fill them all in before the first deploy.
- If the app connected without asking, or to change something later, press the key button, **Connection**.
- For a Docker server, compare the fingerprint with the one on the server itself before you accept it.
- If a kubeconfig signs in with a program, the app shows the command and asks before it runs it.

The credentials stay in the keychain on macOS, the Credential Manager on Windows and the Secret Service on Linux. One that cannot be saved there, such as a long private key on Windows, is kept until you quit, and the app says so. The app's own secrets are only in memory and gone when you quit.

## Deploy

1. Press **Review changes**. The app plans the deploy and changes nothing.
2. Read the warnings, the old and new values, and the destination beside the button. The braces button shows the object sent to the platform.
3. Press **Apply**, and follow the steps until the app is healthy.

**Stop** ends the wait and undoes nothing. Choose **Plan again** to continue. If you quit during a deploy, the app asks first.

To deploy another image, change it in the project file; the app has no field for it.

## Take over an app

If something else created the app, such as `kubectl` or `fly deploy`, the plan fails and says so. Press **Take over…** to see what a deploy would change and what the app would lose. Nothing changes until you press **Apply**, and from then on the app is like any other. The button is only there where taking over is possible; [Take over an app](command-line.md#take-over-an-app) says what each platform keeps.

It counts for that one plan. If the apply stops half way, choose **Plan again** and, if the app is still refused, **Take over…** once more.

## Roll back or remove

- Press **Roll back** beside a release, or choose **Roll back to the last healthy release** in the menu. With Argo CD the menu item works only [after a failed sync](argo-cd.md#roll-back), because nobody knows which earlier release was healthy; choose one from the list.
- Choose **Destroy…** in the menu, and type the app's name to confirm. This is not possible with Argo CD.

Both show a plan first.

## Updates

An app installed from a release after 0.1.0 looks for a newer one once a day and offers it. Choose **Update** to download and install it. The app then starts again; if a deploy is running, it asks first, as it does before you quit. A copy it may not replace, such as one in a folder you cannot write to, opens the release's page instead. **Later** changes nothing, and the next daily check offers it again.

Both items are in the **NSGo Deployer** menu. On Windows and Linux, press Alt or F10 to open the menus:

- **Check for Updates…** looks now.
- **Check for Updates Automatically** has a check mark. Remove it to stop the daily check; the app then contacts GitHub about updates only when you choose the item above.

A check downloads one public file, `nsgo-update.yaml` of the latest [release](https://github.com/nsgo-dev/nsgo-deployer/releases). The app sends nothing about you, your projects or your targets. As with any download, GitHub sees your IP address and what the system adds to a request, which on macOS includes the app's version. The app installs only a package that this file lists, and only if the file is signed with the project's key.

A copy you built with `go run` never updates itself. A package you built with `go tool nsgo build` does, and an update replaces it with the project's release; add `-channel none` to build one that never looks. One that another package manager installed, such as from the AUR, is left to that.

## Try it without an account

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run -tags demo ./apps/deployer
```

Make a project in an empty folder. Whatever you enter, this build shows made-up targets and deploys to memory.
