---
title: Target Controller Documentation
weight: 50
---

## Overview

The Target controller is the central orchestrator of the SolAr rendering pipeline. It manages the lifecycle of `Target` custom resources and drives the two-stage rendering pipeline that produces deployable Helm charts for each target cluster.

For each Target, the controller:

1. Resolves the render `Registry` referenced by `spec.renderRegistryRef`.
2. Builds a pull-secret lookup by listing all `RegistryBinding` resources for the Target, resolving each bound Registry, and mapping `hostname` to `targetPullSecretName`. See [ADR 010](../adrs/010-registry-credentials.md).
3. Collects all `ReleaseBinding` resources that reference the Target.
4. Keeps only the newest of several bindings controlled by the same Profile, preferring a binding that is not being deleted: while a Profile replaces a binding, the old one still exists for a moment and is filtered as superseded. Then runs the release resolver to deduplicate releases by `uniqueName` (highest priority wins) and enforce anti-affinity rules. Sets the `ReleasesResolved` condition and records each binding's outcome in `status.resolvedBindings` (see [Resolved Bindings](#resolved-bindings)).
5. Creates a per-release `RenderTask` for each accepted Release (Stage 1). Each resource's `PullSecretName` is populated from the pull-secret lookup by matching the resource's repository host.
6. Once all release RenderTasks succeed, creates a bootstrap `RenderTask` that bundles all rendered release charts (Stage 2). Bootstrap releases use the render registry's `targetPullSecretName`.
7. Creates a `RenderBinding` and a `RenderArtifact` for each successfully pushed chart, so a shared OCI tag is only deleted once no Target needs it. The binding is created first; see the [RenderArtifact controller](./renderartifact_controller.md).
8. Manages cleanup of stale RenderTasks and RenderBindings when the release set changes, and deletes all owned RenderBindings when the Target itself is deleted.

See [Rendering Pipeline](../rendering-pipeline.md) for a detailed description of the two-stage pipeline.
See [ADR 004](../adrs/004-Unique-Release-Name.md) for the motivation and design of the release resolver.

## Architecture

```mermaid
flowchart TD
    subgraph Inputs
        RB[ReleaseBindings]
        RegB[RegistryBindings]
        Reg[Registry]
        Rel[Releases]
    end

    subgraph Target Controller
        Ctrl[TargetReconciler]
        Resolver[Release Resolver]
    end

    subgraph Outputs
        RT1["RenderTask\n(per release)"]
        RT2["RenderTask\n(bootstrap)"]
    end

    RB -->|triggers| Ctrl
    RegB -->|triggers| Ctrl
    Reg -->|triggers| Ctrl
    Rel -->|triggers| Ctrl
    RT1 -->|status change triggers| Ctrl
    RT2 -->|status change triggers| Ctrl

    Ctrl -->|collected bindings| Resolver
    Resolver -->|accepted releases| Ctrl
    Ctrl -->|creates/tracks| RT1
    Ctrl -->|creates/tracks| RT2
```

## Status Conditions

```mermaid
stateDiagram-v2
    [*] --> RegistryUnresolved: Target created
    RegistryUnresolved --> RegistryResolved: Registry found with SolarSecretRef
    RegistryResolved --> SigningKeyUnresolved: Signing key Secret missing or invalid
    SigningKeyUnresolved --> ReleasesResolved: Signing key Secret fixed
    RegistryResolved --> ReleasesResolved: Release resolver runs
    ReleasesResolved --> ReleasesRendering: ReleaseBindings exist and accepted
    ReleasesRendering --> ReleasesRendered: All release RenderTasks succeeded
    ReleasesRendered --> BootstrapRendering: Bootstrap RenderTask created
    BootstrapRendering --> BootstrapReady: Bootstrap RenderTask succeeded
    BootstrapRendering --> BootstrapFailed: Bootstrap RenderTask failed
    ReleasesRendering --> ReleasesFailed: Any release RenderTask failed
```

