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

var _ = Describe("RegistryBinding REST", func() {
	Describe("ValidateUpdate (update path)", func() {
		old := &solar.RegistryBinding{
			Name:      "rb",
			Namespace: "ns-rb",
			Spec: solar.RegistryBindingSpec{
				TargetRef:   solar.ObjectReference{Name: "a", Namespace: "ns-a"},
				RegistryRef: corev1.LocalObjectReference{Name: "reg"},
			},
		}

		expectInvalid := func(errs field.ErrorList, path string) {
			GinkgoHelper()
			Expect(errs).To(HaveLen(1))
			Expect(errs[0].Type).To(Equal(field.ErrorTypeInvalid))
			Expect(errs[0].Field).To(Equal(path))
		}

		It("accepts a labels-only change", func() {
			updated := old.DeepCopy()
			updated.Labels = map[string]string{"a": "b"}
			Expect(updated.ValidateUpdate(context.Background(), old)).To(BeEmpty())
		})

		It("rejects a changed targetRef.name", func() {
			updated := old.DeepCopy()
			updated.Spec.TargetRef.Name = "b"
			expectInvalid(updated.ValidateUpdate(context.Background(), old), "spec.targetRef")
		})

		It("rejects a changed targetRef.namespace", func() {
			updated := old.DeepCopy()
			updated.Spec.TargetRef.Namespace = ""
			expectInvalid(updated.ValidateUpdate(context.Background(), old), "spec.targetRef")
		})

		It("accepts spelling out the binding's own namespace", func() {
			sameNs := old.DeepCopy()
			sameNs.Spec.TargetRef.Namespace = ""
			updated := sameNs.DeepCopy()
			updated.Spec.TargetRef.Namespace = "ns-rb"
			Expect(updated.ValidateUpdate(context.Background(), sameNs)).To(BeEmpty())
			Expect(sameNs.ValidateUpdate(context.Background(), updated)).To(BeEmpty())
		})

		It("rejects a changed registryRef", func() {
			updated := old.DeepCopy()
			updated.Spec.RegistryRef.Name = "other"
			expectInvalid(updated.ValidateUpdate(context.Background(), old), "spec.registryRef")
		})

		It("reports both changed references", func() {
			updated := old.DeepCopy()
			updated.Spec.TargetRef.Name = "b"
			updated.Spec.RegistryRef.Name = "other"
			Expect(updated.ValidateUpdate(context.Background(), old)).To(ConsistOf(
				HaveField("Field", "spec.targetRef"), HaveField("Field", "spec.registryRef")))
		})
	})
})
