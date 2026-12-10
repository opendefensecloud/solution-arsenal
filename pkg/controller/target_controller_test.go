// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
	"go.opendefense.cloud/solar/pkg/naming"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("TargetController", Ordered, func() {
	var (
		newTarget = func(name string) *solarv1alpha1.Target {
			return &solarv1alpha1.Target{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.TargetSpec{
					RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "test-registry"},
					Userdata:          runtime.RawExtension{Raw: []byte(`{"key":"value"}`)},
				},
			}
		}

		newRegistry = func(name string) *solarv1alpha1.Registry {
			return &solarv1alpha1.Registry{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{
					Hostname: "registry.example.com",
					SolarSecretRef: &corev1.LocalObjectReference{
						Name: "registry-credentials",
					},
				},
			}
		}

		newReleaseBinding = func(name, targetName, releaseName string) *solarv1alpha1.ReleaseBinding {
			return &solarv1alpha1.ReleaseBinding{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.ReleaseBindingSpec{
					TargetRef:  solarv1alpha1.ObjectReference{Name: targetName},
					ReleaseRef: corev1.LocalObjectReference{Name: releaseName},
				},
			}
		}

		newRelease = func(name string) *solarv1alpha1.Release {
			return &solarv1alpha1.Release{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.ReleaseSpec{
					ComponentVersionRef: solarv1alpha1.ObjectReference{Name: "my-cv"},
					UniqueName:          "my-unique-component",
					Values:              runtime.RawExtension{Raw: []byte(`{"key":"value"}`)},
					TargetNamespace:     new("my-namespace"),
				},
			}
		}

		newComponentVersion = func(name string) *solarv1alpha1.ComponentVersion {
			return &solarv1alpha1.ComponentVersion{
				Name:      name,
				Namespace: ns.Name,
				Spec: solarv1alpha1.ComponentVersionSpec{
					ComponentName: "my-component",
					Tag:           "v1.0.0",
					Resources: map[string]solarv1alpha1.ResourceAccess{
						"chart": {Repository: "example.com/resources/chart", Tag: "1.0.0"},
					},
					Entrypoint: solarv1alpha1.Entrypoint{
						ResourceName: "chart",
						Type:         solarv1alpha1.EntrypointTypeHelm,
					},
				},
			}
		}
	)

	Context("when reconciling Target", Label("target"), func() {
		It("should add a finalizer to a new Target", func() {
			registry := newRegistry("test-registry")
			Expect(k8sClient.Create(ctx, registry)).To(Succeed())

			target := newTarget("test-finalizer")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}

				return slices.Contains(t.Finalizers, targetFinalizer)
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should set RegistryResolved=False when Registry does not exist", func() {
			target := newTarget("test-no-registry")
			target.Spec.RenderRegistryRef.Name = "nonexistent-registry"
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeRegistryResolved)

				return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == ReasonNotFound
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should set RegistryResolved=False when Registry has no SolarSecretRef", func() {
			registry := newRegistry("test-registry-nosecret")
			registry.Spec.SolarSecretRef = nil
			Expect(k8sClient.Create(ctx, registry)).To(Succeed())

			target := newTarget("test-no-secret")
			target.Spec.RenderRegistryRef.Name = "test-registry-nosecret"
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeRegistryResolved)

				return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == ReasonMissingSolarSecretRef
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should set ReleasesRendered=NoReleaseBindings when no ReleaseBindings exist", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry) // may already exist

			target := newTarget("test-no-bindings")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)

				return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == ReasonNoReleaseBindings
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should create a release RenderTask when ReleaseBinding exists", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-release-rt")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			binding := newReleaseBinding("binding-1", "test-release-rt", "my-release")
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())

			// Verify a release RenderTask was created
			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-release-rt", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			Expect(rt.Spec.RendererConfig.Type).To(Equal(solarv1alpha1.RendererConfigTypeRelease))
			Expect(rt.Spec.RendererConfig.ReleaseConfig.TargetNamespace).To(Equal("my-namespace"))
			Expect(rt.Spec.BaseURL).To(Equal("registry.example.com"))
			Expect(rt.Spec.PushSecretRef).NotTo(BeNil())
			Expect(rt.Spec.PushSecretRef.Name).To(Equal("registry-credentials"))
			Expect(rt.Spec.OwnerKind).To(Equal("Target"))
			Expect(rt.Spec.OwnerName).To(Equal("test-release-rt"))
		})

		It("should create a release RenderTask when ReleaseBinding sets an explicit same-namespace targetRef.namespace", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-explicit-ns")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// targetRef.namespace points at the target's own namespace instead of "".
			binding := newReleaseBinding("binding-explicit-ns", "test-explicit-ns", "my-release")
			binding.Spec.TargetRef.Namespace = ns.Name
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())

			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-explicit-ns", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed(), "expected RenderTask from a ReleaseBinding with explicit same-namespace targetRef")
		})
	})

	Context("RegistryBinding pull secret resolution", Label("target"), func() {
		It("should not apply a RegistryBinding that targets a same-named Target in another namespace", func() {
			otherNs := &corev1.Namespace{GenerateName: "other-"}
			Expect(k8sClient.Create(ctx, otherNs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, otherNs) })

			sourceRegistry := &solarv1alpha1.Registry{
				Name: "leak-source-registry", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "leaked-creds"},
			}
			Expect(k8sClient.Create(ctx, sourceRegistry)).To(Succeed())
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			Expect(k8sClient.Create(ctx, newComponentVersion("my-cv"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newRelease("my-release"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-leak"))).To(Succeed())

			// Points at other/test-leak, must not affect ns/test-leak.
			rb := &solarv1alpha1.RegistryBinding{
				Name: "rb-leak", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-leak", Namespace: otherNs.Name},
					RegistryRef: corev1.LocalObjectReference{Name: "leak-source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-leak", "test-leak", "my-release"))).To(Succeed())

			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-leak", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())
			Consistently(func(g Gomega) string {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)).To(Succeed())
				return rt.Spec.RendererConfig.ReleaseConfig.Input.Resources["chart"].PullSecretName
			}, "3s", "500ms").Should(BeEmpty())
		})

		It("should apply a RegistryBinding whose targetRef.namespace is its own namespace", func() {
			sourceRegistry := &solarv1alpha1.Registry{
				Name: "own-ns-source-registry", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "own-ns-creds"},
			}
			Expect(k8sClient.Create(ctx, sourceRegistry)).To(Succeed())
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			Expect(k8sClient.Create(ctx, newComponentVersion("my-cv"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newRelease("my-release"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-own-ns"))).To(Succeed())

			rb := &solarv1alpha1.RegistryBinding{
				Name: "rb-own-ns", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-own-ns", Namespace: ns.Name},
					RegistryRef: corev1.LocalObjectReference{Name: "own-ns-source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-own-ns", "test-own-ns", "my-release"))).To(Succeed())

			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-own-ns", 1)
			Eventually(func(g Gomega) string {
				rt := &solarv1alpha1.RenderTask{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)).To(Succeed())

				return rt.Spec.RendererConfig.ReleaseConfig.Input.Resources["chart"].PullSecretName
			}, eventuallyTimeout).Should(Equal("own-ns-creds"))
		})

		It("should populate PullSecretName in the release RenderTask when a RegistryBinding exists", func() {
			// Create a source registry with a targetPullSecretName
			sourceRegistry := &solarv1alpha1.Registry{
				Name:      "source-registry",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{
					Hostname:             "example.com",
					TargetPullSecretName: "target-pull-creds",
				},
			}
			Expect(k8sClient.Create(ctx, sourceRegistry)).To(Succeed())

			// Create the render registry (for pushing)
			renderRegistry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, renderRegistry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-pullsecret")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// Create a RegistryBinding linking the target to the source registry
			rb := &solarv1alpha1.RegistryBinding{
				Name:      "rb-source",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-pullsecret"},
					RegistryRef: corev1.LocalObjectReference{Name: "source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())

			releaseBinding := newReleaseBinding("binding-pullsecret", "test-pullsecret", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			// Verify the release RenderTask has the pull secret populated
			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-pullsecret", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			Expect(rt.Spec.RendererConfig.Type).To(Equal(solarv1alpha1.RendererConfigTypeRelease))
			releaseResources := rt.Spec.RendererConfig.ReleaseConfig.Input.Resources
			Expect(releaseResources).To(HaveKey("chart"))
			Expect(releaseResources["chart"].PullSecretName).To(Equal("target-pull-creds"))
		})

		It("should leave PullSecretName empty when no RegistryBinding matches (relaxed mode)", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-no-rb")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// No RegistryBinding created — relaxed mode should still succeed
			releaseBinding := newReleaseBinding("binding-no-rb", "test-no-rb", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-no-rb", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			releaseResources := rt.Spec.RendererConfig.ReleaseConfig.Input.Resources
			Expect(releaseResources).To(HaveKey("chart"))
			Expect(releaseResources["chart"].PullSecretName).To(BeEmpty())
		})

		It("should recreate release RenderTask when RegistryBinding is added after initial creation (spec drift)", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-drift")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// Create ReleaseBinding without a RegistryBinding — RT will
			// have empty pull secrets in relaxed mode.
			releaseBinding := newReleaseBinding("binding-drift", "test-drift", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-drift", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			// Verify initial RT has empty pull secret
			Expect(rt.Spec.RendererConfig.ReleaseConfig.Input.Resources["chart"].PullSecretName).To(BeEmpty())
			initialUID := rt.UID

			// Now create a source registry and RegistryBinding
			sourceRegistry := &solarv1alpha1.Registry{
				Name:      "drift-source-registry",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{
					Hostname:             "example.com",
					TargetPullSecretName: "drift-pull-creds",
				},
			}
			Expect(k8sClient.Create(ctx, sourceRegistry)).To(Succeed())

			rb := &solarv1alpha1.RegistryBinding{
				Name:      "rb-drift",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-drift"},
					RegistryRef: corev1.LocalObjectReference{Name: "drift-source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())

			// The controller should detect spec drift and recreate the RT
			// with the correct pull secret.
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(rt.UID).NotTo(Equal(initialUID), "RT should have been recreated (new UID)")
				resources := rt.Spec.RendererConfig.ReleaseConfig.Input.Resources
				g.Expect(resources).To(HaveKey("chart"))
				g.Expect(resources["chart"].PullSecretName).To(Equal("drift-pull-creds"))
			}, eventuallyTimeout).Should(Succeed())
		})

		It("should not create a RenderTask when RegistryBindings conflict on the same hostname", func() {
			// Two registries with the SAME hostname but DIFFERENT pull secrets.
			reg1 := &solarv1alpha1.Registry{
				Name: "conflict-reg-1", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{
					Hostname:             "conflict.example.com",
					TargetPullSecretName: "secret-a",
				},
			}
			reg2 := &solarv1alpha1.Registry{
				Name: "conflict-reg-2", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{
					Hostname:             "conflict.example.com",
					TargetPullSecretName: "secret-b",
				},
			}
			Expect(k8sClient.Create(ctx, reg1)).To(Succeed())
			Expect(k8sClient.Create(ctx, reg2)).To(Succeed())

			renderRegistry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, renderRegistry)

			target := newTarget("test-conflict")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			rb1 := &solarv1alpha1.RegistryBinding{
				Name: "conflict-rb-1", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-conflict"},
					RegistryRef: corev1.LocalObjectReference{Name: "conflict-reg-1"},
				},
			}
			rb2 := &solarv1alpha1.RegistryBinding{
				Name: "conflict-rb-2", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-conflict"},
					RegistryRef: corev1.LocalObjectReference{Name: "conflict-reg-2"},
				},
			}
			Expect(k8sClient.Create(ctx, rb1)).To(Succeed())
			Expect(k8sClient.Create(ctx, rb2)).To(Succeed())

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			releaseBinding := newReleaseBinding("binding-conflict", "test-conflict", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			// The conflicting RegistryBindings should prevent RenderTask creation.
			// Verify no release RenderTask appears for this target.
			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-conflict", 1)
			Consistently(func() bool {
				rt := &solarv1alpha1.RenderTask{}
				err := k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)

				return apierrors.IsNotFound(err)
			}, "3s", "500ms").Should(BeTrue(), "RenderTask should not be created when RegistryBindings conflict")
		})

		It("should recreate release RenderTask without PullSecretName when RegistryBinding is deleted", func() {
			// Create source registry with a pull secret
			sourceRegistry := &solarv1alpha1.Registry{
				Name:      "del-source-registry",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{
					Hostname:             "example.com",
					TargetPullSecretName: "del-pull-creds",
				},
			}
			Expect(k8sClient.Create(ctx, sourceRegistry)).To(Succeed())

			renderRegistry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, renderRegistry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-del-rb")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			rb := &solarv1alpha1.RegistryBinding{
				Name:      "rb-del",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-del-rb"},
					RegistryRef: corev1.LocalObjectReference{Name: "del-source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())

			releaseBinding := newReleaseBinding("binding-del-rb", "test-del-rb", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			// Wait for the RT with pull secret populated
			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-del-rb", 1)
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)).To(Succeed())
				resources := rt.Spec.RendererConfig.ReleaseConfig.Input.Resources
				g.Expect(resources).To(HaveKey("chart"))
				g.Expect(resources["chart"].PullSecretName).To(Equal("del-pull-creds"))
			}, eventuallyTimeout).Should(Succeed())

			initialUID := rt.UID

			// Delete the RegistryBinding
			Expect(k8sClient.Delete(ctx, rb)).To(Succeed())

			// The controller should detect spec drift and recreate the RT
			// without the pull secret.
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(rt.UID).NotTo(Equal(initialUID), "RT should have been recreated (new UID)")
				resources := rt.Spec.RendererConfig.ReleaseConfig.Input.Resources
				g.Expect(resources).To(HaveKey("chart"))
				g.Expect(resources["chart"].PullSecretName).To(BeEmpty())
			}, eventuallyTimeout).Should(Succeed())
		})

		It("should not create a RenderTask when RegistryBinding references a non-existent Registry", func() {
			renderRegistry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, renderRegistry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-bad-ref")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// RegistryBinding pointing to a Registry that doesn't exist
			rb := &solarv1alpha1.RegistryBinding{
				Name:      "rb-bad-ref",
				Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-bad-ref"},
					RegistryRef: corev1.LocalObjectReference{Name: "nonexistent-source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())

			releaseBinding := newReleaseBinding("binding-bad-ref", "test-bad-ref", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			// Verify no release RenderTask appears
			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-bad-ref", 1)
			Consistently(func() bool {
				rt := &solarv1alpha1.RenderTask{}
				err := k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)

				return apierrors.IsNotFound(err)
			}, "3s", "500ms").Should(BeTrue(), "RenderTask should not be created when RegistryBinding references non-existent Registry")

			// Verify the Target has the RegistryNotFound condition
			Eventually(func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(ReasonRegistryNotFound))
				g.Expect(cond.Message).To(ContainSubstring("nonexistent-source-registry"))
			}, eventuallyTimeout).Should(Succeed())
		})

		It("should set MissingRegistryBinding condition in strict mode when no binding matches", func() {
			renderRegistry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, renderRegistry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("my-release")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-strict")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// Enable strict mode
			targetReconciler.RegistryBindingStrict = true
			defer func() { targetReconciler.RegistryBindingStrict = false }()

			// No RegistryBinding — in strict mode this should error
			releaseBinding := newReleaseBinding("binding-strict", "test-strict", "my-release")
			Expect(k8sClient.Create(ctx, releaseBinding)).To(Succeed())

			// Verify no release RenderTask appears
			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-strict", 1)
			Consistently(func() bool {
				rt := &solarv1alpha1.RenderTask{}
				err := k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)

				return apierrors.IsNotFound(err)
			}, "3s", "500ms").Should(BeTrue(), "RenderTask should not be created in strict mode without RegistryBinding")

			// Verify the Target has the MissingRegistryBinding condition
			Eventually(func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(ReasonMissingRegistryBinding))
				g.Expect(cond.Message).To(ContainSubstring("example.com"))
			}, eventuallyTimeout).Should(Succeed())
		})

		It("should re-render when the bound Registry's targetPullSecretName changes", func() {
			sourceRegistry := &solarv1alpha1.Registry{
				Name: "rotate-source-registry", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "old-creds"},
			}
			Expect(k8sClient.Create(ctx, sourceRegistry)).To(Succeed())
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			Expect(k8sClient.Create(ctx, newComponentVersion("my-cv"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newRelease("my-release"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-rotate"))).To(Succeed())

			rb := &solarv1alpha1.RegistryBinding{
				Name: "rb-rotate", Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "test-rotate"},
					RegistryRef: corev1.LocalObjectReference{Name: "rotate-source-registry"},
				},
			}
			Expect(k8sClient.Create(ctx, rb)).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-rotate", "test-rotate", "my-release"))).To(Succeed())

			rtName := releaseRenderTaskName(ns.Name, "my-release", "test-rotate", 1)
			pullSecret := func(g Gomega) string {
				rt := &solarv1alpha1.RenderTask{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)).To(Succeed())

				return rt.Spec.RendererConfig.ReleaseConfig.Input.Resources["chart"].PullSecretName
			}
			Eventually(pullSecret, eventuallyTimeout).Should(Equal("old-creds"))

			Eventually(func() error {
				reg := &solarv1alpha1.Registry{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(sourceRegistry), reg); err != nil {
					return err
				}
				reg.Spec.TargetPullSecretName = "new-creds"

				return k8sClient.Update(ctx, reg)
			}, eventuallyTimeout).Should(Succeed())

			Eventually(pullSecret, eventuallyTimeout).Should(Equal("new-creds"))
		})
	})

	Context("when bootstrap version changes", Label("target"), func() {
		markRenderTaskSucceeded := func(name, chartURL string) {
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			apimeta.SetStatusCondition(&rt.Status.Conditions, metav1.Condition{
				Type:   ConditionTypeJobSucceeded,
				Status: metav1.ConditionTrue,
				Reason: ReasonJobSucceeded,
			})
			rt.Status.ChartURL = chartURL
			ExpectWithOffset(1, k8sClient.Status().Update(ctx, rt)).To(Succeed())
		}

		It("should clean up stale bootstrap RenderTasks after a new one succeeds", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			_ = k8sClient.Create(ctx, cv)

			rel1 := newRelease("rel-cleanup-1")
			rel1.Spec.UniqueName = "cleanup-component-1"
			Expect(k8sClient.Create(ctx, rel1)).To(Succeed())

			rel2 := newRelease("rel-cleanup-2")
			rel2.Spec.ComponentVersionRef.Name = "my-cv"
			rel2.Spec.UniqueName = "cleanup-component-2"
			Expect(k8sClient.Create(ctx, rel2)).To(Succeed())

			target := newTarget("test-cleanup")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			binding1 := newReleaseBinding("binding-cleanup-1", "test-cleanup", "rel-cleanup-1")
			Expect(k8sClient.Create(ctx, binding1)).To(Succeed())

			// Wait for release RenderTask, then mark it succeeded
			relRTName := releaseRenderTaskName(ns.Name, "rel-cleanup-1", "test-cleanup", 1)
			markRenderTaskSucceeded(relRTName, "oci://registry.example.com/"+ns.Name+"/release-rel-cleanup-1:v0.0.0")

			// Wait for the first bootstrap RenderTask
			firstVersion := bootstrapVersionAbove(ns.Name, "test-cleanup", 0)
			bootstrapV0 := targetRenderTaskName("test-cleanup", firstVersion)
			markRenderTaskSucceeded(bootstrapV0, fmt.Sprintf("oci://registry.example.com/%s/bootstrap-test-cleanup:v0.0.%d", ns.Name, firstVersion))

			// Verify BootstrapReady=True
			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}

				return apimeta.IsStatusConditionTrue(t.Status.Conditions, ConditionTypeBootstrapReady)
			}, eventuallyTimeout).Should(BeTrue())

			// Add a second release binding — triggers new bootstrap version
			binding2 := newReleaseBinding("binding-cleanup-2", "test-cleanup", "rel-cleanup-2")
			Expect(k8sClient.Create(ctx, binding2)).To(Succeed())

			// Wait for second release RenderTask, then mark it succeeded
			relRT2Name := releaseRenderTaskName(ns.Name, "rel-cleanup-2", "test-cleanup", 1)
			markRenderTaskSucceeded(relRT2Name, "oci://registry.example.com/"+ns.Name+"/release-rel-cleanup-2:v0.0.0")

			// Wait for the new bootstrap RenderTask, at a higher version
			secondVersion := bootstrapVersionAbove(ns.Name, "test-cleanup", firstVersion)
			bootstrapV1 := targetRenderTaskName("test-cleanup", secondVersion)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: bootstrapV1, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed())

			// Mark the new bootstrap RenderTask as succeeded
			markRenderTaskSucceeded(bootstrapV1, fmt.Sprintf("oci://registry.example.com/%s/bootstrap-test-cleanup:v0.0.%d", ns.Name, secondVersion))

			// Verify the old bootstrap RenderTask (v0) is cleaned up
			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: bootstrapV0, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})

				return apierrors.IsNotFound(err)
			}, eventuallyTimeout).Should(BeTrue(), "stale bootstrap RenderTask %s should be deleted", bootstrapV0)

			// Verify the new bootstrap RenderTask (v1) still exists
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: bootstrapV1, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})).To(Succeed())

			// Verify release RenderTasks are NOT cleaned up
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: relRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: relRT2Name, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})).To(Succeed())
		})

		It("should give a recreated Target a bootstrap version above the one it had", func() {
			// The suite's registry-credentials Secret lets the tags of the deleted Target be removed.
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))

			rel := newRelease("rel-recreate")
			rel.Spec.UniqueName = "recreate-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			relRTName := releaseRenderTaskName(ns.Name, "rel-recreate", "test-recreate", 1)
			relChartURL := "oci://registry.example.com/" + ns.Name + "/release-rel-recreate:v0.0.0"

			// bind creates the Target with its binding and returns the version of
			// the bootstrap that follows, which must be above prev.
			bind := func(prev int64) int64 {
				GinkgoHelper()
				Expect(k8sClient.Create(ctx, newTarget("test-recreate"))).To(Succeed())
				Expect(k8sClient.Create(ctx, newReleaseBinding("binding-recreate", "test-recreate", "rel-recreate"))).To(Succeed())
				markRenderTaskSucceeded(relRTName, relChartURL)

				return bootstrapVersionAbove(ns.Name, "test-recreate", prev)
			}

			first := bind(0)
			// The status is written before the RenderTask is created.
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName("test-recreate", first), Namespace: ns.Name},
					&solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed())

			// The Target takes its binding and its RenderTasks with it. Its status,
			// and with it the version, is gone.
			Expect(k8sClient.Delete(ctx, newTarget("test-recreate"))).To(Succeed())
			Eventually(func(g Gomega) {
				for _, obj := range []client.Object{
					&solarv1alpha1.Target{Name: "test-recreate", Namespace: ns.Name},
					&solarv1alpha1.ReleaseBinding{Name: "binding-recreate", Namespace: ns.Name},
					&solarv1alpha1.RenderTask{Name: relRTName, Namespace: ns.Name},
				} {
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T should be gone: %v", obj, err)
				}

				// A chart the old Target used is cleaned up once nothing binds it,
				// and a Target that needs the same chart waits for that.
				artifacts := &solarv1alpha1.RenderArtifactList{}
				g.Expect(k8sClient.List(ctx, artifacts, client.InNamespace(ns.Name))).To(Succeed())
				g.Expect(artifacts.Items).To(BeEmpty())
			}, eventuallyTimeout).Should(Succeed())

			// The registry still holds the chart of the first Target, and one
			// more that no status ever knew of in this etcd.
			fakeBootstrapRegistry.setTags(ns.Name+"/bootstrap-test-recreate",
				bootstrapTag(first), bootstrapTag(first+5))

			second := bind(first)
			Expect(second).To(Equal(first + 6))

			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName("test-recreate", second), Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())
			Expect(rt.Spec.Tag).To(Equal(fmt.Sprintf("v0.0.%d", second)))
		})

		It("should render under a new bootstrap version when the current RenderTask is gone", func() {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))

			rel := newRelease("rel-lost-task")
			rel.Spec.UniqueName = "lost-task-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-lost-task"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-lost-task", "test-lost-task", "rel-lost-task"))).To(Succeed())
			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, "rel-lost-task", "test-lost-task", 1),
				"oci://registry.example.com/"+ns.Name+"/release-rel-lost-task:v0.0.0")

			first := bootstrapVersionAbove(ns.Name, "test-lost-task", 0)
			Eventually(func() []string { return bootstrapTaskNames(ns.Name, "test-lost-task") }, eventuallyTimeout).
				Should(ConsistOf(targetRenderTaskName("test-lost-task", first)))

			// One version leads to one RenderTask: no second one follows.
			Consistently(func() []string { return bootstrapTaskNames(ns.Name, "test-lost-task") }, "3s").
				Should(HaveLen(1))

			// The tag of the first version may still be in the registry, so the
			// render that replaces the lost task must not use it again.
			Expect(k8sClient.Delete(ctx, &solarv1alpha1.RenderTask{
				Name: targetRenderTaskName("test-lost-task", first), Namespace: ns.Name,
			})).To(Succeed())

			second := bootstrapVersionAbove(ns.Name, "test-lost-task", first)
			Eventually(func() []string { return bootstrapTaskNames(ns.Name, "test-lost-task") }, eventuallyTimeout).
				Should(ConsistOf(targetRenderTaskName("test-lost-task", second)))
		})

		It("should wait with the bootstrap while the tags of its repository cannot be read", func() {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))
			fakeBootstrapRegistry.failListWith(fmt.Errorf("registry down"))

			rel := newRelease("rel-no-tags")
			rel.Spec.UniqueName = "no-tags-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-no-tags"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-no-tags", "test-no-tags", "rel-no-tags"))).To(Succeed())
			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, "rel-no-tags", "test-no-tags", 1),
				"oci://registry.example.com/"+ns.Name+"/release-rel-no-tags:v0.0.0")

			// No version is guessed: the condition says why, nothing is rendered.
			Eventually(func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "test-no-tags", Namespace: ns.Name}, t)).To(Succeed())
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeBootstrapReady)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal(ReasonRegistryUnavailable))
				g.Expect(t.Status.BootstrapVersion).To(BeZero())
			}, eventuallyTimeout).Should(Succeed())
			Expect(bootstrapTaskNames(ns.Name, "test-no-tags")).To(BeEmpty())

			fakeBootstrapRegistry.setTags(ns.Name+"/bootstrap-test-no-tags", bootstrapTag(4))
			fakeBootstrapRegistry.failListWith(nil)

			Expect(bootstrapVersionAbove(ns.Name, "test-no-tags", 0)).To(Equal(int64(5)))
		})

		It("should render the bootstrap again when its chart is gone from the registry", func() {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))

			rel := newRelease("rel-gone-chart")
			rel.Spec.UniqueName = "gone-chart-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-gone-chart"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-gone-chart", "test-gone-chart", "rel-gone-chart"))).To(Succeed())
			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, "rel-gone-chart", "test-gone-chart", 1),
				"oci://registry.example.com/"+ns.Name+"/release-rel-gone-chart:v0.0.0")

			first := bootstrapVersionAbove(ns.Name, "test-gone-chart", 0)
			repo := ns.Name + "/bootstrap-test-gone-chart"

			// As after a restore of an old backup: the status names a rendered
			// version, the registry has moved on and no longer holds its chart.
			fakeBootstrapRegistry.setTags(repo, bootstrapTag(first+3))
			fakeBootstrapRegistry.setMissing(repo+":"+bootstrapTag(first), true)
			markRenderTaskSucceeded(targetRenderTaskName("test-gone-chart", first),
				"oci://registry.example.com/"+repo+":"+bootstrapTag(first))

			Expect(bootstrapVersionAbove(ns.Name, "test-gone-chart", first)).To(Equal(first + 4))
		})

		It("should leave the bootstrap as it is while its chart cannot be looked up", func() {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))

			rel := newRelease("rel-no-lookup")
			rel.Spec.UniqueName = "no-lookup-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-no-lookup"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-no-lookup", "test-no-lookup", "rel-no-lookup"))).To(Succeed())
			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, "rel-no-lookup", "test-no-lookup", 1),
				"oci://registry.example.com/"+ns.Name+"/release-rel-no-lookup:v0.0.0")

			first := bootstrapVersionAbove(ns.Name, "test-no-lookup", 0)
			repo := ns.Name + "/bootstrap-test-no-lookup"

			// The chart is gone, but the registry does not say so: no answer
			// is not "not there".
			fakeBootstrapRegistry.failLookupWith(fmt.Errorf("registry down"))
			fakeBootstrapRegistry.setMissing(repo+":"+bootstrapTag(first), true)
			markRenderTaskSucceeded(targetRenderTaskName("test-no-lookup", first),
				"oci://registry.example.com/"+repo+":"+bootstrapTag(first))

			ready := func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: "test-no-lookup", Namespace: ns.Name}, t); err != nil {
					return false
				}

				return apimeta.IsStatusConditionTrue(t.Status.Conditions, ConditionTypeBootstrapReady) &&
					t.Status.BootstrapVersion == first
			}
			Eventually(ready, eventuallyTimeout).Should(BeTrue())
			Consistently(ready, "3s").Should(BeTrue())
			Expect(bootstrapTaskNames(ns.Name, "test-no-lookup")).To(ConsistOf(targetRenderTaskName("test-no-lookup", first)))

			fakeBootstrapRegistry.failLookupWith(nil)

			// Nothing tells the controller that the registry answers again;
			// a change to the Target stands in for its periodic requeue.
			Eventually(func() error {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: "test-no-lookup", Namespace: ns.Name}, t); err != nil {
					return err
				}
				t.Annotations = map[string]string{"test/poke": "1"}

				return k8sClient.Update(ctx, t)
			}, eventuallyTimeout).Should(Succeed())

			Expect(bootstrapVersionAbove(ns.Name, "test-no-lookup", first)).To(Equal(first + 1))
		})

		It("should not report a bootstrap ready whose chart was found missing, while the registry cannot be read", func() {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))

			rel := newRelease("rel-known-gone")
			rel.Spec.UniqueName = "known-gone-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())
			Expect(k8sClient.Create(ctx, newTarget("test-known-gone"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-known-gone", "test-known-gone", "rel-known-gone"))).To(Succeed())
			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, "rel-known-gone", "test-known-gone", 1),
				"oci://registry.example.com/"+ns.Name+"/release-rel-known-gone:v0.0.0")

			first := bootstrapVersionAbove(ns.Name, "test-known-gone", 0)
			repo := ns.Name + "/bootstrap-test-known-gone"

			// The chart is found missing, but the tags cannot be listed.
			fakeBootstrapRegistry.failListWith(fmt.Errorf("registry down"))
			fakeBootstrapRegistry.setMissing(repo+":"+bootstrapTag(first), true)
			markRenderTaskSucceeded(targetRenderTaskName("test-known-gone", first),
				"oci://registry.example.com/"+repo+":"+bootstrapTag(first))

			unavailable := func() string {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: "test-known-gone", Namespace: ns.Name}, t); err != nil {
					return ""
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeBootstrapReady)
				if cond == nil {
					return ""
				}

				return cond.Reason
			}
			Eventually(unavailable, eventuallyTimeout).Should(Equal(ReasonRegistryUnavailable))

			// Now the lookup fails as well. The chart is still known to be missing.
			fakeBootstrapRegistry.failLookupWith(fmt.Errorf("registry down"))
			Consistently(unavailable, "3s").Should(Equal(ReasonRegistryUnavailable))

			// The tags are enough to replace it.
			fakeBootstrapRegistry.failListWith(nil)

			Expect(bootstrapVersionAbove(ns.Name, "test-known-gone", first)).To(Equal(first + 1))
		})

		It("should re-render bootstrap without the removed release after a ReleaseBinding is deleted", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			_ = k8sClient.Create(ctx, cv)

			rel1 := newRelease("rel-rebind-del-1")
			rel1.Spec.UniqueName = "rebind-component-1"
			Expect(k8sClient.Create(ctx, rel1)).To(Succeed())

			rel2 := newRelease("rel-rebind-del-2")
			rel2.Spec.UniqueName = "rebind-component-2"
			Expect(k8sClient.Create(ctx, rel2)).To(Succeed())

			target := newTarget("test-rebind-del")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			binding1 := newReleaseBinding("rb-rebind-del-1", "test-rebind-del", "rel-rebind-del-1")
			Expect(k8sClient.Create(ctx, binding1)).To(Succeed())

			binding2 := newReleaseBinding("rb-rebind-del-2", "test-rebind-del", "rel-rebind-del-2")
			Expect(k8sClient.Create(ctx, binding2)).To(Succeed())

			// Succeed both release RenderTasks.
			relRT1Name := releaseRenderTaskName(ns.Name, "rel-rebind-del-1", "test-rebind-del", 1)
			relRT2Name := releaseRenderTaskName(ns.Name, "rel-rebind-del-2", "test-rebind-del", 1)
			relChartURL1 := "oci://registry.example.com/" + ns.Name + "/release-rel-rebind-del-1:v0.0.0"
			relChartURL2 := "oci://registry.example.com/" + ns.Name + "/release-rel-rebind-del-2:v0.0.0"
			markRenderTaskSucceeded(relRT1Name, relChartURL1)
			markRenderTaskSucceeded(relRT2Name, relChartURL2)

			// Wait for bootstrap v0 and succeed it (both releases present).
			firstVersion := bootstrapVersionAbove(ns.Name, "test-rebind-del", 0)
			bootstrapV0 := targetRenderTaskName("test-rebind-del", firstVersion)
			markRenderTaskSucceeded(bootstrapV0, fmt.Sprintf("oci://registry.example.com/%s/bootstrap-test-rebind-del:v0.0.%d", ns.Name, firstVersion))

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}

				return apimeta.IsStatusConditionTrue(t.Status.Conditions, ConditionTypeBootstrapReady)
			}, eventuallyTimeout).Should(BeTrue(), "BootstrapReady should be True before removing the binding")

			// Verify bootstrap v0 contains both releases in its input (keyed by uniqueName).
			rt0 := &solarv1alpha1.RenderTask{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: bootstrapV0, Namespace: ns.Name}, rt0)).To(Succeed())
			Expect(rt0.Spec.RendererConfig.BootstrapConfig.Input.Releases).To(HaveKey("rebind-component-1"))
			Expect(rt0.Spec.RendererConfig.BootstrapConfig.Input.Releases).To(HaveKey("rebind-component-2"))

			// Delete binding2, this should trigger a new bootstrap version without rel-rebind-del-2.
			Expect(k8sClient.Delete(ctx, binding2)).To(Succeed())

			// Bootstrap v1 must be created and should only contain rel-rebind-del-1.
			secondVersion := bootstrapVersionAbove(ns.Name, "test-rebind-del", firstVersion)
			bootstrapV1 := targetRenderTaskName("test-rebind-del", secondVersion)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: bootstrapV1, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed(), "new bootstrap RenderTask (v1) should be created after binding deletion")

			rt1 := &solarv1alpha1.RenderTask{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: bootstrapV1, Namespace: ns.Name}, rt1)).To(Succeed())
			Expect(rt1.Spec.RendererConfig.BootstrapConfig.Input.Releases).To(HaveKey("rebind-component-1"),
				"bootstrap v1 should still include rebind-component-1")
			Expect(rt1.Spec.RendererConfig.BootstrapConfig.Input.Releases).NotTo(HaveKey("rebind-component-2"),
				"bootstrap v1 must NOT include the removed rebind-component-2")

			// Mark the new bootstrap as succeeded -> this triggers stale RenderTask cleanup.
			markRenderTaskSucceeded(bootstrapV1, fmt.Sprintf("oci://registry.example.com/%s/bootstrap-test-rebind-del:v0.0.%d", ns.Name, secondVersion))

			// The release RenderTask for the removed release must be deleted.
			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: relRT2Name, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})

				return apierrors.IsNotFound(err)
			}, eventuallyTimeout).Should(BeTrue(), "stale release RenderTask for deleted binding must be cleaned up")

			// The release RenderTask for the remaining release must still exist.
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: relRT1Name, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})).To(Succeed())
		})

		// bindAndRender binds one release to a new Target and lets its first bootstrap succeed.
		bindAndRender := func(target *solarv1alpha1.Target, bindingName, releaseName string) *solarv1alpha1.ReleaseBinding {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))
			rel := newRelease(releaseName)
			rel.Spec.UniqueName = releaseName + "-component"
			ExpectWithOffset(1, k8sClient.Create(ctx, rel)).To(Succeed())
			ExpectWithOffset(1, k8sClient.Create(ctx, target)).To(Succeed())
			binding := newReleaseBinding(bindingName, target.Name, releaseName)
			ExpectWithOffset(1, k8sClient.Create(ctx, binding)).To(Succeed())

			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, releaseName, target.Name, 1),
				"oci://registry.example.com/"+ns.Name+"/release-"+releaseName+":v0.0.0")
			markRenderTaskSucceeded(targetRenderTaskName(target.Name, 1),
				"oci://registry.example.com/"+ns.Name+"/bootstrap-"+target.Name+":v0.0.1")
			EventuallyWithOffset(1, func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(t.Status.Conditions, ConditionTypeBootstrapReady)).To(BeTrue())
			}, eventuallyTimeout).Should(Succeed())

			return binding
		}

		It("should not reuse the bootstrap version after the last ReleaseBinding is removed", func() {
			target := newTarget("test-retire")
			binding := bindAndRender(target, "rb-retire", "rel-retire")

			Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
			relRTName := releaseRenderTaskName(ns.Name, "rel-retire", "test-retire", 1)
			Eventually(func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				g.Expect(t.Status.BootstrapVersion).To(Equal(int64(2)))
				for _, name := range []string{targetRenderTaskName("test-retire", 1), relRTName} {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), name)
				}
			}, eventuallyTimeout).Should(Succeed())

			// Another release, so the rebind does not wait for the first release's
			// RenderArtifact, which envtest never finishes garbage collecting.
			rel2 := newRelease("rel-retire-2")
			rel2.Spec.UniqueName = "rel-retire-2-component"
			Expect(k8sClient.Create(ctx, rel2)).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("rb-retire-2", "test-retire", "rel-retire-2"))).To(Succeed())
			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, "rel-retire-2", "test-retire", 1),
				"oci://registry.example.com/"+ns.Name+"/release-rel-retire-2:v0.0.0")
			// The retired version 2 has no RenderTask, so the rebind takes the one after it.
			rebound := bootstrapVersionAbove(ns.Name, "test-retire", 2)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName("test-retire", rebound), Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed(), "rebinding should render a later bootstrap version")
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				client.ObjectKey{Name: targetRenderTaskName("test-retire", 1), Namespace: ns.Name}, &solarv1alpha1.RenderTask{}))).To(BeTrue(),
				"the retired bootstrap version must not be rendered again")
		})

		It("should publish an empty bootstrap once a PruneWhenUnbound Target stays unbound for the grace period", func() {
			target := newTarget("test-prune")
			target.Spec.PruneWhenUnbound = true
			binding := bindAndRender(target, "rb-prune", "rel-prune")

			deletedAt := time.Now()
			Expect(k8sClient.Delete(ctx, binding)).To(Succeed())

			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName("test-prune", 2), Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed(), "an empty bootstrap should be rendered as the next version")
			Expect(rt.CreationTimestamp.Time).To(BeTemporally(">=", deletedAt.Add(targetReconciler.UnboundGracePeriod).Truncate(time.Second)),
				"the empty bootstrap must wait for the grace period")
			Expect(rt.Spec.RendererConfig.BootstrapConfig.Input.Releases).To(BeEmpty())

			Eventually(func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(cond.Reason).To(Equal(ReasonNoReleaseBindings))
			}, eventuallyTimeout).Should(Succeed())
		})

		It("should not publish an empty bootstrap when the binding is recreated within the grace period", func() {
			target := newTarget("test-prune-rebind")
			target.Spec.PruneWhenUnbound = true
			binding := bindAndRender(target, "rb-prune-rebind", "rel-prune-rebind")

			Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("rb-prune-rebind-again", "test-prune-rebind", "rel-prune-rebind"))).To(Succeed())

			Consistently(func(g Gomega) {
				rt := &solarv1alpha1.RenderTask{}
				err := k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName("test-prune-rebind", 2), Namespace: ns.Name}, rt)
				if apierrors.IsNotFound(err) {
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(rt.Spec.RendererConfig.BootstrapConfig.Input.Releases).NotTo(BeEmpty())
			}, 2*targetReconciler.UnboundGracePeriod).Should(Succeed())
		})

		// setupBootstrap binds one release to a new Target and succeeds its release RenderTask.
		setupBootstrap := func(name string) (*solarv1alpha1.Target, *solarv1alpha1.ReleaseBinding) {
			_ = k8sClient.Create(ctx, newRegistry("test-registry"))
			_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))

			rel := newRelease("rel-" + name)
			rel.Spec.UniqueName = "component-" + name
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget(name)
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			binding := newReleaseBinding("rb-"+name, name, rel.Name)
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())

			markRenderTaskSucceeded(releaseRenderTaskName(ns.Name, rel.Name, name, 1),
				"oci://registry.example.com/"+ns.Name+"/release-"+rel.Name+":v0.0.0")

			return target, binding
		}

		setUserdata := func(target *solarv1alpha1.Target, raw string) {
			Eventually(func() error {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return err
				}
				t.Spec.Userdata = runtime.RawExtension{Raw: []byte(raw)}

				return k8sClient.Update(ctx, t)
			}, eventuallyTimeout).Should(Succeed())
		}

		It("should keep BootstrapReady in line with the current bootstrap RenderTask", func() {
			target, binding := setupBootstrap("test-bs-status")

			bootstrapCond := func(g Gomega) *metav1.Condition {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())

				return apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeBootstrapReady)
			}
			expectPending := func(rtName string) {
				Eventually(func(g Gomega) {
					c := bootstrapCond(g)
					g.Expect(c).NotTo(BeNil())
					g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(c.Reason).To(Equal(ReasonPending))
					g.Expect(c.Message).To(ContainSubstring(rtName))
				}, eventuallyTimeout).Should(Succeed())
			}

			bootstrapV1 := targetRenderTaskName(target.Name, 1)
			expectPending(bootstrapV1)

			markRenderTaskSucceeded(bootstrapV1, "oci://registry.example.com/"+ns.Name+"/bootstrap-test-bs-status:v0.0.1")
			Eventually(func(g Gomega) {
				c := bootstrapCond(g)
				g.Expect(c).NotTo(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
			}, eventuallyTimeout).Should(Succeed())

			// A changed input renders a new version, the old chart must not stay Ready meanwhile.
			setUserdata(target, `{"key":"changed"}`)
			expectPending(targetRenderTaskName(target.Name, 2))

			// Without bindings the bootstrap RenderTask is deleted, and the condition with it.
			Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(bootstrapCond(g)).To(BeNil())

				// v2 is deleted with the binding, a re-bind must not get its tag again.
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				g.Expect(t.Status.BootstrapVersion).To(Equal(int64(3)))
			}, eventuallyTimeout).Should(Succeed())
		})

		It("should not adopt an existing bootstrap RenderTask built from another input", func() {
			target, binding := setupBootstrap("test-bs-adopt")

			rt1 := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName(target.Name, 1), Namespace: ns.Name}, rt1)
			}, eventuallyTimeout).Should(Succeed())

			// A leftover v2 built from the old input.
			stale := &solarv1alpha1.RenderTask{Spec: *rt1.Spec.DeepCopy()}
			stale.Name = targetRenderTaskName(target.Name, 2)
			stale.Namespace = ns.Name
			Expect(k8sClient.Create(ctx, stale)).To(Succeed())

			setUserdata(target, `{"key":"changed"}`)

			Eventually(func(g Gomega) {
				rt3 := &solarv1alpha1.RenderTask{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: targetRenderTaskName(target.Name, 3), Namespace: ns.Name}, rt3)).To(Succeed())
				g.Expect(string(rt3.Spec.RendererConfig.BootstrapConfig.Input.Userdata.Raw)).To(MatchJSON(`{"key":"changed"}`))

				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				g.Expect(t.Status.BootstrapVersion).To(Equal(int64(3)))
			}, eventuallyTimeout).Should(Succeed())

			// A leftover v5 that never reached status, with a gap below it: unbinding must move the
			// version past it too.
			stale = &solarv1alpha1.RenderTask{Spec: *rt1.Spec.DeepCopy()}
			stale.Name = targetRenderTaskName(target.Name, 5)
			stale.Namespace = ns.Name
			stale.Spec.Tag = "v0.0.5"
			Expect(k8sClient.Create(ctx, stale)).To(Succeed())

			Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
			Eventually(func(g Gomega) {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
				g.Expect(t.Status.BootstrapVersion).To(Equal(int64(6)))
			}, eventuallyTimeout).Should(Succeed())
		})
	})

	Context("release resolver", Label("resolver"), func() {
		It("should only create a RenderTask for the higher-priority release on a uniqueName conflict", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			relHigh := newRelease("rel-resolver-high")
			relHigh.Spec.UniqueName = "shared-component"
			relHigh.Spec.Priority = 5
			Expect(k8sClient.Create(ctx, relHigh)).To(Succeed())

			relLow := newRelease("rel-resolver-low")
			relLow.Spec.UniqueName = "shared-component"
			relLow.Spec.Priority = 1
			Expect(k8sClient.Create(ctx, relLow)).To(Succeed())

			target := newTarget("test-resolver-prio")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-resolver-high", "test-resolver-prio", "rel-resolver-high"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-resolver-low", "test-resolver-prio", "rel-resolver-low"))).To(Succeed())

			// High-priority release gets a RenderTask
			highRTName := releaseRenderTaskName(ns.Name, "rel-resolver-high", "test-resolver-prio", 1)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: highRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed())

			// Low-priority release must not get a RenderTask
			lowRTName := releaseRenderTaskName(ns.Name, "rel-resolver-low", "test-resolver-prio", 1)
			Consistently(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: lowRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
				return apierrors.IsNotFound(err)
			}, 2*time.Second, 100*time.Millisecond).Should(BeTrue())

			// Target should reflect the conflict resolution
			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesResolved)

				return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == ReasonResolved &&
					strings.Contains(cond.Message, "binding-resolver-low")
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should use namespace-qualified bindingKey as tiebreaker when priorities are equal", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			relA := newRelease("rel-tiebreak-a")
			relA.Spec.UniqueName = "tied-component"
			relA.Spec.Priority = 0
			Expect(k8sClient.Create(ctx, relA)).To(Succeed())

			relZ := newRelease("rel-tiebreak-z")
			relZ.Spec.UniqueName = "tied-component"
			relZ.Spec.Priority = 0
			Expect(k8sClient.Create(ctx, relZ)).To(Succeed())

			target := newTarget("test-resolver-tiebreak")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// "binding-alpha" < "binding-zeta" alphabetically → rel-tiebreak-a wins
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-alpha", "test-resolver-tiebreak", "rel-tiebreak-a"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-zeta", "test-resolver-tiebreak", "rel-tiebreak-z"))).To(Succeed())

			alphaRTName := releaseRenderTaskName(ns.Name, "rel-tiebreak-a", "test-resolver-tiebreak", 1)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: alphaRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed())

			zetaRTName := releaseRenderTaskName(ns.Name, "rel-tiebreak-z", "test-resolver-tiebreak", 1)
			Consistently(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: zetaRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
				return apierrors.IsNotFound(err)
			}, 2*time.Second, 100*time.Millisecond).Should(BeTrue())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesResolved)

				return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == ReasonResolved &&
					strings.Contains(cond.Message, "binding-zeta")
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should block a release whose anti-affinity matches another accepted release", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			// istio: high priority, carries the "service-mesh" label
			istio := newRelease("rel-istio")
			istio.Labels = map[string]string{"solar.opendefense.cloud/category": "service-mesh"}
			istio.Spec.UniqueName = "istio"
			istio.Spec.Priority = 10
			Expect(k8sClient.Create(ctx, istio)).To(Succeed())

			// linkerd: lower priority, declares anti-affinity against any service-mesh release
			linkerd := newRelease("rel-linkerd")
			linkerd.Spec.UniqueName = "linkerd"
			linkerd.Spec.Priority = 5
			linkerd.Spec.AntiAffinity = &metav1.LabelSelector{
				MatchLabels: map[string]string{"solar.opendefense.cloud/category": "service-mesh"},
			}
			Expect(k8sClient.Create(ctx, linkerd)).To(Succeed())

			target := newTarget("test-resolver-antiaffinity")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-istio", "test-resolver-antiaffinity", "rel-istio"))).To(Succeed())
			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-linkerd", "test-resolver-antiaffinity", "rel-linkerd"))).To(Succeed())

			// istio gets a RenderTask
			istioRTName := releaseRenderTaskName(ns.Name, "rel-istio", "test-resolver-antiaffinity", 1)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: istioRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
			}, eventuallyTimeout).Should(Succeed())

			// linkerd is blocked by anti-affinity
			linkerdRTName := releaseRenderTaskName(ns.Name, "rel-linkerd", "test-resolver-antiaffinity", 1)
			Consistently(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: linkerdRTName, Namespace: ns.Name}, &solarv1alpha1.RenderTask{})
				return apierrors.IsNotFound(err)
			}, 2*time.Second, 100*time.Millisecond).Should(BeTrue())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesResolved)

				return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == ReasonResolved
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should set ReleasesResolved=NoConflicts when there are no conflicts", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("rel-no-conflict")
			rel.Spec.UniqueName = "unique-component"
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-resolver-no-conflict")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Expect(k8sClient.Create(ctx, newReleaseBinding("binding-no-conflict", "test-resolver-no-conflict", "rel-no-conflict"))).To(Succeed())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}
				cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesResolved)

				return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == ReasonNoConflicts
			}, eventuallyTimeout).Should(BeTrue())
		})

		Context("resolvedBindings", func() {
			resolved := func(g Gomega, targetName string) []solarv1alpha1.ResolvedBinding {
				t := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: targetName, Namespace: ns.Name}, t)).To(Succeed())

				return t.Status.ResolvedBindings
			}

			entry := func(entries []solarv1alpha1.ResolvedBinding, bindingName string) *solarv1alpha1.ResolvedBinding {
				for i := range entries {
					if entries[i].Name == bindingName {
						return &entries[i]
					}
				}

				return nil
			}

			renderTag := func(g Gomega, relName, targetName string, generation int64) string {
				rt := &solarv1alpha1.RenderTask{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name: releaseRenderTaskName(ns.Name, relName, targetName, generation), Namespace: ns.Name,
				}, rt)).To(Succeed())

				return rt.Spec.Tag
			}
			// artifactOf is the RenderArtifact name of the release's chart.
			artifactOf := func(g Gomega, relName, targetName string, generation int64) string {
				rt := &solarv1alpha1.RenderTask{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name: releaseRenderTaskName(ns.Name, relName, targetName, generation), Namespace: ns.Name,
				}, rt)).To(Succeed())

				return renderArtifactName(ns.Name, rt.Spec.BaseURL, rt.Spec.Repository, rt.Spec.Tag)
			}

			setup := func(targetName string, relNames ...string) {
				GinkgoHelper()
				_ = k8sClient.Create(ctx, newRegistry("test-registry"))
				_ = k8sClient.Create(ctx, newComponentVersion("my-cv"))
				for _, relName := range relNames {
					rel := newRelease(relName)
					rel.Spec.UniqueName = relName
					Expect(k8sClient.Create(ctx, rel)).To(Succeed())
				}
				Expect(k8sClient.Create(ctx, newTarget(targetName))).To(Succeed())
			}

			It("lists accepted, filtered and unresolved bindings", func() {
				setup("test-resolved-list", "rel-resolved-win")
				// Same uniqueName as the winner; its binding sorts after the winner's.
				lose := newRelease("rel-resolved-lose")
				lose.Spec.UniqueName = "rel-resolved-win"
				Expect(k8sClient.Create(ctx, lose)).To(Succeed())

				Expect(k8sClient.Create(ctx, newReleaseBinding("rb-resolved-a-win", "test-resolved-list", "rel-resolved-win"))).To(Succeed())
				Expect(k8sClient.Create(ctx, newReleaseBinding("rb-resolved-b-lose", "test-resolved-list", "rel-resolved-lose"))).To(Succeed())
				Expect(k8sClient.Create(ctx, newReleaseBinding("rb-resolved-missing", "test-resolved-list", "rel-resolved-absent"))).To(Succeed())

				Eventually(func(g Gomega) {
					entries := resolved(g, "test-resolved-list")
					g.Expect(entries).To(HaveLen(3))

					win := entry(entries, "rb-resolved-a-win")
					g.Expect(win).NotTo(BeNil())
					g.Expect(win.Namespace).To(Equal(ns.Name))
					g.Expect(win.UniqueName).To(Equal("rel-resolved-win"))
					g.Expect(win.Filtered).To(BeFalse())
					g.Expect(win.DesiredRevision).To(Equal(renderTag(g, "rel-resolved-win", "test-resolved-list", 1)))
					g.Expect(win.RenderArtifact).To(Equal(artifactOf(g, "rel-resolved-win", "test-resolved-list", 1)))

					lost := entry(entries, "rb-resolved-b-lose")
					g.Expect(lost).NotTo(BeNil())
					g.Expect(lost.Filtered).To(BeTrue())
					g.Expect(lost.UniqueName).To(Equal("rel-resolved-win"))
					g.Expect(lost.Message).To(ContainSubstring("conflict"))

					missing := entry(entries, "rb-resolved-missing")
					g.Expect(missing).NotTo(BeNil())
					g.Expect(missing.UniqueName).To(BeEmpty())
					g.Expect(missing.Message).To(ContainSubstring("rel-resolved-absent"))
				}, eventuallyTimeout).Should(Succeed())
			})

			It("keeps entries for all releases when one render fails", func() {
				setup("test-resolved-fail", "rel-resolved-fail-a", "rel-resolved-fail-b")
				Expect(k8sClient.Create(ctx, newReleaseBinding("rb-resolved-fail-a", "test-resolved-fail", "rel-resolved-fail-a"))).To(Succeed())
				Expect(k8sClient.Create(ctx, newReleaseBinding("rb-resolved-fail-b", "test-resolved-fail", "rel-resolved-fail-b"))).To(Succeed())

				rt := &solarv1alpha1.RenderTask{}
				Eventually(func() error {
					return k8sClient.Get(ctx, client.ObjectKey{
						Name: releaseRenderTaskName(ns.Name, "rel-resolved-fail-a", "test-resolved-fail", 1), Namespace: ns.Name,
					}, rt)
				}, eventuallyTimeout).Should(Succeed())
				apimeta.SetStatusCondition(&rt.Status.Conditions, metav1.Condition{
					Type: ConditionTypeJobFailed, Status: metav1.ConditionTrue, Reason: "Failed",
				})
				Expect(k8sClient.Status().Update(ctx, rt)).To(Succeed())

				Eventually(func(g Gomega) {
					entries := resolved(g, "test-resolved-fail")
					g.Expect(entries).To(HaveLen(2))
					for _, e := range entries {
						g.Expect(e.DesiredRevision).NotTo(BeEmpty(), "entry %s", e.Name)
					}
				}, eventuallyTimeout).Should(Succeed())
			})

			It("knows the new desired revision before the new render finishes", func() {
				setup("test-resolved-next", "rel-resolved-next")
				Expect(k8sClient.Create(ctx, newReleaseBinding("rb-resolved-next", "test-resolved-next", "rel-resolved-next"))).To(Succeed())

				var first string
				Eventually(func(g Gomega) {
					e := entry(resolved(g, "test-resolved-next"), "rb-resolved-next")
					g.Expect(e).NotTo(BeNil())
					g.Expect(e.DesiredRevision).NotTo(BeEmpty())
					first = e.DesiredRevision
				}, eventuallyTimeout).Should(Succeed())

				Eventually(func() error {
					rel := &solarv1alpha1.Release{}
					if err := k8sClient.Get(ctx, client.ObjectKey{Name: "rel-resolved-next", Namespace: ns.Name}, rel); err != nil {
						return err
					}
					rel.Spec.Values = runtime.RawExtension{Raw: []byte(`{"key":"changed"}`)}

					return k8sClient.Update(ctx, rel)
				}, eventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					e := entry(resolved(g, "test-resolved-next"), "rb-resolved-next")
					g.Expect(e).NotTo(BeNil())
					g.Expect(e.DesiredRevision).NotTo(Equal(first))
					g.Expect(e.DesiredRevision).To(Equal(renderTag(g, "rel-resolved-next", "test-resolved-next", 2)))
				}, eventuallyTimeout).Should(Succeed())
			})

			It("clears the list when the last binding is removed", func() {
				setup("test-resolved-clear", "rel-resolved-clear")
				binding := newReleaseBinding("rb-resolved-clear", "test-resolved-clear", "rel-resolved-clear")
				Expect(k8sClient.Create(ctx, binding)).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(resolved(g, "test-resolved-clear")).To(HaveLen(1))
				}, eventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, binding)).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(resolved(g, "test-resolved-clear")).To(BeEmpty())
				}, eventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("when Target is deleted", Label("target"), func() {
		It("should remove the finalizer and allow deletion", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			target := newTarget("test-delete")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			// Wait for finalizer to be added
			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}

				return slices.Contains(t.Finalizers, targetFinalizer)
			}, eventuallyTimeout).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, target)).To(Succeed())

			// Verify Target is eventually deleted
			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)

				return apierrors.IsNotFound(err)
			}, eventuallyTimeout).Should(BeTrue())
		})

		It("should delete ReleaseBindings referencing the Target and keep others", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			target := newTarget("test-delete-rb")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())
			other := newTarget("test-delete-rb-other")
			Expect(k8sClient.Create(ctx, other)).To(Succeed())

			binding := newReleaseBinding("test-delete-rb-binding", target.Name, "test-delete-rb-release")
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			otherBinding := newReleaseBinding("test-delete-rb-other-binding", other.Name, "test-delete-rb-release")
			Expect(k8sClient.Create(ctx, otherBinding)).To(Succeed())

			Eventually(func() bool {
				t := &solarv1alpha1.Target{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
					return false
				}

				return slices.Contains(t.Finalizers, targetFinalizer)
			}, eventuallyTimeout).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, target)).To(Succeed())

			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), &solarv1alpha1.ReleaseBinding{}))
			}, eventuallyTimeout).Should(BeTrue(), "expected ReleaseBinding of the deleted Target to be deleted")

			// A wrongly deleted binding stays readable until its finalizer is removed, so also
			// check that no deletion was requested.
			Consistently(func(g Gomega) {
				rb := &solarv1alpha1.ReleaseBinding{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(otherBinding), rb)).To(Succeed())
				g.Expect(rb.DeletionTimestamp.IsZero()).To(BeTrue())
			}, consistentlyDuration).Should(Succeed(), "expected ReleaseBinding of another Target to be kept")
		})
	})

	Context("RenderArtifact and RenderBinding lifecycle", Label("renderartifact"), func() {
		// markRenderTaskSucceeded sets JobSucceeded on a named RenderTask and
		// sets Status.ChartURL so the target controller can proceed.
		markRenderTaskSucceeded := func(name, chartURL string) {
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			apimeta.SetStatusCondition(&rt.Status.Conditions, metav1.Condition{
				Type:   ConditionTypeJobSucceeded,
				Status: metav1.ConditionTrue,
				Reason: ReasonJobSucceeded,
			})
			rt.Status.ChartURL = chartURL
			ExpectWithOffset(1, k8sClient.Status().Update(ctx, rt)).To(Succeed())
		}

		It("should create a RenderArtifact and RenderBinding when a release RenderTask succeeds", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("rel-art-binding")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-art-binding")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Expect(k8sClient.Create(ctx, newReleaseBinding("rb-art-binding", "test-art-binding", "rel-art-binding"))).To(Succeed())

			relRTName := releaseRenderTaskName(ns.Name, "rel-art-binding", "test-art-binding", 1)

			// Wait for the RenderTask to be created, then read its actual spec coordinates
			// so we don't need to reproduce the tag formula (which depends on Generation).
			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: relRTName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			actualBaseURL := rt.Spec.BaseURL
			actualRepo := rt.Spec.Repository
			actualTag := rt.Spec.Tag
			expectedArtName := renderArtifactName(ns.Name, actualBaseURL, actualRepo, actualTag)
			expectedBindingName := renderBindingName(expectedArtName, "test-art-binding")

			markRenderTaskSucceeded(relRTName, "oci://"+actualBaseURL+"/"+actualRepo+":"+actualTag)

			// Both artifact and binding must be created; the binding keeps the artifact alive.
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: expectedArtName, Namespace: ns.Name}, &solarv1alpha1.RenderArtifact{})).
					To(Succeed(), "RenderArtifact should exist")
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: expectedBindingName, Namespace: ns.Name}, &solarv1alpha1.RenderBinding{})).
					To(Succeed(), "RenderBinding should exist")
			}, eventuallyTimeout).Should(Succeed())

			Consistently(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: expectedArtName, Namespace: ns.Name}, &solarv1alpha1.RenderArtifact{})
				return err == nil
			}, consistentlyDuration).Should(BeTrue(), "RenderArtifact must be kept alive while its RenderBinding exists")
		})

		It("should set RegistryRef on the RenderArtifact and RenderBinding to the resolved Registry", func() {
			reg := newRegistry("test-registry-ref")
			Expect(k8sClient.Create(ctx, reg)).To(Succeed())

			cv := newComponentVersion("my-cv")
			Expect(k8sClient.Create(ctx, cv)).To(Succeed())

			rel := newRelease("rel-registryref")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-registryref-propagation")
			target.Spec.RenderRegistryRef.Name = "test-registry-ref"
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Expect(k8sClient.Create(ctx, newReleaseBinding("rb-registryref", "test-registryref-propagation", "rel-registryref"))).To(Succeed())

			relRTName := releaseRenderTaskName(ns.Name, "rel-registryref", "test-registryref-propagation", 1)

			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: relRTName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			actualBaseURL := rt.Spec.BaseURL
			actualRepo := rt.Spec.Repository
			actualTag := rt.Spec.Tag
			expectedArtName := renderArtifactName(ns.Name, actualBaseURL, actualRepo, actualTag)
			expectedBindingName := renderBindingName(expectedArtName, "test-registryref-propagation")

			markRenderTaskSucceeded(relRTName, "oci://"+actualBaseURL+"/"+actualRepo+":"+actualTag)

			expectedRef := &solarv1alpha1.ObjectReference{Name: "test-registry-ref"}

			Eventually(func(g Gomega) {
				art := &solarv1alpha1.RenderArtifact{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: expectedArtName, Namespace: ns.Name}, art)).To(Succeed())
				g.Expect(art.Spec.RegistryRef).To(Equal(expectedRef))
			}, eventuallyTimeout).Should(Succeed(), "RenderArtifact should carry the resolved RegistryRef")

			Eventually(func(g Gomega) {
				binding := &solarv1alpha1.RenderBinding{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: expectedBindingName, Namespace: ns.Name}, binding)).To(Succeed())
				g.Expect(binding.Spec.RegistryRef).To(Equal(expectedRef))
			}, eventuallyTimeout).Should(Succeed(), "RenderBinding should carry the resolved RegistryRef")

			// Point the Target at a second Registry serving the same host: the OCI coordinates
			// (and therefore the artifact and binding names) do not change, so the existing
			// binding's snapshot must be updated in place rather than left on the old Registry.
			regB := newRegistry("test-registry-ref-b")
			Expect(k8sClient.Create(ctx, regB)).To(Succeed())

			Eventually(func(g Gomega) {
				latest := &solarv1alpha1.Target{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), latest)).To(Succeed())
				latest.Spec.RenderRegistryRef.Name = "test-registry-ref-b"
				g.Expect(k8sClient.Update(ctx, latest)).To(Succeed())
			}, eventuallyTimeout).Should(Succeed())

			newRef := &solarv1alpha1.ObjectReference{Name: "test-registry-ref-b"}

			Eventually(func(g Gomega) {
				binding := &solarv1alpha1.RenderBinding{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: expectedBindingName, Namespace: ns.Name}, binding)).To(Succeed())
				g.Expect(binding.Spec.RegistryRef).To(Equal(newRef))
			}, eventuallyTimeout).Should(Succeed(), "RenderBinding should follow the Target's new RegistryRef")

			Eventually(func(g Gomega) {
				art := &solarv1alpha1.RenderArtifact{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: expectedArtName, Namespace: ns.Name}, art)).To(Succeed())
				g.Expect(art.Spec.RegistryRef).To(Equal(newRef))
			}, eventuallyTimeout).Should(Succeed(), "RenderArtifact should be re-pinned from the refreshed binding")
		})

		It("should delete owned RenderBindings when the Target is deleted", func() {
			registry := newRegistry("test-registry")
			_ = k8sClient.Create(ctx, registry)

			cv := newComponentVersion("my-cv")
			_ = k8sClient.Create(ctx, cv)

			rel := newRelease("rel-bind-del")
			Expect(k8sClient.Create(ctx, rel)).To(Succeed())

			target := newTarget("test-bind-deletion")
			Expect(k8sClient.Create(ctx, target)).To(Succeed())

			Expect(k8sClient.Create(ctx, newReleaseBinding("rb-bind-del", "test-bind-deletion", "rel-bind-del"))).To(Succeed())

			relRTName := releaseRenderTaskName(ns.Name, "rel-bind-del", "test-bind-deletion", 1)

			rt := &solarv1alpha1.RenderTask{}
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: relRTName, Namespace: ns.Name}, rt)
			}, eventuallyTimeout).Should(Succeed())

			actualBaseURL := rt.Spec.BaseURL
			actualRepo := rt.Spec.Repository
			actualTag := rt.Spec.Tag
			expectedArtName := renderArtifactName(ns.Name, actualBaseURL, actualRepo, actualTag)
			expectedBindingName := renderBindingName(expectedArtName, "test-bind-deletion")

			markRenderTaskSucceeded(relRTName, "oci://"+actualBaseURL+"/"+actualRepo+":"+actualTag)

			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: expectedBindingName, Namespace: ns.Name}, &solarv1alpha1.RenderBinding{})
			}, eventuallyTimeout).Should(Succeed(), "RenderBinding should exist before target deletion")

			// Delete the Target — the target controller's finalizer path must delete owned RenderBindings.
			Expect(k8sClient.Delete(ctx, target)).To(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: expectedBindingName, Namespace: ns.Name}, &solarv1alpha1.RenderBinding{})
				return apierrors.IsNotFound(err)
			}, eventuallyTimeout).Should(BeTrue(), "RenderBinding should be deleted when the owning Target is deleted")
		})
	})
})