| Condition            | Status  | Reason                       | Description                                                         |
| -------------------- | ------- | ---------------------------- | ------------------------------------------------------------------- |
| `RegistryResolved`   | `True`  | `Resolved`                   | Registry found and has `solarSecretRef`                             |
| `RegistryResolved`   | `False` | `NotFound`                   | Registry resource not found                                         |
| `RegistryResolved`   | `False` | `MissingSolarSecretRef`      | Registry exists but lacks push credentials                          |
| `SigningKeyResolved` | `True`  | `Resolved`                   | Secret from `spec.signing.solarPrivateKeySecretRef` holds a cosign key |
| `SigningKeyResolved` | `False` | `NotFound`                   | Signing key Secret not found                                        |
| `SigningKeyResolved` | `False` | `InvalidSigningKey`          | `cosign.key` is missing or not a cosign key PEM, or `cosign.pub` is missing or not a PEM public key |
| `ReleasesResolved`   | `True`  | `NoConflicts`                | All bound releases accepted; no deduplication or anti-affinity needed |
| `ReleasesResolved`   | `True`  | `Resolved`                   | Some releases were filtered; message lists filtered bindings         |
| `ReleasesResolved`   | `False` | `NoReleaseBindings`          | No ReleaseBindings found for this Target                            |
| `ReleasesResolved`   | `True`  | `NoReleaseBindings`          | `pruneWhenUnbound` Target without ReleaseBindings, nothing to resolve |
| `ReleasesRendered`   | `True`  | `AllRendered`                | All release RenderTasks completed successfully                       |
| `ReleasesRendered`   | `True`  | `NoReleaseBindings`          | `pruneWhenUnbound` Target without ReleaseBindings, empty bootstrap rendered |
| `ReleasesRendered`   | `False` | `NoReleaseBindings`          | No ReleaseBindings found for this Target; the UI shows it as Idle   |
| `ReleasesRendered`   | `False` | `BindingsNotGranted`         | `pruneWhenUnbound` Target: bindings name it but none is visible, no empty bootstrap |
| `ReleasesRendered`   | `False` | `AllReleaseBindingsFiltered` | All ReleaseBindings were filtered by the resolver                   |
| `ReleasesRendered`   | `False` | `Pending`                    | Waiting for release RenderTasks to complete                         |
| `ReleasesRendered`   | `False` | `MissingDependencies`        | One or more Releases or ComponentVersions not found                 |
| `ReleasesRendered`   | `False` | `ReleaseFailed`              | At least one release RenderTask failed                              |
| `BootstrapReady`     | `True`  | `Ready`                      | Bootstrap RenderTask succeeded; `ChartURL` populated                |
| `BootstrapReady`     | `False` | `Failed`                     | Bootstrap RenderTask failed                                         |
| `BootstrapReady`     | `False` | `Pending`                    | Bootstrap RenderTask for the current `bootstrapVersion` is running  |

Without `pruneWhenUnbound`, a reconcile that finds no ReleaseBindings deletes the bootstrap RenderTask, removes `BootstrapReady` and
increments `bootstrapVersion`, so a later bind never reuses the deleted chart tag. A reconcile that
stops earlier, e.g. on an unresolved Registry, does none of that.

When ReleaseBindings in other namespaces point at the Target but no ReferenceGrant in its namespace authorizes them, the
`ReleasesResolved` message (every reason) and the `ReleasesRendered`/`NoReleaseBindings` message end with
`ReleaseBindings not granted by a ReferenceGrant: <n> from namespace <ns>`, one entry per namespace. The bindings
themselves report `Granted=False` (see the [ReleaseBinding controller](./releasebinding_controller.md)).

`SigningKeyResolved` is only set on a Target with `spec.signing`. A False `SigningKeyResolved` stops reconciliation like the registry conditions do: no RenderTask is created, and cleanup of removed bindings waits until the key is fixed. The controller does not decrypt the key. The key Secret also needs the public key in `cosign.pub`, from which the controller computes the key ID. A wrong `cosign.password`, or a `cosign.pub` that does not belong to `cosign.key`, shows as `ReleasesRendered` `ReleaseFailed`, or as `BootstrapReady` `False` with reason `Failed` for the bootstrap render, with the reason in the render Job's log. Changing the Secret renders the failed tasks again (see [RenderTask controller](./rendertask_controller.md#signing-key-signingkeysecretref)).

