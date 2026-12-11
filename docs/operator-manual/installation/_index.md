---
title: Installation
weight: 10
---

## Non-production installation

If you just want to try out SolAr in a non-production environment (including on desktop via minikube/kind/k3d etc) follow the [quick-start guide](../../getting-started/_index.md).

## Production installation

### Prerequisites

SolAr runs on Kubernetes 1.33 and newer. The chart declares that lower bound in `kubeVersion`, so Helm refuses to install on anything older.

Pick a Helm release whose [supported version skew](https://helm.sh/docs/topics/version_skew/) covers your cluster. Each Helm minor supports the Kubernetes minor it was compiled against plus the three preceding ones, so Helm can be too new for a cluster as well as too old: Kubernetes 1.33 is covered by Helm 3.18.x-3.21.x and 4.0.x-4.2.x, while Helm 3.22 and 4.3 start at 1.34. Rendering offline is a separate constraint. `helm template` and `--dry-run=client` cannot ask the cluster for its version, so they fall back to a compiled-in default that is v1.20 in every Helm 3 release and in Helm 4.0, which trips the `kubeVersion` check. Use Helm 4.1 or newer for those, or pass `--kube-version` to match your target cluster.

SolAr requires [cert-manager](https://cert-manager.io/docs/installation/) as a dependency.

SolAr also requires [Flux](https://fluxcd.io/flux/installation/)'s `source-controller` and `helm-controller` to be installed: SolAr's renderer produces `OCIRepository`/`HelmRelease` resources, and Flux is what actually reconciles them into a deployed release. Without Flux running, releases render but never roll out.

If your OCI registries (component/chart sources) use a private or self-signed CA, also install [trust-manager](https://cert-manager.io/docs/trust/trust-manager/) and set `caBundle.enabled=true` on the SolAr chart so the controller trusts that CA.

### Installation Methods

To install SolAr, navigate to the [releases page](https://github.com/opendefensecloud/solution-arsenal/releases) and find the release you wish to use (the latest full release is preferred).

#### Helm

See [Helm installation](./helm.md) for more information.

### Web UI (OIDC)

The UI is off by default because it needs an OIDC issuer. The backend is a **public client**: it holds no client secret and authenticates the authorization-code exchange with PKCE (S256) instead. Set `ui.oidc.existingSecret` only if your IdP issues a confidential client.

Installing against the Open Defense Cloud Zitadel:

```yaml
ui:
  enabled: true
  oidc:
    issuer: https://zitadel.opendefense.cloud
    clientID: '387085129840888657'
    # The externally reachable /api/auth/callback of this UI. SolAr ships no
    # Ingress, so access is via `kubectl port-forward` and the browser sees
    # loopback. Registered as a native app in Zitadel, which permits loopback
    # redirect URIs without putting the application into development mode.
    redirectURL: http://localhost:8090/api/auth/callback
    existingSecret: '' # public client — PKCE, no secret
```

Then port-forward and open `http://localhost:8090`:

```bash
kubectl port-forward -n solar-system svc/solar-ui 8090:8090
```

Kubernetes RBAC binds to the `email` claim, so the API server must be configured to trust the same issuer with the client ID as audience. See [Roles](../../developer-guide/roles.md) for the persona bindings.
