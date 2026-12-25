<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/banner/en-dark.webp">
    <img src=".github/banner/en-light.webp" alt="NSGo Deployer: one container image, four platforms, see every change first" width="100%">
  </picture>
</p>

<p align="center">
  <strong>English</strong> |
  <a href="docs/readme/README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <a href="https://github.com/nsgo-dev/nsgo-deployer/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/nsgo-dev/nsgo-deployer"></a>
  <a href="https://pkg.go.dev/github.com/nsgo-dev/nsgo-deployer"><img alt="Go Reference" src="https://pkg.go.dev/badge/github.com/nsgo-dev/nsgo-deployer.svg"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
</p>

<p align="center">
  <a href="https://nsgo.dev"><img alt="Website" src="https://img.shields.io/badge/Website-nsgo.dev-0969da"></a>
  <a href="https://nsgo.dev/sponsors/"><img alt="Sponsors" src="https://img.shields.io/badge/Sponsors-nsgo.dev-ea4aaa?logo=githubsponsors&logoColor=white"></a>
</p>

<p align="center">
  Deploy a container image to Kubernetes, Fly.io, Railway or a plain Docker server, and see every change before it is made. A Go library, a command line tool, a desktop app, and a panel to embed in your own <a href="https://github.com/nsgo-dev/nsgo">NSGo</a> app.
</p>

<p align="center">
  <img src="docs/images/screenshot-en.png" alt="The app showing the plan of a deploy: the image, a replica count changed outside, and two variables" width="860">
</p>

## Features

- **One plan for every platform:** a deploy, a rollback and a removal are each a plan first: the resources, the old and new values, and warnings. Nothing changes until you apply it.
- **No state file:** what was deployed is recorded on the platform itself, so any machine can plan the next deploy, and planning again is how to recover from a failed one.
- **Refuses to guess:** if someone deployed the app or changed its settings after the plan was made, applying stops. It does not take over an app it did not create.
- **No server, no agent:** it talks to each platform's own API, and to a Docker server over SSH.
- **Four ways to use it:** a command line tool for terminals and CI, a desktop app in English and Simplified Chinese, a Go library, and a view for your own app.

## Platforms