Every RenderTask of a signed Target carries `spec.signing.keyID`, the ID of the public key it was created for. The renderer refuses to push when the key it mounted is a different one (see the [RenderTask controller](./rendertask_controller.md#signing-key-signingkeysecretref)). Rotating the key gives new tags and task names, and the stale tasks are cleaned up after the new bootstrap succeeds. A stale task whose pod starts after the rotation fails without pushing, which does not affect the Target's conditions, because they only follow tasks named for the current key. See [Signing rendered charts](../../operator-manual/signing.md) for the operator's side of a rotation.

## Removing the last ReleaseBinding

By default the controller deletes the Target's RenderTasks and RenderBindings once no ReleaseBinding is left. GC
then removes the charts from the registry, but no new bootstrap is published, so Flux keeps the releases running
on the cluster. Before deleting the bootstrap RenderTask, the controller moves `status.bootstrapVersion` to the
next version. A later bind renders that new version instead of pushing other content under a tag that was
already published.

With `spec.pruneWhenUnbound: true` the controller publishes an empty bootstrap instead, and Flux removes the
releases. Zero bindings can be a moment in a delete and recreate, e.g. a Profile re-apply, so it waits until
the Target stayed unbound for a grace period (2 minutes) and then confirms with an uncached list that no
ReleaseBinding names the Target. A binding that names the Target without being visible to it, e.g. for lack
of a ReferenceGrant, blocks the empty bootstrap with `BindingsNotGranted`. The grace period is tracked in memory,
a controller restart starts it again. The field is off by default, so an upgrade does not prune Targets that
have no ReleaseBindings but still run workloads.

On a signed Target, `spec.signing.targetPublicKeySecretName` is part of the bootstrap input. The bootstrap chart renders `spec.verify` with that Secret on every per-release OCIRepository, so Flux verifies the signed release charts.

## Resolved Bindings

`status.resolvedBindings` lists what became of each `ReleaseBinding` that names the Target, including bindings from
other namespaces, sorted by namespace and name. The [TargetReport controller](./targetreport_controller.md) derives
each binding's `Deployed` condition from it, and the UI lists a Target's bound releases from it.

| Binding | `uniqueName` | `desiredRevision` | `renderArtifact` | `filtered` | `message` |
| ------- | ------------ | ----------------- | ---------------- | ---------- | --------- |
| Accepted by the resolver | The bootstrap chart's key, the name the agent reports | The release chart's tag, `RenderTaskSpec.Tag` | The chart's `RenderArtifact` in the Target's namespace, which may not exist until it is rendered | | |
| Filtered (superseded by a newer binding of the same Profile, `uniqueName` conflict, anti-affinity, invalid selector) | Set, if computed | | | `true` | Why it was filtered |
| Unresolved (missing Release or ComponentVersion, or no ReferenceGrant for the ComponentVersion) | Empty | | | | What is missing |

The list is written right after the resolver runs, before the per-release render loop, so the loop's early returns
(such as the first failed RenderTask) don't leave entries behind. Each accepted release's RenderTask spec is computed
once at that point and reused by the loop. `desiredRevision` is therefore known as soon as a Release changes, before
its new chart is rendered, and is empty only if the spec can't be computed. Early returns before the resolver, such as
an unresolved render registry, leave the previous list in place. With no bindings the list is cleared. The list is only
written when it changed.

The list exposes binding and Release names across namespaces: anyone who can read a Target can see the names of the
bindings deployed to it, also from namespaces they can't read. This is deliberate, so a Target's owner sees which
release from another namespace fails. Reading the binding itself still needs access to its namespace.

## Finalizers

| Finalizer | On resource | Purpose |
|---|---|---|
| `solar.opendefense.cloud/target-finalizer` | Target | Allows the controller to observe deletion and run cleanup logic before the object is garbage-collected |

On deletion, the controller:

1. Deletes all RenderTasks owned by the Target.
2. Removes `solar.opendefense.cloud/target-finalizer` from the Target, allowing it to be garbage-collected.

The Registry a Target references cannot be deleted while the Target exists. The Target controller does not handle that itself, see [Deletion protection](../deletion-protection.md).

## RenderTask Naming

| RenderTask type | Name pattern                            |
| --------------- | --------------------------------------- |
| Release         | `render-rel-<release-name>-<hash>`      |
| Bootstrap       | `render-tgt-<target-name>-<version>`    |

## Bootstrap Versioning

The bootstrap chart version is incremented whenever the bootstrap input changes: the set of bound releases or their resolved content, `spec.userdata`, or `spec.signing.targetPublicKeySecretName`. It is also incremented when the signing key changes, compared through the bootstrap RenderTask's `spec.signing.keyID`, and when the bootstrap failed and the key data in the Secret has changed since. This ensures a new chart is pushed whenever the desired state changes. Stale RenderTasks from prior versions are cleaned up after the current bootstrap succeeds.

## Pull Secret Resolution

The controller resolves pull credentials for each resource's OCI repository at render time. This replaces the previously hardcoded `regcred` secret name (#165).

### Algorithm

1. List all `RegistryBinding` objects whose `spec.targetRef` references the current Target.
2. For each RegistryBinding, resolve the referenced `Registry` and record `hostname` → `targetPullSecretName`.
3. For each source resource in the `ComponentVersion`, extract the registry host from the repository URL and look up the pull secret name.
4. Populate `ResolvedResourceAccess.PullSecretName` with the matched value (or empty for anonymous pull).

### Strict vs Relaxed Mode

The controller supports two modes via the `--registry-binding-strict` flag:

| Mode | Flag value | Behavior on unmatched host |
| ---- | ---------- | -------------------------- |
| **Relaxed** (default) | `false` | `PullSecretName` is left empty; rendered OCIRepository omits `secretRef` (anonymous pull) |
| **Strict** | `true` | Rendering fails with an error identifying the unmatched host and resource |

The Helm chart exposes this as `controller.args.registryBindingStrict`.

## Agent Credential Injection

A Release annotated `solar.opendefense.cloud/target-credential: "true"` receives the Target's agent credential (see the [AgentCredential controller](./agentcredential_controller.md)). This is active only when `--agent-apiserver-url` is set.

- Once per reconcile the controller looks up the Target's current credential Secret with `currentAgentCredential`: the newest Secret labelled for the Target that already holds a token. It is nil if the Target is revoked or no token exists yet. A lookup error fails the reconcile, so the existing RenderTasks stay in place instead of rendering the agent without its token.
- For an annotated Release, the release RenderTask then carries `spec.targetCredentialSecretRef` (that Secret), `releaseConfig.agentCredential` (API server URL, CA, Target name and namespace), and a chart tag with the suffix `-<connectionTag>-<credentialTag>`, so it reads `v0.0.<generation>-<pullhash>[-<keyTag>]-<connectionTag>-<credentialTag>`, where `keyTag`, the first 16 hex chars of the signing key ID, is only present for a signed Target. `connectionTag` hashes the API server URL and CA.
- The suffix is needed because the chart repository is shared by all Targets in a namespace: each Target's credential needs its own tag, and a rotated credential or a changed API server URL or CA must not hit the renderer's "already pushed" shortcut. `credentialTag` stays last because the AgentCredential controller matches on it.
- Releases without the annotation keep their exact tags and specs, unless the Target has a signing key. Then every release RenderTask gets the `-<keyTag>` suffix.
- The controller watches `Secret`s carrying the agent-credential label, so a minted or rotated credential triggers a new render.

## Watch Triggers

| Watched Resource  | Mapping                                                                                                      |
| ----------------- | ------------------------------------------------------------------------------------------------------------ |
| `Target`          | Direct reconcile of the Target                                                                               |
| `ReleaseBinding`  | Reconcile the Target referenced by the binding (resolves `spec.targetRef.namespace` for cross-namespace bindings). Its spec is immutable, so updates pass only when deletion starts; the TargetReport controller's status writes don't re-render the Target |
| `RegistryBinding` | Reconcile the Target referenced by the binding. Its spec is immutable, so updates pass only when deletion starts |
| `RenderTask`      | Reconcile the owning Target (status change only)                                                             |
| `Registry`        | Reconcile all Targets that reference the Registry                                                            |
| `Release`         | Reconcile all Targets bound to the Release                                                                   |
| `Secret`          | Reconcile the Target named by the `solar.opendefense.cloud/agent-credential` label (agent credential Secrets only) |
| `Secret`          | Reconcile the Targets in its namespace whose `spec.signing.solarPrivateKeySecretRef` names it                            |
| `ReferenceGrant`  | Reconcile Targets affected by grant changes: grants covering `Target → Registry`, `Release → ComponentVersion`, or `ReleaseBinding → Target` patterns |

Cross-namespace `ReleaseBinding` resources — those created by the Profile controller in the provider namespace with `spec.targetNamespace` set — are collected during reconcile by checking `ReferenceGrant` resources in the Target's namespace. See [ReferenceGrants](../../user-guide/reference-grants.md) for the full authorization model.

## Sequence Diagrams

### New Release added via Profile (triggers bootstrap re-render)

```mermaid
sequenceDiagram
    participant User as Deployment Coordinator
    participant K8s as Kubernetes API
    participant ProfileCtrl as Profile Controller
    participant TargetCtrl as Target Controller
    participant RenderTaskCtrl as RenderTask Controller
    participant Registry as OCI Registry

    User->>K8s: Create Profile (targetSelector, releaseRef)
    K8s->>ProfileCtrl: Reconcile(Profile)
    ProfileCtrl->>K8s: Create ReleaseBinding (Target ← Release)

    K8s->>TargetCtrl: Reconcile(Target) [new ReleaseBinding]
    TargetCtrl->>TargetCtrl: Run release resolver (dedup + anti-affinity)
    TargetCtrl->>K8s: Create release RenderTask
    K8s->>RenderTaskCtrl: Reconcile(RenderTask)
    RenderTaskCtrl->>Registry: Push release chart
    RenderTaskCtrl->>K8s: Update RenderTask status (succeeded)

    K8s->>TargetCtrl: Reconcile(Target) [RenderTask status changed]
    TargetCtrl->>K8s: Update status (ReleasesRendered=True)
    Note over TargetCtrl: Bootstrap input changed → create new bootstrap RenderTask,<br/>delete stale one from prior version
    TargetCtrl->>K8s: Create bootstrap RenderTask
    K8s->>RenderTaskCtrl: Reconcile(RenderTask)
    RenderTaskCtrl->>Registry: Push bootstrap chart
    RenderTaskCtrl->>K8s: Update RenderTask status (succeeded)

    K8s->>TargetCtrl: Reconcile(Target) [RenderTask status changed]
    TargetCtrl->>K8s: Update status (BootstrapReady=True)
```

### Target deletion

```mermaid
sequenceDiagram
    participant User as Cluster Maintainer
    participant K8s as Kubernetes API
    participant TargetCtrl as Target Controller

    User->>K8s: Delete Target
    K8s->>TargetCtrl: Reconcile(Target) [DeletionTimestamp set]
    TargetCtrl->>K8s: List owned RenderTasks
    TargetCtrl->>K8s: Delete all owned RenderTasks
    TargetCtrl->>K8s: List owned RenderBindings
    TargetCtrl->>K8s: Delete all owned RenderBindings
    Note over K8s: RenderArtifact controller GCs any now-unreferenced artifacts
    TargetCtrl->>K8s: Delete all ReleaseBindings referencing the Target
    TargetCtrl->>K8s: Remove target-finalizer
    Note over K8s: Target is garbage-collected
```

## Relationship to Other Controllers

```mermaid
flowchart LR
    ProfileCtrl[Profile Controller] -->|creates| ReleaseBinding
    ReleaseBinding -->|triggers| TargetCtrl[Target Controller]
    TargetCtrl -->|creates| RenderTask
    RenderTask -->|managed by| RenderTaskCtrl[RenderTask Controller]
    RenderTaskCtrl -->|status update triggers| TargetCtrl
```
