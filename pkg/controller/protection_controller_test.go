// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A protected object carries its finalizer from creation, and its deletion waits for the
// last referrer. A referrer that switches away no longer holds it (#948).
var _ = Describe("deletion protection", func() {
	var (
		// create creates obj and removes it, finalizers included, when the spec ends.
		create = func(obj client.Object) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				// Delete first: on a live object the apiserver puts the finalizer back.
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
				patch := client.RawPatch(types.JSONPatchType, []byte(`[{"op":"replace","path":"/metadata/finalizers","value":[]}]`))
				Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, obj, patch))).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))
				}, eventuallyTimeout).Should(BeTrue())
			})
		}

		// update re-reads obj, applies mutate and writes it back, retrying on conflicts.
		update = func(obj client.Object, mutate func()) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				mutate()
				g.Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			}, eventuallyTimeout).Should(Succeed())
		}

		gone = func(obj client.Object) func() bool {
			return func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			}
		}

		// held reads obj and checks that its deletion is requested and still waiting.
		held = func(obj client.Object) func(g Gomega) {
			return func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				g.Expect(obj.GetDeletionTimestamp().IsZero()).To(BeFalse())
			}
		}

		componentVersion = func(name string) *solarv1alpha1.ComponentVersion {
			return &solarv1alpha1.ComponentVersion{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.ComponentVersionSpec{
					ComponentName: name,
					Tag:           "v1.0.0",
					Resources: map[string]solarv1alpha1.ResourceAccess{
						"chart": {Repository: "example.com/charts/" + name, Tag: "1.0.0"},
					},
					Entrypoint: solarv1alpha1.Entrypoint{ResourceName: "chart", Type: solarv1alpha1.EntrypointTypeHelm},
				},
			}
		}

		release = func(name, cvName string) *solarv1alpha1.Release {
			return &solarv1alpha1.Release{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.ReleaseSpec{
					ComponentVersionRef: solarv1alpha1.ObjectReference{Name: cvName},
					UniqueName:          name,
				},
			}
		}

		registry = func(name string) *solarv1alpha1.Registry {
			return &solarv1alpha1.Registry{
				Name:      name,
				Namespace: ns.Name,
				Spec:      solarv1alpha1.RegistrySpec{Hostname: "registry.example.com"},
			}
		}
	)

	// protects creates two protected objects and a referrer of the first, and checks that
	// a deletion waits for the referrer to switch away or to go. A nil setRef is for
	// referrers whose reference is immutable: the first object is released once the
	// referrer goes.
	protects := func(newProtected func(name string) client.Object, newReferrer func(name, ref string) client.Object, setRef func(referrer client.Object, ref string)) {
		GinkgoHelper()
		prefix := "pf-" + strings.ToLower(CurrentSpecReport().LeafNodeText)
		a, b := newProtected(prefix+"-a"), newProtected(prefix+"-b")
		create(a)
		create(b)
		ref := newReferrer(prefix+"-ref", a.GetName())
		create(ref)

		By("holding the object the referrer points at")
		Expect(k8sClient.Delete(ctx, a)).To(Succeed())
		Consistently(held(a), consistentlyDuration).Should(Succeed())

		if setRef == nil {
			By("letting it go once the referrer is gone")
			Expect(k8sClient.Delete(ctx, ref)).To(Succeed())
			Eventually(gone(a), eventuallyTimeout).Should(BeTrue())

			return
		}

		By("letting it go once the referrer switches away")
		update(ref, func() { setRef(ref, b.GetName()) })
		Eventually(gone(a), eventuallyTimeout).Should(BeTrue())

		By("holding the object the referrer switched to, until the referrer is gone")
		Expect(k8sClient.Delete(ctx, b)).To(Succeed())
		Consistently(held(b), consistentlyDuration).Should(Succeed())
		Expect(k8sClient.Delete(ctx, ref)).To(Succeed())
		Eventually(gone(b), eventuallyTimeout).Should(BeTrue())
	}

	asCV := func(name string) client.Object { return componentVersion(name) }
	asRelease := func(name string) client.Object { return release(name, "my-cv") }
	asRegistry := func(name string) client.Object { return registry(name) }

	Describe("the finalizer", func() {
		It("is on every protected object from creation", func() {
			for obj, finalizer := range map[client.Object]string{
				componentVersion("pf-new-cv"):  componentVersionRefFinalizer,
				release("pf-new-rel", "my-cv"): releaseRefFinalizer,
				registry("pf-new-reg"):         registryRefFinalizer,
			} {
				create(obj)
				// The create response already has it: the apiserver added it, no controller had to.
				Expect(obj.GetFinalizers()).To(ContainElement(finalizer))
			}
		})

		It("survives an update that leaves it out", func() {
			reg := registry("pf-keep-reg")
			create(reg)
			update(reg, func() { reg.Finalizers = nil })
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(reg), reg)).To(Succeed())
			Expect(reg.Finalizers).To(ContainElement(registryRefFinalizer))
		})

		It("does not hold an object nothing references", func() {
			cv := componentVersion("pf-unreferenced-cv")
			create(cv)
			Expect(k8sClient.Delete(ctx, cv)).To(Succeed())
			Eventually(gone(cv), eventuallyTimeout).Should(BeTrue())
		})
	})

	Describe("a deletion waits for the last referrer", func() {
		It("Release", func() {
			protects(asCV,
				func(name, ref string) client.Object { return release(name, ref) },
				func(o client.Object, ref string) { o.(*solarv1alpha1.Release).Spec.ComponentVersionRef.Name = ref })
		})

		It("Profile", func() {
			protects(asRelease,
				func(name, ref string) client.Object {
					// No Target matches, so the Profile owns no ReleaseBindings.
					return &solarv1alpha1.Profile{
						Name:      name,
						Namespace: ns.Name,
						Spec: solarv1alpha1.ProfileSpec{
							TargetSelector: metav1.LabelSelector{MatchLabels: map[string]string{"pf": "no-such-target"}},
							ReleaseRef:     corev1.LocalObjectReference{Name: ref},
						},
					}
				},
				func(o client.Object, ref string) { o.(*solarv1alpha1.Profile).Spec.ReleaseRef.Name = ref })
		})

		It("ReleaseBinding", func() {
			protects(asRelease,
				func(name, ref string) client.Object {
					return &solarv1alpha1.ReleaseBinding{
						Name:      name,
						Namespace: ns.Name,
						Spec: solarv1alpha1.ReleaseBindingSpec{
							TargetRef:  solarv1alpha1.ObjectReference{Name: "my-target"},
							ReleaseRef: corev1.LocalObjectReference{Name: ref},
						},
					}
				},
				nil)
		})

		It("Target", func() {
			protects(asRegistry,
				func(name, ref string) client.Object {
					return &solarv1alpha1.Target{
						Name:      name,
						Namespace: ns.Name,
						Spec:      solarv1alpha1.TargetSpec{RenderRegistryRef: solarv1alpha1.ObjectReference{Name: ref}},
					}
				},
				func(o client.Object, ref string) { o.(*solarv1alpha1.Target).Spec.RenderRegistryRef.Name = ref })
		})

		It("RegistryBinding", func() {
			protects(asRegistry,
				func(name, ref string) client.Object {
					return &solarv1alpha1.RegistryBinding{
						Name:      name,
						Namespace: ns.Name,
						Spec: solarv1alpha1.RegistryBindingSpec{
							TargetRef:   solarv1alpha1.ObjectReference{Name: "my-target"},
							RegistryRef: corev1.LocalObjectReference{Name: ref},
						},
					}
				},
				nil)
		})

		It("waits for every referrer when there are two", func() {
			cv := componentVersion("pf-two-cv")
			create(cv)
			first, second := release("pf-two-first", cv.Name), release("pf-two-second", cv.Name)
			create(first)
			create(second)

			Expect(k8sClient.Delete(ctx, cv)).To(Succeed())
			Expect(k8sClient.Delete(ctx, first)).To(Succeed())
			Eventually(gone(first), eventuallyTimeout).Should(BeTrue())
			Consistently(held(cv), consistentlyDuration).Should(Succeed())

			Expect(k8sClient.Delete(ctx, second)).To(Succeed())
			Eventually(gone(cv), eventuallyTimeout).Should(BeTrue())
		})

		It("counts a referrer that is itself being deleted until it is gone", func() {
			cv := componentVersion("pf-terminating-cv")
			create(cv)
			rel := release("pf-terminating-rel", cv.Name)
			rel.Finalizers = []string{"example.com/hold"}
			create(rel)

			Expect(k8sClient.Delete(ctx, rel)).To(Succeed())
			Expect(k8sClient.Delete(ctx, cv)).To(Succeed())
			Consistently(held(cv), consistentlyDuration).Should(Succeed())

			update(rel, func() {
				rel.Finalizers = slices.DeleteFunc(rel.Finalizers, func(s string) bool { return s == "example.com/hold" })
			})
			Eventually(gone(cv), eventuallyTimeout).Should(BeTrue())
		})
	})

	Describe("a reference from another namespace", func() {
		var other *corev1.Namespace

		BeforeEach(func() {
			other = &corev1.Namespace{GenerateName: "pf-other-"}
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
		})

		foreignRelease := func(name, cvName string) *solarv1alpha1.Release {
			rel := release(name, cvName)
			rel.Namespace = other.Name
			rel.Spec.ComponentVersionRef.Namespace = ns.Name

			return rel
		}

		It("does not hold the object without a ReferenceGrant", func() {
			cv := componentVersion("pf-ungranted-cv")
			create(cv)
			create(foreignRelease("pf-ungranted-rel", cv.Name))

			Expect(k8sClient.Delete(ctx, cv)).To(Succeed())
			Eventually(gone(cv), eventuallyTimeout).Should(BeTrue())
		})

		It("holds the object with a ReferenceGrant", func() {
			cv := componentVersion("pf-granted-cv")
			create(cv)
			create(&solarv1alpha1.ReferenceGrant{
				Name:      "pf-grant",
				Namespace: ns.Name,
				Spec: solarv1alpha1.ReferenceGrantSpec{
					From: []solarv1alpha1.ReferenceGrantFromSubject{{Group: solarGroup, Kind: "Release", Namespace: other.Name}},
					To:   []solarv1alpha1.ReferenceGrantToTarget{{Group: solarGroup, Kind: "ComponentVersion"}},
				},
			})
			rel := foreignRelease("pf-granted-rel", cv.Name)
			create(rel)

			Expect(k8sClient.Delete(ctx, cv)).To(Succeed())
			Consistently(held(cv), consistentlyDuration).Should(Succeed())

			Expect(k8sClient.Delete(ctx, rel)).To(Succeed())
			Eventually(gone(cv), eventuallyTimeout).Should(BeTrue())
		})
	})
})
