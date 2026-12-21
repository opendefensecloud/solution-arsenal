// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package solar

import (
	"context"

	"go.opendefense.cloud/kit/apiserver/resource"
	"go.opendefense.cloud/kit/apiserver/rest"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/duration"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

var _ resource.Object = &ReleaseBinding{}
var _ resource.ObjectWithStatusSubResource = &ReleaseBinding{}
var _ rest.PrepareForUpdater = &ReleaseBinding{}
var _ rest.PrepareForCreater = &ReleaseBinding{}
var _ rest.TableConverter = &ReleaseBinding{}
var _ rest.ValidateUpdater = &ReleaseBinding{}

func (o *ReleaseBinding) GetObjectMeta() *metav1.ObjectMeta {
	return &o.ObjectMeta
}

func (o *ReleaseBinding) NamespaceScoped() bool {
	return true
}

func (o *ReleaseBinding) New() runtime.Object {
	return &ReleaseBinding{}
}

func (o *ReleaseBinding) NewList() runtime.Object {
	return &ReleaseBindingList{}
}

func (o *ReleaseBinding) GetGroupResource() schema.GroupResource {
	return SchemeGroupVersion.WithResource("releasebindings").GroupResource()
}

func (o *ReleaseBinding) CopyStatusTo(obj runtime.Object) {
	if obj, ok := obj.(*ReleaseBinding); ok {
		obj.Status = o.Status
	}
}

func (o *ReleaseBinding) PrepareForUpdate(ctx context.Context, old runtime.Object) {
	or := old.(*ReleaseBinding)
	incrementGenerationIfNotEqual(o, o.Spec, or.Spec)
}

func (o *ReleaseBinding) PrepareForCreate(ctx context.Context) {
	o.Generation = 1
}

func (o *ReleaseBinding) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	or := old.(*ReleaseBinding)
	spec := field.NewPath("spec")

	return append(
		apivalidation.ValidateImmutableField(withDefaultNamespace(o.Spec.TargetRef, o.Namespace),
			withDefaultNamespace(or.Spec.TargetRef, or.Namespace), spec.Child("targetRef")),
		apivalidation.ValidateImmutableField(o.Spec.ReleaseRef, or.Spec.ReleaseRef, spec.Child("releaseRef"))...)
}

func (o *ReleaseBinding) ConvertToTable(ctx context.Context, tableOptions runtime.Object) (*metav1.Table, error) {
	return newTable(o,
		[]metav1.TableColumnDefinition{
			{Name: "Name", Type: "string", Format: "name"},
			{Name: "Target", Type: "string"},
			{Name: "Release", Type: "string"},
			{Name: "Age", Type: "string"},
		},
		[]any{o.Name, o.Spec.TargetRef.Name, o.Spec.ReleaseRef.Name, duration.HumanDuration(metav1.Now().Sub(o.CreationTimestamp.Time))},
	), nil
}

var _ rest.SelectableFieldsProvider = &ReleaseBinding{}

// SelectableFields allows filtering ReleaseBindings by release name.
func (o *ReleaseBinding) SelectableFields() fields.Set {
	return fields.Set{"spec.releaseRef.name": o.Spec.ReleaseRef.Name}
}
