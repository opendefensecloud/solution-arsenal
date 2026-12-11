---
title: Architecture
weight: 30
---

SolAr is implemented as a Kubernetes Extension API Server integrated with the Kubernetes API Aggregation Layer. This architectural approach provides several advantages over Custom Resource Definitions (CRDs), including dedicated storage isolation, custom API implementation flexibility, and reduced risk to the hosting cluster's control plane.

```mermaid
graph LR
    subgraph UI["User Interface Layer"]
        User["User / Operator"]
        Kubectl["kubectl"]
        GitOps["GitOps Tools"]
        User --> Kubectl
        GitOps --> Kubectl
        WebUI["SolAr Web UI<br/>(solar-ui)"]
    end

    subgraph CP["Control Plane"]
        K8sAPI["K8s API Server"]
        APIAgg["API Aggregation"]
        K8sAPI <--> APIAgg
    end

    subgraph DP["Data Plane"]
        subgraph SolArAPI["SolAr API"]
            SOLARAPI["SolAr API Server"]
            SOLARETCD["SolAr etcd"]
            SOLARAPI <--> SOLARETCD
        end
        subgraph Controllers["SolAr Controller Manager"]
            TargetCtrl["Target Controller"]
            ReleaseCtrl["Release Controller"]
            ProfileCtrl["Profile Controller"]
            RenderTaskCtrl["RenderTask Controller"]
        end
        Discovery["solar-discovery"]
        RenderJob["RenderTask Jobs"]
    end

    subgraph ES["External Services"]
        subgraph US["Upstream"]
            SrcReg["Source Registries<br/>OCI / S3 / Helm"]
        end
        subgraph DS["Downstream"]
            DstReg["Render Registries<br/>OCI"]
        end
    end

    subgraph TC["Target Cluster"]
        Flux["Flux"]
        App["Deployed App"]
        Flux --> App
    end

    Kubectl -->|"API requests"| K8sAPI
    APIAgg -->|"proxies solar.* requests"| SOLARAPI

    ProfileCtrl -->|"watches Profiles +<br/>Targets, creates<br/>ReleaseBindings"| SOLARAPI
    ReleaseCtrl -->|"validates Release →<br/>ComponentVersion"| SOLARAPI
    TargetCtrl -->|"reads ReleaseBindings,<br/>Registries, Releases, CVs;<br/>creates RenderTasks"| SOLARAPI
    RenderTaskCtrl -->|"watches RenderTasks,<br/>reads PushSecret,<br/>updates status"| SOLARAPI
    RenderTaskCtrl -->|"creates + manages Jobs"| RenderJob

    Discovery -->|"scans"| SrcReg
    Discovery -->|"writes Components +<br/>ComponentVersions"| K8sAPI
    RenderJob -->|"pushes charts"| DstReg
    User -->|"Creates Releases,<br/>Targets, Profiles"| Kubectl
    User -->|"Browses catalog,<br/>manages deployments"| WebUI
    GitOps -->|"Declarative Config"| Kubectl
    Kubectl -->|"API Requests"| K8sAPI
    WebUI -->|"OIDC Auth +<br/>K8s API Proxy"| K8sAPI

    Flux -->|"pulls charts"| DstReg
    Flux -->|"pulls images"| SrcReg
```

**Architecture: SolAr System Components and Data Flow**

The system follows a layered architecture where users interact through `kubectl`, GitOps tools, or the **SolAr Web UI**. Requests flow through the Kubernetes API aggregation layer to the SolAr API Server. Controllers reconcile the declared resources and drive the rendering pipeline.

The Web UI (`solar-ui`) is a Go Backend-for-Frontend (BFF) that serves a React SPA and proxies authenticated requests to the Kubernetes API. It handles OIDC authentication via Dex, forwarding the user's identity token as a K8s bearer token. See [ADR-010](adrs/010-UI-Architecture.md) for architectural details.

**Key Design Decisions:**

