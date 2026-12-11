---
title: Deletion Protection
weight: 130
---

A ComponentVersion, Release or Registry cannot be deleted while another object
references it. The delete is accepted, and the object stays in `Terminating` until its
last referrer is gone or points elsewhere.

| Protected kind | Finalizer | Referrers |
|---|---|---|
| ComponentVersion | `solar.opendefense.cloud/componentversion-ref` | Release |
| Release | `solar.opendefense.cloud/release-ref` | Profile, ReleaseBinding |
| Registry | `solar.opendefense.cloud/registry-ref` | Target, RegistryBinding |

Owner references are not used for this, because they cannot cross namespaces.

## How it works

This follows the pattern of the Kubernetes PVC protection.

```mermaid
flowchart LR
    API[solar-apiserver] -->|adds the finalizer on create| P[protected object]
    PC[protection controller] -->|removes it once the object<br/>is deleted and unreferenced| P
    R[referrer] -->|spec names| P
    PC -.->|watches| R
```

- **The apiserver adds the finalizer when the object is created.** It also puts it back
  if an update leaves it out, as long as the object is not being deleted. So the
  protection is in place before any controller has seen the object.
- **The protection controller is the only one that removes it**, and only from an object
  that is being deleted and has no referrer. It asks its cache first and then the API
  server, so a referrer created a moment ago still counts.
- **Referrers do not touch the finalizer.** A referrer that switches to another object
  needs no handling: it no longer names the old one.

## What counts as a referrer

An object whose spec names the protected object, for as long as it exists in the API.
That includes a referrer that is itself being deleted.

A reference into another namespace (Release to ComponentVersion, Target to Registry)
counts only while a `ReferenceGrant` permits it. Without a grant nobody can hold an
object they may not use.

## Finding out why a delete waits

The protection controller records a `DeletionBlocked` event on the object and names one
referrer:

```sh
kubectl describe componentversion <name>
# Normal  DeletionBlocked  ComponentVersion is still referenced by Release <namespace>/<name>
```

A waiting delete is looked at again whenever a referrer changes or goes away, and every
two minutes.

## Operating notes

- **Deleting a protected object needs the controller manager.** While it is down, such
  deletes wait, also for objects nothing references.
- **Escape hatch.** On an object that is being deleted, the finalizers can be removed by
  hand. On any other object the apiserver puts the protection finalizer back.

    ```sh
    kubectl patch registry <name> --type=json \
      -p '[{"op":"remove","path":"/metadata/finalizers"}]'
    ```

- **Upgrade.** Objects created before this mechanism get the finalizer from the
  protection controller when it starts.
- **Rollback.** Earlier versions remove the finalizer only when a referrer is deleted.
  After a rollback, an object that never had a referrer stays in `Terminating` when
  deleted, until the finalizer is removed by hand as above.
