// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package solar_test

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"go.opendefense.cloud/solar/api/solar"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ReleaseBinding REST", func() {
	Describe("ValidateUpdate (update path)", func() {
		old := &solar.ReleaseBinding{
			Name:      "rb",
			Namespace: "ns-rb",
			Spec: solar.ReleaseBindingSpec{
				TargetRef:  solar.ObjectReference{Name: "a", Namespace: "ns-a"},
				ReleaseRef: corev1.LocalObjectReference{Name: "my-release"},
			},
		}

		It("accepts an update that keeps both references", func() {
			updated := old.DeepCopy()
			updated.Labels = map[string]string{"a": "b"}
			Expect(updated.ValidateUpdate(context.Background(), old)).To(BeEmpty())
		})

		It("rejects a changed releaseRef", func() {
			updated := old.DeepCopy()
			updated.Spec.ReleaseRef.Name = "other-release"
			errs := updated.ValidateUpdate(context.Background(), old)
			Expect(errs).To(HaveLen(1))
			Expect(errs[0].Type).To(Equal(field.ErrorTypeInvalid))
			Expect(errs[0].Field).To(Equal("spec.releaseRef"))
		})

		It("rejects a changed targetRef.name", func() {
			updated := old.DeepCopy()
			updated.Spec.TargetRef.Name = "b"
			errs := updated.ValidateUpdate(context.Background(), old)
			Expect(errs).To(HaveLen(1))
			Expect(errs[0].Type).To(Equal(field.ErrorTypeInvalid))
			Expect(errs[0].Field).To(Equal("spec.targetRef"))
		})

		It("rejects a changed targetRef.namespace", func() {
			updated := old.DeepCopy()
			updated.Spec.TargetRef.Namespace = ""
			errs := updated.ValidateUpdate(context.Background(), old)
			Expect(errs).To(HaveLen(1))
			Expect(errs[0].Type).To(Equal(field.ErrorTypeInvalid))
			Expect(errs[0].Field).To(Equal("spec.targetRef"))
		})

		It("accepts spelling out the binding's own namespace", func() {
			sameNs := old.DeepCopy()
			sameNs.Spec.TargetRef.Namespace = ""
			updated := sameNs.DeepCopy()
			updated.Spec.TargetRef.Namespace = "ns-rb"
			Expect(updated.ValidateUpdate(context.Background(), sameNs)).To(BeEmpty())
			Expect(sameNs.ValidateUpdate(context.Background(), updated)).To(BeEmpty())
		})
	})
})
