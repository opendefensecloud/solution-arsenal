// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

// TestProtectionConfirmsUncached covers a Release being deleted while the cache has not yet
// seen a Profile or ReleaseBinding that was just created for it. The cache client lacks the
// referrer, the APIReader has it: the Release must stay protected.
func TestProtectionConfirmsUncached(t *testing.T) {
	t.Parallel()

	var releases protection
	for _, p := range protections() {
		if p.kind == "Release" {
			releases = p
		}
	}
	key := client.ObjectKey{Namespace: "ns", Name: "x"}
	newRelease := func() *solarv1alpha1.Release {
		now := metav1.Now()

		return &solarv1alpha1.Release{
			Name:              key.Name,
			Namespace:         key.Namespace,
			Finalizers:        []string{releaseRefFinalizer},
			DeletionTimestamp: &now,
		}
	}
	newClient := func(t *testing.T, objs ...client.Object) client.Client {
		t.Helper()

		return fake.NewClientBuilder().WithScheme(newEnsureRenderArtifactScheme(t)).WithObjects(objs...).Build()
	}

	for name, referrer := range map[string]client.Object{
		"ReleaseBinding": &solarv1alpha1.ReleaseBinding{
			Name:      "manual",
			Namespace: key.Namespace,
			Spec: solarv1alpha1.ReleaseBindingSpec{
				TargetRef:  solarv1alpha1.ObjectReference{Name: "t"},
				ReleaseRef: corev1.LocalObjectReference{Name: key.Name},
			},
		},
		"Profile": &solarv1alpha1.Profile{
			Name:      "b",
			Namespace: key.Namespace,
			Spec:      solarv1alpha1.ProfileSpec{ReleaseRef: corev1.LocalObjectReference{Name: key.Name}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cached := newClient(t, newRelease())
			r := &ProtectionReconciler{Client: cached, APIReader: newClient(t, newRelease(), referrer)}
			if _, err := r.reconcile(t.Context(), releases, key); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			if err := cached.Get(t.Context(), key, &solarv1alpha1.Release{}); err != nil {
				t.Fatalf("Release released although the API still has a %s referencing it: %v", name, err)
			}
		})
	}

	t.Run("unreferenced in the API too", func(t *testing.T) {
		t.Parallel()

		cached := newClient(t, newRelease())
		r := &ProtectionReconciler{Client: cached, APIReader: newClient(t, newRelease())}
		if _, err := r.reconcile(t.Context(), releases, key); err != nil {
			t.Fatalf("reconcile: %v", err)
		}

		// The fake client removes an object being deleted once its last finalizer is gone.
		if err := cached.Get(t.Context(), key, &solarv1alpha1.Release{}); !apierrors.IsNotFound(err) {
			t.Fatalf("Release kept although nothing references it: %v", err)
		}
	})
}
