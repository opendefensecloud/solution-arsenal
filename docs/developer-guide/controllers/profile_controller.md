---
title: Profile Controller Documentation
weight: 40
---

## Overview

The Profile controller manages the lifecycle of `Profile` custom resources in SolAr. It evaluates each Profile's `targetSelector` label selector against Targets in the same namespace and, when a `ReferenceGrant` permits it, against Targets in other namespaces as well. It creates or deletes `ReleaseBinding` resources accordingly.

Each owned binding follows the Profile's `releaseRef`. When `releaseRef` changes, the controller updates the existing bindings in place rather than recreating them, so a Target is never rendered without its binding during the switch.

A Profile is the mechanism for automated, fleet-wide rollouts: rather than manually binding each Target to a Release, an operator defines a Profile that continuously keeps the binding set in sync with the set of matching Targets.

`ReleaseBinding` resources are always created in the **Profile's namespace**. When the matched Target lives in a different namespace, the binding carries `spec.targetNamespace` pointing to the Target's namespace. The Target controller discovers these cross-namespace bindings using the same `ReferenceGrant`. See [ReferenceGrants](../../user-guide/reference-grants.md) for details.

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

> **Warning:** Deleting a Profile is a destructive, cascading operation.

The Profile has no finalizer. Its ReleaseBindings carry a controller owner reference to it, so the Kubernetes garbage collector deletes them once the Profile is gone. The bindings may outlive the Profile for a moment.

The Release a Profile references cannot be deleted while the Profile or one of its ReleaseBindings exists, also while the binding waits for the garbage collector. See [Deletion protection](../deletion-protection.md).

The garbage collector deletes all owned ReleaseBindings. There is no grace period or confirmation step. Each matched Target then undeploys the Release, except when it was the Target's last binding and the Target does not set `pruneWhenUnbound`: such a Target keeps its releases running (see [Target controller](target_controller.md)).

To remove a Profile without triggering undeployment, first remove or relabel all matching Targets so the Profile controller reconciles and removes the ReleaseBindings itself, then delete the Profile once it has no owned bindings.

`kubectl delete profile <name> --cascade=orphan` keeps the bindings: the garbage collector removes their owner reference instead of deleting them. They stay deployed and no longer belong to any Profile, so they are neither updated nor deleted by the Profile controller anymore, also not by a new Profile with the same name. Such a Profile creates its own bindings next to them; the Target controller deploys each Release once and reports the second binding as filtered (see [Deduplication by priority](../adrs/004-Unique-Release-Name.md#deduplication-by-priority)). Delete the orphaned bindings by hand once they are no longer needed.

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

