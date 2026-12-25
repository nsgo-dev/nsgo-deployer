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

## Roll back or remove

- Press **Roll back** beside a release, or choose **Roll back to the last healthy release** in the menu. With Argo CD the menu item works only [after a failed sync](argo-cd.md#roll-back), because nobody knows which earlier release was healthy; choose one from the list.
- Choose **Destroy…** in the menu, and type the app's name to confirm. This is not possible with Argo CD.

Both show a plan first.

## Try it without an account

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run -tags demo ./apps/deployer
```

Make a project in an empty folder. Whatever you enter, this build shows made-up targets and deploys to memory.
