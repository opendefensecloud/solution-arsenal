---
title: Reporting Rejected Packages
weight: 240
status: accepted
date: 2026-12-22
---

## Context and Problem Statement

Discovery adds a component version to the catalog only if it follows the
[packaging contract](../../user-guide/ocm-packaging.md). When a version breaks
the contract, discovery logs the reason and drops it. Package authors and
catalog users cannot tell a rejected package from one that has not been
discovered yet
([#987](https://github.com/opendefensecloud/solution-arsenal/issues/987)).

Where are rejections reported, so that package authors and catalog users see
them through the API as well as in the UI, and how is a large number of
rejections handled?

Prepared by the spike
[#988](https://github.com/opendefensecloud/solution-arsenal/issues/988).

## Decision Drivers

- A rejection names the package, its version and the rule it breaks.
- A rejection disappears once the version follows the contract or is removed
  from the registry.
- The catalog still lists only versions that follow the contract.
- Temporary failures, such as registry errors, are not rejections and are
  handled as today.
- The same data serves `kubectl` and the UI, with no extra service.
- Many rejections in one registry do not degrade the API or the UI.

## Considered Options

**A, Kubernetes Events.** Discovery records an Event per rejection.

**B, list in the Registry status.** Discovery keeps a list of rejected
versions in `Registry.status`.

**C, condition on the `ComponentVersion`.** Discovery creates the
`ComponentVersion` for a rejected version as well and sets a `Rejected`
condition on it.

**D, one resource per rejected version.** A new resource,
`RejectedComponentVersion`, holds one rejected version each.

| | A, Events | B, Registry status | C, condition on `ComponentVersion` | D, own resource |
|---|---|---|---|---|
| Lifetime | expires after about an hour, even if the package still breaks the contract | as long as the entry | as long as the object | as long as the object |
| Disappears once the contract is met | no | yes, entry removed | yes, condition cleared | yes, object deleted |
| Catalog lists only versions that follow the contract | yes | yes | no, every consumer of `ComponentVersion` objects has to filter | yes |
| `kubectl` | `kubectl get events`, mixed with all other events | only with `-o yaml`, no filtering | `kubectl get cv`, mixed with accepted versions | `kubectl get rcv` with columns, labels and field selectors |
| UI | Events on a detail page, no current list | registry detail page | a filter on every view of `ComponentVersion` objects | a separate list, like Components |
| Many rejections | not bounded, deduplicated only by count | one object grows with every rejection, rewritten on every change, limited to about 1.5 MiB | one object each | one object each, listed with paging |
| Work | small | small, plus RBAC to write Registry status | changes in catalog, Releases, catalog chaining and UI | new API type, RBAC, periodic re-check, UI list |

## Decision Outcome

Chosen: **D, one resource per rejected version, with A for the history.** D
is the only option that keeps the catalog clean, scales with the number of
rejections, and gives the API and the UI the same list without special
handling. The resource holds the current state, Events on the `Registry`
the history.

### Resource

`RejectedComponentVersion`, short name `rcv`, lives in the discovery
namespace and mirrors the `ComponentVersion`:

- **Same as `ComponentVersion`:** name (`naming.ComponentVersionName`),
  component label, the `spec` fields `componentName`, `scheme`, `registry`,
  `repository`, `tag` and `digest`, and the field selectors on
  `spec.componentName`, `spec.tag` and `spec.digest`.
- **`status` holds `reason` and `message`:** `spec` names the descriptor that
  was checked, `status` the result against the current contract, which can
  change for the same digest when a discovery release adds or changes a rule.
  Plain fields, not a condition: a condition on a `RejectedComponentVersion`
  would never change state.
- **No status subresource:** discovery is the only writer and writes the
  whole object in one call.
- **Owned by the `Registry` that rejected the version.**

```yaml
apiVersion: solar.opendefense.cloud/v1alpha1
kind: RejectedComponentVersion
metadata:
  name: example-com-app-1-2-0
  namespace: solar-system
  labels:
    solar.opendefense.cloud/component: example-com-app
spec:
  componentName: example.com/app
  scheme: https
  registry: registry.example.com
  repository: ocm/component-descriptors/example.com/app
  tag: 1.2.0
  digest: sha256:4f1c...
status:
  reason: MissingHelmChart
  message: found no resource of type helmChart
```

`reason` is a stable identifier of the broken rule, listed next to the rule
in the packaging contract. A rejection names the first rule broken; once that
rule is met, the version may be rejected for the next. Descriptors that
discovery cannot process for good, such as a Helm chart that cannot be
loaded, are rejections too, each with a reason of its own.

### Identity

A version has either a `ComponentVersion` or a `RejectedComponentVersion`,
under the same name, never both. Component name and version identify it; the
digest is recorded, not part of the identity:

- **Same tag pushed again:** maps to the same `RejectedComponentVersion`,
  which is deleted if the version is now accepted, or updated otherwise. A
  `ComponentVersion` instead keeps its digest, because a descriptor in the
  catalog is immutable.
- **Contract met under a new tag:** a different version. The old
  `RejectedComponentVersion` stays while its tag is in the registry, because
  that version still breaks the contract.
- **Accepted version pushed again, breaking the contract:** no
  `RejectedComponentVersion` is written while the `ComponentVersion` exists.
  The `ComponentVersion` reports its recorded descriptor as unavailable once
  that digest is no longer in the registry.
- **Same version in two registries:** the `Registry` that rejected it first
  owns the `RejectedComponentVersion`; only its events and re-checks update
  or delete it. Once the version is accepted from any registry, it is in the
  catalog, so the `RejectedComponentVersion` is deleted.

### Lifecycle

Discovery is the only writer of `RejectedComponentVersion` objects.

- **Rejected:** created, or updated if digest, reason or message changed.
- **Accepted:** deleted when discovery creates the `ComponentVersion`.
- **Version removed, webhook mode:** a delete event that carries a digest
  triggers the re-check of the owning `Registry`'s `RejectedComponentVersion`
  with that digest, as for `ComponentVersion` objects.
- **Re-check:** discovery periodically re-checks every
  `RejectedComponentVersion`, in every mode. It is deleted if its tag is gone
  or a `ComponentVersion` exists, turned into a `ComponentVersion` if the
  version is now accepted, and updated otherwise. A failed lookup changes
  nothing. This covers lost or digest-less delete events, deleted
  repositories and rules changed by a discovery release.
- **Registry removed:** its `RejectedComponentVersion` objects are
  garbage-collected with it.

`ComponentVersion` objects stay and are marked unavailable when their version
leaves the registry, because Releases may refer to them. Nothing refers to a
`RejectedComponentVersion`, so it is deleted.

If the API server does not serve `RejectedComponentVersion` yet, for example
when discovery is upgraded first, discovery logs the rejection as today.

### Events

Discovery records a `ContractViolation` Warning Event on the `Registry` when
a version is rejected, or when its reason changes. Events expire, so the
current state comes only from the `RejectedComponentVersion` objects.

### UI

- **Rejected Components:** a list next to Components, laid out like it and
  paged by the API server, with reason and message per version. Components
  stays limited to the catalog.
- **Registry detail:** the registry's recent Events.

### Consequences

- ➕ Rejections are visible through `kubectl` and the UI, without access to
  the discovery log, with their recent history in the Events of the
  `Registry`.
- ➕ The catalog, Releases and catalog chaining are unaffected.
- ➕ Many rejections cost one small object each, listed with paging.
- ➖ A new API type to maintain.
- ➖ Discovery needs RBAC to write `RejectedComponentVersion` objects and
  Events, and a periodic re-check.
- ➖ The UI backend needs routes for `RejectedComponentVersion` objects and
  Registry Events, and users need read access to both.
- ➖ A rejected version is fetched and checked again on every scan and
  re-check.
- ➖ An accepted version pushed again with a descriptor that breaks the
  contract shows only as unavailable, not as rejected.
- ➖ In registries without scan mode, versions rejected before the upgrade
  appear only when they are pushed again. The same applies to a version also
  rejected by another `Registry` once the owning `Registry` loses it.
- ➖ The name inherits the collisions of `naming.ComponentVersionName`, which
  truncates without a hash. Fixing it for both types is a separate change.

## More Information

Not decided here:

- **Skipping unchanged versions.** Discovery could skip a version whose
  `RejectedComponentVersion` records the same digest, if the load of repeated
  checks matters.
- **Versions not found by discovery.** `ComponentVersion` objects created
  without discovery are not checked; validation before handover is covered
  by [#848](https://github.com/opendefensecloud/solution-arsenal/issues/848).
