---
title: Getting Started
description: Deploy a small public image, update it, roll it back and remove it, with one project file and a few commands.
group: Using NSGo Deployer
order: 3
---

This deploys [`traefik/whoami`](https://hub.docker.com/r/traefik/whoami), a public image that answers with details of each request. You need the [command line tool](install.md) and an account, a cluster or a server on one of the four platforms.

## Describe the app

Save this as `nsgo-deployer.yaml` in an empty folder:

```yaml
app:
  name: hello
  image: docker.io/traefik/whoami:v1.10.4
  port: 80
  healthPath: /health

targets:
  production:
    k8s: {namespace: default}
```

For another platform, replace the last line:

| Platform | Last line | Sign in with |
| --- | --- | --- |
| [Kubernetes](kubernetes.md#sign-in) | `k8s: {namespace: default}` | Your kubeconfig |
| [Fly.io](fly.md#sign-in) | `fly: {org: personal, region: nrt, public: true}` | `fly auth login`, or `FLY_API_TOKEN` |
| [Railway](railway.md#sign-in) | `railway: {project: <project ID>, environment: production, public: true}` | `railway login`, or `RAILWAY_TOKEN` |
| [Docker server](docker-server.md#sign-in) | `dockerhost: {host: box.example.com, user: root}` | `DEPLOY_SSH_KEY_FILE` |

- App names are shared by all of Fly.io, so pick one of your own there instead of `hello`.
- A Docker server's first connection stops and prints a [host key](docker-server.md#host-key) to add to the file.

## Plan

```sh
nsgo-deploy plan production
```

It lists what would be created and changes nothing. On Kubernetes, shortened:

```text
target: Kubernetes context my-cluster at https://127.0.0.1:6443, namespace default
warning: image docker.io/traefik/whoami:v1.10.4 is a tag, which can move; pin it by digest so that every release and rollback runs what you tested
create Service/hello
  …
create Deployment/hello
  …
  spec.template.spec.containers[hello].image: docker.io/traefik/whoami:v1.10.4
  spec.template.spec.containers[hello].readinessProbe.httpGet.path: /health
```

Check the `target:` line: it says where the deploy goes.

## Apply

```sh
nsgo-deploy apply production
```

It shows the plan again, asks `Apply these changes? [y/N]`, makes the changes and waits until the app is healthy. Then look at it:

```sh
nsgo-deploy status production
nsgo-deploy logs production -follow
```

`status` prints the app's address where it has a public one. On Kubernetes, forward a port instead and open `http://localhost:8080`:

```sh
kubectl port-forward service/hello 8080:80
```

## Update and roll back

Change the image to `docker.io/traefik/whoami:v1.11.0` in the file and apply again. The plan now has only what differs:

```text
update Deployment/hello
  spec.template.metadata.annotations.nsgo-deployer/release: 20261225-130820-mr85zt -> 20261225-130821-2b4wsr
  spec.template.spec.containers[hello].image: docker.io/traefik/whoami:v1.10.4 -> docker.io/traefik/whoami:v1.11.0
```

Go back to the release before it, which is a plan to confirm as well:

```sh
nsgo-deploy rollback production
```

`releases` lists what you can go back to. The file still names v1.11.0, so the next `apply` deploys that again.

## Remove it

```sh
nsgo-deploy destroy production
```

Next, write a file for your own app with the [Project File](project-file.md) page, or deploy from [CI](command-line.md#deploy-from-ci).