var _ = Describe("TargetController cross-namespace ReleaseBinding", Ordered, func() {
	var providerNs *corev1.Namespace

	BeforeAll(func() {
		providerNs = &corev1.Namespace{
			GenerateName: "provider-",
		}
		Expect(k8sClient.Create(ctx, providerNs)).To(Succeed())
	})

	AfterAll(func() {
		Expect(k8sClient.Delete(ctx, providerNs)).To(Succeed())
	})

	newProviderRelease := func(name string) *solarv1alpha1.Release {
		return &solarv1alpha1.Release{
			Name: name, Namespace: providerNs.Name,
			Spec: solarv1alpha1.ReleaseSpec{
				ComponentVersionRef: solarv1alpha1.ObjectReference{Name: "provider-cv"},
				UniqueName:          "provider-component",
				Values:              runtime.RawExtension{Raw: []byte(`{}`)},
				TargetNamespace:     new("app-namespace"),
			},
		}
	}

	newProviderCV := func() *solarv1alpha1.ComponentVersion {
		return &solarv1alpha1.ComponentVersion{
			Name: "provider-cv", Namespace: providerNs.Name,
			Spec: solarv1alpha1.ComponentVersionSpec{
				ComponentName: "provider-comp",
				Tag:           "v1.0.0",
				Resources: map[string]solarv1alpha1.ResourceAccess{
					"chart": {Repository: "example.com/chart", Tag: "1.0.0"},
				},
				Entrypoint: solarv1alpha1.Entrypoint{
					ResourceName: "chart",
					Type:         solarv1alpha1.EntrypointTypeHelm,
				},
			},
		}
	}

	newCrossNsBinding := func(name, targetName, releaseName, targetNamespace string) *solarv1alpha1.ReleaseBinding {
		return &solarv1alpha1.ReleaseBinding{
			Name: name, Namespace: providerNs.Name,
			Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: targetName, Namespace: targetNamespace},
				ReleaseRef: corev1.LocalObjectReference{Name: releaseName},
			},
		}
	}

	newReferenceGrant := func(name string) *solarv1alpha1.ReferenceGrant {
		return &solarv1alpha1.ReferenceGrant{
			Name: name, Namespace: ns.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "ReleaseBinding", Namespace: providerNs.Name},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Target"},
				},
			},
		}
	}

	It("should create a RenderTask from a cross-namespace ReleaseBinding when a ReferenceGrant permits it", func() {
		registry := &solarv1alpha1.Registry{
			Name: "xns-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, registry)).To(Succeed())

		cv := newProviderCV()
		Expect(k8sClient.Create(ctx, cv)).To(Succeed())

		rel := newProviderRelease("xns-release")
		Expect(k8sClient.Create(ctx, rel)).To(Succeed())

		target := &solarv1alpha1.Target{
			Name: "xns-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		grant := newReferenceGrant("xns-grant")
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())

		binding := newCrossNsBinding("xns-binding", "xns-target", "xns-release", ns.Name)
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		rtName := releaseRenderTaskName(providerNs.Name, "xns-release", "xns-target", 1)
		rt := &solarv1alpha1.RenderTask{}
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
		}, eventuallyTimeout).Should(Succeed(), "expected RenderTask from cross-namespace ReleaseBinding")
	})

	It("should NOT create a RenderTask from a cross-namespace ReleaseBinding without a ReferenceGrant", func() {
		registry := &solarv1alpha1.Registry{
			Name: "xns2-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, registry)).To(Succeed())

		cv := &solarv1alpha1.ComponentVersion{
			Name: "provider-cv2", Namespace: providerNs.Name,
			Spec: newProviderCV().Spec,
		}
		Expect(k8sClient.Create(ctx, cv)).To(Succeed())

		rel := newProviderRelease("xns2-release")
		rel.Spec.ComponentVersionRef.Name = cv.Name
		Expect(k8sClient.Create(ctx, rel)).To(Succeed())

		target := &solarv1alpha1.Target{
			Name: "xns2-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns2-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		// No ReferenceGrant created
		binding := newCrossNsBinding("xns2-binding", "xns2-target", "xns2-release", ns.Name)
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		rtName := releaseRenderTaskName(providerNs.Name, "xns2-release", "xns2-target", 1)
		Consistently(func() bool {
			rt := &solarv1alpha1.RenderTask{}
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt))
		}, 3*time.Second).Should(BeTrue(), "expected no RenderTask without a ReferenceGrant")

		Eventually(func() bool {
			t := &solarv1alpha1.Target{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
				return false
			}
			cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)

			return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == ReasonNoReleaseBindings
		}, eventuallyTimeout).Should(BeTrue(), "expected ReleasesRendered=False/NoReleaseBindings without a grant")

		hint := "ReleaseBindings not granted by a ReferenceGrant: 1 from namespace " + providerNs.Name
		Eventually(func(g Gomega) {
			t := &solarv1alpha1.Target{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
			for _, typ := range []string{ConditionTypeReleasesRendered, ConditionTypeReleasesResolved} {
				cond := apimeta.FindStatusCondition(t.Status.Conditions, typ)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Message).To(ContainSubstring(hint), typ)
			}
		}, eventuallyTimeout).Should(Succeed(), "expected the ungranted binding's namespace in the Target's messages")
	})

	It("should not publish an empty bootstrap while an ungranted ReleaseBinding names a PruneWhenUnbound Target", func() {
		registry := &solarv1alpha1.Registry{
			Name: "xns-prune-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, registry)).To(Succeed())

		target := &solarv1alpha1.Target{
			Name: "xns-prune-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns-prune-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
				PruneWhenUnbound:  true,
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		// No ReferenceGrant: the binding names the Target but is not visible to it.
		binding := newCrossNsBinding("xns-prune-binding", "xns-prune-target", "xns-prune-release", ns.Name)
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		Eventually(func(g Gomega) {
			t := &solarv1alpha1.Target{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
			cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Reason).To(Equal(ReasonBindingsNotGranted))
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		}, eventuallyTimeout).Should(Succeed())

		Consistently(func() []string {
			return bootstrapTaskNames(ns.Name, "xns-prune-target")
		}, 2*time.Second).Should(BeEmpty(), "an ungranted binding must not let the Target publish an empty bootstrap")
	})

	It("should name ungranted cross-namespace ReleaseBindings in ReleasesResolved next to granted ones", func() {
		strangerNs := &corev1.Namespace{GenerateName: "stranger-"}
		Expect(k8sClient.Create(ctx, strangerNs)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, strangerNs) })

		registry := &solarv1alpha1.Registry{
			Name: "xns7-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, registry)).To(Succeed())

		cv := &solarv1alpha1.ComponentVersion{
			Name: "provider-cv7", Namespace: providerNs.Name,
			Spec: newProviderCV().Spec,
		}
		Expect(k8sClient.Create(ctx, cv)).To(Succeed())

		rel := newProviderRelease("xns7-release")
		rel.Spec.ComponentVersionRef.Name = cv.Name
		Expect(k8sClient.Create(ctx, rel)).To(Succeed())

		target := &solarv1alpha1.Target{
			Name: "xns7-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns7-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		grant := newReferenceGrant("xns7-grant")
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())

		granted := newCrossNsBinding("xns7-binding", "xns7-target", "xns7-release", ns.Name)
		Expect(k8sClient.Create(ctx, granted)).To(Succeed())

		// The grant only covers providerNs, so this binding stays ungranted.
		ungranted := newCrossNsBinding("xns7-stranger", "xns7-target", "xns7-release", ns.Name)
		ungranted.Namespace = strangerNs.Name
		Expect(k8sClient.Create(ctx, ungranted)).To(Succeed())

		resolvedMessage := func(g Gomega) string {
			t := &solarv1alpha1.Target{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t)).To(Succeed())
			cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesResolved)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			return cond.Message
		}
		Eventually(resolvedMessage, eventuallyTimeout).Should(
			Equal("ReleaseBindings not granted by a ReferenceGrant: 1 from namespace " + strangerNs.Name))

		patch := client.RawPatch(types.JSONPatchType, []byte(`[{"op":"replace","path":"/metadata/finalizers","value":[]}]`))
		Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, ungranted, patch))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ungranted))).To(Succeed())
		Eventually(resolvedMessage, eventuallyTimeout).ShouldNot(ContainSubstring("not granted by a ReferenceGrant"))
	})

	It("should create exactly one RenderTask when two grants cover the same provider namespace", func() {
		registry := &solarv1alpha1.Registry{
			Name: "xns3-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, registry)).To(Succeed())

		cv := &solarv1alpha1.ComponentVersion{
			Name: "provider-cv3", Namespace: providerNs.Name,
			Spec: newProviderCV().Spec,
		}
		Expect(k8sClient.Create(ctx, cv)).To(Succeed())

		rel := newProviderRelease("xns3-release")
		rel.Spec.ComponentVersionRef.Name = cv.Name
		Expect(k8sClient.Create(ctx, rel)).To(Succeed())

		target := &solarv1alpha1.Target{
			Name: "xns3-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns3-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		// Two grants, both covering the same providerNs — collectCrossNamespaceReleaseBindings
		// must deduplicate so the binding is not processed twice.
		grant1 := newReferenceGrant("xns3-grant-1")
		Expect(k8sClient.Create(ctx, grant1)).To(Succeed())
		grant2 := newReferenceGrant("xns3-grant-2")
		Expect(k8sClient.Create(ctx, grant2)).To(Succeed())

		binding := newCrossNsBinding("xns3-binding", "xns3-target", "xns3-release", ns.Name)
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		Eventually(func() ([]solarv1alpha1.RenderTask, error) {
			rtList := &solarv1alpha1.RenderTaskList{}
			if err := k8sClient.List(ctx, rtList, client.InNamespace(ns.Name)); err != nil {
				return nil, err
			}
			var matched []solarv1alpha1.RenderTask
			for _, rt := range rtList.Items {
				if strings.HasPrefix(rt.Name, "render-rel-xns3-release-") {
					matched = append(matched, rt)
				}
			}

			return matched, nil
		}, eventuallyTimeout).Should(HaveLen(1), "expected exactly one RenderTask for xns3-release despite overlapping grants")
	})

	It("should not assign a cross-namespace ReleaseBinding to a same-named Target in the provider namespace", func() {
		// Two Targets with the same name exist: one in ns (consumer) and one in providerNs.
		// The cross-namespace ReleaseBinding points to the consumer Target.
		// Without the targetNamespace index filter the provider-ns Target would incorrectly
		// pick up the cross-namespace binding via the same-namespace list.
		consumerRegistry := &solarv1alpha1.Registry{
			Name: "xns4-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, consumerRegistry)).To(Succeed())

		// Give the provider-ns Target its own Registry so it clears registry resolution
		// and reaches the ReleaseBinding lookup — where the targetNamespace filter is
		// what prevents it from picking up the cross-namespace binding.
		providerRegistry := &solarv1alpha1.Registry{
			Name: "xns4-provider-registry", Namespace: providerNs.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, providerRegistry)).To(Succeed())

		cv := &solarv1alpha1.ComponentVersion{
			Name: "provider-cv4", Namespace: providerNs.Name,
			Spec: newProviderCV().Spec,
		}
		Expect(k8sClient.Create(ctx, cv)).To(Succeed())

		rel := newProviderRelease("xns4-release")
		rel.Spec.ComponentVersionRef.Name = cv.Name
		Expect(k8sClient.Create(ctx, rel)).To(Succeed())

		// Consumer target in ns — this is the intended target of the cross-namespace binding.
		consumerTarget := &solarv1alpha1.Target{
			Name: "xns4-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns4-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, consumerTarget)).To(Succeed())

		// Provider target with the SAME name in providerNs — must not receive the binding.
		// References its own registry so registry resolution succeeds and the test verifies
		// the targetNamespace filter is what prevents the spurious RenderTask.
		providerTarget := &solarv1alpha1.Target{
			Name: "xns4-target", Namespace: providerNs.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns4-provider-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, providerTarget)).To(Succeed())

		grant := newReferenceGrant("xns4-grant")
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())

		// Cross-namespace binding: lives in providerNs, targets consumer "xns4-target" in ns.
		binding := newCrossNsBinding("xns4-binding", "xns4-target", "xns4-release", ns.Name)
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		rtName := releaseRenderTaskName(providerNs.Name, "xns4-release", "xns4-target", 1)

		// Consumer target in ns must eventually get its RenderTask.
		Eventually(func() error {
			rt := &solarv1alpha1.RenderTask{}
			return k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)
		}, eventuallyTimeout).Should(Succeed(), "expected RenderTask for consumer target in ns")

		// Provider-ns target with the same name must never get a RenderTask from this binding.
		Consistently(func() bool {
			rt := &solarv1alpha1.RenderTask{}
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: providerNs.Name}, rt))
		}, 3*time.Second).Should(BeTrue(), "expected no RenderTask for provider-ns target with same name")
	})

	It("should delete cross-namespace ReleaseBindings when their Target is deleted", func() {
		// A same-named Target in providerNs must keep its own binding: only bindings
		// whose targetRef resolves to the deleted Target's namespace are removed.
		consumerTarget := &solarv1alpha1.Target{
			Name: "xns5-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns5-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, consumerTarget)).To(Succeed())

		providerTarget := &solarv1alpha1.Target{
			Name: "xns5-target", Namespace: providerNs.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns5-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, providerTarget)).To(Succeed())

		crossBinding := newCrossNsBinding("xns5-cross-binding", "xns5-target", "xns5-release", ns.Name)
		Expect(k8sClient.Create(ctx, crossBinding)).To(Succeed())
		localBinding := newCrossNsBinding("xns5-local-binding", "xns5-target", "xns5-release", "")
		Expect(k8sClient.Create(ctx, localBinding)).To(Succeed())

		Eventually(func() bool {
			t := &solarv1alpha1.Target{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(consumerTarget), t); err != nil {
				return false
			}

			return slices.Contains(t.Finalizers, targetFinalizer)
		}, eventuallyTimeout).Should(BeTrue())

		Expect(k8sClient.Delete(ctx, consumerTarget)).To(Succeed())

		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(crossBinding), &solarv1alpha1.ReleaseBinding{}))
		}, eventuallyTimeout).Should(BeTrue(), "expected cross-namespace ReleaseBinding of the deleted Target to be deleted")

		Consistently(func(g Gomega) {
			rb := &solarv1alpha1.ReleaseBinding{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(localBinding), rb)).To(Succeed())
			g.Expect(rb.DeletionTimestamp.IsZero()).To(BeTrue())
		}, consistentlyDuration).Should(Succeed(), "expected ReleaseBinding of the same-named provider-ns Target to be kept")
	})

	It("does not double-count a same-namespace ReleaseBinding when a grant also names the Target's namespace", func() {
		// Self-grant: from.namespace == target namespace. The binding lives in the
		// target's own namespace, which is collected as "local", so the self-grant must
		// not surface it a second time through the cross-namespace path.
		selfGrant := &solarv1alpha1.ReferenceGrant{
			Name: "xns6-self-grant", Namespace: ns.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "ReleaseBinding", Namespace: ns.Name},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Target"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, selfGrant)).To(Succeed())

		target := &solarv1alpha1.Target{
			Name: "xns6-target", Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xns6-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		binding := &solarv1alpha1.ReleaseBinding{
			Name: "xns6-binding", Namespace: ns.Name,
			Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: "xns6-target", Namespace: ns.Name},
				ReleaseRef: corev1.LocalObjectReference{Name: "xns6-release"},
			},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		Eventually(func(g Gomega) {
			bindings, _, err := targetReconciler.collectReleaseBindings(ctx, target)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(bindings).To(HaveLen(1), "binding must not be double-counted")
		}, eventuallyTimeout).Should(Succeed())
	})
})

