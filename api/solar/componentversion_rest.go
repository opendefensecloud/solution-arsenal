// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package solar

import (
	"context"

	"go.opendefense.cloud/kit/apiserver/resource"
	"go.opendefense.cloud/kit/apiserver/rest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/duration"
)

var _ resource.Object = &ComponentVersion{}
var _ rest.PrepareForUpdater = &ComponentVersion{}
var _ rest.PrepareForCreater = &ComponentVersion{}
var _ rest.TableConverter = &ComponentVersion{}
var _ resource.ObjectWithStatusSubResource = &ComponentVersion{}

func (o *ComponentVersion) GetObjectMeta() *metav1.ObjectMeta {
	return &o.ObjectMeta
}

func (o *ComponentVersion) NamespaceScoped() bool {
	return true
}

func (o *ComponentVersion) New() runtime.Object {
	return &ComponentVersion{}
}

func (o *ComponentVersion) NewList() runtime.Object {
	return &ComponentVersionList{}
}

func (o *ComponentVersion) GetGroupResource() schema.GroupResource {
	return SchemeGroupVersion.WithResource("componentversions").GroupResource()
}

func (o *ComponentVersion) PrepareForUpdate(ctx context.Context, old runtime.Object) {
	or := old.(*ComponentVersion)
	incrementGenerationIfNotEqual(o, o.Spec, or.Spec)
	keepFinalizer(o, or, ComponentVersionProtectionFinalizer)
}

func (o *ComponentVersion) CopyStatusTo(obj runtime.Object) {
	if obj, ok := obj.(*ComponentVersion); ok {
		obj.Status = o.Status
	}
}

func (o *ComponentVersion) PrepareForCreate(ctx context.Context) {
	o.Generation = 1
	ensureFinalizer(o, ComponentVersionProtectionFinalizer)
	o.Status = ComponentVersionStatus{}
}

func (o *ComponentVersion) ConvertToTable(ctx context.Context, tableOptions runtime.Object) (*metav1.Table, error) {
	return newTable(o,
		[]metav1.TableColumnDefinition{
			{Name: "Name", Type: "string", Format: "name"},
			{Name: "Component Name", Type: "string"},
			{Name: "Tag", Type: "string"},
			{Name: "Registry", Type: "string"},
			{Name: "Repository", Type: "string"},
			{Name: "Age", Type: "string"},
		},
		[]any{o.Name, o.Spec.ComponentName, o.Spec.Tag, o.Spec.Registry, o.Spec.Repository, duration.HumanDuration(metav1.Now().Sub(o.CreationTimestamp.Time))},
	), nil
}

var _ rest.SelectableFieldsProvider = &ComponentVersion{}

// SelectableFields allows filtering ComponentVersions by component name, tag and digest.
func (o *ComponentVersion) SelectableFields() fields.Set {
	return fields.Set{
		"spec.componentName": o.Spec.ComponentName,
		"spec.tag":           o.Spec.Tag,
		"spec.digest":        o.Spec.Digest,
	}
}
