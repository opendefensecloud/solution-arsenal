# RenderTask Controller Documentation

## Overview

The RenderTask controller manages the lifecycle of `RenderTask` custom
resources in SolAr. It creates and manages a Kubernetes Job that executes the
renderer container, along with a configuration Secret.

A RenderTask is immutable once created.

## Architecture

```mermaid
flowchart TD
    subgraph Kubernetes
        Ctrl[RenderTask Controller]
        RT[RenderTask]
        J[Job]
        J -->|creates| Renderer[Renderer Pod]
        CS[Config Secret]
        PS[Push Secret]
        SS[Source Secret]
        KS[Signing Key Secret]
    end

    subgraph Registry
        Chart[OCI Helm Chart]
        Comp[OCM Component]
    end

    Ctrl -->|reconciles| RT

    RT -->|creates| CS
    RT -->|creates| J
    RT -.->|referenced via pushSecretRef| PS
    RT -.->|referenced via sourceSecretRef| SS
    RT -.->|referenced via signingKeySecretRef| KS

    Renderer -->|pushes| Chart
    Renderer -->|reads values template| Comp

    Renderer -.-|mounts| CS
    Renderer -.-|mounts| PS
    Renderer -.-|mounts / env from| SS
    Renderer -.-|mounts / env from| KS
```

## Resource Owner References

```mermaid
flowchart LR
    subgraph RenderTask
        RT[RenderTask]
    end

    subgraph Owned Resources
        JS[Job]
        CS[Config Secret]
    end

    RT -->|owns| JS
    RT -->|owns| CS
```

## Status Conditions

The controller updates the RenderTask status with the following conditions:

```mermaid
stateDiagram-v2
    [*] --> JobScheduled: Job Created
    JobScheduled --> JobSucceeded: job.Status.Succeeded > 0
    JobScheduled --> JobFailed: job.Status.Failed > 0
    JobScheduled --> JobScheduled: job active
    JobSucceeded --> [*]
    JobFailed --> [*]
```

| Condition      | Status  | Reason                     |
| -------------- | ------- | -------------------------- |
| `JobScheduled` | `True`  | Job is running (active)    |
| `JobScheduled` | `False` | Job does not exist         |
| `JobSucceeded` | `True`  | Job completed successfully |
| `JobFailed`    | `True`  | Job failed                 |

## Resource Naming Convention

| Resource     | Name Pattern               | Namespace |
| ------------ | -------------------------- | --------- |
| RenderJob    | `render-<rendertask-name>` | Inherited |
| ConfigSecret | `render-<rendertask-name>` | Inherited |

## Cleanup Behavior

- **On successful completion**: Deletes Job and config Secret.
- **On deletion**: Owned resources (Job and config Secret) are garbage-collected by Kubernetes via owner references.
- **On failure**: Config Secret is deleted after `spec.failedJobTTL` (default 1 hour). The Job is removed by Kubernetes via `TTLSecondsAfterFinished`.
- **On recreation under the same name**: The Target controller recreates tasks under their old name, after spec drift or to retry a failed render. A Job or config Secret controlled by an earlier RenderTask of that name is deleted before the new task creates its own, so the new task never reads the old Job's status. An object of that name that no such RenderTask controls is left alone, and the task reports an error instead.

## Controller Configuration

Configuration of the controller is managed by the controller manager. The
RenderTask controller can be configured with the following parameters:

