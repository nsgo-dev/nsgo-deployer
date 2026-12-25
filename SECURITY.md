# Security policy

Fixes land on `main` and in the next release. Only the latest release is supported.

Report a vulnerability privately through [GitHub's advisory form](https://github.com/nsgo-dev/nsgo-deployer/security/advisories/new), never in a public issue. Include what it affects, the platform, and how to reproduce it.

## What to expect

- **Project files hold no credentials.** They can still name any server, image and environment variable. Read one you did not write before you deploy it, above all its `secrets`: `nsgo-deploy` sends the values of those variables to the app. It refuses only the variables it reads its own credentials from.
- **Passwords are bound to a server.** An SSH password is only sent to the server you name for it, and a registry password is only used for the registry you name. Railway stores that one, and a Docker server sees it pass through. With an unknown or changed SSH host key nothing is sent: `nsgo-deploy` stops, and the desktop app asks you to check the fingerprint.
- **Secrets are masked.** A plan never shows the value of one. In errors and logs they are found by their value, which is a safety net: one shorter than four bytes, or printed in another form, gets through. Fly.io gives no secret back, and Railway no sealed variable, so in their logs only values you give again are masked: for `nsgo-deploy`, the ones set in its environment, and for the desktop app, the ones typed under Connection.
- **Who can read a deployed secret** is up to the platform. In Kubernetes, anyone who may read Secrets, create Pods or run commands in them in the namespace. On Railway, anyone with access to the variables. On a Docker server, anyone who can use Docker there. Fly.io shows only a digest, but anyone who can run commands in a Machine can read the value.
- **The desktop app** keeps the credentials you sign in with in the system's secret store, or in memory until it quits if there is none or it refuses them. Values of the app's own secrets are only ever in memory.
