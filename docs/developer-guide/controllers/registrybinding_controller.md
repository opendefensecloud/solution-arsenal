---
title: RegistryBinding Controller Documentation
weight: 80
---

## Overview

The RegistryBinding controller only manages the finalizer of each `RegistryBinding`.

The Registry a binding references cannot be deleted while the binding exists. The controller does not handle that itself, see [Deletion protection](../deletion-protection.md).

## Architecture

```mermaid
flowchart TD
    subgraph Kubernetes
        Ctrl[RegistryBinding Controller]
        RegB[RegistryBinding]
        Reg[Registry]
    end

    Ctrl -->|reconciles| RegB
    RegB -->|spec.registryRef| Reg
```

## Finalizers

| Finalizer | On resource | Purpose |
|---|---|---|
| `solar.opendefense.cloud/registrybinding-finalizer` | RegistryBinding | Allows the controller to observe deletion and run cleanup logic before the object is garbage-collected |

On deletion, the controller removes `solar.opendefense.cloud/registrybinding-finalizer` from the RegistryBinding, allowing it to be garbage-collected.

## Watch Triggers

The RegistryBinding controller is triggered when:

- A `RegistryBinding` resource is created or deleted, or its deletion starts. Its `spec.targetRef` and `spec.registryRef`
  are immutable; to bind another Target or Registry, delete the binding and create a new one.

## Relationship to Other Controllers

```mermaid
flowchart LR
    Protection[Protection Controller] -->|protects| Registry
    TargetCtrl[Target Controller]
    TargetCtrl -->|consumes| RegistryBinding
```
