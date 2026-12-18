---
title: Component Contracts in Solar
weight: 230
status: proposed
date: 2026-12-11
---

## Context and Problem Statement

An application that creates `Certificate` objects needs the cert-manager API and controller on its Target. ocm-kit supports declaring these requirements and provisions through [OCM community PR #127](https://github.com/open-component-model/community/pull/127). How should Solar find and deploy the Releases that provide them?

## Considered Options

- **Follow OCM `ComponentReferences`.** [ADR-011](./011-component-dependencies.md) rejected scheduling ComponentVersion renders in the Release controller. Package references identify content, not configured Releases authorized to deploy on a Target.
- **Verify contracts only.** This finds missing capabilities but does not deploy their providers.
- **Bind matching provider Releases.** Reuse Solar's existing rollout path on the same Target.

### Store contracts in the Solar API

OCM authors use the component descriptor labels `ext.ocm.software/component-contract.requires` and `ext.ocm.software/component-contract.provides`.

Extend the `ComponentVersion` spec with an optional `componentContract` field: It holds typed `requires` and `provides` corresponding to the discovered component contract.

Discovery parses the labels and stores the result with the descriptor digest.

Release resources store a reference to a ComponentVersion. Decide wether a projection of the Contract should be stored in the Release resource or lookups are okay.

![Solar OCM Contracts](./img/021-solar-ocm-contracts.png)

### Resolve and bind providers

Implement `ocm-kit`'s `Probe` interface for a Solar catalog: The probe looks for Releases in the consumer's namespace, excluding the consumer itself. Releases available via Reference Grants are out of scope for now (#Cross-Namespace-Resolving).

The probe returns the provider Release's namespace and name.

Prefer an already bound Release over matching another one using contracts.

Resolve that provider's own requirements the same way and reject cycles using a directed acyclic graph.

![Solar OCM Contracts Control Flow](./img/021-solar-ocm-contracts-flow.png)

### Resolve and suggest only

Alternatively a first iteration of the component-contract integration could only inform the users about the requirements:

![Solar OCM Contracts Suggestions](./img/021-solar-ocm-contracts-suggestions.png)

In that case Suggestions could also target ComponentVersions directly.

![Solar OCM Contracts Suggestions ComponentVersions](./img/021-solar-ocm-contracts-suggestions-cv.png)

### Example

Bind `Release/my-app` to `Target/edge-1` in namespace `default`.

The app needs `cert-manager.io`/`Certificate`/`v1` and feature `cert-manager.io/controller`.

If `Release/cert-manager` in namespace `default` provides both and is not already bound to `Target/edge-1`, Solar creates a binding for it on `Target/edge-1`/ adds suggestion information to the `my-app`-binding.

A provider that offers only `v1beta1` leaves the API requirement unmet.

## Cross Namespace Resolving

Resolving and adding Provider Releases could have a fallback check [ReferenceGrants](./012-ReferenceGrants.md) for matching Releases in other namespaces which are allowed to be bound to the Target. This introduces several layers of complexity:

### Behavior on Changing / Removed Reference Grants

Releases need to be re-resolved when affected reference grants change or are removed.

### Re-modeling ReleaseBinding API

ReleaseBindings currently store an `ObjectRef` for Targets and a `LocalObjectRef` for Releases. This forces the ReleaseBindings to be local to the Release.
Checking what releases are bound to a Target is therefore an operation across namespaces.

Suggestion: Switching the "polarity" of the local Reference would make this check easier.

### Adding Helpers to the ReferenceGrant API

Querying the API to get Granted Resources is currently solved on its own by affected controllers:

Implement a generic API that allows Listing Resources a `group/kind` in `namespace` has access to. Example signature: `ListAvailable[T](ctx, namespace, group, kind) []T` This function lists Resources of T inside the Namespace as well as Resources granted to `group/kind`s in the `namespace` using ReferenceGrants.
Use this API in controllers and solve the FIXME perfomance / caching issues centrally. An API like this would also aid us in getting Releases we can evaluate for the contract Probe.


## Decision Outcome

The first iteration of the component-contract support should introduce an API
model that stores the contract data in Solar's ComponentVersion Resources and
allows resolution of contracts via ocm-kit libraries (`Probe` interface).

Resolution should consider recursive dependencies and fail if dependencies
cannot be resolved or a cyclic dependendy was detected.

Resolution Results will be stored as a suggestion, no additional
ReleaseBindings get created yet.

In the first iteration the resolution algorithm should **not** consider
Releases in namespaces other than the target's namespace. For this we first
want to implement the suggested improvements to ReleaseBinding and
ReferenceGrant APIs (see headings above).

## Consequences

Open Topics:
- **`dependsOn`** This ADR suggests adding only ReleaseBindings for matches. Ordering Releases / ReleaseBindings is not defined at the time of writing this ADR.
- **Upgrades** How does Solar handle a new Version of a dependency becoming available? Should there be a schedule for contract resolutions?
- **Automatically Bind Dependencies**