var _ = Describe("TargetController cross-namespace Registry", func() {
	// registryNs holds the shared Registry; the Target lives in the reconciled ns.
	newRegistryNs := func() *corev1.Namespace {
		registryNs := &corev1.Namespace{GenerateName: "xns-registry-ns-"}
		Expect(k8sClient.Create(ctx, registryNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, registryNs)).To(Succeed()) })

		return registryNs
	}

	newSharedRegistry := func(registryNs string) *solarv1alpha1.Registry {
		return &solarv1alpha1.Registry{
			Name: "shared-registry", Namespace: registryNs,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		}
	}

	newCrossNsTarget := func(name, registryNs string) *solarv1alpha1.Target {
		return &solarv1alpha1.Target{
			Name: name, Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "shared-registry", Namespace: registryNs},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
	}

	It("sets RegistryResolved=False/NotGranted when no ReferenceGrant permits the cross-namespace Registry", func() {
		registryNs := newRegistryNs()
		Expect(k8sClient.Create(ctx, newSharedRegistry(registryNs.Name))).To(Succeed())

		target := newCrossNsTarget("xns-reg-notgranted", registryNs.Name)
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		Eventually(func() bool {
			t := &solarv1alpha1.Target{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
				return false
			}
			cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeRegistryResolved)

			return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == ReasonNotGranted
		}, eventuallyTimeout).Should(BeTrue())
	})

	It("sets RegistryResolved=True/Resolved when a ReferenceGrant permits the cross-namespace Registry", func() {
		registryNs := newRegistryNs()
		Expect(k8sClient.Create(ctx, newSharedRegistry(registryNs.Name))).To(Succeed())

		grant := &solarv1alpha1.ReferenceGrant{
			Name: "registry-grant", Namespace: registryNs.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "Target", Namespace: ns.Name},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Registry"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())

		target := newCrossNsTarget("xns-reg-resolved", registryNs.Name)
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		Eventually(func() bool {
			t := &solarv1alpha1.Target{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), t); err != nil {
				return false
			}
			cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeRegistryResolved)

			return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == ReasonResolved
		}, eventuallyTimeout).Should(BeTrue())
	})
})

