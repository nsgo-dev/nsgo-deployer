---
title: Fly.io
description: Deploy to Fly.io as one app with a Machine per replica in one region, with a public address if you want one.
group: Platforms
order: 10
---

```yaml
targets:
  production:
    fly: {org: acme, region: nrt, public: true}
    replicas: 3
```

The first deploy creates the Fly.io app. App names are shared by all of Fly.io, so one that somebody else has is refused. Each replica is a Machine, named `web-1`, `web-2` and so on.

Staging and production therefore need two names, even in two organizations. Give one of the targets a [`name`](project-file.md#a-name-for-a-target):

```yaml
targets:
  production:
    fly: {org: acme, region: nrt, public: true}
  staging:
    name: web-staging
    fly: {org: acme, region: nrt, public: true}
```

Changing the name of a target that is deployed already makes a second Fly.io app at another address. The old one keeps running, and costing money, until you destroy it.

## Sign in

`nsgo-deploy` tries these in order:

1. `FLY_API_TOKEN`
2. The login of the `fly` command line tool, from `fly auth login`

The first deploy creates the app, so its token must be allowed to do that in the organization.

## Settings

| Key | Meaning |
| --- | --- |
| `org` | Required. The organization's slug; `personal` is your own |
| `region` | Required. One region code, such as `nrt` |
| `cpus` | Per Machine; keeps the current number, or 1 at first |
| `memoryMB` | Per Machine, a multiple of 256; keeps the current size, or the least Fly.io allows |
| `public` | Serve the app at `https://<name>.fly.dev`. Needs `port` |
| `machinePatch` | A JSON merge patch for the Machine config, in Fly.io's field names, for [everything else](#change-anything-else) |

Changing `region` makes new Machines there and then removes the old ones.

## How a deploy runs

- New Machines come first, then the existing ones are updated one at a time. Each has to be healthy before the next.
- An app with one Machine is down for a few seconds during an update. Set `replicas` to 2 or more to avoid that.
- Fly.io does not reveal secrets, so a plan lists every one you give a value for. A Machine restarts only if the value is new.

## Release command

The [`releaseCommand`](project-file.md#release-command) runs on a Machine of its own, such as `web-release-command`, with the size, variables and secrets of the new release. It has no services, checks or volume, is never restarted, and is destroyed at the end.

- Fly.io tells only after a secret is written whether its value is new. If nothing else changes, the plan therefore shows the command, and the deploy leaves it out when no value was new.
- If `machinePatch` sets `init.entrypoint`, that program runs with the release command as its arguments.
- While it runs, the Machine may have an address in the app's private DNS.
- As in `logs`, only the secret values set in your environment are hidden in its output, because Fly.io gives none back.

If a deploy says that an earlier command still runs, and you know that it hangs, destroy that Machine on Fly.io.

## Change anything else

```yaml
fly:
  org: acme
  region: nrt
  machinePatch:
    restart: {policy: on-failure}
```

The patch replaces whole lists: to change one setting of `services`, give the complete list. It cannot change the image, and it cannot set `init.cmd` or `init.exec` if the app has a [`command`](project-file.md#command). A plan never shows the values it sets.

A Machine that the patch lets stop by itself, for example with `autostop` or a `schedule`, is not started for a deploy if it is stopped at that time. The deploy then succeeds without knowing whether the release works, and `releases` does not call it healthy as long as that is unknown.

## Roll back

A rollback brings back the whole Machine config of an earlier release: image, command, variables, size, services and checks. Secrets keep today's values, and the number of Machines stays.

The releases come from the versions Fly.io keeps of each Machine. A Machine that is removed takes its history with it, and a release whose image is gone from the registry cannot be restored.

## Take over an app

`nsgo-deploy plan <target> -adopt <app>` shows what [taking over](command-line.md#take-over-an-app) an app of `fly deploy` would change:

- The Machines are updated in place, one after another. They get your image, variables, health check and, with `public`, a service on ports 80 and 443. All other services go.
- The size, the volumes and variables you do not declare stay. So do the app's secrets.
- A Machine in another region is replaced by a new one, and a second Machine beyond `replicas` is removed. The plan lists what only that Machine had. One with a volume cannot move.
- An app with several process groups, or with Machines that run several containers, cannot be taken over.
- `fly deploy` still works on the app and would put its own version back, so stop using it there.

Afterwards `destroy` deletes the whole app, as with any other.

## What it leaves alone

- An app whose Machines something else created, such as `fly deploy`, is refused until you [take it over](#take-over-an-app). An existing app that is empty is used.
- After that, a new Machine of someone else in the same process group stops a deploy, until you take it over in the same way. Machines in other process groups, or in none, are left alone, and the plan names them. So if taking over Machines without a process group stops half way, remove the ones it did not reach yourself.
- Secrets and variables that others set stay on a deploy.
- `destroy` deletes the whole app, with those too. It refuses an app with volumes, certificates or Machines of others.

## Limits

- It takes no registry login, so an image from another registry than Fly.io's own must be public.
- It creates no volumes, and one app runs in one region.
- `logs` reaches back about a week. It hides only the secret values set in your environment, because Fly.io gives none back.
