// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ReleaseSpec defines the desired state of a Release.
// It specifies which component version to release and its deployment configuration.
type ReleaseSpec struct {
	// ComponentVersionRef is a reference to the ComponentVersion to be released. It points to
	// the specific version of a component that this release is based on. When Namespace is set,
	// the ComponentVersion resides in another namespace; cross-namespace references require a
	// ReferenceGrant in the ComponentVersion's namespace that grants access to this Release's
	// namespace.
	ComponentVersionRef ObjectReference `json:"componentVersionRef"`
	// TargetNamespace is the namespace the ComponentVersion gets deployed to.
	// +optional
	TargetNamespace *string `json:"targetNamespace,omitempty"`
	// UniqueName is a logical identifier that ensures only one Release of this
	// component is deployed per Target when multiple Profiles match.
	// If not set, it defaults to the sanitized component name of the referenced
	// ComponentVersion. Immutable once set.
	// +optional
	UniqueName string `json:"uniqueName,omitempty"`
	// AntiAffinity excludes this Release from a Target that also gets a Release
	// whose labels match the selector. The rule works in both directions: of
	// two conflicting Releases the one with the higher Priority is deployed,
	// and the other is filtered, which shows in the Target's status.
	// An empty selector is rejected; leave the field out for no exclusion.
	// Two Releases of the same component are handled by UniqueName instead.
	// +optional
	AntiAffinity *metav1.LabelSelector `json:"antiAffinity,omitempty"`
	// Values contains deployment-specific values or configuration for the release.
	// These values override defaults from the component version and are used during deployment.
	// +optional
	Values runtime.RawExtension `json:"values,omitempty"`
	// failedJobTTL is the TTL in seconds after which a failed render job and its secrets are cleaned up.
	// After this duration, the Kubernetes TTL controller will delete the Job and the controller will delete
	// the Secrets (ConfigSecret, AuthSecret). On success, Job and Secrets are deleted immediately.
	// If not set, defaults to 3600 (1 hour).
	// +optional
	FailedJobTTL *int32 `json:"failedJobTTL,omitempty"`
	// Priority determines which Release takes precedence when multiple Releases
	// share the same unique name on a Target. Higher values indicate higher priority.
	// If not set, defaults to 0.
	// +optional
	Priority int32 `json:"priority,omitempty"`
}

// ReleaseStatus defines the observed state of a Release.
type ReleaseStatus struct {
	// Conditions represent the latest available observations of a Release's state.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchMergeKey:"type" patchStrategy:"merge"`

	// RenderTaskRef is a reference to the RenderTask responsible for this Release.
	// +optional
	RenderTaskRef *corev1.ObjectReference `json:"renderTaskRef,omitempty"`

	// EffectiveUniqueName is the unique name used for deduplication on Targets.
	// Equals Spec.UniqueName when set; otherwise the sanitized component name of
	// the referenced ComponentVersion.
	// +optional
	EffectiveUniqueName string `json:"effectiveUniqueName,omitempty"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Release represents a specific deployment instance of a component.
// It combines a component version with deployment values and configuration for a particular use case.
type Release struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec   ReleaseSpec   `json:"spec,omitempty" protobuf:"bytes,2,opt,name=spec"`
	Status ReleaseStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ReleaseList contains a list of Release resources.
type ReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Items []Release `json:"items" protobuf:"bytes,2,rep,name=items"`
}

func (r *Release) GetSingularName() string {
	return "release"
}

func (r *Release) ShortNames() []string {
	return []string{"rel"}
}
