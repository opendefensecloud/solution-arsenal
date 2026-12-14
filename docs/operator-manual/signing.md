---
title: Signing rendered charts
---

This page is for operators of a SolAr installation, more precisely for whoever
provides the target clusters. It covers how to give a Target a signing key, how
to have Flux verify the charts from the first contact on, how to rotate or
revoke the key, and how to find out why verification fails. For how signing
works inside SolAr, see the [Target
controller](../developer-guide/controllers/target_controller.md) and [ADR
014](../developer-guide/adrs/014-artifact-signing.md).

## What a signature proves

SolAr signs every chart it renders for a signed Target, the release charts and
the bootstrap chart, with that Target's cosign key. Flux on the target cluster
verifies the release charts with the public key before it uses them, and the
bootstrap chart once you add `verify` to its OCIRepository (see [Verify the
bootstrap chart at first contact](#verify-the-bootstrap-chart-at-first-contact)).
A valid signature proves that SolAr rendered the chart for this Target and that
nobody changed it since. Until
[#1073](https://github.com/opendefensecloud/solution-arsenal/issues/1073) is
fixed, there is one exception: SolAr signs what the chart tag points to right
after the push, so whoever can write to the render registry and replaces the
chart in that moment gets it signed. The charts the releases pull from the
components' source registries are not signed by SolAr.

It does not prove that the chart is the newest one. An older chart SolAr signed
for the same Target still verifies, so whoever can write to the render registry
can move tags back to it. And since SolAr can read the private key, a
compromised SolAr can sign anything.

Give each Target its own keypair, so that a leaked key affects one Target only,
and back up each private key: SolAr does not create or store keys.

## Give a Target a signing key

1. Create a keypair with `cosign generate-key-pair`.
2. On the SolAr cluster, in the Target's namespace (`<target-namespace>`
   below), create a Secret with the
   private key in `cosign.key`, its password in `cosign.password` and the
   public key in `cosign.pub`. SolAr identifies the key by its public half:

    ```sh
    kubectl create secret generic my-target-signing -n <target-namespace> \
      --from-file=cosign.key=cosign.key --from-literal=cosign.password=<password> \
      --from-file=cosign.pub=cosign.pub
    ```

    `cosign generate-key-pair k8s://<target-namespace>/my-target-signing` creates
    such a Secret directly.

3. On the target cluster, in the namespace the bootstrap chart is installed
   into (`<namespace>` below, where it creates the release OCIRepositories),
   create a Secret with the public key. Any key ending in `.pub` is used:

    ```sh
    kubectl create secret generic my-target-cosign-pub -n <namespace> \
      --from-file=cosign.pub=cosign.pub
    ```

    The public key has to reach the target cluster on a path you trust, not
    through SolAr or its registry: it is what tells a genuine chart from a
    forged one.

4. Set `spec.signing` on the Target:

    ```yaml
    spec:
      signing:
        solarPrivateKeySecretRef:
          name: my-target-signing
        targetPublicKeySecretName: my-target-cosign-pub
    ```

The Target's `SigningKeyResolved` condition shows whether SolAr found a valid
key. A wrong password or a mismatched `cosign.pub` only shows once a render
fails, see [Troubleshooting](#troubleshooting).

## Verify the bootstrap chart at first contact

The bootstrap chart decides which releases the target cluster runs and with
which public key it verifies them. Verify it from the first pull on: add
`spec.verify` to the bootstrap OCIRepository you create at [first
contact](../user-guide/agent-registration.md#first-contact-manual), with the
public key Secret from step 3 above. The Secret has to be in the
OCIRepository's namespace:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: solar-bootstrap
  namespace: <namespace>
spec:
  interval: 5m0s
  url: oci://<render-registry>/<target-namespace>/bootstrap-<target>
  layerSelector:
    mediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
    operation: copy
  ref:
    semver: ">=0.0.0"
  secretRef:
    name: regcred
  verify:
    provider: cosign
    secretRef:
      name: my-target-cosign-pub
```

Create the public key Secret first. Without it Flux pulls nothing, and with
`verify.secretRef` left out it tries keyless verification against the public
Sigstore instance, which fails for charts SolAr signed.

## Check that it works

On the SolAr cluster, the Target's `SigningKeyResolved` is `True`, and the
chart references of the Target's RenderTasks are in `status.chartURL`:

```sh
kubectl get rendertasks -n <target-namespace> -o custom-columns=NAME:.metadata.name,CHART:.status.chartURL
```

Log in to the render registry first. For a registry with a private CA, point
`SSL_CERT_FILE` at the CA bundle. Then check a chart with the public key, leaving
out the `oci://` prefix of `chartURL`. SolAr does not upload signatures to a
transparency log, so tell cosign not to look for one:

```sh
cosign login <registry>
cosign verify --key cosign.pub --insecure-ignore-tlog=true <registry>/<repository>:<tag>
```

On the target cluster, the bootstrap OCIRepository and every release
OCIRepository report `SourceVerified` `True`:

```sh
kubectl get ocirepositories -n <namespace> \
  -o custom-columns='NAME:.metadata.name,VERIFIED:.status.conditions[?(@.type=="SourceVerified")].status,MESSAGE:.status.conditions[?(@.type=="SourceVerified")].message'
```

The list also holds an OCIRepository per release chart that pulls the
component's own chart from its source registry. These have no `SourceVerified`,
because SolAr does not sign them. The signed release chart pins such a chart by
digest only if the component's OCM resource references it by digest. A chart
referenced by tag alone can be replaced in the source registry without any
check noticing.

With the [solar-agent](./solar-agent.md), the Target page shows the same as a
`Verified` label on each release.

## Turn on signing for a running Target

A Target that already runs unsigned charts can be switched without downtime:

1. Create the public key Secret on the target cluster (step 3 of [Give a Target
   a signing key](#give-a-target-a-signing-key)).
2. Create the private key Secret and set `spec.signing` on the Target (steps 2
   and 4). SolAr renders and signs all charts again under new tags, and the
   Target's `status.bootstrapVersion` goes up.
3. Once `BootstrapReady` is `True` with the new version, add `verify` to your
   bootstrap OCIRepository. Adding it earlier only makes Flux reject the
   unsigned bootstrap chart and keep running the last one it pulled.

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

## Revoking a compromised key

If the private key may have leaked, stop trusting it at once instead of
waiting for the new charts.

If the render registry's write credentials may have leaked as well, rotate
them first, or whoever has them can push a forged chart again after you clean
up. SolAr pushes with the same credentials, so don't only revoke them: create
new ones, put them into the Secret named by the Registry's `solarSecretRef`,
and into the target clusters' pull Secrets if they pull with the same
credentials, and then revoke the old ones.

Save the digests SolAr has recorded so far before step 1. Step 4 needs them,
and SolAr deletes the RenderArtifacts of the old charts once the new ones are
ready:

```sh
kubectl get renderartifacts -n <target-namespace> \
  -o custom-columns=CHART:.status.chartURL,DIGEST:.status.digest > digests-before.txt
```

1. **Swap the private key** as in step 2 of [Rotating a key](#rotating-a-key).
2. **Replace the public key** in the Secrets on the target cluster with the
   new one only, in the same step.
3. **Wait for the new charts** as in step 3 of [Rotating a
   key](#rotating-a-key). Until then, each source still on a chart of the old
   key fails with `VerificationError` (Flux 2.10 and later, at its next
   reconcile). It keeps its last artifact, so the workload keeps running, but
   it takes no update. This clears once the new bootstrap chart is pulled.

    If the bootstrap OCIRepository does not move to
    `v0.0.<bootstrapVersion>` once `BootstrapReady` is `True` for it, check
    that the Secret your bootstrap OCIRepository verifies with holds the new
    public key. Then list the tags of the bootstrap repository, and compare
    the digest of `v0.0.<bootstrapVersion>` with the bootstrap RenderArtifact's
    `status.digest` (see step 4). With the registry API, for example (add
    `--cacert <ca-bundle>` for a private CA, use `http://` for a plain-HTTP
    registry):

    ```sh
    curl -u <user>:<password> https://<registry>/v2/<target-namespace>/bootstrap-<target>/tags/list
    curl -u <user>:<password> -I -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
      https://<registry>/v2/<target-namespace>/bootstrap-<target>/manifests/v0.0.<bootstrapVersion>
    ```

    The second command shows the digest in its `Docker-Content-Digest`
    header.

    - **Another tag reads as the same or a higher version:** whoever has the
      leaked key and write access to the render registry pushed it. Flux
      picks the highest version (`semver: ">=0.0.0"`), and among tags of the
      same version any one of them. Such tags are versions above
      `v0.0.<bootstrapVersion>` and other spellings of it, such as
      `0.0.<bootstrapVersion>` or `v0.0.<bootstrapVersion>_<anything>` (a
      Helm chart tag writes the `+` of SemVer build metadata as `_`). Delete
      them, and Flux moves to SolAr's chart by itself:

      ```sh
      curl -u <user>:<password> -X DELETE https://<registry>/v2/<target-namespace>/bootstrap-<target>/manifests/<tag>
      ```

      Some registries delete a manifest only by its digest, not by its tag.

    - **The digest differs:** `v0.0.<bootstrapVersion>` was overwritten, and
      SolAr does not push it again. Save the digests again, to a second file
      for step 4, and swap the private key once more (steps 1 and 2 with
      another new keypair). SolAr then renders everything again under new
      tags.

    On Flux 2.10 and later, the source shows `VerificationError` in both
    cases. Earlier versions show no error for a forged chart they pulled
    before step 2.

4. **Check what the target cluster has installed.** A forged chart signed with
   the leaked key and pulled before the swap may have been installed, even if
   SolAr's chart has replaced it since. On the SolAr cluster, list the digests
   SolAr recorded for the new charts:

    ```sh
    kubectl get renderartifacts -n <target-namespace> \
      -o custom-columns=CHART:.status.chartURL,DIGEST:.status.digest
    ```

    On the target cluster, list the HelmReleases of SolAr's charts, chart
    `bootstrap-<target>` and each chart `release-<release>`, with the Helm
    release each one manages. The other HelmReleases install the components'
    own charts, which SolAr doesn't render:

    ```sh
    kubectl get helmreleases -n <namespace> \
      -o custom-columns='NAME:.metadata.name,READY:.status.conditions[?(@.type=="Ready")].status,CHART:.status.history[0].chartName,RELEASE:.status.history[0].name,STORAGE:.status.storageNamespace'
    ```

    Then list what each of these Helm releases has installed. The HelmRelease
    status only keeps the last two installs, Helm keeps more:

    ```sh
    helm history <release> -n <storage-namespace>
    ```

    The chart version in the `CHART` column ends in the first 12 hex
    characters of the chart's digest. The line with `STATUS` `deployed` is
    the current install and must match a digest of the new charts. Every line
    since the key may have leaked must match one of them or of the saved
    digests. A HelmRelease with a forged chart is `Ready` too, so only the
    digest can tell them apart.

    Run this check right after step 3. Once the Target renders again, SolAr
    deletes the RenderArtifacts of the charts it replaces, and their digests
    are gone as well. The same holds for charts SolAr replaced between the
    leak and step 1, so a line that matches neither list is forged or one of
    those. The check cannot tell them apart: treat such a line as forged
    unless you can account for it otherwise.

    A match is strong evidence, not proof. SolAr reads each digest from the
    registry shortly after it pushes the chart, so a chart overwritten in
    that moment is recorded as SolAr's.

    helm-controller appends the digest to the version unless it runs with
    `--feature-gates=DisableChartDigestTracking=true`. Without it, this check
    is not possible. Helm keeps only the latest revisions (the HelmRelease's
    `spec.maxHistory`, 5 by default), so an older install cannot be checked
    this way. Neither can a release that was removed since the key may have
    leaked, as its Helm history went with it. For both, only audit records
    that cover that time and show which charts were installed can help:
    Kubernetes audit logs at `Metadata` level show that a Helm release Secret
    changed, not what it holds. Without such records, treat the target
    cluster as compromised. Don't rely
    on the [solar-agent](./solar-agent.md) here: its own chart may have been
    forged with the leaked key as well.

    If a forged chart was installed at any point, treat the target cluster as
    compromised. Helm removes the chart's own resources once SolAr's chart
    replaces it, but not what its workloads did while it ran.

## Troubleshooting

### On the SolAr cluster

Render Jobs run in the Target's namespace, named `render-<rendertask>`, cut
short with a hash for a long RenderTask name. A Job
that succeeds is deleted right away. A failed one is kept for an hour, or for
the Release's `spec.failedJobTTL` if it sets one, so read its log soon. The last
line holds the error. During a rotation, the last row's log line also shows
up for a render of the old key that starts after the swap. That is expected
and sets no condition on the Target:

```sh
kubectl get jobs -n <target-namespace>
kubectl logs -n <target-namespace> job/<job>
```

| Symptom | Cause | Fix |
|---|---|---|
| `SigningKeyResolved` `False`, reason `NotFound` | The Secret named by `solarPrivateKeySecretRef` does not exist in the Target's namespace. | Create it, or fix the name. |
| `SigningKeyResolved` `False`, reason `InvalidSigningKey` | `cosign.key` is missing or not an encrypted cosign key, or `cosign.pub` is missing or not a PEM public key. The message names which. | Fix the Secret. |
| `ReleasesRendered` `False`, reason `ReleaseFailed`, or `BootstrapReady` `False`, reason `Failed`; Job log `failed to load key: decrypt: encrypted: decryption failed` | `cosign.password` is wrong. | Fix the password. SolAr renders the failed charts again. |
| `ReleasesRendered` `False`, reason `ReleaseFailed`, or `BootstrapReady` `False`, reason `Failed`; Job log `signing key <id> is not the key <id> this task was created for` | `cosign.pub` does not belong to `cosign.key`. | Put the matching public key into `cosign.pub`. |

### On the target cluster

A failed verification sets the OCIRepository's `Ready` to `False` with reason
`VerificationError`. Flux keeps the last chart it verified and retries with
backoff, so the HelmRelease stays `Ready` and the workload keeps running, but
it takes no update. Read the reason from `SourceVerified` (see [Check that it
works](#check-that-it-works)):

| `SourceVerified` message | Cause | Fix |
|---|---|---|
| `failed to verify the signature using provider 'cosign': secrets "<name>" not found` | The public key Secret is missing, or is in another namespace than the OCIRepository. | Create it in the OCIRepository's namespace. |
| `failed to verify the signature using provider 'cosign': no matching signatures were found for '<chart>'` | No key ending in `.pub` in the Secret verifies the chart: the Secret holds another Target's key, the key was rotated without step 1, the Secret has no key ending in `.pub`, the chart was rendered before signing was turned on, or the chart was changed after signing. | Compare the public key with the Target's `cosign.pub`. Check the chart with `cosign verify`. If the right key fails, treat the chart as tampered. |
| `failed to verify the signature using provider 'cosign keyless': …` | `verify.secretRef` is missing on your bootstrap OCIRepository. | Add it. |

Fixing the Secret needs no further step: Flux retries the verification by
itself.
