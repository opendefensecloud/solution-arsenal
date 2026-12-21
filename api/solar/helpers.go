// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package solar

import (
	"slices"

	"go.opendefense.cloud/kit/apiserver/resource"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// newTable creates a metav1.Table with the given column definitions and a single row of cells.
// The original object is embedded in the row so the API server can extract metadata.
func newTable(obj runtime.Object, columns []metav1.TableColumnDefinition, cells []any) *metav1.Table {
	return &metav1.Table{
		ColumnDefinitions: columns,
		Rows: []metav1.TableRow{
			{
				Cells:  cells,
				Object: runtime.RawExtension{Object: obj},
			},
		},
	}
}

// incrementGenerationIfNotEqual increments the generation of an object if the given objects are not equal
func incrementGenerationIfNotEqual(o resource.Object, a, b any) {
	if !apiequality.Semantic.DeepEqual(a, b) {
		om := o.GetObjectMeta()
		gen := om.GetGeneration()
		om.SetGeneration(gen + 1)
	}
}

// withDefaultNamespace returns ref with an empty namespace set to ns, the namespace of the
// referencing object.
func withDefaultNamespace(ref ObjectReference, ns string) ObjectReference {
	if ref.Namespace == "" {
		ref.Namespace = ns
	}

	return ref
}

// Protection finalizers. Every ComponentVersion, Release and Registry carries its
// finalizer from creation. The protection controller removes it once the object is
// being deleted and nothing references it any more.
const (
	ComponentVersionProtectionFinalizer = "solar.opendefense.cloud/componentversion-ref"
	ReleaseProtectionFinalizer          = "solar.opendefense.cloud/release-ref"
	RegistryProtectionFinalizer         = "solar.opendefense.cloud/registry-ref"
)

// ensureFinalizer adds finalizer to o unless it is already there.
func ensureFinalizer(o resource.Object, finalizer string) {
	om := o.GetObjectMeta()
	if !slices.Contains(om.Finalizers, finalizer) {
		om.Finalizers = append(om.Finalizers, finalizer)
	}
}

// keepFinalizer puts finalizer back on o if an update dropped it while the object is
// not being deleted. Only the deletion path may let go of a protection.
func keepFinalizer(o, old resource.Object, finalizer string) {
	if old.GetObjectMeta().DeletionTimestamp == nil {
		ensureFinalizer(o, finalizer)
	}
}
