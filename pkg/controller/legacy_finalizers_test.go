// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("own finalizers", func() {
	var (
		registryBinding = func() client.Object {
			return &solarv1alpha1.RegistryBinding{Name: "own-fin", Namespace: ns.Name, Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: "my-target"},
				RegistryRef: corev1.LocalObjectReference{Name: "my-registry"},
			}}
		}
		componentVersion = func() client.Object {
			return &solarv1alpha1.ComponentVersion{Name: "own-fin", Namespace: ns.Name, Spec: solarv1alpha1.ComponentVersionSpec{
				ComponentName: "example.com/own-fin",
				Tag:           "v1.0.0",
			}}
		}
		release = func() client.Object {
			return &solarv1alpha1.Release{Name: "own-fin", Namespace: ns.Name, Spec: solarv1alpha1.ReleaseSpec{
				ComponentVersionRef: solarv1alpha1.ObjectReference{Name: "my-cv"},
				UniqueName:          "own-fin",
			}}
		}
		releaseBinding = func() client.Object {
			return &solarv1alpha1.ReleaseBinding{Name: "own-fin", Namespace: ns.Name, Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: "my-target"},
				ReleaseRef: corev1.LocalObjectReference{Name: "my-release"},
			}}
		}
		profile = func() client.Object {
			return &solarv1alpha1.Profile{Name: "own-fin", Namespace: ns.Name, Spec: solarv1alpha1.ProfileSpec{
				ReleaseRef: corev1.LocalObjectReference{Name: "my-release"},
			}}
		}
	)

	entries := []TableEntry{
		Entry("RegistryBinding", registryBinding, "solar.opendefense.cloud/registrybinding-finalizer"),
		Entry("ComponentVersion", componentVersion, "solar.opendefense.cloud/componentversion-finalizer"),
		Entry("Release", release, "solar.opendefense.cloud/release-finalizer"),
		Entry("ReleaseBinding", releaseBinding, "solar.opendefense.cloud/releasebinding-finalizer"),
		Entry("Profile", profile, "solar.opendefense.cloud/profile-finalizer"),
	}

	DescribeTable("are not added to new objects",
		func(newObject func() client.Object, finalizer string) {
			obj := newObject()
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				g.Expect(obj.GetFinalizers()).NotTo(ContainElement(finalizer))
			}, consistentlyDuration).Should(Succeed())
		},
		entries,
	)

	// An earlier version can add its finalizer at any time before it stops, also after this
	// version started, so the finalizer is removed when the object is deleted.
	DescribeTable("do not block the deletion of objects an earlier version created",
		func(newObject func() client.Object, finalizer string) {
			obj := newObject()
			obj.SetFinalizers([]string{finalizer})
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			}, eventuallyTimeout).Should(BeTrue())
		},
		entries,
	)
})
