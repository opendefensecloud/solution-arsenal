# Rendering Pipeline

This document describes how SolAr renders Helm charts for deployment targets and how the resulting FluxCD resources relate to each other.

## Overview

When a Target has ReleaseBindings (created manually or via Profiles), the Target controller orchestrates a two-stage rendering pipeline:

1. **Release rendering** — each bound Release is rendered into a standalone Helm chart and pushed to the render registry.
2. **Bootstrap rendering** — all rendered release charts are bundled into a single bootstrap Helm chart per target, which FluxCD installs on the target cluster.

```mermaid
flowchart TD
    subgraph "User Resources"
        Target
        Release1["Release A"]
        Release2["Release B"]
        RB1["ReleaseBinding A→Target"]
        RB2["ReleaseBinding B→Target"]
        Profile["Profile"]
    end

    subgraph "Render Pipeline"
        RT1["RenderTask<br/>render-rel-a-*"]
        RT2["RenderTask<br/>render-rel-b-*"]
        RTB["RenderTask<br/>render-tgt-target-N"]
    end

    subgraph "OCI Registry"
        ChartA["release-a chart"]
        ChartB["release-b chart"]
        Bootstrap["bootstrap-target chart"]
    end

    Profile -->|creates| RB2
    RB1 -->|binds| Release1
    RB1 -->|binds| Target
    RB2 -->|binds| Release2
    RB2 -->|binds| Target

    Target -->|creates| RT1
    Target -->|creates| RT2
    RT1 -->|pushes| ChartA
    RT2 -->|pushes| ChartB

    Target -->|creates| RTB
    RTB -->|bundles| ChartA
    RTB -->|bundles| ChartB
    RTB -->|pushes| Bootstrap
```

## Stage 1: Release RenderTasks

For each ReleaseBinding on a Target, the Target controller creates a per-release RenderTask scoped to that target. The RenderTask name is deterministic: `render-rel-<release-name>-<hash>`, where the hash is derived from the release namespace, release name, target name, and release generation. Since RenderTask is a namespaced resource, each target in a namespace gets its own release RenderTask.

When multiple Targets in the same namespace share the same render Registry and reference the same Release, they each create a separate RenderTask, but the renderer job handles deduplication at the artifact level — it skips rendering if the chart already exists in the registry.

The renderer container produces a Helm chart that wraps the original OCM component's entrypoint chart. The rendered chart template contains:

- A FluxCD **OCIRepository** pointing to the original chart in the source registry
- A FluxCD **HelmRelease** that installs the chart from that OCIRepository
- A **ConfigMap** of rendered Helm values, referenced by the HelmRelease via `valuesFrom` — only when the component ships a [values template](../user-guide/helm-values-templating.md)

Discovery pins the chart Flux pulls by digest where it can, so an overwritten chart tag does not change what gets deployed. The limits are:

- A resource is pinned only when its component descriptor records an `ociArtifactDigest/v1` SHA-256 digest for it, which `ocm add componentversion` does for OCI artifacts. Without one, the OCIRepository keeps using the tag.
- Pinning happens when discovery writes a ComponentVersion: when it is first discovered, or when a registry webhook reports its descriptor again with the same digest. A ComponentVersion discovered before pinning existed keeps its tags until then.
- Container images are not pinned. A values template gets them from the component descriptor, which carries a digest only when the resource's `imageReference` already has one.
- The values template comes from the component descriptor, which OCM looks up by tag only. The renderer then checks that the descriptor manifest it fetched has the ComponentVersion's `spec.digest`, or for a descriptor stored as an OCI index, that it is the first manifest of the index with that digest. It fails the render otherwise, so it renders exactly what it checked.

The chart tag includes a hash of the component reference and the resource references (repository, tag, insecure flag), so a ComponentVersion whose pins or resource locations change gets its release charts rendered again instead of hitting the renderer's "already pushed" shortcut.

The same render inputs give the same chart digest, also when a tag is pushed again after garbage collection deleted it. For that, every pushed chart carries a fixed timestamp: the files in its archive and the creation time of its OCI manifest are set to `1970-01-01T00:00:00Z`. A chart dated 1970 in the registry is intended.

