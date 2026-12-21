---
title: ReleaseBinding Controller Documentation
weight: 30
---

## Overview

The ReleaseBinding controller maintains the `Granted` condition of each `ReleaseBinding`, see [Status](#status).

The Release a binding references cannot be deleted while the binding exists. The controller does not handle that itself, see [Deletion protection](../deletion-protection.md).

## Architecture

```mermaid
flowchart TD
    subgraph Kubernetes
        Ctrl[ReleaseBinding Controller]
        RB[ReleaseBinding]
        Rel[Release]
    end

    Ctrl -->|reconciles| RB
    RB -->|spec.releaseRef| Rel
    Ctrl -->|writes Granted| RB
```

## Finalizers

| Finalizer | On resource | Purpose |
|---|---|---|
| `solar.opendefense.cloud/releasebinding-finalizer` | ReleaseBinding | Allows the controller to observe deletion and run cleanup logic before the object is garbage-collected |

On deletion, the controller removes `solar.opendefense.cloud/releasebinding-finalizer` from the ReleaseBinding, allowing it to be garbage-collected.

## Status

`ReleaseBinding` has a `/status` subresource: updates to the main resource keep the stored status. This controller
writes only the `Granted` condition, and only on bindings whose `spec.targetRef.namespace` names another namespace:

| Type | Status | Reason | Meaning |
|---|---|---|---|
| `Granted` | `True` | `Granted` | A ReferenceGrant in the Target's namespace lets ReleaseBindings from this namespace reference Targets there |
| `Granted` | `False` | `NotGranted` | No such grant exists; the Target controller ignores the binding |

A same-namespace binding carries no `Granted` condition. `spec.targetRef` is immutable, so a binding never moves between
the two cases. The [TargetReport controller](./targetreport_controller.md) writes the `Deployed` condition, the flag conditions
(`RolledBack`, `Drifted`, `TestFailed`, `Verified`) and `status.deployment` from the bound Target's
`status.resolvedBindings` and its `TargetReport`.

## Watch Triggers

The ReleaseBinding controller is triggered when:

- A `ReleaseBinding` resource is created or deleted, or its deletion starts. Its spec is immutable; status writes, such
  as the TargetReport controller's, don't trigger it.
- A `ReferenceGrant` that lets ReleaseBindings reference Targets is created, updated, or deleted. It enqueues the
  ReleaseBindings in its `from` namespaces that point at Targets in the grant's namespace, so `Granted` follows the grant.

## Relationship to Other Controllers

```mermaid
flowchart LR
    ProfileCtrl[Profile Controller] -->|creates| ReleaseBinding
    Protection[Protection Controller] -->|protects| Release
    TargetCtrl[Target Controller] -->|consumes| ReleaseBinding
```
