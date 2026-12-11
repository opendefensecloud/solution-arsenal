---
title: Signing rendered charts
---

This page is for operators of a SolAr installation, more precisely for whoever
provides the target clusters. It covers how to give a Target a signing key and
how to rotate that key. For how signing works inside SolAr, see the [Target
controller](../developer-guide/controllers/target_controller.md) and [ADR
014](../developer-guide/adrs/014-artifact-signing.md).

## Give a Target a signing key

Each Target can have its own cosign keypair. SolAr signs every chart it renders
for the Target, the release charts and the bootstrap chart, with the private
key. Flux on the target cluster verifies them with the public key.

1. Create a keypair with `cosign generate-key-pair`.
2. On the SolAr cluster, in the Target's namespace, create a Secret with the
   private key in `cosign.key`, its password in `cosign.password` and the
   public key in `cosign.pub`. SolAr identifies the key by its public half:

    ```sh
    kubectl create secret generic my-target-signing -n <namespace> \
      --from-file=cosign.key=cosign.key --from-literal=cosign.password=<password> \
      --from-file=cosign.pub=cosign.pub
    ```

    `cosign generate-key-pair k8s://<namespace>/my-target-signing` creates
    such a Secret directly.

3. On the target cluster, in the namespace the bootstrap chart is installed
   into (where it creates the release OCIRepositories), create a Secret with
   the public key. Any key ending in `.pub` is used:

    ```sh
    kubectl create secret generic my-target-cosign-pub -n <namespace> \
      --from-file=cosign.pub=cosign.pub
    ```

4. Set `spec.signing` on the Target:

    ```yaml
    spec:
      signing:
        solarPrivateKeySecretRef:
          name: my-target-signing
        targetPublicKeySecretName: my-target-cosign-pub
    ```

The Target's `SigningKeyResolved` condition shows whether SolAr found a valid
key. A wrong password, or a `cosign.pub` that does not belong to `cosign.key`,
shows as `ReleasesRendered` `ReleaseFailed`, with the reason in the render
Job's log. Fix the Secret, and SolAr renders the failed charts again. The bootstrap chart renders `spec.verify` with
`targetPublicKeySecretName` on every release OCIRepository. To have Flux also
verify the bootstrap chart itself, add the same `verify` block to the
OCIRepository you created for it.

## Rotating a key

Rotating means giving the Target a new keypair. SolAr then renders and signs
everything for the Target again under new chart tags, and deletes the old tags
once the new bootstrap chart is ready. A render for the old key whose Job pod
starts after you changed the key fails instead of signing with the wrong key,
so no chart ends up signed with the old key only or pushed unsigned. A render
that was already running keeps the old key and finishes normally.

Flux accepts a chart if any public key in the Secret verifies it. So the target
cluster has to trust both keys while it moves from the old charts to the new
ones:

1. **Add the new public key.** Add it under a second name, such as
   `cosign-new.pub`, to the Secret named by `targetPublicKeySecretName`. Do
   the same for the Secret your own bootstrap OCIRepository verifies with.
2. **Swap the private key.** Replace `cosign.key`, `cosign.password` and
   `cosign.pub` in the Secret named by `solarPrivateKeySecretRef`. Pointing
   `solarPrivateKeySecretRef` at a new Secret works as well.
3. **Wait until the target cluster runs the new charts.** On the SolAr side,
   `status.bootstrapVersion` goes up and `BootstrapReady` turns `True` with
   the new version in its message. `BootstrapReady` only says that SolAr
   pushed the new chart, and the old tags are deleted right after it (a release
   tag only once no other Target binds it). So also
   wait until the target cluster has picked up the new charts: the bootstrap
   OCIRepository and each release OCIRepository report `SourceVerified`
   `True` on the new revision, or, with the
   [solar-agent](./solar-agent.md), its releases report `Deployed`.
4. **Remove the old public key** from the Secrets of step 1. If you pointed
   `solarPrivateKeySecretRef` at a new Secret, delete the old Secret now, not
   earlier: render Jobs of the old key still mount it until the new bootstrap
   is ready.

Step 3 matters because of how Flux reacts to step 4. Flux 2.10 and later verify
the current chart again whenever the key Secret changes. A source still on a
chart of the old key then fails with `VerificationError`. It keeps its last
artifact, so the workload keeps running, but Flux pulls no update for it until
it verifies again. Earlier Flux versions only verify a chart when its revision
or the OCIRepository's spec changes. They would let a chart of the old key keep
running unnoticed.

Switching back to the old key before step 3 is done is safe: renders of the
old key that failed during the rotation run again, because the key Secret
changed since they failed.
