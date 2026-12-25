# Contributing

Bug reports and pull requests are welcome. For a new platform or a change to `deployer.Target`, open an issue first.

## Layout

| Path | What it holds |
| --- | --- |
| `deployer.go`, `plan.go`, `secret.go` | The interface every platform implements |
| `platform/` | One package per platform |
| `project/` | `nsgo-deployer.yaml` and the credentials it needs |
| `deployview/` | The NSGo view other apps embed |
| `apps/deployer/`, `cmd/nsgo-deploy/` | The desktop app and the command line tool |
| `login/` | Signing in to Fly.io and Railway, in the browser or with the login of their command line tools |
| `internal/` | Masking, comparing, following a Deployment in a cluster, and a platform in memory |
| `docs/public/` | The documentation [nsgo.dev](https://nsgo.dev) shows, with the same pages in English and Simplified Chinese |

`deps_test.go` keeps the parts apart: a program links only the platforms it imports, and only the view, the app and the example link NSGo.

## Build and test

You need the Go version in [go.mod](go.mod). The NSGo tool comes with the module, as `go tool nsgo`.

```sh
gofmt -l .                          # must print nothing
go vet ./...
go vet -tags demo ./apps/deployer
go test -race ./...
```

That needs `git`, but no account, no Docker and no cluster. The app can also be tested in real windows, with `go tool nsgo test -target macos ./apps/deployer`.

After editing a `locales/*.yaml`, run `go generate ./...`.

### Tests against the real thing

They skip themselves unless you switch them on. The Kubernetes, Argo CD and Docker ones, and the app in real Linux windows, also run on GitHub when you start the Test workflow by hand, with `gh workflow run test.yml --ref <branch>`.

| Tests | Switch on with | What they do |
| --- | --- | --- |
| Kubernetes API server | `KUBEBUILDER_ASSETS`, the directory `go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use -p path` prints | Start an API server without nodes |
| Kubernetes, whole cluster | `NSD_K3S=1` | Start k3s in a privileged container |
| Argo CD | `NSD_ARGOCD=1`, on Linux | Start k3s in a privileged container and install Argo CD, which reads a Git server of the test |
| Docker server | `NSD_DOCKERHOST_TEST=1` | Start a server in a privileged container |
| Fly.io | `NSD_FLY_LIVE=1`, `FLY_API_TOKEN`, and `FLY_ORG` if it is not `personal`, which `./apps/deployer` always uses | Create apps named `nsd-live-…` and delete them. Costs a little money |
| Railway | `NSD_RAILWAY_LIVE=1` and a project token in `RAILWAY_TOKEN`; `./apps/deployer` also needs `RAILWAY_PROJECT_ID` and `RAILWAY_ENVIRONMENT_ID` | Create services and delete them. Costs a little money. Use a project that holds nothing else |

Run the Fly.io and Railway tests one package at a time, such as `go test ./platform/railway`. If one is killed, look for `nsd-live-…` apps left behind.

## Pull requests

- One change per pull request, with a [Conventional Commit](https://www.conventionalcommits.org) title.
- A fix comes with a test that fails without it.
- For a visible change, add images from before and after.
- A secret must never reach a plan, an error, a log line or the screen. The tests look for one; extend them when you add a way out.
