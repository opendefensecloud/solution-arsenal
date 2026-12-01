// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

// TestUnprotectIfUnreferencedConfirmsUncached covers a Profile reconciling while its cache
// has not yet seen a Profile or ReleaseBinding that was just created for another Release.
// The cache client lacks the new referrer, the APIReader has it: the Release must stay protected.
func TestUnprotectIfUnreferencedConfirmsUncached(t *testing.T) {
	t.Parallel()

	newRelease := func() *solarv1alpha1.Release {
		return &solarv1alpha1.Release{
			Name:       "x",
			Namespace:  "ns",
			Finalizers: []string{releaseRefFinalizer},
		}
	}
	// The reconciling Profile, already moved away from Release x.
	reconciling := &solarv1alpha1.Profile{
		Name:      "a",
		Namespace: "ns",
		Spec:      solarv1alpha1.ProfileSpec{ReleaseRef: corev1.LocalObjectReference{Name: "y"}},
	}

	newClient := func(t *testing.T, objs ...client.Object) client.Client {
		t.Helper()

		return fake.NewClientBuilder().
			WithScheme(newEnsureRenderArtifactScheme(t)).
			WithObjects(objs...).
			WithIndex(&solarv1alpha1.Profile{}, indexProfileByReleaseName, func(obj client.Object) []string {
				return []string{obj.(*solarv1alpha1.Profile).Spec.ReleaseRef.Name}
			}).
			WithIndex(&solarv1alpha1.ReleaseBinding{}, indexReleaseBindingReleaseName, func(obj client.Object) []string {
				return []string{obj.(*solarv1alpha1.ReleaseBinding).Spec.ReleaseRef.Name}
			}).
			Build()
	}

	for name, referrer := range map[string]client.Object{
		"unowned ReleaseBinding": &solarv1alpha1.ReleaseBinding{
			Name:      "manual",
			Namespace: "ns",
			Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: "t"},
				ReleaseRef: corev1.LocalObjectReference{Name: "x"},
			},
		},
		"other Profile": &solarv1alpha1.Profile{
			Name:      "b",
			Namespace: "ns",
			Spec:      solarv1alpha1.ProfileSpec{ReleaseRef: corev1.LocalObjectReference{Name: "x"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cached := newClient(t, newRelease(), reconciling.DeepCopy())
			api := newClient(t, newRelease(), reconciling.DeepCopy(), referrer.DeepCopyObject().(client.Object))
			r := &ProfileReconciler{Client: cached, APIReader: api}

			if err := r.unprotectIfUnreferenced(t.Context(), reconciling, newRelease()); err != nil {
				t.Fatalf("unprotectIfUnreferenced: %v", err)
			}

			got := &solarv1alpha1.Release{}
			if err := cached.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "x"}, got); err != nil {
				t.Fatalf("get Release: %v", err)
			}
			if !slices.Contains(got.Finalizers, releaseRefFinalizer) {
				t.Fatalf("release-ref dropped although the API still has a %s referencing the Release", name)
			}
		})
	}

	t.Run("unreferenced in the API too", func(t *testing.T) {
		t.Parallel()

		cached := newClient(t, newRelease(), reconciling.DeepCopy())
		api := newClient(t, newRelease(), reconciling.DeepCopy())
		r := &ProfileReconciler{Client: cached, APIReader: api}

		if err := r.unprotectIfUnreferenced(t.Context(), reconciling, newRelease()); err != nil {
			t.Fatalf("unprotectIfUnreferenced: %v", err)
		}

		got := &solarv1alpha1.Release{}
		if err := cached.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "x"}, got); err != nil {
			t.Fatalf("get Release: %v", err)
		}
		if slices.Contains(got.Finalizers, releaseRefFinalizer) {
			t.Fatal("release-ref kept although nothing references the Release")
		}
	})
}
