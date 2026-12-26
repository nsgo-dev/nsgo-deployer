---
title: Install
description: Install the nsgo-deploy command line tool with Go, run the desktop app from source, and see which packages the first release will bring.
group: Using NSGo Deployer
order: 2
---

No version is released yet, so there is nothing to download. Until then, both the command line tool and the app are built from source with [Go](https://go.dev/dl/) 1.27.5 or later.

## Command line tool

```sh
go install github.com/nsgo-dev/nsgo-deployer/cmd/nsgo-deploy@latest
nsgo-deploy version
```

Go puts the program in `$(go env GOPATH)/bin`, which has to be in your `PATH`. While there is no release, `@latest` is the newest commit of the main branch.

The tool works without `kubectl`, `docker` or `ssh`. Only a target for [Argo CD](argo-cd.md#sign-in) needs other programs: `git` 2.29 or later, and `ssh` if the repository is reached that way.

## Desktop app

```sh
git clone https://github.com/nsgo-dev/nsgo-deployer
cd nsgo-deployer
go run ./apps/deployer
```

To build packages for macOS, Windows and Linux instead, in `apps/deployer/dist/releases`:

```sh
cd apps/deployer
go tool nsgo build
```

On Linux the app needs GTK 4.14 or newer, Pango and Cairo.

## Packages of the first release

They will be on [GitHub Releases](https://github.com/nsgo-dev/nsgo-deployer/releases), with their checksums in `SHA256SUMS.txt`. `<arch>` is `arm64` or `amd64`.

| Platform | App | Command line tool |
| --- | --- | --- |
| macOS | Disk image (arm64, x64) | `nsgo-deploy_darwin_<arch>.tar.gz` |
| Windows | Setup (x64, arm64) | `nsgo-deploy_windows_<arch>.zip` |
| Linux | AppImage, Debian and Arch packages (x64, arm64) | `nsgo-deploy_linux_<arch>.tar.gz` |

The Windows setup will not be signed, so SmartScreen will warn about it.

The app [updates itself](desktop-app.md#updates), except version 0.1.0, which you replace once by hand. The command line tool does not: download the newer archive. `THIRD-PARTY-NOTICES.txt` in the archive has the licenses of the modules in the tool.

Continue with [Getting Started](getting-started.md).
