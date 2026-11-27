// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.opendefense.cloud/solar/api/solar"
	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

// blockedRecheckInterval is how often a blocked deletion is looked at again. Referrer
// events drive the normal case; the interval covers what has no event of its own, such
// as a ReferenceGrant that was withdrawn.
const blockedRecheckInterval = 2 * time.Minute

// Short names for the protection finalizers.
const (
	componentVersionRefFinalizer = solar.ComponentVersionProtectionFinalizer
	releaseRefFinalizer          = solar.ReleaseProtectionFinalizer
	registryRefFinalizer         = solar.RegistryProtectionFinalizer
)

// ProtectionReconciler keeps ComponentVersions, Releases and Registries from being
// deleted while something references them.
//
// The apiserver puts the protection finalizer on each of them at creation, and this
// reconciler is the only one to remove it: once the object is being deleted and no
// referrer is left. Referrers do not touch the finalizer, so a referrer that switches
// to another object needs no handling at all (#948).
type ProtectionReconciler struct {
	client.Client
	// APIReader reads from the API server. It confirms that an object is unreferenced
	// before its finalizer is removed, so a referrer the cache has not seen yet counts.
	APIReader client.Reader
	Recorder  events.EventRecorder
}

//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=componentversions;releases;registries,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=profiles;releasebindings;targets;registrybindings;referencegrants,verbs=get;list;watch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// protection describes one protection finalizer: the kind it protects and who refers to it.
type protection struct {
	name      string
	kind      string
	finalizer string
	newObject func() client.Object
	referrers []referrer
}

// referrer is a kind that references a protected kind.
type referrer struct {
	kind    string
	object  client.Object
	newList func() client.ObjectList
	// refs returns what obj references.
	refs func(obj client.Object) []types.NamespacedName
	// granted is set if a reference may leave the referrer's namespace. Such a reference
	// only counts while a ReferenceGrant permits it: granted reports whether grant lets
	// this kind, from fromNamespace, reference the protected kind.
	granted func(grant *solarv1alpha1.ReferenceGrant, fromNamespace string) bool
}

func protections() []protection {
	return []protection{
		{
			name:      "componentversion-protection",
			kind:      "ComponentVersion",
			finalizer: solar.ComponentVersionProtectionFinalizer,
			newObject: func() client.Object { return &solarv1alpha1.ComponentVersion{} },
			referrers: []referrer{{
				kind:    "Release",
				object:  &solarv1alpha1.Release{},
				newList: func() client.ObjectList { return &solarv1alpha1.ReleaseList{} },
				granted: grantPermitsComponentVersionAccess,
				refs: func(obj client.Object) []types.NamespacedName {
					rel := obj.(*solarv1alpha1.Release)
					return nonEmpty(cmp.Or(rel.Spec.ComponentVersionRef.Namespace, rel.Namespace), rel.Spec.ComponentVersionRef.Name)
				},
			}},
		},
		{
			name:      "release-protection",
			kind:      "Release",
			finalizer: solar.ReleaseProtectionFinalizer,
			newObject: func() client.Object { return &solarv1alpha1.Release{} },
			referrers: []referrer{
				{
					kind:    "Profile",
					object:  &solarv1alpha1.Profile{},
					newList: func() client.ObjectList { return &solarv1alpha1.ProfileList{} },
					refs: func(obj client.Object) []types.NamespacedName {
						p := obj.(*solarv1alpha1.Profile)
						return nonEmpty(p.Namespace, p.Spec.ReleaseRef.Name)
					},
				},
				{
					kind:    "ReleaseBinding",
					object:  &solarv1alpha1.ReleaseBinding{},
					newList: func() client.ObjectList { return &solarv1alpha1.ReleaseBindingList{} },
					refs: func(obj client.Object) []types.NamespacedName {
						rb := obj.(*solarv1alpha1.ReleaseBinding)
						return nonEmpty(rb.Namespace, rb.Spec.ReleaseRef.Name)
					},
				},
			},
		},
		{
			name:      "registry-protection",
			kind:      "Registry",
			finalizer: solar.RegistryProtectionFinalizer,
			newObject: func() client.Object { return &solarv1alpha1.Registry{} },
			referrers: []referrer{
				{
					kind:    "Target",
					object:  &solarv1alpha1.Target{},
					newList: func() client.ObjectList { return &solarv1alpha1.TargetList{} },
					granted: func(grant *solarv1alpha1.ReferenceGrant, fromNamespace string) bool {
						return grantPermitsRegistryAccess(grant, "Target", fromNamespace)
					},
					refs: func(obj client.Object) []types.NamespacedName {
						t := obj.(*solarv1alpha1.Target)
						return nonEmpty(cmp.Or(t.Spec.RenderRegistryRef.Namespace, t.Namespace), t.Spec.RenderRegistryRef.Name)
					},
				},
				{
					kind:    "RegistryBinding",
					object:  &solarv1alpha1.RegistryBinding{},
					newList: func() client.ObjectList { return &solarv1alpha1.RegistryBindingList{} },
					refs: func(obj client.Object) []types.NamespacedName {
						rb := obj.(*solarv1alpha1.RegistryBinding)
						return nonEmpty(rb.Namespace, rb.Spec.RegistryRef.Name)
					},
				},
			},
		},
	}
}

func nonEmpty(namespace, name string) []types.NamespacedName {
	if name == "" {
		return nil
	}

	return []types.NamespacedName{{Namespace: namespace, Name: name}}
}