This holds only as long as the [values template](../user-guide/helm-values-templating.md) is deterministic. A template that calls sprig functions like `randAlphaNum`, `uuidv4`, `now` or `genCA` renders different values on every render, and with them a different digest.

## Stage 2: Bootstrap RenderTask

Once all release RenderTasks have succeeded, the Target controller creates a bootstrap RenderTask (`render-tgt-<target>-<version>`). This bundles all rendered release charts into a single bootstrap Helm chart.

The bootstrap chart template iterates over all releases and creates, for each one:

- A FluxCD **OCIRepository** pointing to the rendered release chart in the render registry
- A FluxCD **HelmRelease** that installs the rendered release chart

These are the **inner HelmReleases** — they are managed by the **outer HelmRelease** (the bootstrap itself).

Each release is keyed in the bootstrap input by its **`uniqueName`** — the same deduplication key the release resolver uses (`Release.Spec.UniqueName`, or the OCM component name from the ComponentVersion when unset; see [ADR 004](./adrs/004-Unique-Release-Name.md)). This is deliberate: the Kubernetes release object name is **not** unique across namespaces, so two same-named releases bound from different namespaces (possible with cross-namespace ReleaseBindings) would otherwise collide and silently overwrite each other in the bootstrap map. Because the resolver guarantees `uniqueName` is unique among accepted releases, keying on it keeps every release distinct.

### Bootstrap Versioning