var _ = Describe("mapRegistryToTargets", func() {
	It("enqueues a cross-namespace Target when a ReferenceGrant permits registry access", func() {
		registryNs := &corev1.Namespace{GenerateName: "map-registry-ns-"}
		Expect(k8sClient.Create(ctx, registryNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, registryNs)).To(Succeed()) })

		targetNs := &corev1.Namespace{GenerateName: "map-registry-target-"}
		Expect(k8sClient.Create(ctx, targetNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, targetNs)).To(Succeed()) })

		target := &solarv1alpha1.Target{
			Name: "my-target", Namespace: targetNs.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "shared-registry", Namespace: registryNs.Name},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		grant := &solarv1alpha1.ReferenceGrant{
			Name: "registry-grant", Namespace: registryNs.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "Target", Namespace: targetNs.Name},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Registry"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())

		reg := &solarv1alpha1.Registry{
			Name: "shared-registry", Namespace: registryNs.Name,
		}

		Eventually(func(g Gomega) {
			requests := targetReconciler.mapRegistryToTargets(ctx, reg)
			g.Expect(requests).To(ContainElement(reconcile.Request{
				Name: "my-target", Namespace: targetNs.Name,
			}))
		}, eventuallyTimeout).Should(Succeed())
	})

	It("enqueues Targets bound to the Registry via RegistryBinding", func() {
		registryNs := &corev1.Namespace{GenerateName: "map-rb-registry-"}
		Expect(k8sClient.Create(ctx, registryNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, registryNs)).To(Succeed()) })

		reg := &solarv1alpha1.Registry{
			Name: "bound-registry", Namespace: registryNs.Name,
			Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com"},
		}
		Expect(k8sClient.Create(ctx, reg)).To(Succeed())
		rb := &solarv1alpha1.RegistryBinding{
			Name: "rb-bound", Namespace: registryNs.Name,
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: "bound-target", Namespace: "user"},
				RegistryRef: corev1.LocalObjectReference{Name: "bound-registry"},
			},
		}
		Expect(k8sClient.Create(ctx, rb)).To(Succeed())

		Eventually(func() []reconcile.Request {
			return targetReconciler.mapRegistryToTargets(ctx, reg)
		}, eventuallyTimeout).Should(ContainElement(
			reconcile.Request{Namespace: "user", Name: "bound-target"},
		))
	})
})

