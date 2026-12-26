---
title: Go Library
description: Plan, apply and roll back deploys from your own Go program, with the same platforms and safety as the tool.
group: Go library
order: 13
---

```sh
go get github.com/nsgo-dev/nsgo-deployer
```

It needs Go 1.27.5 or later. No version is tagged yet, so this gets the newest commit of the main branch, and the API may still change.

## Deploy an app

Make a target, ask it for a plan, show the plan, and apply it:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/fly"
)

func main() {
	ctx := context.Background()
	target, err := fly.New(fly.Config{
		Token:  deployer.NewSecret(os.Getenv("FLY_API_TOKEN")),
		Org:    "acme",
		Region: "nrt",
	})
	if err != nil {
		log.Fatal(err)
	}
	plan, err := target.Plan(ctx, deployer.App{
		Name:       "web",
		Image:      "ghcr.io/acme/web:2.9.0",
		Port:       8080,
		HealthPath: "/healthz",
		Secrets:    map[string]deployer.Secret{"DATABASE_URL": deployer.NewSecret(os.Getenv("DATABASE_URL"))},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, w := range plan.Warnings {
		fmt.Println("warning:", w)
	}
	for _, c := range plan.Changes {
		fmt.Println(c.Action, c.Resource)
	}
	if err := plan.Apply(ctx, func(e deployer.Event) { fmt.Println(e.Message) }); err != nil {
		log.Fatal(err)
	}
}
```

- `Apply` returns once the app is healthy. A plan can be applied once.
- With an empty plan, `Apply` only waits until the app is healthy.
- A zero `deployer.Secret{}` keeps the value on the platform. Printing a `Secret` never shows its value.

## Pick a platform

Every package has a `Config`, a `New` that contacts nothing, and a target that implements `deployer.Target`. Your program links only the platforms it imports, and no UI.

| Package | Required in `Config` |
| --- | --- |
| `platform/k8s` | Nothing; it uses the default kubeconfig |
| `platform/argocd` | `Repository` |
| `platform/fly` | `Token`, `Org`, `Region` |
| `platform/railway` | `Token` or `TokenSource`, `Project`, `Environment` |
| `platform/dockerhost` | `Host`, `User`, and `PrivateKey` or `Password` |

The other fields are the settings of the platform's page: [Kubernetes](kubernetes.md#settings), [Argo CD](argo-cd.md#settings), [Fly.io](fly.md#settings), [Railway](railway.md#settings), [Docker server](docker-server.md#settings).

## Status, logs and rollback

```go
func rollBack(ctx context.Context, target deployer.Target) error {
	status, err := target.Status(ctx, "web")
	if err != nil {
		return err
	}
	fmt.Println(status.State, status.Ready, "of", status.Wanted)

	for line, err := range target.Logs(ctx, "web", deployer.LogOptions{Since: time.Now().Add(-10 * time.Minute)}) {
		if err != nil {
			return err
		}
		fmt.Println(line.Instance, line.Text)
	}

	releases, err := target.Releases(ctx, "web") // newest first
	if err != nil {
		return err
	}
	for _, r := range releases {
		if r.Current || !r.Healthy || r.NoRollback != "" {
			continue
		}
		plan, err := target.PlanRollback(ctx, "web", r.ID)
		if err != nil {
			return err
		}
		return plan.Apply(ctx, nil)
	}
	return errors.New("no healthy release to go back to")
}
```

`PlanDestroy` plans the removal of the app in the same way. With Argo CD it fails with an error that is `errors.ErrUnsupported`.

With Argo CD `Healthy` is only ever set for the current release, because nobody records it for earlier ones. Let a person choose there. After a failed sync `Status.NewerFailed` is true, and the current release is the one to go back to.

## Handle a failed deploy

```go
err := plan.Apply(ctx, nil)
var failed *deployer.ApplyError
if errors.As(err, &failed) {
	fmt.Println("already changed:", len(failed.Done))
}
switch {
case errors.Is(err, deployer.ErrStale):
	// Something changed since the plan was made: plan again and show the new plan.
case errors.Is(err, deployer.ErrReleaseCommand):
	// App.ReleaseCommand failed: nothing of the release was started, and the old one still runs.
case errors.Is(err, deployer.ErrUnhealthy):
	// The release did not become healthy: roll back, or fix the app and deploy again.
case errors.Is(err, deployer.ErrPending):
	// No failure: the change is made and waits for something else, such as a pull request to be merged. Only with Argo CD.
}
```

Cancelling the context stops `Apply` where it is and undoes nothing. To continue, plan and apply again.

`Plan` fails with `deployer.ErrNotOwned` if something else created the app. If the error is also `deployer.ErrAdoptable`, planning again with `Adopt` in the platform's `Config` takes the app over. `PlanRollback` fails with `deployer.ErrNoRelease` if the release cannot be restored.

## Read a project file

Package `project` reads [`nsgo-deployer.yaml`](project-file.md) and opens its targets. It links every platform.

```go
file, err := project.Load(project.FileName)
if err != nil {
	return err
}
target, app, err := file.Open("production", project.Credentials{
	FlyToken: deployer.NewSecret(os.Getenv("FLY_API_TOKEN")),
	Secret:   os.LookupEnv, // the values of the app's own secrets
})
if err != nil {
	return err
}
plan, err := target.Plan(ctx, app)
```

A project file may come from somebody else. A password in `Credentials` therefore names the server it is for, in `SSHHost` or `RegistryServer`, and `Open` refuses to send it elsewhere. For the same reason, refuse a file whose `secrets` name one of your own credentials, because `os.LookupEnv` would give it to the app.

`Credentials.Adopt` is the name of an app that `Open` may prepare to take over. It has to be the app of the target.

### Use the login of a command line tool

Package `login` finds the login that `fly` or `railway` has on this machine, so nobody has to paste a token:

```go
if token, ok, err := login.FlyTool(); err != nil {
	return err
} else if ok {
	creds.FlyToken = token
}
if tokens, ok, err := login.RailwayTool(); err != nil {
	return err
} else if ok {
	creds.RailwayTokenSource = tokens
}
```

`login.FlyUser` and `login.RailwayUser` say whose login a token is, and fail with `login.ErrExpired` if the platform no longer takes it. `login.Fly` and `login.Railway` sign in through the browser instead.

A program that no shell started, such as a desktop app or a service, may not find the `railway` tool or the program a kubeconfig signs in with. Call `login.ExtendPath` when it starts.

## Settings only Go has

A project file cannot set these fields of a `Config`:

| Field | Package | Meaning |
| --- | --- | --- |
| `Adopt` | All but `argocd` | [Take over an app](command-line.md#take-over-an-app) that something else created. Use such a target for one deploy only: on Fly.io it can also delete the app |
| `Kubeconfig`, `AllowExec` | `k8s`, `argocd` | Another kubeconfig, and whether it may run its sign-in program |
| `REST` | `k8s`, `argocd` | Your own connection to the cluster |
| `ProjectToken` | `railway` | Says that `Token` is a project token |
| `TokenSource` | `railway` | Gives an account token before every request, for one that does not last |
| `Transport` | `fly`, `railway` | Your own `http.RoundTripper` |

Without a `HostKey`, a `dockerhost` target fails with a `*dockerhost.HostKeyError`. It holds the key and its fingerprint for a person to check.

The [API reference](https://pkg.go.dev/github.com/nsgo-dev/nsgo-deployer) has the rest.
