// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

func TestBootstrapChartGone(t *testing.T) {
	t.Parallel()

	target := &solarv1alpha1.Target{Name: "t", Namespace: "ns", UID: "uid"}
	registry := &solarv1alpha1.Registry{Spec: solarv1alpha1.RegistrySpec{Hostname: "registry.example.com"}}
	task := func(tag string) *solarv1alpha1.RenderTask {
		return &solarv1alpha1.RenderTask{Spec: solarv1alpha1.RenderTaskSpec{
			BaseURL: "registry.example.com", Repository: "ns/bootstrap-t", Tag: tag,
		}}
	}

	// The reconciler answers one lookup after the other and counts them.
	type answer struct {
		found bool
		err   error
	}
	newReconciler := func(answers ...answer) (*TargetReconciler, *int) {
		calls := 0

		return &TargetReconciler{
			BootstrapVerifyInterval: time.Hour,
			ManifestExists: func(context.Context, string, authn.Authenticator, bool) (bool, error) {
				a := answers[calls]
				calls++

				return a.found, a.err
			},
		}, &calls
	}

	t.Run("a failed lookup is not repeated within the interval", func(t *testing.T) {
		t.Parallel()
		r, calls := newReconciler(answer{err: errors.New("registry down")})

		for range 3 {
			if r.bootstrapChartGone(t.Context(), target, registry, task("v0.0.1")) {
				t.Fatal("a chart that could not be looked up was reported gone")
			}
		}
		if *calls != 1 {
			t.Errorf("got %d lookups, want 1", *calls)
		}
	})

	t.Run("a chart found missing stays missing without another lookup", func(t *testing.T) {
		t.Parallel()
		r, calls := newReconciler(answer{found: false})

		for range 3 {
			if !r.bootstrapChartGone(t.Context(), target, registry, task("v0.0.1")) {
				t.Fatal("a missing chart was reported as there")
			}
		}
		if *calls != 1 {
			t.Errorf("got %d lookups, want 1", *calls)
		}

		// Its replacement is another chart and was just pushed.
		if r.bootstrapChartGone(t.Context(), target, registry, task("v0.0.2")) {
			t.Error("the replacement was reported gone")
		}
		if *calls != 1 {
			t.Errorf("got %d lookups, want 1", *calls)
		}
	})
}

func TestBootstrapRegistryCredentialsUnreadable(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	asked := false
	r := &TargetReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		ListTags: func(context.Context, string, authn.Authenticator, bool) ([]string, error) {
			asked = true

			return nil, nil
		},
		ManifestExists: func(context.Context, string, authn.Authenticator, bool) (bool, error) {
			asked = true

			return false, nil
		},
	}

	target := &solarv1alpha1.Target{Name: "t", Namespace: "ns", UID: "uid"}
	registry := &solarv1alpha1.Registry{
		Name: "reg", Namespace: "ns",
		Spec: solarv1alpha1.RegistrySpec{
			Hostname:       "registry.example.com",
			SolarSecretRef: &corev1.LocalObjectReference{Name: "not-there"},
		},
	}
	task := &solarv1alpha1.RenderTask{Spec: solarv1alpha1.RenderTaskSpec{
		BaseURL: "registry.example.com", Repository: "ns/bootstrap-t", Tag: "v0.0.1",
	}}

	if _, err := r.listBootstrapTags(t.Context(), target, registry); err == nil {
		t.Error("listing tags without the credentials did not fail")
	}
	if r.bootstrapChartGone(t.Context(), target, registry, task) {
		t.Error("a chart was reported gone without the credentials")
	}
	if asked {
		t.Error("the registry was asked anonymously")
	}
}