var _ = Describe("mapReferenceGrantToTargets", func() {
	It("enqueues the Target namespace from a cross-namespace ReleaseBinding on ComponentVersion grant change", func() {
		providerNs := &corev1.Namespace{GenerateName: "cv-grant-provider-"}
		Expect(k8sClient.Create(ctx, providerNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, providerNs)).To(Succeed()) })

		targetNs := &corev1.Namespace{GenerateName: "cv-grant-target-"}
		Expect(k8sClient.Create(ctx, targetNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, targetNs)).To(Succeed()) })

		binding := &solarv1alpha1.ReleaseBinding{
			Name: "cv-grant-binding", Namespace: providerNs.Name,
			Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: "my-target", Namespace: targetNs.Name},
				ReleaseRef: corev1.LocalObjectReference{Name: "my-release"},
			},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		grant := &solarv1alpha1.ReferenceGrant{
			Name: "cv-grant", Namespace: providerNs.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "Release", Namespace: providerNs.Name},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "ComponentVersion"},
				},
			},
		}

		Eventually(func(g Gomega) {
			requests := targetReconciler.mapReferenceGrantToTargets(ctx, grant)
			g.Expect(requests).To(ConsistOf(reconcile.Request{
				Name: "my-target", Namespace: targetNs.Name,
			}))
		}, eventuallyTimeout).Should(Succeed())
	})

	It("enqueues the Targets in the grant namespace for a RegistryBinding grant", func() {
		targetNs := &corev1.Namespace{GenerateName: "rb-grant-target-"}
		Expect(k8sClient.Create(ctx, targetNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, targetNs)).To(Succeed()) })

		Expect(k8sClient.Create(ctx, &solarv1alpha1.Target{
			Name: "my-target", Namespace: targetNs.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "render-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		})).To(Succeed())

		grant := &solarv1alpha1.ReferenceGrant{
			Name: "rb-grant", Namespace: targetNs.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "RegistryBinding", Namespace: "provider"},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Target"},
				},
			},
		}

		Eventually(func(g Gomega) {
			g.Expect(targetReconciler.mapReferenceGrantToTargets(ctx, grant)).To(ContainElement(
				reconcile.Request{Namespace: targetNs.Name, Name: "my-target"},
			))
		}, eventuallyTimeout).Should(Succeed())
	})

	It("ignores grant subjects without a namespace", func() {
		grantNs := &corev1.Namespace{GenerateName: "empty-from-grant-"}
		Expect(k8sClient.Create(ctx, grantNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, grantNs)).To(Succeed()) })

		targetNs := &corev1.Namespace{GenerateName: "empty-from-target-"}
		Expect(k8sClient.Create(ctx, targetNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, targetNs)).To(Succeed()) })

		target := &solarv1alpha1.Target{
			Name: "my-target", Namespace: targetNs.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "shared-registry", Namespace: grantNs.Name},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		grant := &solarv1alpha1.ReferenceGrant{
			Name: "empty-from-grant", Namespace: grantNs.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "Target", Namespace: ""},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Registry"},
				},
			},
		}

		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(target), &solarv1alpha1.Target{})
		}, eventuallyTimeout).Should(Succeed())
		Consistently(func() []reconcile.Request {
			return targetReconciler.mapReferenceGrantToTargets(ctx, grant)
		}, "2s", "500ms").Should(BeEmpty())
	})

	It("enqueues the Target from a cross-namespace Registry grant change", func() {
		registryNs := &corev1.Namespace{GenerateName: "reg-grant-registry-"}
		Expect(k8sClient.Create(ctx, registryNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, registryNs)).To(Succeed()) })

		targetNs := &corev1.Namespace{GenerateName: "reg-grant-target-"}
		Expect(k8sClient.Create(ctx, targetNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, targetNs)).To(Succeed()) })

		target := &solarv1alpha1.Target{
			Name: "my-target", Namespace: targetNs.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "shared-registry", Namespace: registryNs.Name},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		Expect(k8sClient.Create(ctx, target)).To(Succeed())

		// Grant lives in the registry namespace and authorizes Targets in targetNs
		// to reference Registry resources there.
		grant := &solarv1alpha1.ReferenceGrant{
			Name: "registry-grant", Namespace: registryNs.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "Target", Namespace: targetNs.Name},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Registry"},
				},
			},
		}

		Eventually(func(g Gomega) {
			requests := targetReconciler.mapReferenceGrantToTargets(ctx, grant)
			g.Expect(requests).To(ConsistOf(reconcile.Request{
				Name: "my-target", Namespace: targetNs.Name,
			}))
		}, eventuallyTimeout).Should(Succeed())
	})
})