| Parameter                  | Type       | Description                                                                                    |
| -------------------------- | ---------- | ---------------------------------------------------------------------------------------------- |
| `RendererImage`            | `string`   | Image to be used for the render Job / Pod                                                      |
| `RendererCommand`          | `string`   | Command for the render Job / Pod                                                               |
| `RendererArgs`             | `[]string` | Additional args for the render Job / Pod                                                       |
| `RendererCAConfigMap`      | `string`   | ConfigMap name carrying a CA bundle mounted into the render Pod for registry connections       |
| `RendererImagePullSecrets` | `[]string` | Image pull Secret names attached to the render Pod (must exist in each RenderTask's namespace) |

## Per-Task Registry Credentials

A render Job talks to two registries, and each gets its own credentials on
the RenderTask spec.

### Push credentials (`pushSecretRef`)

Each RenderTask carries its own `baseURL` and `pushSecretRef`, which are
resolved by the Target controller from the Target's `renderRegistryRef`:

1. The Target references a **Registry** resource via `spec.renderRegistryRef`.
2. The Registry provides the OCI hostname (`spec.hostname`) and a secret
   reference (`spec.solarSecretRef`) containing push credentials.
3. When creating a RenderTask, the Target controller sets these values on the
   RenderTask spec so the renderer Job can authenticate to the registry.

If `pushSecretRef` is set on the RenderTask, the controller mounts the
referenced secret directly into the renderer Pod. The push secret is managed
externally and is not owned by the RenderTask.

A `kubernetes.io/dockerconfigjson` push secret is mounted as
`/etc/renderer/docker/config.json`, and `DOCKER_CONFIG` is set to the directory
`/etc/renderer/docker`. It has to be the directory, because the keychain that
signing authenticates with looks for `config.json` inside it.

### Target credential (`targetCredentialSecretRef`)

When `spec.targetCredentialSecretRef` is set, the Job's container gets the env var `TARGET_CREDENTIAL_TOKEN`, sourced from that Secret's `token` key via a `secretKeyRef`. The token value never passes through the RenderTask or its config Secret.

Before it creates the Job, the controller checks that the Secret is a credential of the Target that owns the task: `spec.ownerKind` must be `Target` in the task's namespace, and the Secret must carry the labels `solar.opendefense.cloud/agent-credential: <ownerName>` and `solar.opendefense.cloud/agent-credential-target-uid: <Target UID>`. Otherwise no Job is created, an `InvalidTargetCredential` event is recorded and the reconcile is retried. Creating such a RenderTask also needs the verb `inject-target-credential` on `rendertasks` (admission plugin `SolarTargetCredential`); the controller-manager's ClusterRole holds it.

### Signing key (`signingKeySecretRef`)

The Target controller copies `spec.signing.solarPrivateKeySecretRef` from the Target onto its release and bootstrap RenderTasks, once the key passed validation (see the `SigningKeyResolved` condition of the [Target controller](./target_controller.md)).

- The Secret's `cosign.key` is mounted read-only at `/etc/renderer/signing/cosign.key`, through a `subPath` mount so the file never changes while the pod runs. Only this path goes into the config Secret, as `signing.keyPath`, next to the task's `signing.keyID`. The RenderTask spec holds just the Secret name and `spec.signing.keyID`. A `spec.signing` on a task without `signingKeySecretRef` is ignored.
- `COSIGN_PASSWORD` comes from the Secret's `cosign.password` via an optional `secretKeyRef`, because a key may have an empty password.
- The key ID is the hex SHA-256 of the key's public half in DER SubjectPublicKeyInfo form (`v1alpha1.SigningKeyID`). The Target controller computes it from the Secret's `cosign.pub` without decrypting the private key. Before it pushes anything, and before it checks for an existing chart, the renderer decrypts the private key, derives its public key and fails unless its ID equals `signing.keyID`. The Job reads the Secret when its pod starts, so a task created before a key rotation, or a retry of it, would otherwise sign its tag with the new key. A key and password from different Secret versions fail the same way, either when decrypting or when comparing IDs. A config with `signing` but no `keyID` fails the same way.
- A release RenderTask carries the first 16 hex chars of the key ID in its tag, so it reads `v0.0.<generation>-<pullhash>-<keyTag>`, followed by the agent credential suffix if there is one. The chart repository is shared by all Targets in a namespace, and a re-push under a shared tag would break the earlier signature. The key ID is public, so the tag reveals nothing about the private key or its password.
- The same key tag goes into the hash in the task name (`render-rel-<release-name>-<hash>`), so a task created for a new key gets a new name.
- A bootstrap RenderTask keeps its name and tag pattern, because its repository belongs to one Target. A new key still leads to a new bootstrap version: the Target controller compares the bootstrap task's `spec.signing.keyID` as well as its input.
- Every RenderTask of a signed Target records the key Secret's `resourceVersion` in the annotation `solar.opendefense.cloud/signing-key-version`. A changed password keeps the key ID, and with it the task name and tag. So when a task has failed and the Secret has changed since, the Target controller creates the release task again under the same name, or the bootstrap under a new version. This is how fixing a wrong password renders again.
- Like `targetCredentialSecretRef`, creating or changing a RenderTask with `signingKeySecretRef` needs the verb `inject-target-credential` on `rendertasks`, so only solar-controller-manager can point a render Job at a key.

### Source credentials (`sourceSecretRef`)

The renderer also reads the OCM component itself, to fetch and render the
component's [helm values template](../user-guide/helm-values-templating.md).
That source registry is frequently not the push registry.

The Target controller resolves it by matching the ComponentVersion's
`spec.registry` hostname against the Registry resources in the ComponentVersion's
namespace, and copies that Registry's `spec.solarSecretRef` onto the
RenderTask as `sourceSecretRef`. A source registry with no matching
Registry resource is read anonymously.

Both shapes a `solarSecretRef` can take are handled, mirroring the push path:
A basic-auth Secret and a `kubernetes.io/dockerconfigjson` Secret.
Basic-auth selection is by key rather than Secret type, because the discovery
worker consumes `solarSecretRef` the same way and existing credentials are a mix
of `kubernetes.io/basic-auth` and `Opaque`. Keys present but empty are treated as
absent. The docker config is mounted at its own path so it cannot collide with
the push secret's, which commonly belongs to a different registry.

A Secret matching neither shape leaves the renderer on anonymous access. There is
no implicit fallback: SolAr never applies OCM's default config handlers, so
`~/.docker/config.json` is not consulted unless passed explicitly.

Only secret _names_ are stored on the RenderTask. Credential material never
goes into `RendererConfig`, because that struct is inlined into
`RenderTaskSpec` and would end up readable by anyone with RenderTask read
access.
