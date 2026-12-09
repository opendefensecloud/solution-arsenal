// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

// ReleaseBindingReconciler manages the deletion-protection finalizer on the Release referenced
// by each ReleaseBinding. This covers both Profile-created and manually created ReleaseBindings.
type ReleaseBindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// WatchNamespace restricts reconciliation to this namespace.
	// Should be empty in production (watches all namespaces).
	// Intended for use in integration tests only.
	WatchNamespace string
}

//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=releasebindings,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=releasebindings/finalizers,verbs=update
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=releasebindings/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=referencegrants,verbs=get;list;watch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=releases,verbs=get;list;watch

func (r *ReleaseBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	log.V(1).Info("ReleaseBinding is being reconciled", "req", req)

	if r.WatchNamespace != "" && req.Namespace != r.WatchNamespace {
		return ctrl.Result{}, nil
	}

	rb := &solarv1alpha1.ReleaseBinding{}
	if err := r.Get(ctx, req.NamespacedName, rb); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get ReleaseBinding: %w", err)
	}

	// Handle deletion.
	if !rb.DeletionTimestamp.IsZero() {
		if slices.Contains(rb.Finalizers, releaseBindingFinalizer) {
			latest := &solarv1alpha1.ReleaseBinding{}
			if err := r.Get(ctx, req.NamespacedName, latest); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to get latest ReleaseBinding for finalizer removal: %w", err)
			}
			original := latest.DeepCopy()
			latest.Finalizers = slices.DeleteFunc(latest.Finalizers, func(s string) bool { return s == releaseBindingFinalizer })
			if err := r.Patch(ctx, latest, client.MergeFrom(original)); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from ReleaseBinding: %w", err)
			}
		}

		return ctrl.Result{}, nil
	}

	// Ensure self-finalizer exists.
	if !slices.Contains(rb.Finalizers, releaseBindingFinalizer) {
		latest := &solarv1alpha1.ReleaseBinding{}
		if err := r.Get(ctx, req.NamespacedName, latest); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get latest ReleaseBinding for finalizer addition: %w", err)
		}
		if !slices.Contains(latest.Finalizers, releaseBindingFinalizer) {
			original := latest.DeepCopy()
			latest.Finalizers = append(latest.Finalizers, releaseBindingFinalizer)
			if err := r.Patch(ctx, latest, client.MergeFrom(original)); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to add finalizer to ReleaseBinding: %w", err)
			}
		}
		// Patch wrote the server's response into latest; the cache may still hold the
		// version before it, which would make the status write below conflict.
		rb = latest
	}

	if err := r.syncGranted(ctx, rb); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// syncGranted sets the Granted condition on a binding whose targetRef points into another
// namespace, and removes it from one that doesn't. rb must be the latest known version.
func (r *ReleaseBindingReconciler) syncGranted(ctx context.Context, rb *solarv1alpha1.ReleaseBinding) error {
	var changed bool
	targetNs := rb.Spec.TargetRef.Namespace
	if targetNs == "" || targetNs == rb.Namespace {
		changed = apimeta.RemoveStatusCondition(&rb.Status.Conditions, solarv1alpha1.ConditionTypeGranted)
	} else {
		granted, err := releaseBindingGranted(ctx, r.Client, rb.Namespace, targetNs)
		if err != nil {
			return fmt.Errorf("failed to check ReferenceGrant for ReleaseBinding: %w", err)
		}

		cond := metav1.Condition{
			Type:               solarv1alpha1.ConditionTypeGranted,
			Status:             metav1.ConditionTrue,
			Reason:             solarv1alpha1.ReasonGranted,
			ObservedGeneration: rb.Generation,
		}
		if !granted {
			cond.Status = metav1.ConditionFalse
			cond.Reason = solarv1alpha1.ReasonNotGranted
			cond.Message = fmt.Sprintf("No ReferenceGrant in namespace %s allows ReleaseBindings from namespace %s to reference Targets", targetNs, rb.Namespace)
		}
		changed = apimeta.SetStatusCondition(&rb.Status.Conditions, cond)
	}

	if !changed {
		return nil
	}
	if err := r.Status().Update(ctx, rb); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to update ReleaseBinding Granted condition: %w", err)
	}

	return nil
}

// mapReferenceGrantToReleaseBindings enqueues the ReleaseBindings whose Granted condition
// a ReferenceGrant can change: those in its from namespaces that point at Targets in the
// grant's namespace. On updates it is called for the old and the new grant, so removed
// from entries are covered too.
func (r *ReleaseBindingReconciler) mapReferenceGrantToReleaseBindings(ctx context.Context, obj client.Object) []reconcile.Request {
	grant, ok := obj.(*solarv1alpha1.ReferenceGrant)
	if !ok {
		return nil
	}

	var requests []reconcile.Request
	for _, ns := range grantFromNamespaces(grant, "ReleaseBinding") {
		bindings := &solarv1alpha1.ReleaseBindingList{}
		if err := r.List(ctx, bindings, client.InNamespace(ns)); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "failed to list ReleaseBindings for ReferenceGrant mapping", "namespace", ns)
			continue
		}
		for _, rb := range bindings.Items {
			if rb.Spec.TargetRef.Namespace == grant.Namespace {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rb)})
			}
		}
	}

	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *ReleaseBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&solarv1alpha1.ReleaseBinding{}).
		Watches(
			&solarv1alpha1.ReferenceGrant{},
			handler.EnqueueRequestsFromMapFunc(r.mapReferenceGrantToReleaseBindings),
		).
		Complete(r)
}