var _ = Describe("renderInputsTag", func() {
	noHosts := map[string]string{}

	It("is deterministic for the same input", func() {
		resolved := map[string]solarv1alpha1.ResolvedResourceAccess{
			"chart": {PullSecretName: "regcred"},
			"image": {PullSecretName: "other"},
		}
		// Repeat so that unsorted map iteration would show up.
		first := renderInputsTag("", resolved, noHosts)
		for range 50 {
			Expect(renderInputsTag("", resolved, noHosts)).To(Equal(first))
		}
	})

	It("changes when pull secrets change", func() {
		a := map[string]solarv1alpha1.ResolvedResourceAccess{
			"chart": {PullSecretName: "regcred"},
		}
		b := map[string]solarv1alpha1.ResolvedResourceAccess{
			"chart": {PullSecretName: "other"},
		}
		Expect(renderInputsTag("", a, noHosts)).NotTo(Equal(renderInputsTag("", b, noHosts)))
	})

	It("changes between empty and non-empty pull secrets", func() {
		empty := map[string]solarv1alpha1.ResolvedResourceAccess{
			"chart": {PullSecretName: ""},
		}
		nonEmpty := map[string]solarv1alpha1.ResolvedResourceAccess{
			"chart": {PullSecretName: "regcred"},
		}
		Expect(renderInputsTag("", empty, noHosts)).NotTo(Equal(renderInputsTag("", nonEmpty, noHosts)))
	})

	It("returns a consistent hash for empty resources", func() {
		empty := map[string]solarv1alpha1.ResolvedResourceAccess{}
		Expect(renderInputsTag("", empty, noHosts)).To(Equal(renderInputsTag("", empty, noHosts)))
	})

	It("changes when a binding for an unused host changes", func() {
		// The values template can call pullSecretFor on a host no resource in
		// this component uses. Without hashing the full lookup, such a change
		// would reuse the OCI tag and ChartExists would skip the re-push.
		resolved := map[string]solarv1alpha1.ResolvedResourceAccess{
			"chart": {PullSecretName: "regcred"},
		}
		before := map[string]string{"quay.io": ""}
		after := map[string]string{"quay.io": "quay-cred"}

		Expect(renderInputsTag("", resolved, before)).NotTo(Equal(renderInputsTag("", resolved, after)))
	})

	It("changes when the component ref gets a digest pin", func() {
		const ref = "https://ghcr.io/ns//opendefense.cloud/arc:v1"
		Expect(renderInputsTag(ref, nil, noHosts)).NotTo(Equal(renderInputsTag(ref+"@sha256:abc", nil, noHosts)))
	})

	It("changes when a resource tag gets a digest pin", func() {
		tagged := map[string]solarv1alpha1.ResolvedResourceAccess{"chart": {Tag: "v1"}}
		pinned := map[string]solarv1alpha1.ResolvedResourceAccess{"chart": {Tag: "@sha256:abc"}}
		Expect(renderInputsTag("", tagged, noHosts)).NotTo(Equal(renderInputsTag("", pinned, noHosts)))
	})

	It("changes when a resource's repository or insecure flag changes", func() {
		base := map[string]solarv1alpha1.ResolvedResourceAccess{"chart": {Repository: "a.io/chart", Tag: "v1"}}
		moved := map[string]solarv1alpha1.ResolvedResourceAccess{"chart": {Repository: "b.io/chart", Tag: "v1"}}
		insecure := map[string]solarv1alpha1.ResolvedResourceAccess{"chart": {Repository: "a.io/chart", Tag: "v1", Insecure: true}}
		Expect(renderInputsTag("", base, noHosts)).NotTo(Equal(renderInputsTag("", moved, noHosts)))
		Expect(renderInputsTag("", base, noHosts)).NotTo(Equal(renderInputsTag("", insecure, noHosts)))
	})
})

