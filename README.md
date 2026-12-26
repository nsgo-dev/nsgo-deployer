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
  <a href="https://pkg.go.dev/github.com/nsgo-dev/nsgo-deployer"><img alt="Go Reference" src="https://pkg.go.dev/badge/github.com/nsgo-dev/nsgo-deployer.svg"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
</p>

<p align="center">
  <a href="https://nsgo.dev/deployer/"><img alt="Website" src="https://img.shields.io/badge/Website-nsgo.dev%2Fdeployer-0969da"></a>
  <a href="https://nsgo.dev/deployer/docs/"><img alt="Docs" src="https://img.shields.io/badge/docs-nsgo.dev%2Fdeployer-0969da"></a>
  <a href="https://nsgo.dev/sponsors/"><img alt="Sponsors" src="https://img.shields.io/badge/Sponsors-nsgo.dev-ea4aaa?logo=githubsponsors&logoColor=white"></a>
</p>

<p align="center">
  Deploy a container image to Kubernetes, directly or through Argo CD, to Fly.io, Railway or a plain Docker server, and see every change before it is made. A Go library, a command line tool, a desktop app, and a panel to embed in your own <a href="https://github.com/nsgo-dev/nsgo">NSGo</a> app.
</p>

<p align="center">
  <img src="docs/images/screenshot-en.png" alt="The app showing the plan of a deploy: the image, a replica count changed outside, and two variables" width="860">
</p>

## Features

- **One plan for every platform:** a deploy, a rollback and a removal are each a plan first: the resources, the old and new values, and warnings. Nothing changes until you apply it.
- **No state file:** what was deployed is recorded on the platform itself, so any machine can plan the next deploy, and planning again is how to recover from a failed one.
- **Refuses to guess:** if someone deployed the app or changed its settings after the plan was made, applying stops. It takes over an app it did not create only when you ask for it by name, after a plan that shows what the app would lose.
- **Migrates before it switches:** a command such as a database migration runs once with the new image, and if it fails, the old version keeps running. Not with Argo CD.
- **No server, no agent:** it talks to each platform's own API, and to a Docker server over SSH. For Argo CD it uses your own `git`.
- **Four ways to use it:** a command line tool for terminals and CI, a desktop app in English and Simplified Chinese, a Go library, and a view for your own app.

## Platforms

| | Creates | Rolls back | Needs |
| --- | --- | --- | --- |
| **Kubernetes** | A Deployment, a Service if the app has a port, a Secret if it has secrets | The whole Pod template, from the ReplicaSets | A kubeconfig and an existing namespace |
| **Argo CD** | Nothing. It commits the new image to the Git repository Argo CD reads, or opens a pull request | The image only | An Application that deploys Kustomize files or plain manifests, a kubeconfig, and `git` with access to the repository |
| **Fly.io** | One app with a Machine per replica, in one region; public addresses if asked | The whole Machine config, from the Machines' versions | A login or a token |
| **Railway** | One service in an existing project and environment; a Railway domain if asked | The image only | A login or a token |
| **Docker server** | Containers behind a shared [kamal-proxy](https://github.com/basecamp/kamal-proxy), with Let's Encrypt certificates for the domains you list | Image, command, variables, port and health path, for up to five earlier releases | Linux with Docker 25 or newer, SSH as root or a user who may use Docker, an SSH server that allows forwarding (`AllowTcpForwarding yes` or `local`; Alpine Linux turns it off), and ports 80 and 443 free |

A rollback never brings back an old secret value: it uses today's. Removing an app from Fly.io or Railway also removes the secrets and variables others added, and on Railway its domains. It stops if the app has a volume or, on Fly.io, a certificate for a custom domain.

## Install

No version is released yet. With Go 1.27.5 or later, install the command line tool from the main branch:

```sh
go install github.com/nsgo-dev/nsgo-deployer/cmd/nsgo-deploy@latest
```

Or run the desktop app from source:

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run ./apps/deployer
```

[Install](docs/public/en/install.md) lists what the app needs on Linux and the packages of the first release.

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

`status`, `releases`, `destroy`, `targets` and `version` are the other commands. In CI, where nobody can answer, `apply` needs `-yes`, and `-image` deploys the image that was just built. [Project File](docs/public/en/project-file.md) lists every setting, and [Command Line & CI](docs/public/en/command-line.md) every command and flag.

An app that Argo CD already deploys keeps its manifests. Name the repository they are in, and a deploy changes the image there and follows the rollout:

```yaml
targets:
  cluster:
    argocd: {repository: git@github.com:acme/deploy.git, context: prod}
```

Each platform's page says how to sign in and lists its settings: [Kubernetes](docs/public/en/kubernetes.md), [Argo CD](docs/public/en/argo-cd.md), [Fly.io](docs/public/en/fly.md), [Railway](docs/public/en/railway.md) and [Docker server](docs/public/en/docker-server.md). The [desktop app](docs/public/en/desktop-app.md) opens the same project files, or makes a new one from a form.

All the documentation starts at the [introduction](docs/public/en/index.md).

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

The targets of `platform/k8s`, `platform/argocd`, `platform/railway` and `platform/dockerhost` implement the same `deployer.Target` interface, which also has `Status`, `Releases`, `Logs`, `PlanRollback` and `PlanDestroy`. Your program links only the platforms it imports, and no UI. Package `project` reads `nsgo-deployer.yaml` and opens its targets. [Go Library](docs/public/en/library.md) has whole programs, rollback and errors.

## Embedding in your own app

`deployview` is the app's main area as a view: what runs, the plan, progress, releases and logs, in your theme.

```go
model := deployview.Bind(cx, target, app)
model.Destination = "Fly.io organization acme, region nrt" // shown beside the button that applies a plan

deployview.Panel{Model: model}
```

[`examples/embed`](examples/embed/main.go) is a whole app around it: `go run ./examples/embed`. Its target is in memory and internal to this module; yours comes from a platform package. [Embed deployview](docs/public/en/embedding.md) has the rest.

## Limits

It does not build images, does not roll back by itself and creates no volumes. [Limits](docs/public/en/limits.md) has the rest, and what keeps running when a release fails.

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

Licensed under the [Apache License, Version 2.0](LICENSE). The project is not made or endorsed by Fly.io, Railway, Docker, or the Kubernetes and Argo projects; their names and marks are their own.

Unless you explicitly state otherwise, any contribution intentionally submitted for inclusion in the project by you, as defined in the Apache-2.0 license, shall be licensed under Apache-2.0, without any additional terms or conditions.