| | Creates | Rolls back | Needs |
| --- | --- | --- | --- |
| **Kubernetes** | A Deployment, a Service if the app has a port, a Secret if it has secrets | The whole Pod template, from the ReplicaSets | A kubeconfig and an existing namespace |
| **Fly.io** | One app with a Machine per replica, in one region; public addresses if asked | The whole Machine config, from the Machines' versions | A login or a token |
| **Railway** | One service in an existing project and environment; a Railway domain if asked | The image only | A login or a token |
| **Docker server** | Containers behind a shared [kamal-proxy](https://github.com/basecamp/kamal-proxy), with Let's Encrypt certificates for the domains you list | Image, variables, port and health path, for up to five earlier releases | Linux with Docker 25 or newer, SSH as root or a user who may use Docker, and ports 80 and 443 free |

A rollback never brings back an old secret value: it uses today's. Removing an app from Fly.io or Railway removes all of it, with the secrets, variables and domains others added.

## Install

Download the app or the command line tool from the [latest release](https://github.com/nsgo-dev/nsgo-deployer/releases/latest). In the names below `<arch>` is `arm64` or `amd64`, and `SHA256SUMS.txt` lists the checksums.

| Platform | App | Command line |
| --- | --- | --- |
| macOS | Disk image (arm64, x64) | `nsgo-deploy_darwin_<arch>.tar.gz` |
| Windows | Setup (x64, arm64) | `nsgo-deploy_windows_<arch>.zip` |
| Linux | AppImage, Debian and Arch packages (x64, arm64) | `nsgo-deploy_linux_<arch>.tar.gz` |

The Windows setup is not signed yet, so SmartScreen warns about it. On Linux the app needs GTK 4.14 or newer, Pango and Cairo.

With Go, install the command line tool directly:

```sh
go install github.com/nsgo-dev/nsgo-deployer/cmd/nsgo-deploy@latest
```

## Getting started

Describe the app and where it goes in `nsgo-deployer.yaml`, and commit the file. It holds the names of secrets, never their values.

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
  office:
    dockerhost: {host: box.example.com, user: deploy, domains: [web.example.com]}
```

```sh
export DATABASE_URL=...          # one that is not set keeps the value already on the platform
nsgo-deploy plan production      # show what would change
nsgo-deploy apply production     # show it, ask, deploy, wait until healthy
nsgo-deploy logs production -follow
nsgo-deploy rollback production  # to the healthy release before this one, or name one
```

`status`, `releases`, `destroy`, `targets` and `version` are the other commands. In CI, where nobody can answer, `apply` needs `-yes`, and `-image` deploys the image that was just built. [Every setting of the file](docs/project-file.md) is listed separately.

### Signing in

| Target | Credentials, in the order they are tried |
| --- | --- |
| Kubernetes | `KUBECONFIG`, or the default kubeconfig when that is not set. Without either, the cluster it runs in, for a target without `context` |
| Fly.io | `FLY_API_TOKEN`, then the login of the `fly` command line tool |
| Railway | `RAILWAY_TOKEN` (one project), `RAILWAY_API_TOKEN` (an account), then the login of the `railway` command line tool |
| Docker server | `DEPLOY_SSH_KEY_FILE`, with `DEPLOY_SSH_KEY_PASSPHRASE` if it is encrypted, then `DEPLOY_SSH_PASSWORD`, with the target's `host` in `DEPLOY_SSH_HOST`. The SSH agent and `~/.ssh` are not used |

Until the file has a Docker server's key, connecting stops and prints the fingerprint and the key. Check the fingerprint, then add the key to the target's `dockerhost` as `hostKey`.

A private image needs [a registry login](docs/project-file.md#private-images).

### In the desktop app

It opens the same project files, or makes a new one from a form. Sign in to Fly.io and Railway in the browser, with the login their command line tools already have, or with a token. Those credentials stay in the system's secret store. The app does not read the environment: type the values of the app's own `secrets` under Connection before the first deploy. They are forgotten when you quit.

To look around without an account, clone the repository, run `go run -tags demo ./apps/deployer`, and make a project in an empty folder. Whatever you enter, it shows made-up targets and deploys to memory.

## Library

```sh
go get github.com/nsgo-dev/nsgo-deployer
```

```go
target, err := fly.New(fly.Config{Token: deployer.NewSecret(token), Org: "acme", Region: "nrt"})
if err != nil {
	return err
}
plan, err := target.Plan(ctx, deployer.App{
	Name:       "web",
	Image:      "ghcr.io/acme/web:2.9.0",
	Port:       8080,
	HealthPath: "/healthz",
	Secrets:    map[string]deployer.Secret{"DATABASE_URL": deployer.NewSecret(databaseURL)},
})
if err != nil {
	return err
}
for _, c := range plan.Changes {
	fmt.Println(c.Action, c.Resource)
}
return plan.Apply(ctx, func(e deployer.Event) { fmt.Println(e.Message) })
```

The targets of `platform/k8s`, `platform/railway` and `platform/dockerhost` implement the same `deployer.Target` interface, which also has `Status`, `Releases`, `Logs`, `PlanRollback` and `PlanDestroy`. Your program links only the platforms it imports, and no UI. Package `project` reads `nsgo-deployer.yaml` and opens its targets.

## Embedding in your own app

`deployview` is the app's main area as a view: what runs, the plan, progress, releases and logs, in your theme.

```go
model := deployview.Bind(cx, target, app)
model.Destination = "Fly.io organization acme, region nrt" // shown beside the button that applies a plan

deployview.Panel{Model: model}
```

[`examples/embed`](examples/embed/main.go) is a whole app around it: `go run ./examples/embed`. Its target is in memory and internal to this module; yours comes from a platform package.

## What it does not do

- It does not build images. Push one first, and name it by digest if you can: except on a Docker server, a tag that moved is not seen as a change.
- It does not roll back by itself. A release that does not become healthy is reported as failed. On a Docker server it is removed and the old one keeps serving. Elsewhere it stays until you plan a rollback or deploy again, and an app with a single Fly.io Machine is down until then.
- On Kubernetes it makes no Ingress and no certificate.
- On Fly.io it takes no registry login, so it cannot deploy a private image from another registry.
- It creates no volumes, so files written in a container are gone with the next release.
- On Railway it uses an API that Railway marks as experimental.

## Development

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go vet ./...
go test ./...
go run ./apps/deployer                      # run the app
(cd apps/deployer && go tool nsgo build)    # build its packages, in apps/deployer/dist/releases
```

[CONTRIBUTING.md](CONTRIBUTING.md) has the layout of the code and the tests against real platforms. Report a bug in [GitHub Issues](https://github.com/nsgo-dev/nsgo-deployer/issues), and a vulnerability as [SECURITY.md](SECURITY.md) describes.

## Sponsors

<a href="https://blacksmith.sh"><img src=".github/sponsors/blacksmith-powered-wob.png" alt="CI powered by Blacksmith" width="300"></a>

## License

Licensed under the [Apache License, Version 2.0](LICENSE). The project is not made or endorsed by Fly.io, Railway, Docker or the Kubernetes project; their names and marks are their own.

Unless you explicitly state otherwise, any contribution intentionally submitted for inclusion in the project by you, as defined in the Apache-2.0 license, shall be licensed under Apache-2.0, without any additional terms or conditions.