var _ = Describe("resolveResources", func() {
	resources := map[string]solarv1alpha1.ResourceAccess{
		"chart": {
			Repository: "registry.example.com/charts/my-chart",
			Tag:        "1.0.0",
			Insecure:   true,
		},
		"image": {
			Repository: "docker.io/library/nginx",
			Tag:        "1.25",
		},
	}

	Context("relaxed mode (strict=false)", func() {
		It("should populate PullSecretName when a matching host is found", func() {
			lookup := map[string]string{
				"registry.example.com": "my-pull-secret",
			}
			resolved, err := resolveResources(resources, lookup, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved).To(HaveLen(2))
			Expect(resolved["chart"].PullSecretName).To(Equal("my-pull-secret"))
			Expect(resolved["chart"].Repository).To(Equal("registry.example.com/charts/my-chart"))
			Expect(resolved["chart"].Tag).To(Equal("1.0.0"))
			Expect(resolved["chart"].Insecure).To(BeTrue())
		})

		It("should leave PullSecretName empty when no matching host is found", func() {
			lookup := map[string]string{
				"registry.example.com": "my-pull-secret",
			}
			resolved, err := resolveResources(resources, lookup, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved["image"].PullSecretName).To(BeEmpty())
		})

		It("should succeed with empty lookup", func() {
			resolved, err := resolveResources(resources, map[string]string{}, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved).To(HaveLen(2))
			Expect(resolved["chart"].PullSecretName).To(BeEmpty())
			Expect(resolved["image"].PullSecretName).To(BeEmpty())
		})

		It("should preserve Helm metadata", func() {
			res := map[string]solarv1alpha1.ResourceAccess{
				"chart": {
					Repository: "registry.example.com/charts/my-chart",
					Tag:        "1.0.0",
					Helm: &solarv1alpha1.HelmResourceMetadata{
						Name:       "my-chart",
						Version:    "1.0.0",
						AppVersion: "2.0.0",
					},
				},
			}
			resolved, err := resolveResources(res, map[string]string{}, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved["chart"].Helm).NotTo(BeNil())
			Expect(resolved["chart"].Helm.Name).To(Equal("my-chart"))
			Expect(resolved["chart"].Helm.AppVersion).To(Equal("2.0.0"))
		})
	})

	Context("strict mode (strict=true)", func() {
		It("should succeed when all hosts have matching bindings", func() {
			lookup := map[string]string{
				"registry.example.com": "my-pull-secret",
				"docker.io":            "docker-secret",
			}
			resolved, err := resolveResources(resources, lookup, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved["chart"].PullSecretName).To(Equal("my-pull-secret"))
			Expect(resolved["image"].PullSecretName).To(Equal("docker-secret"))
		})

		It("should return error when a host has no matching binding", func() {
			lookup := map[string]string{
				"registry.example.com": "my-pull-secret",
				// docker.io is missing
			}
			_, err := resolveResources(resources, lookup, true)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no RegistryBinding for host"))
			Expect(err.Error()).To(ContainSubstring("docker.io"))
		})

		It("should return error with empty lookup", func() {
			_, err := resolveResources(resources, map[string]string{}, true)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no RegistryBinding for host"))
		})
	})
})

var _ = Describe("resolveReleaseConflicts", func() {
	makeRI := func(bindingKey, name, uniqueName string, priority int32, relLabels map[string]string, antiAffinity *metav1.LabelSelector, cv *solarv1alpha1.ComponentVersion) releaseInfo {
		bindingNamespace, bindingName, _ := strings.Cut(bindingKey, "/")

		return releaseInfo{
			bindingKey:       bindingKey,
			bindingNamespace: bindingNamespace,
			bindingName:      bindingName,
			name:             name,
			cv:               cv,
			release: &solarv1alpha1.Release{
				Name:   name,
				Labels: relLabels,
				Spec: solarv1alpha1.ReleaseSpec{
					UniqueName:   uniqueName,
					Priority:     priority,
					AntiAffinity: antiAffinity,
				},
			},
		}
	}

	makeCV := func(componentName string) *solarv1alpha1.ComponentVersion {
		return &solarv1alpha1.ComponentVersion{
			Spec: solarv1alpha1.ComponentVersionSpec{
				ComponentName: componentName,
			},
		}
	}

	It("returns nil for nil input", func() {
		accepted, skipped := resolveReleaseConflicts(nil)
		Expect(accepted).To(BeNil())
		Expect(skipped).To(BeNil())
	})

	It("deduplicates releases with empty uniqueName using the component name from the CV", func() {
		low := makeRI("ns/binding-low", "rel-low", "", 1, nil, nil, makeCV("kyverno"))
		high := makeRI("ns/binding-high", "rel-high", "", 5, nil, nil, makeCV("kyverno"))
		accepted, skipped := resolveReleaseConflicts([]releaseInfo{low, high})
		Expect(accepted).To(HaveLen(1))
		Expect(accepted[0].name).To(Equal("rel-high"))
		Expect(skipped).To(HaveLen(1))
		Expect(skipped[0].message).To(ContainSubstring("ns/binding-low"))
		Expect(skipped[0].message).To(ContainSubstring("kyverno"))
	})

	Context("uniqueName deduplication", func() {
		It("keeps the release with the higher priority", func() {
			low := makeRI("ns/binding-low", "rel-low", "kyverno", 1, nil, nil, nil)
			high := makeRI("ns/binding-high", "rel-high", "kyverno", 5, nil, nil, nil)
			accepted, skipped := resolveReleaseConflicts([]releaseInfo{low, high})
			Expect(accepted).To(HaveLen(1))
			Expect(accepted[0].name).To(Equal("rel-high"))
			Expect(skipped).To(HaveLen(1))
			Expect(skipped[0].message).To(ContainSubstring("ns/binding-low"))
			Expect(skipped[0].message).To(ContainSubstring("kyverno"))
			Expect(skipped[0].bindingNamespace).To(Equal("ns"))
			Expect(skipped[0].bindingName).To(Equal("binding-low"))
			Expect(skipped[0].uniqueName).To(Equal("kyverno"))
		})

		It("uses namespace-qualified bindingKey as tiebreaker for equal priority", func() {
			a := makeRI("ns-a/binding-alpha", "rel-a", "kyverno", 0, nil, nil, nil)
			b := makeRI("ns-z/binding-zeta", "rel-b", "kyverno", 0, nil, nil, nil)
			// pass b before a to verify sort is not input-order-dependent
			accepted, skipped := resolveReleaseConflicts([]releaseInfo{b, a})
			Expect(accepted).To(HaveLen(1))
			Expect(accepted[0].bindingKey).To(Equal("ns-a/binding-alpha"))
			Expect(skipped).To(HaveLen(1))
			Expect(skipped[0].message).To(ContainSubstring("ns-z/binding-zeta"))
		})
	})

	Context("anti-affinity", func() {
		It("blocks a release whose anti-affinity matches an already-accepted release", func() {
			// istio comes first (higher priority), gets accepted
			istio := makeRI("ns/binding-istio", "istio", "istio", 10,
				map[string]string{"solar.opendefense.cloud/category": "service-mesh"}, nil, nil)
			// linkerd declares anti-affinity against any service-mesh release
			linkerd := makeRI("ns/binding-linkerd", "linkerd", "linkerd", 5, nil,
				&metav1.LabelSelector{
					MatchLabels: map[string]string{"solar.opendefense.cloud/category": "service-mesh"},
				}, nil)
			accepted, skipped := resolveReleaseConflicts([]releaseInfo{istio, linkerd})
			Expect(accepted).To(HaveLen(1))
			Expect(accepted[0].name).To(Equal("istio"))
			Expect(skipped).To(HaveLen(1))
			Expect(skipped[0].message).To(ContainSubstring("ns/binding-linkerd"))
			Expect(skipped[0].bindingName).To(Equal("binding-linkerd"))
			Expect(skipped[0].uniqueName).To(Equal("linkerd"))
			Expect(skipped[0].message).To(ContainSubstring("anti-affinity"))
		})

		It("blocks a lower-priority release when a higher-priority release declares anti-affinity against it", func() {
			// A has higher priority and declares anti-affinity against releases labelled "service-mesh".
			// B has that label but no anti-affinity of its own.
			// A is accepted first; B should be blocked by A's anti-affinity.
			a := makeRI("ns/binding-a", "rel-a", "", 10, nil,
				&metav1.LabelSelector{
					MatchLabels: map[string]string{"solar.opendefense.cloud/category": "service-mesh"},
				}, makeCV("rel-a"))
			b := makeRI("ns/binding-b", "rel-b", "", 5,
				map[string]string{"solar.opendefense.cloud/category": "service-mesh"}, nil, makeCV("rel-b"))
			accepted, skipped := resolveReleaseConflicts([]releaseInfo{a, b})
			Expect(accepted).To(HaveLen(1))
			Expect(accepted[0].name).To(Equal("rel-a"))
			Expect(skipped).To(HaveLen(1))
			Expect(skipped[0].message).To(ContainSubstring("ns/binding-b"))
			Expect(skipped[0].message).To(ContainSubstring("anti-affinity"))
		})

		It("accepts a release when no other release matches its anti-affinity", func() {
			ri := makeRI("ns/binding-a", "rel-a", "", 0, nil,
				&metav1.LabelSelector{
					MatchLabels: map[string]string{"solar.opendefense.cloud/category": "service-mesh"},
				}, makeCV("rel-a"))
			accepted, skipped := resolveReleaseConflicts([]releaseInfo{ri})
			Expect(accepted).To(HaveLen(1))
			Expect(skipped).To(BeEmpty())
		})

		It("skips a release with an invalid anti-affinity selector", func() {
			ri := makeRI("ns/binding-invalid", "rel-invalid", "", 0, nil,
				&metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{Key: "k", Operator: "InvalidOp", Values: []string{"v"}},
					},
				}, makeCV("rel-invalid"))
			accepted, skipped := resolveReleaseConflicts([]releaseInfo{ri})
			Expect(accepted).To(BeEmpty())
			Expect(skipped).To(HaveLen(1))
			Expect(skipped[0].message).To(ContainSubstring("ns/binding-invalid"))
			Expect(skipped[0].message).To(ContainSubstring("invalid"))
		})
	})
})

var _ = Describe("buildBootstrapInput", func() {
	target := &solarv1alpha1.Target{
		Name: "target", Namespace: "some-ns",
	}

	makeRelease := func(uniqueName string) *solarv1alpha1.Release {
		return &solarv1alpha1.Release{
			Name: "my-release",
			Spec: solarv1alpha1.ReleaseSpec{UniqueName: uniqueName},
		}
	}

	makeCVFor := func(componentName string) *solarv1alpha1.ComponentVersion {
		return &solarv1alpha1.ComponentVersion{
			Spec: solarv1alpha1.ComponentVersionSpec{
				ComponentName: componentName,
			},
		}
	}

	It("returns an error when uniqueName is empty (resolveReleaseConflicts was not called)", func() {
		releases := []releaseInfo{{name: "my-release", chartURL: "registry.example.com/ns/my-release:v1.0.0"}}
		_, err := buildBootstrapInput(target, releases, "", false)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty uniqueName"))
	})

	It("both same-named cross-namespace releases appear after resolveReleaseConflicts populates uniqueName", func() {
		// Two releases with the same K8s object name from different namespaces.
		// No UniqueName set — the resolver must derive it from the CV component name.
		releases := []releaseInfo{
			{
				name:       "my-release",
				bindingKey: "ns-a/binding-a",
				release:    makeRelease(""),
				cv:         makeCVFor("component-a"),
				chartURL:   "registry.example.com/ns-a/my-release:v1.0.0",
			},
			{
				name:       "my-release",
				bindingKey: "ns-b/binding-b",
				release:    makeRelease(""),
				cv:         makeCVFor("component-b"),
				chartURL:   "registry.example.com/ns-b/my-release:v1.0.0",
			},
		}

		resolved, skipped := resolveReleaseConflicts(releases)
		Expect(skipped).To(BeEmpty())
		// Confirm the resolver derived uniqueName from the CV component name.
		resolvedUniqueNames := []string{resolved[0].uniqueName, resolved[1].uniqueName}
		Expect(resolvedUniqueNames).To(ConsistOf("component-a", "component-b"))

		input, err := buildBootstrapInput(target, resolved, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(input.Releases).To(HaveLen(2), "both releases must appear; same ri.name must not cause a collision")
		Expect(input.Releases).To(HaveKey("component-a"))
		Expect(input.Releases).To(HaveKey("component-b"))
	})

	It("gracefully handles chartURL with oci:// prefix and explicit port", func() {
		releases := []releaseInfo{{
			name:       "my-release",
			uniqueName: "uniq-release",
			chartURL:   "oci://zot.zot.svc.cluster.local:5000/solar-system/solar-system/release-ocm-demo-release:v0.0.2-ec0e3b98",
		}}
		input, err := buildBootstrapInput(target, releases, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(input.Releases).To(HaveLen(1))
		Expect(input.Releases).To(HaveKey("uniq-release"))
		Expect(input.Releases["uniq-release"].Tag).To(Equal("v0.0.2-ec0e3b98"))
		Expect(input.Releases["uniq-release"].Repository).To(Equal("zot.zot.svc.cluster.local:5000/solar-system/solar-system/release-ocm-demo-release"))
	})

	It("sets insecure=true on all releases when insecure argument is true", func() {
		releases := []releaseInfo{{
			name:       "my-release",
			uniqueName: "uniq-release",
			chartURL:   "oci://registry.example.com/ns/my-release:v1.0.0",
		}}
		input, err := buildBootstrapInput(target, releases, "pull-secret", true)
		Expect(err).NotTo(HaveOccurred())
		Expect(input.Releases).To(HaveLen(1))
		Expect(input.Releases["uniq-release"].Insecure).To(BeTrue())
	})

	It("sets insecure=false on all releases when insecure argument is false", func() {
		releases := []releaseInfo{{
			name:       "my-release",
			uniqueName: "uniq-release",
			chartURL:   "oci://registry.example.com/ns/my-release:v1.0.0",
		}}
		input, err := buildBootstrapInput(target, releases, "pull-secret", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(input.Releases).To(HaveLen(1))
		Expect(input.Releases["uniq-release"].Insecure).To(BeFalse())
	})
})

var _ = Describe("resolveComponentSource", func() {
	var (
		sourceNs *corev1.Namespace
		cv       *solarv1alpha1.ComponentVersion
	)

	BeforeEach(func() {
		sourceNs = &corev1.Namespace{GenerateName: "comp-source-"}
		Expect(k8sClient.Create(ctx, sourceNs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, sourceNs)).To(Succeed()) })

		cv = &solarv1alpha1.ComponentVersion{
			Name: "demo-v1-0-0", Namespace: sourceNs.Name,
			Spec: solarv1alpha1.ComponentVersionSpec{
				Tag: "v1.0.0",
			},
		}
	})

	setSource := func(ocmName string) {
		cv.Spec.ComponentName = ocmName
		cv.Spec.Scheme = "https"
		cv.Spec.Registry = "registry.example.com"
		cv.Spec.Repository = "components/opendefense.cloud/demo"
	}

	createRegistryIn := func(namespace, hostname string, secretRef *corev1.LocalObjectReference) {
		reg := &solarv1alpha1.Registry{
			Name: "source-registry", Namespace: namespace,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       hostname,
				SolarSecretRef: secretRef,
			},
		}
		Expect(k8sClient.Create(ctx, reg)).To(Succeed())
	}

	createRegistry := func(hostname string, secretRef *corev1.LocalObjectReference) {
		createRegistryIn(sourceNs.Name, hostname, secretRef)
	}

	It("returns the OCM ref and the source registry's secret", func() {
		setSource("opendefense.cloud/demo")
		createRegistry("registry.example.com", &corev1.LocalObjectReference{Name: "source-creds"})

		ref, secretRef, err := targetReconciler.resolveComponentSource(ctx, cv, sourceNs.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ref).To(Equal("https://registry.example.com/components//opendefense.cloud/demo:v1.0.0"))
		Expect(secretRef).NotTo(BeNil())
		Expect(secretRef.Name).To(Equal("source-creds"))
	})

	It("matches the registry hostname case-insensitively", func() {
		setSource("opendefense.cloud/demo")
		createRegistry("Registry.Example.COM", &corev1.LocalObjectReference{Name: "source-creds"})

		// resolveComponentSource reads via the informer cache, so the objects
		// created above may not be visible synchronously.
		Eventually(func(g Gomega) {
			_, secretRef, err := targetReconciler.resolveComponentSource(ctx, cv, sourceNs.Name)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(secretRef).NotTo(BeNil())
		}, eventuallyTimeout).Should(Succeed())
	})

	It("returns the ref with no secret when no Registry matches", func() {
		setSource("opendefense.cloud/demo")

		ref, secretRef, err := targetReconciler.resolveComponentSource(ctx, cv, sourceNs.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ref).NotTo(BeEmpty())
		Expect(secretRef).To(BeNil())
	})

	It("returns an empty ref for a ComponentVersion without componentName", func() {
		setSource("")

		ref, secretRef, err := targetReconciler.resolveComponentSource(ctx, cv, sourceNs.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ref).To(BeEmpty())
		Expect(secretRef).To(BeNil())
	})

	It("derives the dedup key from the sanitized component name", func() {
		long := "example.com/" + strings.Repeat("very-long-component-segment/", 4) + "app"
		cv.Spec.ComponentName = long
		rel := &solarv1alpha1.Release{}
		Expect(effectiveUniqueName(rel, cv)).To(Equal(naming.SanitizeWithHash(long)))
		cv.Spec.ComponentName = "opendefense.cloud/demo"
		Expect(effectiveUniqueName(rel, cv)).To(Equal("opendefense-cloud-demo"))
	})

	Context("when the ComponentVersion lives in another namespace than the Target", func() {
		var renderNs *corev1.Namespace

		BeforeEach(func() {
			renderNs = &corev1.Namespace{GenerateName: "comp-render-"}
			Expect(k8sClient.Create(ctx, renderNs)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, renderNs)).To(Succeed()) })
		})

		It("resolves the secret from the render namespace, not the component's", func() {
			setSource("opendefense.cloud/demo")
			createRegistry("registry.example.com", &corev1.LocalObjectReference{Name: "catalog-only-creds"})
			createRegistryIn(renderNs.Name, "registry.example.com", &corev1.LocalObjectReference{Name: "render-ns-creds"})

			// resolveComponentSource reads via the informer cache, so the objects
			// created above may not be visible synchronously.
			Eventually(func(g Gomega) {
				ref, secretRef, err := targetReconciler.resolveComponentSource(ctx, cv, renderNs.Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ref).To(Equal("https://registry.example.com/components//opendefense.cloud/demo:v1.0.0"))
				g.Expect(secretRef).NotTo(BeNil())
				// The RenderTask, and so the render Job, lives in renderNs — a Pod
				// cannot mount catalog-only-creds from sourceNs.
				g.Expect(secretRef.Name).To(Equal("render-ns-creds"))
			}, eventuallyTimeout).Should(Succeed())
		})

		It("reads anonymously when only the component's namespace has a Registry", func() {
			setSource("opendefense.cloud/demo")
			createRegistry("registry.example.com", &corev1.LocalObjectReference{Name: "catalog-only-creds"})

			ref, secretRef, err := targetReconciler.resolveComponentSource(ctx, cv, renderNs.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(ref).NotTo(BeEmpty())
			Expect(secretRef).To(BeNil(), "must not name a Secret that does not exist in the render namespace")
		})
	})
})

