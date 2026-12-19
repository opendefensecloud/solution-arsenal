// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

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
	}

	target := &solarv1alpha1.Target{Name: "t", Namespace: "ns", UID: "uid"}
	registry := &solarv1alpha1.Registry{
		Name: "reg", Namespace: "ns",
		Spec: solarv1alpha1.RegistrySpec{
			Hostname:       "registry.example.com",
			SolarSecretRef: &corev1.LocalObjectReference{Name: "not-there"},
		},
	}

	if _, err := r.listBootstrapTags(t.Context(), target, registry); err == nil {
		t.Error("listing tags without the credentials did not fail")
	}
	if asked {
		t.Error("the registry was asked anonymously")
	}
}
