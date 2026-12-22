---
title: Profile Controller Documentation
weight: 40
---

## Overview

The Profile controller manages the lifecycle of `Profile` custom resources in SolAr. It evaluates each Profile's `targetSelector` label selector against Targets in the same namespace and, when a `ReferenceGrant` permits it, against Targets in other namespaces as well. It creates or deletes `ReleaseBinding` resources accordingly.

Each owned binding follows the Profile's `releaseRef`. A binding's `spec.releaseRef` is immutable, so when the Profile's `releaseRef` changes, the controller replaces each binding: it creates a binding for the new Release first and deletes the old one after, so a Target is never rendered without a binding during the switch. The new binding gets a new name. Until the old one is gone, the Target controller ignores it as superseded, so the Target never renders both Releases. If the controller finds several bindings for the current Release, for example after a retry, it keeps the newest and deletes the others. It lists the bindings from the API server, not the cache, so a binding it deleted earlier is never kept in place of its live replacement.

A Profile is the mechanism for automated, fleet-wide rollouts: rather than manually binding each Target to a Release, an operator defines a Profile that continuously keeps the binding set in sync with the set of matching Targets.

`ReleaseBinding` resources are always created in the **Profile's namespace**. When the matched Target lives in a different namespace, the binding's `spec.targetRef.namespace` names the Target's namespace. The Target controller discovers these cross-namespace bindings using the same `ReferenceGrant`. See [ReferenceGrants](../../user-guide/reference-grants.md) for details.

## Architecture

```mermaid
flowchart TD
    subgraph Kubernetes
        Ctrl[Profile Controller]
        Prof[Profile]
        T1[Target A]
        T2[Target B]
        T3[Target C ✗]
        RB1[ReleaseBinding A]
        RB2[ReleaseBinding B]
        Rel[Release]
    end

    Ctrl -->|reconciles| Prof
    Prof -->|evaluates targetSelector| T1
    Prof -->|evaluates targetSelector| T2
    Prof -->|no match| T3

    Prof -->|creates / owns| RB1
    Prof -->|creates / owns| RB2

    RB1 -->|binds Target A to| Rel
    RB2 -->|binds Target B to| Rel
```

## Resource Owner References

```mermaid
flowchart LR
    subgraph Profile
        P[Profile]
    end

    subgraph Owned Resources
        RB1[ReleaseBinding A]
        RB2[ReleaseBinding B]
    end

    P -->|owns| RB1
    P -->|owns| RB2
```

ReleaseBindings are created with a controller owner reference to the Profile, through which the garbage collector deletes them with the Profile.

## Status Fields

| Field              | Description                                      |
| ------------------ | ------------------------------------------------ |
| `matchedTargets`   | Number of Targets currently matched by the selector |

## Watch Triggers

The Profile controller is triggered when:

- A `Profile` resource is created, updated, or deleted.
- A `ReleaseBinding` owned by the Profile changes (via `Owns`).
- A `Target` in the same namespace changes — the controller re-evaluates all Profiles whose selector might match the changed Target.
- A `Target` in another namespace changes — if a `ReferenceGrant` in that namespace permits the Profile's namespace to access Targets there, the controller re-evaluates matching Profiles.
- A `ReferenceGrant` changes — the controller re-evaluates all Profiles in namespaces listed in the grant's `from` entries.

## ReleaseBinding Naming

ReleaseBindings are created with `generateName` using the pattern:

```text
<profile-name>-<target-name>-<random-suffix>
```

Names are truncated to 57 characters before the suffix to stay within the 63-character Kubernetes label value limit.

## Deletion Behavior

> **Warning:** Deleting a Profile can undeploy its Release from every matched Target.

The Profile's ReleaseBindings carry a controller owner reference to it, so the Kubernetes garbage collector deletes them with the Profile. A Target keeps its releases running when it loses its last binding and does not set `pruneWhenUnbound` (see [Target controller](target_controller.md)). The Release stays protected from deletion until the bindings are gone (see [Deletion protection](../deletion-protection.md)).

`kubectl delete profile <name> --cascade=orphan` keeps the bindings deployed without an owner. No Profile updates or deletes them anymore, so delete them by hand once they are no longer needed.

## Relationship to Other Controllers

```mermaid
flowchart LR
    ProfileCtrl[Profile Controller] -->|creates / updates / deletes| ReleaseBinding
    ReleaseBinding -->|triggers| TargetCtrl[Target Controller]
    TargetCtrl -->|creates| RenderTask
```

Deleting a Profile cascades into:

1. The garbage collector deletes all owned ReleaseBindings.
2. Target controller notices the missing bindings and stops managing the corresponding RenderTasks.