- **Extension API Server architecture** provides dedicated storage isolation in a separate etcd instance
- **Declarative, Kubernetes-native API** for GitOps compatibility

## Resource Model and Dependencies

```mermaid
graph TB
    subgraph "Catalog Resources"
        ComponentVersion["ComponentVersion"]
    end

    subgraph "Deployment Resources"
        Release["Release"]
        Target["Target"]
        Profile["Profile"]
    end

    subgraph "Binding Resources"
        ReleaseBinding["ReleaseBinding"]
        RegistryBinding["RegistryBinding"]
        Registry["Registry"]
    end

    subgraph "Internal Resources"
        RenderTask["RenderTask"]
        RenderArtifact["RenderArtifact"]
        RenderBinding["RenderBinding"]
    end

    SolArDiscovery["solar-discovery<br/>(standalone)"] -->|"discovers"| ComponentVersion

    Release -->|"references"| ComponentVersion

    Profile -->|"references"| Release
    Profile -->|"creates"| ReleaseBinding

    ReleaseBinding -->|"binds"| Release
    ReleaseBinding -->|"binds"| Target

    Target -->|"references"| Registry
    RegistryBinding -->|"grants access"| Registry
    RegistryBinding -->|"binds"| Target
    Target -->|"creates"| RenderTask

    Registry -->|"provides credentials<br/>and hostname"| RenderTask

    RenderTask -->|"pushed artifact<br/>tracked by"| RenderArtifact
    Target -->|"creates"| RenderBinding
    RenderBinding -->|"reference count on"| RenderArtifact
    RenderArtifact -->|"resolves credentials<br/>for tag cleanup"| Registry
```

### Resource Roles

- **ComponentVersion** — catalog entries discovered from OCI registries by solar-discovery.
- **Release** — declares which ComponentVersion to deploy and with what configuration.
- **Target** — represents a deployment target (cluster). References a Registry via `renderRegistryRef` for pushing rendered charts.
- **Registry** — stores OCI registry hostname and push credentials (`solarSecretRef`).
- **RegistryBinding** — grants a specific Target permission to use a specific Registry for chart pushing.
- **ReleaseBinding** — declares that a Release should be deployed to a Target. Created manually or automatically by the Profile controller.
- **Profile** — matches Targets by label selector and automatically creates ReleaseBindings for a given Release.
- **RenderTask** — internal resource created by the Target controller to drive chart rendering jobs.
- **RenderArtifact** — internal resource tracking one chart that a RenderTask pushed to a render registry. Deleted, along with its OCI tag, once nothing references it.
- **RenderBinding** — internal resource recording that a Target still needs a RenderArtifact. Acts as the reference count that keeps a shared OCI tag alive; see the [RenderArtifact controller](./controllers/renderartifact_controller.md).

## Controllers

- [Rendering pipeline](./rendering-pipeline.md) — how Targets, Releases, and RenderTasks produce deployable Helm charts
- [ComponentVersion controller](./controllers/componentversion_controller.md) — self-finalizer on ComponentVersions so their deletion is observable
- [Release controller](./controllers/release_controller.md) — validates Release → ComponentVersion references
- [ReleaseBinding controller](./controllers/releasebinding_controller.md) — `Granted` condition of cross-namespace bindings
- [Profile controller](./controllers/profile_controller.md) — automates ReleaseBinding creation via label selectors
- [Target controller](./controllers/target_controller.md) — orchestrates the rendering pipeline per target cluster
- [RegistryBinding controller](./controllers/registrybinding_controller.md) — finalizer of RegistryBindings
- [Deletion protection](./deletion-protection.md) — keeps referenced ComponentVersions, Releases and Registries from being deleted
- [RenderTask controller](./controllers/rendertask_controller.md) — lifecycle of individual RenderTask resources
- [RenderArtifact controller](./controllers/renderartifact_controller.md) — reference counting and OCI tag cleanup for pushed charts

## Discovery

- [Discovery pipeline](./discovery_pipeline.md) — how solar-discovery scans OCI registries and writes ComponentVersion resources