// SetupWithManager sets up one controller per protection finalizer.
func (r *ProtectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	for _, p := range protections() {
		b := ctrl.NewControllerManagedBy(mgr).Named(p.name).For(p.newObject())
		for _, ref := range p.referrers {
			b = b.Watches(ref.object, enqueueReferenced(ref.refs))
		}
		if err := b.Complete(reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
			return r.reconcile(ctx, p, req.NamespacedName)
		})); err != nil {
			return fmt.Errorf("failed to set up %s controller: %w", p.name, err)
		}
	}

	return nil
}

func (r *ProtectionReconciler) reconcile(ctx context.Context, p protection, key types.NamespacedName) (reconcile.Result, error) {
	obj := p.newObject()
	if err := r.Get(ctx, key, obj); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	has := slices.Contains(obj.GetFinalizers(), p.finalizer)

	if obj.GetDeletionTimestamp().IsZero() {
		if has {
			return reconcile.Result{}, nil
		}
		// Created before the apiserver added the finalizer.
		return reconcile.Result{}, patchFinalizers(ctx, r.Client, obj, append(slices.Clone(obj.GetFinalizers()), p.finalizer))
	}
	if !has {
		return reconcile.Result{}, nil
	}

	// The cache answers the common case. Only if it knows no referrer is the API server
	// asked, so a referrer created a moment ago still counts.
	for _, reader := range []client.Reader{r.Client, r.APIReader} {
		by, err := referencedBy(ctx, reader, p, obj)
		if err != nil {
			return reconcile.Result{}, err
		}
		if by != "" {
			if r.Recorder != nil {
				r.Recorder.Eventf(obj, nil, corev1.EventTypeNormal, "DeletionBlocked", "Delete",
					"%s is still referenced by %s", p.kind, by)
			}

			return reconcile.Result{RequeueAfter: blockedRecheckInterval}, nil
		}
	}

	return reconcile.Result{}, dropFinalizer(ctx, r.Client, obj, p.finalizer)
}

// referencedBy names a referrer of obj, or returns "" if there is none.
//
// A referrer is an object whose spec names obj. It counts until it is gone from the API,
// also while it is being deleted. A reference into another namespace counts only while a
// ReferenceGrant permits it, so nobody can hold an object they may not use.
func referencedBy(ctx context.Context, c client.Reader, p protection, obj client.Object) (string, error) {
	key := client.ObjectKeyFromObject(obj)
	for _, ref := range p.referrers {
		list := ref.newList()
		var opts []client.ListOption
		if ref.granted == nil {
			opts = append(opts, client.InNamespace(key.Namespace))
		}
		if err := c.List(ctx, list, opts...); err != nil {
			return "", fmt.Errorf("failed to list %ss for %s protection: %w", ref.kind, p.kind, err)
		}
		var found string
		err := apimeta.EachListItem(list, func(o runtime.Object) error {
			item := o.(client.Object)
			if found != "" || !slices.Contains(ref.refs(item), key) {
				return nil
			}
			if item.GetNamespace() != key.Namespace {
				granted, err := referenceGranted(ctx, c, key.Namespace, item.GetNamespace(), ref.granted)
				if err != nil || !granted {
					return err
				}
			}
			found = fmt.Sprintf("%s %s/%s", ref.kind, item.GetNamespace(), item.GetName())

			return nil
		})
		if err != nil || found != "" {
			return found, err
		}
	}

	return "", nil
}

// referenceGranted reports whether a ReferenceGrant in toNamespace permits, by permits, a
// reference from fromNamespace.
func referenceGranted(ctx context.Context, c client.Reader, toNamespace, fromNamespace string, permits func(*solarv1alpha1.ReferenceGrant, string) bool) (bool, error) {
	grants := &solarv1alpha1.ReferenceGrantList{}
	if err := c.List(ctx, grants, client.InNamespace(toNamespace)); err != nil {
		return false, fmt.Errorf("failed to list ReferenceGrants in %s: %w", toNamespace, err)
	}
	for i := range grants.Items {
		if permits(&grants.Items[i], fromNamespace) {
			return true, nil
		}
	}

	return false, nil
}

// enqueueReferenced enqueues what a referrer references when the referrer goes away or
// changes. An update enqueues the old reference too: that is the object a switch leaves.
func enqueueReferenced(refs func(client.Object) []types.NamespacedName) handler.EventHandler {
	add := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], objs ...client.Object) {
		for _, obj := range objs {
			for _, key := range refs(obj) {
				q.Add(reconcile.Request{NamespacedName: key})
			}
		}
	}

	return handler.Funcs{
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(q, e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(q, e.Object)
		},
	}
}

// dropFinalizer removes finalizer from obj.
func dropFinalizer(ctx context.Context, c client.Client, obj client.Object, finalizer string) error {
	kept := slices.DeleteFunc(slices.Clone(obj.GetFinalizers()), func(s string) bool { return s == finalizer })
	if err := patchFinalizers(ctx, c, obj, kept); err != nil {
		return err
	}
	ctrl.LoggerFrom(ctx).V(1).Info("Removed protection finalizer", "finalizer", finalizer, "object", client.ObjectKeyFromObject(obj))

	return nil
}

// patchFinalizers sets the finalizers of obj. The patch is locked to the version of obj
// the caller looked at, so it conflicts, and the caller retries, if obj changed since.
func patchFinalizers(ctx context.Context, c client.Client, obj client.Object, finalizers []string) error {
	patched, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("cannot copy %T", obj)
	}
	patched.SetFinalizers(finalizers)
	if err := c.Patch(ctx, patched, client.MergeFromWithOptions(obj, client.MergeFromWithOptimisticLock{})); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to update the finalizers of %s: %w", client.ObjectKeyFromObject(obj), err)
	}

	return nil
}
