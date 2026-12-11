// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
)

const (
	RendererConfigTypeBootstrap RendererConfigType = "bootstrap"
	RendererConfigTypeRelease   RendererConfigType = "release"
	RendererConfigTypeProfile   RendererConfigType = "profile"
)

// RendererConfigType is the output type of the renderer.
// +enum
type RendererConfigType string

// ChartConfig defines parameters for the rendered chart.
type ChartConfig struct {
	// Name is the name of the chart.
	Name string `json:"name"`
	// Description is the description of the chart.
	Description string `json:"description"`
	// Version is the version of the chart.
	Version string `json:"version"`
	// AppVersion is the version of the app.
	AppVersion string `json:"appVersion"`
}

// RendererConfig defines the configuration for the renderer.
type RendererConfig struct {
	// Type defines the output type of the renderer.
	Type RendererConfigType `json:"type"`
	// ReleaseConfig is a config for a release.
	ReleaseConfig ReleaseConfig `json:"release"`
	// BootstrapConfig is a config for a bootstrap.
	BootstrapConfig BootstrapConfig `json:"bootstrap"`
	// Signing configures cosign key-based signing of the pushed artifact.
	// Nil disables signing.
	// +optional
	Signing *SigningConfig `json:"signing,omitempty"`
}

// SigningConfig configures cosign key-based signing of the rendered artifact.
// The key password is read from the COSIGN_PASSWORD environment variable.
type SigningConfig struct {
	// KeyPath is the path to the cosign private key mounted into the render job.
	// The RenderTask controller sets it; it is empty in a RenderTask spec.
	// +optional
	KeyPath string `json:"keyPath,omitempty"`
	// KeyID is the SigningKeyID of the public key this render must sign with.
	// The Target controller sets it whenever the task has a signing key. The
	// renderer refuses to push when the mounted private key does not belong to
	// it, so a task created before a key rotation never signs with the new key.
	// +optional
	KeyID string `json:"keyID,omitempty"`
}

// GetKeyID returns KeyID, or "" for a nil config, which signs nothing.
func (c *SigningConfig) GetKeyID() string {
	if c == nil {
		return ""
	}

	return c.KeyID
}

// SigningKeyID identifies a signing key by the hex SHA-256 of its public key. It
// is public, so it can appear in chart tags and object names, and the
// controller computes it from cosign.pub without decrypting the private key.
func SigningKeyID(pub crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("failed to encode public key: %w", err)
	}
	sum := sha256.Sum256(der)

	return hex.EncodeToString(sum[:]), nil
}

// ReleaseConfig defines the render config for a release.
type ReleaseConfig struct {
	// Chart is the ChartConfig for the rendered chart.
	Chart ChartConfig `json:"chart"`
	// Input is the input of the release.
	Input ReleaseInput `json:"input"`
	// TargetNamespace is the namespace the Component gets deployed to.
	TargetNamespace string `json:"targetNamespace"`
	// Values are additional values to be rendered into the release chart.
	Values runtime.RawExtension `json:"values"`
	// AgentCredential, when set, makes the renderer add the solar-agent connection
	// values for one Target. It holds no secret: the token reaches the renderer
	// through RenderTaskSpec.TargetCredentialSecretRef.
	// +optional
	AgentCredential *AgentCredentialConfig `json:"agentCredential,omitempty"`
}

// AgentCredentialConfig is the non-secret part of a Target's agent connection.
type AgentCredentialConfig struct {
	// APIServerURL is the SolAr cluster's kube-apiserver as target clusters reach it.
	APIServerURL string `json:"apiServerURL"`
	// CAData is the PEM CA bundle for APIServerURL, base64-encoded in JSON.
	// Empty uses the system roots.
	// +optional
	CAData []byte `json:"caData,omitempty"`
	// TargetName and TargetNamespace name the Target the agent reports for.
	TargetName      string `json:"targetName"`
	TargetNamespace string `json:"targetNamespace"`
}

// ResolvedResourceAccess extends ResourceAccess with pull secret information
// resolved from RegistryBindings at render time.
type ResolvedResourceAccess struct {
	// Repository of the Resource.
	Repository string `json:"repository"`
	// Insecure switches TLS/HTTPS off if true
	Insecure bool `json:"insecure"`
	// Tag of the Resource, or "@<digest>" when discovery pinned it to the
	// digest recorded in the component descriptor.
	Tag string `json:"tag"`
	// Helm contains metadata for Helm chart resources, populated during discovery.
	Helm *HelmResourceMetadata `json:"helm,omitempty"`
	// PullSecretName is the name of the pull secret on the target cluster for
	// this resource's registry. Resolved from Registry.spec.targetPullSecretName
	// via RegistryBinding. Empty means anonymous pull.
	PullSecretName string `json:"pullSecretName,omitempty"`
}

// ReleaseInput defines the inputs to render a release.
type ReleaseInput struct {
	// Component is a reference to the component.
	Component ReleaseComponent `json:"component"`
	// Resources is the map of resolved resources in the component.
	Resources map[string]ResolvedResourceAccess `json:"resources"`
	// Entrypoint is the resource to be used as an entrypoint for deployment.
	Entrypoint Entrypoint `json:"entrypoint"`
	// PullSecrets maps a registry hostname to the name of the pull secret on the
	// target cluster, resolved from the target's RegistryBindings.
	// +optional
	PullSecrets map[string]string `json:"pullSecrets,omitempty"`
}

// ReleaseComponent is a reference to a component.
type ReleaseComponent struct {
	// Name is the name of the component.
	Name string `json:"name"`
	// Ref is the OCM component version reference the renderer resolves to fetch
	// the component's Helm values template, in the form
	// "[<protocol>://]<host>/<namespace>//<component-name>:<version>[@<digest>]".
	// With a digest, the renderer fails if the version's descriptor no longer
	// has that digest. Empty disables values-template rendering for this release.
	// +optional
	Ref string `json:"ref,omitempty"`
}

// BootstrapConfig defines the render config for a bootstrap.
type BootstrapConfig struct {
	// Chart is the ChartConfig for the rendered chart.
	Chart ChartConfig `json:"chart"`
	// Input is the input of the bootstrap.
	Input BootstrapInput `json:"input"`
}

// BootstrapInput defines the inputs to render a bootstrap.
type BootstrapInput struct {
	Releases map[string]ResolvedResourceAccess `json:"releases"` // NOTE: This should be Profiles eventually
	// Userdata is additional data to be rendered into the bootstrap chart values.
	Userdata runtime.RawExtension `json:"userdata"`
	// TargetPublicKeySecretName is copied from the Target's
	// spec.signing.targetPublicKeySecretName. It is empty when the Target has no
	// spec.signing; the bootstrap chart then renders no spec.verify.
	// +optional
	TargetPublicKeySecretName string `json:"targetPublicKeySecretName,omitempty"`
}

// RenderResult defines the Result of a render operation.
type RenderResult struct {
	// Dir is the directory the chart was rendered to.
	Dir string `json:"dir"`
}

func (r *RenderResult) Close() error {
	return os.RemoveAll(r.Dir)
}

// PushResult contains the result of a push operation.
type PushResult struct {
	// Ref is the full OCI reference of the pushed chart
	Ref string `json:"ref"`
}
