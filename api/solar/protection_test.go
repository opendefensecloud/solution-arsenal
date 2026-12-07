// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package solar_test

import (
	"context"

	"go.opendefense.cloud/kit/apiserver/resource"
	"go.opendefense.cloud/kit/apiserver/rest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"go.opendefense.cloud/solar/api/solar"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("protection finalizer", func() {
	for _, c := range []struct {
		kind      string
		finalizer string
		newObj    func() resource.Object
	}{
		{"ComponentVersion", solar.ComponentVersionProtectionFinalizer, func() resource.Object { return &solar.ComponentVersion{} }},
		{"Release", solar.ReleaseProtectionFinalizer, func() resource.Object { return &solar.Release{} }},
		{"Registry", solar.RegistryProtectionFinalizer, func() resource.Object { return &solar.Registry{} }},
	} {
		Describe(c.kind, func() {
			create := func(obj resource.Object) {
				obj.(rest.PrepareForCreater).PrepareForCreate(context.Background())
			}
			update := func(obj, old resource.Object) {
				obj.(rest.PrepareForUpdater).PrepareForUpdate(context.Background(), old.(runtime.Object))
			}

			It("is added on create, next to the finalizers the client sent", func() {
				obj := c.newObj()
				obj.GetObjectMeta().Finalizers = []string{"example.com/other"}
				create(obj)
				Expect(obj.GetObjectMeta().Finalizers).To(ConsistOf("example.com/other", c.finalizer))
			})

			It("is not added twice", func() {
				obj := c.newObj()
				obj.GetObjectMeta().Finalizers = []string{c.finalizer}
				create(obj)
				Expect(obj.GetObjectMeta().Finalizers).To(ConsistOf(c.finalizer))
			})

			It("is put back by an update that leaves it out", func() {
				old, obj := c.newObj(), c.newObj()
				create(old)
				update(obj, old)
				Expect(obj.GetObjectMeta().Finalizers).To(ConsistOf(c.finalizer))
			})

			It("is added by an update of an object created without it", func() {
				old, obj := c.newObj(), c.newObj()
				update(obj, old)
				Expect(obj.GetObjectMeta().Finalizers).To(ConsistOf(c.finalizer))
			})

			It("can be removed once the object is being deleted", func() {
				old, obj := c.newObj(), c.newObj()
				create(old)
				now := metav1.Now()
				old.GetObjectMeta().DeletionTimestamp = &now
				update(obj, old)
				Expect(obj.GetObjectMeta().Finalizers).To(BeEmpty())
			})
		})
	}

	It("is not added to kinds that are not protected", func() {
		target := &solar.Target{}
		target.PrepareForCreate(context.Background())
		Expect(target.Finalizers).To(BeEmpty())
	})
})
