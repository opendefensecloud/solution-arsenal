---
title: Responding to a compromised signing key
weight: 50
---

This page is for operators of a SolAr installation. It covers what to do when
the private key of a signed Target may have leaked: stop trusting the key, get
the target cluster onto charts of a new key, and check what it installed in the
meantime. It builds on [Signing rendered charts](./signing.md).

If the private key may have leaked, stop trusting it at once instead of
waiting for the new charts.

If the render registry's write credentials may have leaked as well, rotate them
too, but after step 2: the target cluster trusts the leaked key until then, and
rotating credentials across clusters takes time. Rotate them before you delete
any tags in step 3, or whoever has them can push such tags again, which keeps
Flux on its last chart. SolAr pushes with the same credentials, so don't only
revoke them: create new ones, put them into the Secret named by the Registry's
`solarSecretRef`, and into the target clusters' pull Secrets if they pull with
the same credentials, and then revoke the old ones.

Save the digests SolAr has recorded so far before step 1. Step 4 needs them,
and SolAr deletes the RenderArtifacts of the old charts once the new ones are
ready:

```sh
kubectl get renderartifacts -n <target-namespace> \
  -o custom-columns=CHART:.status.chartURL,DIGEST:.status.digest > digests-before.txt
```

1. **Swap the private key** as in step 2 of [Rotating a
   key](./signing.md#rotating-a-key).
2. **Replace the public key** in the Secrets on the target cluster with the
   new one only, in the same step.
3. **Wait for the new charts** as in step 3 of [Rotating a
   key](./signing.md#rotating-a-key). Until then, each source still on a chart
   of the old key fails with `VerificationError` (Flux 2.10 and later, at its
   next reconcile). It keeps its last artifact, so the workload keeps running,
   but it takes no update. This clears once the new bootstrap chart is pulled.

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
      Helm chart tag writes the `+` of SemVer build metadata as `_`). Compare
      the digest of each with SolAr's, with the second command and that tag.
      Delete those whose digest differs, and Flux moves to SolAr's chart by
      itself:

      ```sh
      curl -u <user>:<password> -X DELETE https://<registry>/v2/<target-namespace>/bootstrap-<target>/manifests/<tag>
      ```

      Some registries delete a manifest only by its digest, not by its tag.
      There, deleting a tag with SolAr's digest would delete SolAr's chart as
      well. Leave such a tag: it is SolAr's chart under another name and
      verifies with the new key.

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