var _ = Describe("TargetController cross-namespace RegistryBinding", Ordered, func() {
	var providerNs *corev1.Namespace

	BeforeAll(func() {
		providerNs = &corev1.Namespace{GenerateName: "provider-"}
		Expect(k8sClient.Create(ctx, providerNs)).To(Succeed())
	})

	AfterAll(func() {
		Expect(k8sClient.Delete(ctx, providerNs)).To(Succeed())
	})

	// setup creates render registry, component version, release, Target and a
	// same-namespace ReleaseBinding in ns. The chart resource host is example.com.
	setup := func(targetName string) {
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
			Name: "xrb-render-registry", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       "registry.example.com",
				SolarSecretRef: &corev1.LocalObjectReference{Name: "registry-credentials"},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.ComponentVersion{
			Name: "xrb-cv", Namespace: ns.Name,
			Spec: solarv1alpha1.ComponentVersionSpec{
				ComponentName: "xrb-comp",
				Tag:           "v1.0.0",
				Resources: map[string]solarv1alpha1.ResourceAccess{
					"chart": {Repository: "example.com/resources/chart", Tag: "1.0.0"},
				},
				Entrypoint: solarv1alpha1.Entrypoint{ResourceName: "chart", Type: solarv1alpha1.EntrypointTypeHelm},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Release{
			Name: "xrb-release", Namespace: ns.Name,
			Spec: solarv1alpha1.ReleaseSpec{
				ComponentVersionRef: solarv1alpha1.ObjectReference{Name: "xrb-cv"},
				UniqueName:          "xrb-component",
				Values:              runtime.RawExtension{Raw: []byte(`{}`)},
				TargetNamespace:     new("app-namespace"),
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Target{
			Name: targetName, Namespace: ns.Name,
			Spec: solarv1alpha1.TargetSpec{
				RenderRegistryRef: solarv1alpha1.ObjectReference{Name: "xrb-render-registry"},
				Userdata:          runtime.RawExtension{Raw: []byte(`{}`)},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.ReleaseBinding{
			Name: "xrb-binding", Namespace: ns.Name,
			Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: targetName},
				ReleaseRef: corev1.LocalObjectReference{Name: "xrb-release"},
			},
		})).To(Succeed())
	}

	// providerBinding creates a Registry for example.com plus a RegistryBinding in
	// the provider namespace pointing at ns/targetName. Names must be unique per
	// spec, providerNs is shared by the whole suite.
	providerBinding := func(name, targetName, pullSecret string) {
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
			Name: name, Namespace: providerNs.Name,
			Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: pullSecret},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.RegistryBinding{
			Name: name, Namespace: providerNs.Name,
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: targetName, Namespace: ns.Name},
				RegistryRef: corev1.LocalObjectReference{Name: name},
			},
		})).To(Succeed())
	}

	grant := func(name, kind, fromNamespace string) *solarv1alpha1.ReferenceGrant {
		return &solarv1alpha1.ReferenceGrant{
			Name: name, Namespace: ns.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{{Group: solarGroup, Kind: kind, Namespace: fromNamespace}},
				To:   []solarv1alpha1.ReferenceGrantToTarget{{Group: solarGroup, Kind: "Target"}},
			},
		}
	}

	pullSecret := func(targetName string) func(g Gomega) string {
		return func(g Gomega) string {
			rt := &solarv1alpha1.RenderTask{}
			rtName := releaseRenderTaskName(ns.Name, "xrb-release", targetName, 1)
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: rtName, Namespace: ns.Name}, rt)).To(Succeed())

			return rt.Spec.RendererConfig.ReleaseConfig.Input.Resources["chart"].PullSecretName
		}
	}

	It("uses the pull secret of a granted cross-namespace RegistryBinding", func() {
		// Two grants for the same provider namespace: the binding still counts once.
		Expect(k8sClient.Create(ctx, grant("xrb1-grant-a", "RegistryBinding", providerNs.Name))).To(Succeed())
		Expect(k8sClient.Create(ctx, grant("xrb1-grant-b", "RegistryBinding", providerNs.Name))).To(Succeed())
		providerBinding("xrb1", "xrb1-target", "provider-creds")
		setup("xrb1-target")

		Eventually(pullSecret("xrb1-target"), eventuallyTimeout).Should(Equal("provider-creds"))
	})

	It("ignores a cross-namespace RegistryBinding without a ReferenceGrant", func() {
		providerBinding("xrb2", "xrb2-target", "provider-creds")
		setup("xrb2-target")

		Eventually(pullSecret("xrb2-target"), eventuallyTimeout).Should(BeEmpty())
		Consistently(pullSecret("xrb2-target"), "3s", "500ms").Should(BeEmpty())
	})

	It("ignores a RegistryBinding grant without a namespace", func() {
		// An empty from.namespace must not act as a wildcard over all namespaces.
		Expect(k8sClient.Create(ctx, grant("xrb8-grant", "RegistryBinding", ""))).To(Succeed())
		providerBinding("xrb8", "xrb8-target", "provider-creds")
		setup("xrb8-target")

		Eventually(pullSecret("xrb8-target"), eventuallyTimeout).Should(BeEmpty())
		Consistently(pullSecret("xrb8-target"), "3s", "500ms").Should(BeEmpty())
	})

	It("does not treat a ReleaseBinding grant as a RegistryBinding grant", func() {
		Expect(k8sClient.Create(ctx, grant("xrb3-grant", "ReleaseBinding", providerNs.Name))).To(Succeed())
		providerBinding("xrb3", "xrb3-target", "provider-creds")
		setup("xrb3-target")

		Eventually(pullSecret("xrb3-target"), eventuallyTimeout).Should(BeEmpty())
		Consistently(pullSecret("xrb3-target"), "3s", "500ms").Should(BeEmpty())
	})

	It("reports a conflict when same- and cross-namespace bindings disagree on the pull secret", func() {
		Expect(k8sClient.Create(ctx, grant("xrb4-grant", "RegistryBinding", providerNs.Name))).To(Succeed())
		providerBinding("xrb4", "xrb4-target", "provider-creds")
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
			Name: "xrb4-tenant", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "tenant-creds"},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.RegistryBinding{
			Name: "xrb4-tenant", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: "xrb4-target"},
				RegistryRef: corev1.LocalObjectReference{Name: "xrb4-tenant"},
			},
		})).To(Succeed())
		setup("xrb4-target")

		Eventually(func(g Gomega) {
			t := &solarv1alpha1.Target{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "xrb4-target", Namespace: ns.Name}, t)).To(Succeed())
			cond := apimeta.FindStatusCondition(t.Status.Conditions, ConditionTypeReleasesRendered)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Reason).To(Equal(ReasonRegistryBindingConflict))
			g.Expect(cond.Message).To(ContainSubstring(ns.Name + "/xrb4-tenant"))
			g.Expect(cond.Message).To(ContainSubstring(providerNs.Name + "/xrb4"))
		}, eventuallyTimeout).Should(Succeed())
	})

	It("merges same- and cross-namespace bindings with the same pull secret", func() {
		Expect(k8sClient.Create(ctx, grant("xrb5-grant", "RegistryBinding", providerNs.Name))).To(Succeed())
		providerBinding("xrb5", "xrb5-target", "shared-creds")
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
			Name: "xrb5-tenant", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "shared-creds"},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.RegistryBinding{
			Name: "xrb5-tenant", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: "xrb5-target"},
				RegistryRef: corev1.LocalObjectReference{Name: "xrb5-tenant"},
			},
		})).To(Succeed())
		setup("xrb5-target")

		Eventually(pullSecret("xrb5-target"), eventuallyTimeout).Should(Equal("shared-creds"))
	})

	It("does not double-count a same-namespace binding when the grant also names the Target's namespace", func() {
		// Self-grant: from.namespace == target namespace. With the lenient same-ns rule a
		// binding with targetRef.namespace == ns would otherwise be listed twice. Two
		// copies with the same secret would merge silently, so give the binding's
		// Registry a unique secret and assert the render succeeds with it.
		Expect(k8sClient.Create(ctx, grant("xrb6-self-grant", "RegistryBinding", ns.Name))).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
			Name: "xrb6-tenant", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "self-creds"},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.RegistryBinding{
			Name: "xrb6-tenant", Namespace: ns.Name,
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: "xrb6-target", Namespace: ns.Name},
				RegistryRef: corev1.LocalObjectReference{Name: "xrb6-tenant"},
			},
		})).To(Succeed())
		setup("xrb6-target")

		Eventually(pullSecret("xrb6-target"), eventuallyTimeout).Should(Equal("self-creds"))
		Expect(targetReconciler.collectRegistryBindings(ctx, &solarv1alpha1.Target{
			Name: "xrb6-target", Namespace: ns.Name,
		})).To(HaveLen(1))
	})

	It("returns collected bindings sorted by name", func() {
		for _, name := range []string{"xrb9-b", "xrb9-a"} {
			Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
				Name: name, Namespace: ns.Name,
				Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: name},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, &solarv1alpha1.RegistryBinding{
				Name: name, Namespace: ns.Name,
				Spec: solarv1alpha1.RegistryBindingSpec{
					TargetRef:   solarv1alpha1.ObjectReference{Name: "xrb9-target"},
					RegistryRef: corev1.LocalObjectReference{Name: name},
				},
			})).To(Succeed())
		}

		Eventually(func(g Gomega) []string {
			bindings, err := targetReconciler.collectRegistryBindings(ctx, &solarv1alpha1.Target{Name: "xrb9-target", Namespace: ns.Name})
			g.Expect(err).NotTo(HaveOccurred())
			names := make([]string, 0, len(bindings))
			for _, rb := range bindings {
				names = append(names, rb.Name)
			}

			return names
		}, eventuallyTimeout).Should(Equal([]string{"xrb9-a", "xrb9-b"}))

		// A single poll can match by chance, so repeat to catch unsorted output.
		for range 20 {
			bindings, err := targetReconciler.collectRegistryBindings(ctx, &solarv1alpha1.Target{Name: "xrb9-target", Namespace: ns.Name})
			Expect(err).NotTo(HaveOccurred())
			Expect(bindings).To(HaveLen(2))
			Expect([]string{bindings[0].Name, bindings[1].Name}).To(Equal([]string{"xrb9-a", "xrb9-b"}))
		}
	})

	It("resolves an empty targetRef.namespace to the binding's own namespace", func() {
		Expect(k8sClient.Create(ctx, grant("xrb10-grant", "RegistryBinding", providerNs.Name))).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.Registry{
			Name: "xrb10", Namespace: providerNs.Name,
			Spec: solarv1alpha1.RegistrySpec{Hostname: "example.com", TargetPullSecretName: "provider-creds"},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &solarv1alpha1.RegistryBinding{
			Name: "xrb10", Namespace: providerNs.Name,
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef:   solarv1alpha1.ObjectReference{Name: "xrb10-target"},
				RegistryRef: corev1.LocalObjectReference{Name: "xrb10"},
			},
		})).To(Succeed())
		setup("xrb10-target")

		Eventually(pullSecret("xrb10-target"), eventuallyTimeout).Should(BeEmpty())
		Consistently(pullSecret("xrb10-target"), "3s", "500ms").Should(BeEmpty())
	})

	It("ignores a RegistryBinding grant with the wrong group", func() {
		Expect(k8sClient.Create(ctx, &solarv1alpha1.ReferenceGrant{
			Name: "xrb11-grant", Namespace: ns.Name,
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{{Group: "example.com", Kind: "RegistryBinding", Namespace: providerNs.Name}},
				To:   []solarv1alpha1.ReferenceGrantToTarget{{Group: solarGroup, Kind: "Target"}},
			},
		})).To(Succeed())
		providerBinding("xrb11", "xrb11-target", "provider-creds")
		setup("xrb11-target")

		Eventually(pullSecret("xrb11-target"), eventuallyTimeout).Should(BeEmpty())
		Consistently(pullSecret("xrb11-target"), "3s", "500ms").Should(BeEmpty())
	})

	It("re-renders when the ReferenceGrant is added and removed", func() {
		providerBinding("xrb7", "xrb7-target", "provider-creds")
		setup("xrb7-target")
		Eventually(pullSecret("xrb7-target"), eventuallyTimeout).Should(BeEmpty())

		g := grant("xrb7-grant", "RegistryBinding", providerNs.Name)
		Expect(k8sClient.Create(ctx, g)).To(Succeed())
		Eventually(pullSecret("xrb7-target"), eventuallyTimeout).Should(Equal("provider-creds"))

		Expect(k8sClient.Delete(ctx, g)).To(Succeed())
		Eventually(pullSecret("xrb7-target"), eventuallyTimeout).Should(BeEmpty())
	})
})

var _ = Describe("mapRegistryBindingToTarget", func() {
	It("enqueues the Target in targetRef.namespace when set", func() {
		rb := &solarv1alpha1.RegistryBinding{
			Name: "rb", Namespace: "provider",
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef: solarv1alpha1.ObjectReference{Name: "my-target", Namespace: "user"},
			},
		}
		Expect(targetReconciler.mapRegistryBindingToTarget(ctx, rb)).To(ConsistOf(
			reconcile.Request{Namespace: "user", Name: "my-target"},
		))
	})

	It("enqueues the Target in the binding's namespace when targetRef.namespace is empty", func() {
		rb := &solarv1alpha1.RegistryBinding{
			Name: "rb", Namespace: "provider",
			Spec: solarv1alpha1.RegistryBindingSpec{
				TargetRef: solarv1alpha1.ObjectReference{Name: "my-target"},
			},
		}
		Expect(targetReconciler.mapRegistryBindingToTarget(ctx, rb)).To(ConsistOf(
			reconcile.Request{Namespace: "provider", Name: "my-target"},
		))
	})
})
