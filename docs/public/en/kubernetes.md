---
title: Kubernetes
description: Deploy to a namespace of a cluster, with the kubeconfig you have, as one Deployment, one Service and one Secret.
group: Platforms
order: 8
---

```yaml
targets:
  staging:
    k8s: {context: staging, namespace: web}
```

The namespace must exist. The app becomes a Deployment with the app's name, a Service of the same name if it has a `port`, and a Secret if it has `secrets`.

For a second target in the same namespace, give it a [`name`](project-file.md#a-name-for-a-target) of its own. Changing the name of a target that is deployed already makes a second Deployment, and the old one keeps running.

## Sign in

`nsgo-deploy` uses the files in `KUBECONFIG`, or the default kubeconfig when that is not set. With neither, it uses the cluster it runs in, for a target without `context`.

The user or service account needs these rights in the namespace:

| Resources | Rights |
| --- | --- |
| Deployments, Services, Secrets | Read and write |
| ReplicaSets | Read and patch |
| Pods, their logs, Events | Read |
| Jobs, if the app has a [`releaseCommand`](#release-command) | Read, create, patch and delete |

## Settings

| Key | Meaning |
| --- | --- |
| `context` | The kubeconfig context; the current one when left out |
| `namespace` | Must exist; the context's when left out |
| `cpu` | CPU request, such as `250m`. No limit is set |
| `memory` | Memory request and limit, such as `256Mi` |
| `pullSecret` | An existing image pull Secret, for a private image |
| `deploymentPatch` | A strategic merge patch for the Deployment, for [everything else](#change-anything-else) |

Leave `replicas` out of the project file if an autoscaler sets it: the current count is kept.

## Reach the app

Inside the cluster, the Service answers on the app's `port`. From your computer, forward it:

```sh
kubectl port-forward -n web service/web 8080:8080
```

For a public address, add an Ingress or a Gateway route to that Service yourself.

## Change anything else

`deploymentPatch` is merged into the Deployment. Containers are matched by name, and the app's container has the app's name:

```yaml
k8s:
  namespace: web
  deploymentPatch:
    spec:
      revisionHistoryLimit: 20
      template:
        spec:
          serviceAccountName: web
          containers:
            - name: web
              livenessProbe: {httpGet: {path: /healthz, port: 8080}}
```

It cannot change the image, the app's variables or the replica count, nor `args` if the app has a [`command`](project-file.md#command). The entrypoint is the field that Kubernetes calls `command`, and a patch may set it. A plan shows the values a patch sets as `[secret]`.

## Release command

The [`releaseCommand`](project-file.md#release-command) runs in a Job named after the app, such as `web-release-command`, which is removed at the end. Its Pod is the one of the new release, with everything `deploymentPatch` adds, such as volumes, a service account or sidecars. These parts differ:

- It has no probes, no ports, no lifecycle hooks on the app's container, none of the labels the Service and the Deployment select by, and no rules that spread replicas.
- A volume that only one node can mount, such as `ReadWriteOnce`, holds it back if it lands on another node than the running Pod. The deploy then ends with that reason.
- A NetworkPolicy that lets the app reach its database by the label `nsgo-deployer/app` does not cover it. Allow `nsgo-deployer/release-command: web` too.

If a deploy says that an earlier command still runs, and you know that it hangs, remove it with `kubectl delete job -n web web-release-command`.

## Roll back

A rollback brings back the whole Pod template of an earlier release: image, command, variables, port, health check and the rest. Secrets keep today's values, and the replica count stays.

The releases are the Deployment's ReplicaSets, and Kubernetes keeps ten old ones unless the patch sets `revisionHistoryLimit`. A release that needs a secret you have removed since cannot be restored.

## Take over an app

`nsgo-deploy plan <target> -adopt <app>` shows what [taking over](command-line.md#take-over-an-app) a Deployment that something else created would change. The Deployment and the Service of that name are updated in place:

- The image, port, health check and variables become yours. Everything you do not declare stays: other variables, volumes, more containers, labels and the Service's type.
- A variable you declare under `secrets` without a value keeps the one it has, and moves to a Secret.
- A Service that sends traffic to pods of something else, such as a StatefulSet, is pointed to this app at once. Nothing answers until the app is ready, and the plan warns of it.
- A Deployment that runs several containers needs one with the app's name, or the annotation `kubectl.kubernetes.io/default-container` in its Pod template. Otherwise it cannot be taken over.
- Whatever made them can still change them. Take them out of its files, or it puts its own version back.

## What it leaves alone

- Fields that others set on the same objects stay, such as annotations added with `kubectl`.
- A Deployment or Service of the same name that something else created is refused until you [take it over](#take-over-an-app). One that Argo CD or Flux manages is always refused. For an app that Argo CD manages, use an [Argo CD target](argo-cd.md).
- `destroy` deletes the Deployment, the Service and the app's Secrets. The namespace stays.
