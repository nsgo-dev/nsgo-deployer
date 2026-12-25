# nsgo-deployer.yaml

One app, and the places it is deployed to. An unknown key is an error, so a typo cannot drop a setting silently.

## app

| Key | Meaning |
| --- | --- |
| `name` | Required. 1 to 40 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen |
| `image` | Required. The container image; a digest is best, because a tag can move |
| `port` | The port the app listens on, also given to it as `PORT`. Leave it out for a worker |
| `healthPath` | An HTTP path that must answer with success before a release counts as healthy. Needs `port` |
| `env` | Plain variables. Anyone who can read the deployment can read them. Put a name or value in quotes if YAML would not read it as text, such as the value `"1.10"`, `"0022"`, `"yes"` or `""`, or the name `"N"`; without them it is an error |
| `secrets` | Names of secrets. `nsgo-deploy` reads each value from the environment variable of that name; one that is not set keeps the value on the platform, so the first deploy needs them all; one that is set but empty is an error |
| `replicas` | How many to run. Left out, it keeps the current count, or 1 at first. 0 stops the app, which Railway does not support |

Without `healthPath`, healthy means that the app stayed up for a while; on a Docker server an app with a port must also answer `GET /` with a status from 200 to 299.

A Fly.io Machine that `machinePatch` lets stop by itself, for example with `autostop` or a `schedule`, is not started for a deploy if it is stopped at that time. The deploy then succeeds without knowing whether the release works, and `releases` does not call it healthy as long as that is unknown.

## targets

A map from a name of your choice to one of `k8s`, `fly`, `railway` or `dockerhost`. A target may also have `env`, which is added to the app's and wins over it, and `replicas`, which replaces the app's.

### k8s

| Key | Meaning |
| --- | --- |
| `context` | The kubeconfig context; the current one when left out |
| `namespace` | Must exist; the context's when left out |
| `cpu` | CPU request, such as `250m`. No limit is set |
| `memory` | Memory request and limit, such as `256Mi` |
| `pullSecret` | An existing image pull Secret, for a private image |
| `deploymentPatch` | A strategic merge patch for the Deployment, for everything else. It cannot change the image, the app's variables or the replica count |

### fly

| Key | Meaning |
| --- | --- |
| `org` | Required. The organization's slug; `personal` is your own |
| `region` | Required. One region code, such as `nrt` |
| `cpus` | Per Machine; keeps the current number, or 1 at first |
| `memoryMB` | Per Machine, a multiple of 256; keeps the current size, or the least Fly.io allows |
| `public` | Serve the app at `https://<name>.fly.dev`. Needs `port` |
| `machinePatch` | A JSON merge patch for the Machine config, in Fly.io's field names. It replaces whole lists, and cannot change the image |

### railway

| Key | Meaning |
| --- | --- |
| `project` | Required. The project's ID |
| `environment` | Required. The environment's name or ID |
| `region` | Such as `us-west2`; keeps the current one, or Railway's default |
| `public` | Give the app a Railway domain. Needs `port`. Turning it off later leaves the domain, which you remove on Railway |
| `registryUser` | The registry user for a private image |

### dockerhost

| Key | Meaning |
| --- | --- |
| `host` | Required. The server's name or address |
| `user` | Required. `root`, or a user who may use Docker |
| `port` | SSH port, 22 when left out |
| `hostKey` | The server's public key. `nsgo-deploy` prints the line to add at the first connection |
| `domains` | Host names to serve, each with a Let's Encrypt certificate. DNS must point at the server first. Without any, the app answers every name no other app has, over plain HTTP |
| `disableTLS` | Serve the domains over plain HTTP; a wildcard needs it |
| `registry` | `{server, username}` for a private image; Docker Hub when `server` is left out |
| `memoryMB`, `cpus` | Limits per container; none when left out |
| `timeoutSeconds` | How long a release may take to become healthy, 60 when left out |

## Private images

Kubernetes uses `pullSecret`. For Railway and a Docker server, `nsgo-deploy` reads the password from the environment variable `REGISTRY_PASSWORD`, and the registry it belongs to from `REGISTRY_SERVER`, Docker Hub when that is not set. It passes through the Docker server, so there `DEPLOY_SSH_HOST` must name that server too. The desktop app asks for the password. Fly.io targets take no registry login.
