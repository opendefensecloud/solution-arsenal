---
title: Reporting Rejected Packages
weight: 230
status: proposed
date: 2026-12-17
---

## Context and Problem Statement

Discovery adds a component version to the catalog only if it follows the
[packaging contract](../../user-guide/ocm-packaging.md). When a version breaks
the contract, discovery logs the reason and drops it. Package authors and
catalog users cannot tell a rejected package from one that has not been
discovered yet ([#987](https://github.com/opendefensecloud/solution-arsenal/issues/987)).

Where are rejections reported, so that package authors and catalog users see
them through the API as well as in the UI, and how is a large number of
rejections handled?

Prepared by the spike
[#988](https://github.com/opendefensecloud/solution-arsenal/issues/988).

## Decision Drivers

- A rejection names the package, its version and the rule it breaks.
- A rejection disappears once the package is fixed or removed from the
  registry.
- The catalog still lists only packages that follow the contract.
- Temporary failures, such as registry errors, are not rejections and are
  retried as today.
- The same data serves `kubectl` and the UI, with no extra service.
- Many rejections in one registry do not degrade the API or the UI.

## Considered Options

**A, Kubernetes Events.** Discovery records an Event per rejection.

**B, list in the Registry status.** Discovery keeps a list of rejected
versions in `Registry.status`.

**C, condition on the ComponentVersion.** Discovery creates the
`ComponentVersion` for a rejected version as well and sets a `Rejected`
condition on it.

**D, one resource per rejected version.** A new resource,
`RejectedComponentVersion`, holds one rejected version each.

| | A, Events | B, Registry status | C, condition on ComponentVersion | D, own resource |
|---|---|---|---|---|
| Lifetime | expires after about an hour, even if the package is still broken | as long as the entry | as long as the object | as long as the object |
| Disappears once fixed | no | yes, entry removed | yes, condition cleared | yes, object deleted |
| Catalog lists only valid packages | yes | yes | no, every consumer of ComponentVersions has to filter | yes |
| `kubectl` | `kubectl get events`, mixed with all other events | only with `-o yaml`, no filtering | `kubectl get cv`, mixed with valid versions | `kubectl get rcv` with columns, labels and field selectors |
| UI | no list to build on | registry detail page | a filter on every view of ComponentVersions | one list call, the same pattern as ComponentVersions |
| Many rejections | not bounded, deduplicated only by count | one object grows with every rejection, rewritten on every change, limited to about 1.5 MiB | one object each | one object each, listed with paging |
| Work | small | small, plus RBAC to write Registry status | changes in catalog, Releases, catalog chaining and UI | new API type, RBAC |

## Decision Outcome

Chosen: **D, one resource per rejected version, with A for the history.** D
is the only option that keeps the catalog clean, scales with the number of
rejections, and gives the API and the UI the same list without special
handling. The resource holds the current state. Events on the `Registry`
record when a version was rejected and when it was accepted again.

### Resource

`RejectedComponentVersion`, short name `rcv`, lives in the discovery
namespace next to the ComponentVersions. Its name is the name the
ComponentVersion would have had (`naming.ComponentVersionName`), so a
rejected version is found under the name expected for it.

A rejection is observed state, not desired state, so its fields are in
`status` and the type has no `spec`. It has no status subresource either:
discovery writes the whole object in one call.

```yaml
apiVersion: solar.opendefense.cloud/v1alpha1
kind: RejectedComponentVersion
metadata:
  name: example-com-app-1-2-0
  namespace: solar-system
  labels:
    solar.opendefense.cloud/component: example-com-app
status:
  registry: example-registry
  repository: ocm/component-descriptors/example.com/app
  componentName: example.com/app
  tag: 1.2.0
  digest: sha256:4f1c...
  reason: MultipleHelmCharts
  message: found 2 resources of type helmChart, expected exactly 1
```

- `reason` is a stable identifier of the broken rule. The packaging contract
  lists the identifier next to each rule.
- `message` says what was found, limited to a short length.
- One rejection names one rule, the first one broken. Fixing it may reveal
  the next.
- The component label works as on ComponentVersions. Field selectors on
  `status.componentName`, `status.tag` and `status.registry` list the
  rejections of one component, version or registry.

The table converter shows:

```
$ kubectl get rcv
NAME                    COMPONENT         VERSION   REASON               MESSAGE                                     AGE
example-com-app-1-2-0   example.com/app   1.2.0     MultipleHelmCharts   found 2 resources of type helmChart, ...    3m
```

### Rejections and temporary failures

The checks of the packaging contract return a dedicated error that carries
the reason and the message. Only this error creates a
`RejectedComponentVersion`. All other errors, including registry errors,
authentication failures and an exhausted retry budget, are logged and retried
as today.

### Lifecycle

Discovery is the only writer.

- **Rejected:** discovery creates the object, or updates it if reason,
  message or digest changed. A version rejected again for the same reason,
  with the same message and digest, causes no write: the object keeps its
  `resourceVersion` and age, and watches see no change. The age therefore
  shows when the rejection first appeared, not when it was last confirmed.
- **Concurrent rejection:** if a webhook event and a scan reject the same
  version at once, one create fails with `AlreadyExists`. Discovery treats
  this as an existing rejection and updates it only if something changed.
- **Accepted:** when discovery creates the ComponentVersion, it deletes the
  rejection of the same name.
- **Removed, webhook mode:** a delete event for the version deletes the
  rejection.
- **Removed, scan mode:** after listing a repository's tags, discovery deletes
  the rejections of that repository whose tag is no longer listed.
- **Registry removed:** the `Registry` owns its rejections, so they are
  garbage-collected with it.

### Events

Discovery records an Event on the `Registry` when a rejection is created or
changed, and when it is deleted because the version is accepted:

- `ContractViolation` (Warning) when a version is rejected, or rejected for a
  different reason. The message names component, version, reason and message.
- `ContractSatisfied` (Normal) when a rejected version is accepted.

A version rejected again without change records no Event, as it causes no
write. The Events show the history with `kubectl describe registry <name>`
and `kubectl events --for registry/<name>`. They expire and are merged by
Kubernetes, so the current state is always read from the
`RejectedComponentVersion` objects, never from Events.

### UI

- **Components:** rejected versions appear next to the versions of their
  component, marked as rejected, with reason and message. A component that
  has only rejected versions still appears.
- **Registry detail:** a table of the registry's rejected versions, and the
  registry's recent Events.

Both read the same list, grouped client-side as the component list is today.

### Consequences

➕ is a gain over today, ➖ a cost or an open point.

- ➕ Rejections are visible without access to the discovery log, through
  `kubectl` and the UI alike.
- ➕ The catalog, Releases and catalog chaining are unaffected. Rejections are
  not part of the catalog and are not chained.
- ➕ The history of rejections appears where Kubernetes users look for it,
  in the Events of the `Registry`.
- ➕ Many rejections cost one small object each, and lists are paged by the
  API server.
- ➖ A new API type to maintain, with storage in the API server and a table
  converter.
- ➖ Discovery needs create, update and delete on `rejectedcomponentversions`,
  and create on Events.
- ➖ Scan mode needs a cleanup step it does not have today.
- ➖ A rejected version is fetched and checked again on every scan, as today.
- ➖ Without authentication ([ADR 008](008-No-Auth-Architecture.md)), every
  user of the API sees every rejection, as for ComponentVersions.

## More Information

Not decided here:

- **Skipping unchanged versions.** Discovery could skip a version whose
  rejection records the same digest, as it skips versions that already have a
  ComponentVersion. Worth adding if the load of repeated checks matters.
- **Rejections of other kinds.** ComponentVersions created without discovery
  are not checked, and validation before handover is covered by
  [#848](https://github.com/opendefensecloud/solution-arsenal/issues/848).
- **New rules.** Rules added later, such as the `values-for` checks of
  [#930](https://github.com/opendefensecloud/solution-arsenal/issues/930),
  get a reason identifier of their own and are reported the same way.
