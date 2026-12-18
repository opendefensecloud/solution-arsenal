// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"path"
	"slices"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

// FIXME: delete together with its call in cmd/solar-controller-manager once no installation
// older than the release that removed these finalizers is left to upgrade.

// legacyFinalizers are the own finalizers that earlier versions put on these kinds. Nothing
// handles them anymore, so an object that still carries one would never finish deleting.
var legacyFinalizers = []struct {
	finalizer string
	newObject func() client.Object
}{
	{"solar.opendefense.cloud/registrybinding-finalizer", func() client.Object { return &solarv1alpha1.RegistryBinding{} }},
	{"solar.opendefense.cloud/componentversion-finalizer", func() client.Object { return &solarv1alpha1.ComponentVersion{} }},
	{"solar.opendefense.cloud/release-finalizer", func() client.Object { return &solarv1alpha1.Release{} }},
	{"solar.opendefense.cloud/releasebinding-finalizer", func() client.Object { return &solarv1alpha1.ReleaseBinding{} }},
	{"solar.opendefense.cloud/profile-finalizer", func() client.Object { return &solarv1alpha1.Profile{} }},
}

//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=registrybindings,verbs=patch

// SetupLegacyFinalizerCleanup sets up one controller per legacy finalizer that removes it from
// objects being deleted. It does not run once at start, because an earlier version that still
// runs during a rolling update can add its finalizer again afterwards.
func SetupLegacyFinalizerCleanup(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	for _, l := range legacyFinalizers {
		deleting := predicate.NewPredicateFuncs(func(o client.Object) bool {
			return !o.GetDeletionTimestamp().IsZero() && slices.Contains(o.GetFinalizers(), l.finalizer)
		})
		if err := ctrl.NewControllerManagedBy(mgr).Named("legacy-"+path.Base(l.finalizer)).
			For(l.newObject(), builder.WithPredicates(deleting)).
			Complete(reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
				obj := l.newObject()
				if err := c.Get(ctx, req.NamespacedName, obj); err != nil || !slices.Contains(obj.GetFinalizers(), l.finalizer) {
					return reconcile.Result{}, client.IgnoreNotFound(err)
				}

				return reconcile.Result{}, dropFinalizer(ctx, c, obj, l.finalizer)
			})); err != nil {
			return err
		}
	}

	return nil
}