The bootstrap chart version is `v0.0.<bootstrapVersion>`, where `bootstrapVersion` is stored in `target.status.bootstrapVersion`. Each time the bootstrap content changes (e.g. a Profile creates a new ReleaseBinding) the controller picks a higher version and a new chart is pushed. It also moves on when the last ReleaseBinding is removed (see [Removing the last ReleaseBinding](./target_controller.md#removing-the-last-releasebinding)).

Targets pull the highest tag, so a new version must be above every tag already in the bootstrap repository. The status alone cannot guarantee that: it is lost when the Target is deleted and created again or when SolAr's etcd is lost or restored from a backup, while the tags stay in the registry. The controller therefore lists the tags of `<namespace>/bootstrap-<target>` when it decides on a new render and takes one above the highest of them and of the status. A first render into an empty repository is `v0.0.1`; a Target re-applied after its tags went up to `v0.0.7` continues with `v0.0.8`. While the registry cannot be listed no version is chosen: `BootstrapReady` is `False` with reason `RegistryUnavailable` and the render waits.

A version is used for one render only. It is written to the status before its RenderTask is created, and when the RenderTask of the current version is gone the next render takes a new version instead of pushing to the old tag again.

A rendered bootstrap is looked up in the registry from time to time (every 10 minutes per Target, and once after the controller starts). If its chart is not there, for example after a restore of an older etcd backup, it is rendered again under a new version. A registry that gives no answer, or credentials that cannot be read, are not "not there": the bootstrap stays as it is and the lookup is repeated after the same interval.

## HelmRelease Hierarchy

When FluxCD installs the bootstrap chart on a target cluster, the result is a three-level hierarchy:

```
Outer HelmRelease (solar-bootstrap)
  └── Bootstrap chart (bootstrap-<target>)
        ├── Inner HelmRelease (solar-bootstrap-<release-a>)
        │     └── Release chart (release-<release-a>)
        │           └── Innermost HelmRelease
        │                 └── Original application chart (e.g. demo)
        └── Inner HelmRelease (solar-bootstrap-<release-b>)
              └── Release chart (release-<release-b>)
                    └── Innermost HelmRelease
                          └── Original application chart
```

| Level     | Resource                                | Created By               | Purpose                                                          |
| --------- | --------------------------------------- | ------------------------ | ---------------------------------------------------------------- |
| Outer     | HelmRelease `solar-bootstrap`           | User / GitOps            | Installs the bootstrap chart from the render registry            |
| Inner     | HelmRelease `solar-bootstrap-<release>` | Bootstrap chart template | Installs each rendered release chart                             |
| Innermost | HelmRelease `<bootstrap>-<component>`   | Release chart template   | Installs the original application chart from the source registry |

### Name Truncation

Inner HelmRelease names are constructed as `<bootstrap-release-name>-<release-key>`, where `<release-key>` is the release's `uniqueName` (the bootstrap map key described in Stage 2). Since Kubernetes object names are limited to 253 characters (and Helm release names to 53), names exceeding 53 characters are truncated and suffixed with a short SHA-256 hash to preserve uniqueness.

## Data Flow: From ReleaseBinding to Deployment

```mermaid
sequenceDiagram
    participant User
    participant Target Controller
    participant RenderTask Controller
    participant Registry
    participant FluxCD

    User->>Target Controller: Create ReleaseBinding
    Target Controller->>Target Controller: Resolve Release → ComponentVersion
    Target Controller->>RenderTask Controller: Create release RenderTask
    RenderTask Controller->>Registry: Push rendered release chart
    RenderTask Controller->>Target Controller: RenderTask succeeded

    Target Controller->>Target Controller: All releases rendered, bump bootstrapVersion
    Target Controller->>RenderTask Controller: Create bootstrap RenderTask
    RenderTask Controller->>Registry: Push bootstrap chart (v0.0.N)
    RenderTask Controller->>Target Controller: Bootstrap RenderTask succeeded

    FluxCD->>Registry: Poll OCIRepository, detect new version
    FluxCD->>FluxCD: Install/upgrade bootstrap HelmRelease
    FluxCD->>FluxCD: Bootstrap chart creates inner HelmReleases
    FluxCD->>FluxCD: Inner releases install application workloads
```

## Artifact Tracking and Cleanup

Every successful RenderTask — release and bootstrap alike — causes the Target controller to create a `RenderBinding` and a `RenderArtifact` for the pushed chart. The RenderArtifact records the OCI coordinates; the RenderBinding records that this Target still needs them.

This matters because release chart paths are scoped by namespace rather than by target name (see [Registry Layout](#registry-layout)), so two Targets in the same namespace bound to the same Release push to the same tag — as long as they also resolve the same render Registry and the same pull secrets, both of which feed the coordinates. The RenderArtifact name is derived from those coordinates, so such Targets converge on one object and hold one binding each. Deleting one Target deletes only its own bindings; the tag survives as long as another binding remains, and is deleted from the registry when the last one goes.

Bootstrap charts are never shared this way: their path includes the target name, so each Target's bootstrap artifact has exactly one binding.

See the [RenderArtifact controller](./renderartifact_controller.md) for the reference-counting and OCI cleanup details.

## Registry Layout

Release chart paths are scoped by both the target namespace and the release namespace to avoid collisions when the same release name appears in multiple namespaces. Release names are not unique across namespaces; the namespace qualifier ensures no collision even when two namespaces define a release with the same name. Bootstrap charts are scoped by target namespace only.

For a target `cluster-1` in namespace `prod` with two releases also in `prod`:

```text
<registry-hostname>/
  prod/
    prod/
      release-my-app-release         # Rendered release chart (v0.0.0)
      release-monitoring-release     # Rendered release chart (v0.0.0)
    bootstrap-cluster-1              # Bootstrap chart (v0.0.<bootstrapVersion>)
```

In a cross-namespace setup where the releases live in a `provider` namespace:

```text
<registry-hostname>/
  prod/
    provider/
      release-my-app-release         # Rendered release chart (v0.0.0)
      release-monitoring-release     # Rendered release chart (v0.0.0)
    bootstrap-cluster-1              # Bootstrap chart (v0.0.<bootstrapVersion>)
```

## Profiles and Indirect Binding

Profiles automate ReleaseBinding creation. A Profile references a Release and a target label selector. The Profile controller watches for matching Targets and creates ReleaseBindings with owner references back to the Profile.

When a Profile creates a new ReleaseBinding for a Target that already has a bootstrap chart, the Target controller detects the changed release set, raises `bootstrapVersion`, and triggers a new bootstrap render that includes the additional release.
