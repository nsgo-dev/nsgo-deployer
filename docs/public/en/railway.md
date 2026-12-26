---
title: Railway
description: Deploy to Railway as one service in a project and environment you already have, with a Railway domain if you want one.
group: Platforms
order: 11
---

```yaml
targets:
  production:
    railway: {project: 1b4e28ba-2fa1-11d2-883f-0016d3cca427, environment: production, public: true}
```

The project and the environment must exist. The app becomes one service with the app's name, in that environment only.

Staging and production can share the name if they are two environments. For a second target in the same environment, give it a [`name`](project-file.md#a-name-for-a-target) of its own. Changing the name of a target that is deployed already makes a second service, and the old one keeps running.

## Sign in

`nsgo-deploy` tries these in order:

1. `RAILWAY_TOKEN`, a token for one project and environment
2. `RAILWAY_API_TOKEN`, a token for an account
3. The login of the `railway` command line tool, from `railway login`

A project token for another project or environment than the target's is refused.

## Settings

| Key | Meaning |
| --- | --- |
| `project` | Required. The project's ID |
| `environment` | Required. The environment's name or ID |
| `region` | Such as `us-west2`; keeps the current one, or Railway's default |
| `public` | Give the app a Railway domain. Needs `port`. Turning it off later leaves the domain, which you remove on Railway |
| `registryUser` | The registry user for a [private image](project-file.md#private-images) |

## Command

Railway's start command replaces the image's `ENTRYPOINT` as well as its `CMD`. If the image needs its entrypoint, begin the [`command`](project-file.md#command) with it:

```yaml
command: [docker-entrypoint.sh, redis-server, --appendonly, "yes"]
```

Railway stores the command as one line, and NSGo Deployer puts arguments with spaces or quotes into quotes. Railway does not document how it reads that line, so a deploy refuses what might arrive changed: an empty argument, a line break, `${{`, and a single quote together with a double quote, a backslash or a backtick. Put such a command into a script in the image.

A start command that somebody set in the dashboard stays as long as the app has none, and a plan warns about it.

## Release command

The [`releaseCommand`](project-file.md#release-command) becomes the service's pre-deploy command. Railway runs it in a container of its own, without the service's volume, before it switches to the new deployment. Like the start command it replaces the image's `ENTRYPOINT` too, is stored as one line, and is refused if it might arrive changed.

- Railway keeps it, and every later deployment may run it again, also one that you start in the dashboard or by changing a variable or the number of replicas there.
- Changing only `releaseCommand` starts a deployment, which runs it.
- A new service with more than one replica takes two deployments, and both run it, possibly at the same time. Make the first deploy with one replica to avoid that.
- If you interrupt the deploy while it runs, the deployment is cancelled. If it has not begun yet, Railway goes on with the deployment and runs it.
- A pre-deploy command that somebody set in the dashboard stays as long as the app has none, and a plan warns about it.

## Roll back

Only the image goes back. Variables, secrets and settings stay as they are today, except that the release command is taken out, so that the old image does not run it. The next deploy puts it back.

A release with the image that is set now cannot be chosen, because nothing would change. Nor can one from another registry, if the service has a registry login.

## Staged changes

If changes made in the dashboard are waiting to be deployed in the environment, a deploy is refused, because Railway could ship them together with yours. Deploy or discard them there first.

## Take over an app

`nsgo-deploy plan <target> -adopt <app>` shows what [taking over](command-line.md#take-over-an-app) a service made in the dashboard would change:

- The image, the health check, your variables and your `command`, if the app has one, are set. Everything else stays, such as other variables and the region.
- A service built from a repository runs your image instead, and a push no longer deploys it.
- With `public`, a Railway domain that points to another port is moved to yours. Other domains keep the port they point to, and the plan names them.

Afterwards `destroy` deletes the whole service, as with any other.

## What it leaves alone

- A service that something else created is refused until you [take it over](#take-over-an-app). One that another Railway configuration owns is always refused.
- A service that takes its settings from a file in a repository is refused until you remove that setting.
- Variables that others set stay on a deploy.
- `destroy` deletes the whole service, with those variables and all its domains. It refuses a service with a volume.

## Limits

- `replicas: 0` is an error: a Railway service runs at least one.
- It uses an API that Railway marks as experimental.
- Railway replaces `${{…}}` in a variable or secret with another variable's value. A plan warns about a secret that has it.
- Anyone with access to the variables can read the secrets there.
