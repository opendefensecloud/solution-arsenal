// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

func TestRenderArtifactDeletion(t *testing.T) {
	t.Parallel()

	newTerminatingArtifact := func() *solarv1alpha1.RenderArtifact {
		now := metav1.NewTime(time.Now())
		return &solarv1alpha1.RenderArtifact{
			Name:              "art",
			Namespace:         "ns",
			DeletionTimestamp: &now,
			Finalizers:        []string{renderArtifactFinalizer},
			Spec: solarv1alpha1.RenderArtifactSpec{
				BaseURL:       "registry.example.com",
				Repository:    "ns/repo",
				Tag:           "v1",
				RenderTaskRef: "rt",
			},
		}
	}

	newBinding := func() *solarv1alpha1.RenderBinding {
		return &solarv1alpha1.RenderBinding{
			Name:      "bind",
			Namespace: "ns",
			Spec: solarv1alpha1.RenderBindingSpec{
				RenderArtifactRef: corev1.LocalObjectReference{Name: "art"},
			},
		}
	}

	newClient := func(t *testing.T, objs ...client.Object) client.WithWatch {
		t.Helper()

		return fake.NewClientBuilder().
			WithScheme(newEnsureRenderArtifactScheme(t)).
			WithStatusSubresource(&solarv1alpha1.RenderArtifact{}).
			WithObjects(objs...).
			WithIndex(&solarv1alpha1.RenderBinding{}, indexRenderBindingArtifactName, func(obj client.Object) []string {
				rb := obj.(*solarv1alpha1.RenderBinding)
				if rb.Spec.RenderArtifactRef.Name == "" {
					return nil
				}

				return []string{rb.Spec.RenderArtifactRef.Name}
			}).
			Build()
	}

	reconcile := func(t *testing.T, c client.Client, apiReader client.Reader, td *stubTagDeleter) (<-chan string, error) {
		t.Helper()

		recorder := events.NewFakeRecorder(10)

		r := &RenderArtifactReconciler{
			Client:    c,
			APIReader: apiReader,
			DeleteTag: td.DeleteTag,
			Recorder:  recorder,
		}

		_, err := r.Reconcile(t.Context(), ctrl.Request{Name: "art", Namespace: "ns"})

		return recorder.Events, err
	}

	assertArtifactDeleted := func(t *testing.T, c client.Client) {
		t.Helper()

		err := c.Get(t.Context(), client.ObjectKey{Name: "art", Namespace: "ns"}, &solarv1alpha1.RenderArtifact{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected the artifact to be deleted after finalizer removal, got %v", err)
		}
	}

	assertArtifactStillTerminating := func(t *testing.T, c client.Client) *solarv1alpha1.RenderArtifact {
		t.Helper()

		got := &solarv1alpha1.RenderArtifact{}
		if err := c.Get(t.Context(), client.ObjectKey{Name: "art", Namespace: "ns"}, got); err != nil {
			t.Fatalf("artifact should still exist: %v", err)
		}
		if !slices.Contains(got.Finalizers, renderArtifactFinalizer) {
			t.Error("expected the finalizer to still be present")
		}
		if got.DeletionTimestamp.IsZero() {
			t.Error("artifact should still be terminating")
		}

		return got
	}

	assertCleanupSkipped := func(t *testing.T, c client.Client, reason string) {
		t.Helper()

		td := &stubTagDeleter{}
		recorded, err := reconcile(t, c, c, td)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertArtifactDeleted(t, c)
		if calls := td.calls(); len(calls) != 0 {
			t.Errorf("expected no DeleteTag call when cleanup is skipped, got %v", calls)
		}
		select {
		case event := <-recorded:
			if !strings.HasPrefix(event, "Warning "+reason+" ") ||
				!strings.Contains(event, "registry.example.com/ns/repo:v1") {
				t.Errorf("expected warning %s naming the OCI tag, got %q", reason, event)
			}
		default:
			t.Error("expected a warning that OCI cleanup was skipped")
		}
	}

	t.Run("keeps the OCI tag and retains the finalizer when a binding still references the artifact", func(t *testing.T) {
		t.Parallel()

		td := &stubTagDeleter{}
		c := newClient(t, newTerminatingArtifact(), newBinding())

		if _, err := reconcile(t, c, c, td); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if calls := td.calls(); len(calls) != 0 {
			t.Errorf("expected no DeleteTag call while the artifact is still bound, got %v", calls)
		}
		assertArtifactStillTerminating(t, c)
	})

	t.Run("deletes the OCI tag and removes the finalizer when no binding references the artifact", func(t *testing.T) {
		t.Parallel()

		td := &stubTagDeleter{}
		c := newClient(t, newTerminatingArtifact())

		if _, err := reconcile(t, c, c, td); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if calls := td.calls(); len(calls) != 1 {
			t.Errorf("expected exactly one DeleteTag call, got %v", calls)
		}
		assertArtifactDeleted(t, c)
	})

	t.Run("releases the finalizer when the same-namespace Registry is missing", func(t *testing.T) {
		t.Parallel()

		art := newTerminatingArtifact()
		art.Spec.RegistryRef = &solarv1alpha1.ObjectReference{Name: "registry-a"}
		assertCleanupSkipped(t, newClient(t, art), "OCICleanupRegistryMissing")
	})

	t.Run("releases the finalizer when a granted cross-namespace Registry is missing", func(t *testing.T) {
		t.Parallel()

		art := newTerminatingArtifact()
		art.Spec.RegistryRef = &solarv1alpha1.ObjectReference{Name: "registry-a", Namespace: "registry-ns"}
		grant := &solarv1alpha1.ReferenceGrant{
			Name: "grant", Namespace: "registry-ns",
			Spec: solarv1alpha1.ReferenceGrantSpec{
				From: []solarv1alpha1.ReferenceGrantFromSubject{
					{Group: solarGroup, Kind: "RenderArtifact", Namespace: art.Namespace},
				},
				To: []solarv1alpha1.ReferenceGrantToTarget{
					{Group: solarGroup, Kind: "Registry"},
				},
			},
		}
		assertCleanupSkipped(t, newClient(t, art, grant), "OCICleanupRegistryMissing")
	})

	t.Run("releases the finalizer without reading a cross-namespace Registry when the grant is missing", func(t *testing.T) {
		t.Parallel()

		art := newTerminatingArtifact()
		art.Spec.RegistryRef = &solarv1alpha1.ObjectReference{Name: "registry-a", Namespace: "registry-ns"}
		c := interceptor.NewClient(newClient(t, art), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*solarv1alpha1.Registry); ok {
					t.Fatal("must not read the Registry without a ReferenceGrant")
				}

				return c.Get(ctx, key, obj, opts...)
			},
		})
		assertCleanupSkipped(t, c, "OCICleanupNotGranted")
	})

	t.Run("keeps the finalizer when the Registry push secret is missing", func(t *testing.T) {
		t.Parallel()

		art := newTerminatingArtifact()
		art.Spec.RegistryRef = &solarv1alpha1.ObjectReference{Name: "registry-a"}
		registry := &solarv1alpha1.Registry{
			Name: "registry-a", Namespace: art.Namespace,
			Spec: solarv1alpha1.RegistrySpec{
				Hostname:       art.Spec.BaseURL,
				SolarSecretRef: &corev1.LocalObjectReference{Name: "missing-secret"},
			},
		}
		td := &stubTagDeleter{}
		c := newClient(t, art, registry)

		if _, err := reconcile(t, c, c, td); !apierrors.IsNotFound(err) {
			t.Fatalf("expected a retryable NotFound error, got %v", err)
		}
		got := assertArtifactStillTerminating(t, c)
		cond := apimeta.FindStatusCondition(got.Status.Conditions, ConditionTypeOCICleanup)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonAuthFailed ||
			!strings.Contains(cond.Message, "failed to get push secret ns/missing-secret") {
			t.Errorf("expected OCICleanup=False / AuthFailed for the missing push Secret, got %+v", cond)
		}
		if calls := td.calls(); len(calls) != 0 {
			t.Errorf("expected no DeleteTag call without the push secret, got %v", calls)
		}
	})

	t.Run("keeps the finalizer when OCI cleanup fails", func(t *testing.T) {
		t.Parallel()

		td := &stubTagDeleter{}
		td.failWith(errors.New("registry temporarily unavailable"))
		c := newClient(t, newTerminatingArtifact())

		if _, err := reconcile(t, c, c, td); err == nil {
			t.Fatal("expected an error from OCI cleanup")
		}
		assertArtifactStillTerminating(t, c)
	})

	t.Run("keeps the OCI tag when the cache misses a binding the API server has", func(t *testing.T) {
		t.Parallel()

		td := &stubTagDeleter{}
		// The cached client has not seen the binding yet; the APIReader has.
		cache := newClient(t, newTerminatingArtifact())
		apiReader := newClient(t, newTerminatingArtifact(), newBinding())

		if _, err := reconcile(t, cache, apiReader, td); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if calls := td.calls(); len(calls) != 0 {
			t.Errorf("expected no DeleteTag call when the API server still has a binding, got %v", calls)
		}
		assertArtifactStillTerminating(t, cache)
	})
}
