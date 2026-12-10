// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	ociname "github.com/google/go-containerregistry/pkg/name"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
	solaradmission "go.opendefense.cloud/solar/pkg/admission"
	"go.opendefense.cloud/solar/pkg/naming"
	"go.opendefense.cloud/solar/pkg/ociregistry"
)

const (
	targetFinalizer = "solar.opendefense.cloud/target-finalizer"

	ConditionTypeRegistryResolved   = "RegistryResolved"
	ConditionTypeSigningKeyResolved = "SigningKeyResolved"
	ConditionTypeReleasesResolved   = "ReleasesResolved"
	ConditionTypeReleasesRendered   = "ReleasesRendered"
	ConditionTypeBootstrapReady     = "BootstrapReady"

	// Reasons for ConditionTypeRegistryResolved, besides the shared
	// ReasonNotGranted, ReasonNotFound and ReasonResolved.
	ReasonMissingSolarSecretRef = "MissingSolarSecretRef"

	// Reasons for ConditionTypeSigningKeyResolved, besides the shared
	// ReasonNotFound and ReasonResolved.
	ReasonInvalidSigningKey = "InvalidSigningKey"

	// Reasons for ConditionTypeReleasesResolved, besides the shared ReasonResolved.
	// ReasonNoReleaseBindings is also set on ConditionTypeReleasesRendered.
	ReasonNoReleaseBindings = "NoReleaseBindings"
	ReasonNoConflicts       = "NoConflicts"

	// Reasons for ConditionTypeReleasesRendered.
	ReasonRegistryBindingLookupFailed = "RegistryBindingLookupFailed"
	ReasonRegistryBindingConflict     = "RegistryBindingConflict"
	ReasonRegistryNotFound            = "RegistryNotFound"
	ReasonAllReleaseBindingsFiltered  = "AllReleaseBindingsFiltered"
	ReasonMissingRegistryBinding      = "MissingRegistryBinding"
	ReasonReleaseFailed               = "ReleaseFailed"
	ReasonMissingDependencies         = "MissingDependencies"
	ReasonPending                     = "Pending"
	ReasonAllRendered                 = "AllRendered"
	ReasonBindingsNotGranted          = "BindingsNotGranted"

	// Reasons for ConditionTypeBootstrapReady, besides ReasonPending.
	ReasonFailed              = "Failed"
	ReasonRegistryUnavailable = "RegistryUnavailable"
	ReasonReady               = "Ready"

	defaultRequeueTime = 30 * time.Second

	// defaultUnboundGracePeriod is how long a Target with PruneWhenUnbound must have
	// no ReleaseBindings before its empty bootstrap is published. It covers bindings
	// that are deleted and recreated, e.g. by a Profile re-apply.
	defaultUnboundGracePeriod = 2 * time.Minute

	// bootstrapTagFormat turns a bootstrapVersion into the chart tag of its RenderTask, and back.
	bootstrapTagFormat = bootstrapTagPrefix + "%d"

	// defaultBootstrapVerifyInterval is how often the chart of a ready bootstrap
	// is looked up in the registry.
	defaultBootstrapVerifyInterval = 10 * time.Minute
)

var ErrReleaseNotRenderedYet = errors.New("release is not rendered yet")

// errRegistryBindingConflict marks RegistryBindings that disagree on the pull
// secret for the same registry host.
var errRegistryBindingConflict = errors.New("conflicting RegistryBindings")

type releaseInfo struct {
	// bindingKey is "<namespace>/<name>" of the originating ReleaseBinding, used as a
	// deterministic tiebreaker when two releases share the same priority.
	bindingKey string
	// bindingNamespace and bindingName identify that ReleaseBinding.
	bindingNamespace string
	bindingName      string
	name             string
	// uniqueName is the deduplication key computed by resolveReleaseConflicts:
	// Spec.UniqueName when set, otherwise the sanitized OCM component name from the CV.
	// It is guaranteed unique across all surviving releases and used as the
	// bootstrap map key to avoid collisions between same-named cross-namespace releases.
	uniqueName          string
	release             *solarv1alpha1.Release
	cv                  *solarv1alpha1.ComponentVersion
	rtName              string
	chartURL            string
	artifactName        string
	artifactBindingName string
	// renderSpec is the release's desired RenderTask spec, or renderSpecErr if
	// it can't be computed. Set once per reconcile for accepted releases.
	renderSpec    solarv1alpha1.RenderTaskSpec
	renderSpecErr error
}

// skippedRelease is a binding the release resolver filtered out.
type skippedRelease struct {
	bindingNamespace string
	bindingName      string
	uniqueName       string
	message          string
}

type TargetReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	APIReader client.Reader
	// WatchNamespace restricts reconciliation to this namespace.
	// Should be empty in production (watches all namespaces).
	// Intended for use in integration tests only.
	WatchNamespace string
	// RegistryBindingStrict enables strict registry binding mode.
	// When true, rendering fails if a resource's registry host has no
	// matching RegistryBinding. When false (default/relaxed), unmatched
	// hosts are treated as anonymous pull (no secretRef rendered).
	RegistryBindingStrict bool
	// AgentAPIServerURL and AgentAPIServerCA are rendered into the agent's
	// kubeconfig for Releases annotated to receive the Target credential.
	// An empty URL disables that injection.
	AgentAPIServerURL string
	AgentAPIServerCA  []byte
	// UnboundGracePeriod overrides defaultUnboundGracePeriod when set.
	UnboundGracePeriod time.Duration

	// unboundSince maps a Target's NamespacedName to when it was first seen without
	// ReleaseBindings. In memory only: a restart restarts the grace period, which
	// delays a prune but never brings it forward.
	unboundSince sync.Map

	// ListTags overrides how the tags of a bootstrap repository are read.
	// Defaults to ociregistry.ListTags; replaced in tests.
	ListTags func(ctx context.Context, rawRepo string, auth authn.Authenticator, insecure bool) ([]string, error)
	// ManifestExists overrides how a bootstrap chart is looked up.
	// Defaults to ociregistry.ManifestExists; replaced in tests.
	ManifestExists func(ctx context.Context, rawRef string, auth authn.Authenticator, insecure bool) (bool, error)
	// BootstrapVerifyInterval is how often the chart of a ready bootstrap is
	// looked up in the registry. Defaults to defaultBootstrapVerifyInterval.
	BootstrapVerifyInterval time.Duration

	// bootstrapVerified holds, per Target UID, a bootstrapLookup: when its
	// chart was last looked up and whether it was missing. It is not
	// persisted: after a restart every Target is looked up once.
	bootstrapVerified sync.Map
}

// bootstrapRepository returns the repository of the Target's bootstrap chart,
// relative to the render registry.
func bootstrapRepository(target *solarv1alpha1.Target) string {
	return fmt.Sprintf("%s/bootstrap-%s", target.Namespace, target.Name)
}

// bootstrapRegistryAuth returns the credentials for reading the Target's
// bootstrap repository. Credentials that cannot be read are an error, not an
// anonymous request: a registry that hides a private repository behind a 404
// would answer it with "no tags" and "no chart".
func (r *TargetReconciler) bootstrapRegistryAuth(ctx context.Context, registry *solarv1alpha1.Registry) (authn.Authenticator, error) {
	auth, err := registryAuth(ctx, r.Client, registry)
	if err != nil {
		return nil, fmt.Errorf("failed to read the credentials of registry %s: %w", registry.Name, err)
	}
	if auth == nil {
		return authn.Anonymous, nil
	}

	return auth, nil
}

// listBootstrapTags returns the tags of the Target's bootstrap repository.
func (r *TargetReconciler) listBootstrapTags(ctx context.Context, target *solarv1alpha1.Target, registry *solarv1alpha1.Registry) ([]string, error) {
	list := r.ListTags
	if list == nil {
		list = ociregistry.ListTags
	}

	auth, err := r.bootstrapRegistryAuth(ctx, registry)
	if err != nil {
		return nil, err
	}

	rawRepo := normalizeRegistryHost(registry.Spec.Hostname) + "/" + bootstrapRepository(target)

	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	tags, err := list(listCtx, rawRepo, auth, registry.Spec.PlainHTTP)
	if err != nil {
		return nil, fmt.Errorf("failed to list the tags of %s: %w", rawRepo, err)
	}

	return tags, nil
}

// bootstrapLookup is what the controller remembers about a Target's bootstrap
// chart between reconciles.
type bootstrapLookup struct {
	// at is when the registry was last asked, with or without an answer.
	at time.Time
	// missing is the chart the registry answered "not there" for.
	missing string
}

// bootstrapChartGone reports whether the chart of a rendered bootstrap is
// missing from the registry. It asks at most once per BootstrapVerifyInterval
// and Target, and only a clear "not there" counts: a registry that cannot be
// asked leaves the bootstrap as it is. A chart found missing stays missing
// until another one is rendered, also while the registry cannot be asked.
func (r *TargetReconciler) bootstrapChartGone(ctx context.Context, target *solarv1alpha1.Target, registry *solarv1alpha1.Registry, rt *solarv1alpha1.RenderTask) bool {
	interval := r.BootstrapVerifyInterval
	if interval <= 0 {
		interval = defaultBootstrapVerifyInterval
	}

	rawRef := normalizeRegistryHost(rt.Spec.BaseURL) + "/" + strings.TrimPrefix(rt.Spec.Repository, "/") + ":" + rt.Spec.Tag

	now := time.Now()
	if v, ok := r.bootstrapVerified.Load(target.UID); ok {
		if last, isLookup := v.(bootstrapLookup); isLookup {
			if last.missing == rawRef {
				return true
			}
			if now.Sub(last.at) < interval {
				return false
			}
		}
	}

	found, err := r.bootstrapChartExists(ctx, registry, rawRef)
	if err != nil {
		ctrl.LoggerFrom(ctx).V(1).Info("Could not look up the bootstrap chart", "chart", rawRef, "error", err.Error())
		r.bootstrapVerified.Store(target.UID, bootstrapLookup{at: now})

		return false
	}
	if !found {
		r.bootstrapVerified.Store(target.UID, bootstrapLookup{at: now, missing: rawRef})

		return true
	}

	r.bootstrapVerified.Store(target.UID, bootstrapLookup{at: now})

	return false
}

// bootstrapChartExists asks the registry whether rawRef is there.
func (r *TargetReconciler) bootstrapChartExists(ctx context.Context, registry *solarv1alpha1.Registry, rawRef string) (bool, error) {
	exists := r.ManifestExists
	if exists == nil {
		exists = ociregistry.ManifestExists
	}

	auth, err := r.bootstrapRegistryAuth(ctx, registry)
	if err != nil {
		return false, err
	}

	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	return exists(checkCtx, rawRef, auth, registry.Spec.PlainHTTP)
}

//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=targets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=targets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=targets/finalizers,verbs=update
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=registries,verbs=get;list;watch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=releasebindings,verbs=get;list;watch;delete
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=registrybindings,verbs=get;list;watch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=releases,verbs=get;list;watch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=componentversions,verbs=get;list;watch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=referencegrants,verbs=get;list;watch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=rendertasks,verbs=get;list;watch;create;update;patch;delete
// The SolarTargetCredential admission plugin requires this verb for RenderTasks that carry an agent credential or signing key.
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=rendertasks,verbs=inject-target-credential
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=renderartifacts,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=renderbindings,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile collects ReleaseBindings, resolves the render registry, creates per-release
// RenderTasks (with dedup), and creates a per-target bootstrap RenderTask.
func (r *TargetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	log.V(1).Info("Target is being reconciled", "req", req)

	if r.WatchNamespace != "" && req.Namespace != r.WatchNamespace {
		return ctrl.Result{}, nil
	}

	// Fetch target
	target := &solarv1alpha1.Target{}
	if err := r.Get(ctx, req.NamespacedName, target); err != nil {
		if apierrors.IsNotFound(err) {
			r.unboundSince.Delete(req.NamespacedName)

			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get Target: %w", err)
	}

	// Handle deletion
	if !target.DeletionTimestamp.IsZero() {
		log.V(1).Info("Target is being deleted")
		r.Recorder.Eventf(target, nil, corev1.EventTypeWarning, "Deleting", "Reconcile", "Target is being deleted, cleaning up RenderTasks")

		// Delete owned RenderTasks
		if err := r.deleteOwnedRenderTasks(ctx, target); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete owned RenderTasks: %w", err)
		}

		// Delete owned RenderBindings so the GC controller can clean up orphaned RenderArtifacts.
		if err := r.deleteOwnedRenderBindings(ctx, target); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete owned RenderBindings: %w", err)
		}

		// A ReleaseBinding without its Target is obsolete, so delete all that reference it.
		if err := r.deleteReleaseBindings(ctx, target); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete ReleaseBindings: %w", err)
		}

		// Remove finalizer
		if slices.Contains(target.Finalizers, targetFinalizer) {
			latest := &solarv1alpha1.Target{}
			if err := r.Get(ctx, req.NamespacedName, latest); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to get latest Target for finalizer removal: %w", err)
			}

			original := latest.DeepCopy()
			latest.Finalizers = slices.DeleteFunc(latest.Finalizers, func(s string) bool {
				return s == targetFinalizer
			})
			if err := r.Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from Target: %w", err)
			}
		}

		r.bootstrapVerified.Delete(target.UID)

		return ctrl.Result{}, nil
	}

	// Set finalizer if not set
	if !slices.Contains(target.Finalizers, targetFinalizer) {
		latest := &solarv1alpha1.Target{}
		if err := r.Get(ctx, req.NamespacedName, latest); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get latest Target for finalizer addition: %w", err)
		}

		if !slices.Contains(latest.Finalizers, targetFinalizer) {
			original := latest.DeepCopy()
			latest.Finalizers = append(latest.Finalizers, targetFinalizer)
			if err := r.Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to add finalizer to Target: %w", err)
			}
		}

		return ctrl.Result{}, nil
	}

	// Resolve render registry — supports cross-namespace via ReferenceGrant
	registryNamespace := target.Namespace
	if target.Spec.RenderRegistryRef.Namespace != "" {
		registryNamespace = target.Spec.RenderRegistryRef.Namespace
	}

	// If the registry lives in a different namespace, verify a ReferenceGrant permits it
	// before attempting to fetch the object.
	if registryNamespace != target.Namespace {
		granted, err := registryGranted(ctx, r.Client, registryNamespace, "Target", target.Namespace)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to check ReferenceGrant for Registry: %w", err)
		}
		if !granted {
			if condErr := r.setCondition(ctx, target, ConditionTypeRegistryResolved, metav1.ConditionFalse, ReasonNotGranted,
				"No ReferenceGrant allows access to Registry "+target.Spec.RenderRegistryRef.Name+" in namespace "+registryNamespace); condErr != nil {
				return ctrl.Result{}, condErr
			}

			return ctrl.Result{RequeueAfter: requeueAfterForCondition(
				apimeta.FindStatusCondition(target.Status.Conditions, ConditionTypeRegistryResolved), time.Now())}, nil
		}
	}

	registry := &solarv1alpha1.Registry{}
	if err := r.Get(ctx, client.ObjectKey{
		Name:      target.Spec.RenderRegistryRef.Name,
		Namespace: registryNamespace,
	}, registry); err != nil {
		if apierrors.IsNotFound(err) {
			if condErr := r.setCondition(ctx, target, ConditionTypeRegistryResolved, metav1.ConditionFalse, ReasonNotFound,
				"Registry not found: "+target.Spec.RenderRegistryRef.Name); condErr != nil {
				return ctrl.Result{}, condErr
			}

			return ctrl.Result{RequeueAfter: requeueAfterForCondition(
				apimeta.FindStatusCondition(target.Status.Conditions, ConditionTypeRegistryResolved), time.Now())}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get Registry: %w", err)
	}

	if registry.Spec.SolarSecretRef == nil {
		if condErr := r.setCondition(ctx, target, ConditionTypeRegistryResolved, metav1.ConditionFalse, ReasonMissingSolarSecretRef,
			"Registry does not have SolarSecretRef set, required for rendering"); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{}, nil
	}

	if condErr := r.setCondition(ctx, target, ConditionTypeRegistryResolved, metav1.ConditionTrue, ReasonResolved,
		"Registry resolved: "+registry.Name); condErr != nil {
		return ctrl.Result{}, condErr
	}

	signingKey, ready, err := r.resolveSigningKey(ctx, target)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return ctrl.Result{}, nil
	}

	// Build hostname→targetPullSecretName lookup from RegistryBindings for this target.
	pullSecretsByHost, err := r.buildPullSecretsLookup(ctx, target)
	if err != nil {
		reason := ReasonRegistryBindingLookupFailed

		switch {
		case errors.Is(err, errRegistryBindingConflict):
			reason = ReasonRegistryBindingConflict
		case apierrors.IsNotFound(err):
			reason = ReasonRegistryNotFound
		}

		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, reason,
			err.Error()); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{}, fmt.Errorf("failed to build pull secrets lookup from RegistryBindings: %w", err)
	}

	// Collect ReleaseBindings for this target: its own namespace plus cross-namespace
	// ones authorized by ReferenceGrants in target's namespace.
	bindings, ungranted, err := r.collectReleaseBindings(ctx, target)
	if err != nil {
		return ctrl.Result{}, err
	}
	hint := ungrantedBindingsHint(ungranted)

	bindingList := &solarv1alpha1.ReleaseBindingList{}
	bindingList.Items = bindings

	if len(bindingList.Items) == 0 && target.Spec.PruneWhenUnbound {
		return r.reconcileUnbound(ctx, target, ungranted, registry, signingKey)
	}
	r.unboundSince.Delete(req.NamespacedName)

	if len(bindingList.Items) == 0 {
		log.V(1).Info("No ReleaseBindings found for target")
		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonNoReleaseBindings,
			withHint("No ReleaseBindings found for this target", hint)); condErr != nil {
			return ctrl.Result{}, condErr
		}

		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesResolved, metav1.ConditionFalse, ReasonNoReleaseBindings,
			withHint("No ReleaseBindings found for this target", hint)); condErr != nil {
			return ctrl.Result{}, condErr
		}

		if err := r.setResolvedBindings(ctx, target, nil); err != nil {
			return ctrl.Result{}, err
		}

		if err := r.retireBootstrapVersion(ctx, target); err != nil {
			return ctrl.Result{}, err
		}

		// Clean up any stale RenderTasks and RenderBindings left from prior reconciles.
		if err := r.deleteStaleRenderTasks(ctx, target, map[string]struct{}{}); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to clean up stale RenderTasks after all bindings removed: %w", err)
		}
		if err := r.deleteStaleRenderBindings(ctx, target, map[string]struct{}{}); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to clean up stale RenderBindings after all bindings removed: %w", err)
		}

		return ctrl.Result{}, nil
	}

	// The config Secret and Job are found by the task's name, so a recreated
	// task must not reuse an old task's unsigned objects: a new key or password
	// gets a new name. "@" cannot appear in an object name, so signed "foo"
	// never collides with an unsigned Target named "foo-<tag>".
	rtTarget := target.Name
	if signingKey != nil {
		rtTarget += "@" + signingKey.tag()
	}

	// For each bound release, ensure a per-release RenderTask exists
	var releases []releaseInfo

	pendingDeps := false

	// unresolved lists the bindings skipped below for a missing dependency, for
	// status.resolvedBindings.
	var unresolved []solarv1alpha1.ResolvedBinding

	for _, binding := range bindingList.Items {
		skip := func(message string) {
			pendingDeps = true
			unresolved = append(unresolved, solarv1alpha1.ResolvedBinding{
				Namespace: binding.Namespace,
				Name:      binding.Name,
				Message:   message,
			})
		}

		rel := &solarv1alpha1.Release{}
		if err := r.Get(ctx, client.ObjectKey{
			Name:      binding.Spec.ReleaseRef.Name,
			Namespace: binding.Namespace,
		}, rel); err != nil {
			if apierrors.IsNotFound(err) {
				log.V(1).Info("Release not found", "release", binding.Spec.ReleaseRef.Name)
				skip(fmt.Sprintf("Release %s/%s not found", binding.Namespace, binding.Spec.ReleaseRef.Name))

				continue
			}

			return ctrl.Result{}, fmt.Errorf("failed to get Release: %w", err)
		}

		cv := &solarv1alpha1.ComponentVersion{}
		cvNamespace := rel.Namespace
		if rel.Spec.ComponentVersionRef.Namespace != "" {
			cvNamespace = rel.Spec.ComponentVersionRef.Namespace
		}

		if cvNamespace != rel.Namespace {
			granted := false
			grantList := &solarv1alpha1.ReferenceGrantList{}
			if err := r.List(ctx, grantList, client.InNamespace(cvNamespace)); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to check ReferenceGrant for cross-namespace ComponentVersion: %w", err)
			}
			for i := range grantList.Items {
				if grantPermitsComponentVersionAccess(&grantList.Items[i], rel.Namespace) {
					granted = true
					break
				}
			}
			if !granted {
				log.V(1).Info("ComponentVersion access not granted", "cv", rel.Spec.ComponentVersionRef.Name, "namespace", cvNamespace)
				skip(fmt.Sprintf("no ReferenceGrant in %s grants namespace %s access to ComponentVersion %s",
					cvNamespace, rel.Namespace, rel.Spec.ComponentVersionRef.Name))

				continue
			}
		}

		if err := r.Get(ctx, client.ObjectKey{
			Name:      rel.Spec.ComponentVersionRef.Name,
			Namespace: cvNamespace,
		}, cv); err != nil {
			if apierrors.IsNotFound(err) {
				log.V(1).Info("ComponentVersion not found", "cv", rel.Spec.ComponentVersionRef.Name)
				skip(fmt.Sprintf("ComponentVersion %s/%s not found", cvNamespace, rel.Spec.ComponentVersionRef.Name))

				continue
			}

			return ctrl.Result{}, fmt.Errorf("failed to get ComponentVersion: %w", err)
		}

		rtName := releaseRenderTaskName(rel.Namespace, rel.Name, rtTarget, rel.GetGeneration())
		releases = append(releases, releaseInfo{
			bindingKey:       binding.Namespace + "/" + binding.Name,
			bindingNamespace: binding.Namespace,
			bindingName:      binding.Name,
			name:             rel.Name,
			release:          rel,
			cv:               cv,
			rtName:           rtName,
		})
	}

	// Resolve conflicts: deduplicate by uniqueName (priority wins) and apply anti-affinity rules.
	var skipped []skippedRelease
	releases, skipped = resolveReleaseConflicts(releases)

	var agentCred *corev1.Secret
	if r.AgentAPIServerURL != "" {
		// A read error must not render the agent without its credential: that
		// would recreate its RenderTask and push a chart without the token.
		if agentCred, err = currentAgentCredential(ctx, r.Client, target); err != nil {
			return ctrl.Result{}, fmt.Errorf("reading agent credential: %w", err)
		}
	}
	if condErr := r.setResolvedCondition(ctx, target, skipped, hint); condErr != nil {
		return ctrl.Result{}, condErr
	}

	// Every accepted release's spec is computed here, before the render loop
	// below can return early, so status.resolvedBindings carries each desired
	// revision as soon as a Release changes, and a failed sibling doesn't hide it.
	for i := range releases {
		releases[i].renderSpec, releases[i].renderSpecErr = r.computeReleaseRenderTaskSpec(
			ctx, releases[i].release, releases[i].cv, registry, target, pullSecretsByHost, agentCred, signingKey)
		if releases[i].renderSpecErr != nil {
			log.V(1).Info("Cannot compute the desired revision", "release", releases[i].name, "error", releases[i].renderSpecErr)
		}
	}

	if err := r.setResolvedBindings(ctx, target, resolvedBindings(target.Namespace, releases, skipped, unresolved)); err != nil {
		return ctrl.Result{}, err
	}

	if len(releases) == 0 && !pendingDeps {
		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonAllReleaseBindingsFiltered,
			"All ReleaseBindings were filtered out by the release resolver (uniqueName conflicts or anti-affinity rules)"); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{}, nil
	}

	// Create per-release RenderTasks (one per target+release pair).
	// The renderer job handles dedup by skipping if the chart already exists in the registry.
	allRendered := true

	for i, ri := range releases {
		rt := &solarv1alpha1.RenderTask{}
		err := r.Get(ctx, client.ObjectKey{Name: ri.rtName, Namespace: target.Namespace}, rt)

		switch {
		case apierrors.IsNotFound(err):
			spec, specErr := ri.renderSpec, ri.renderSpecErr
			if specErr != nil {
				if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonMissingRegistryBinding,
					specErr.Error()); condErr != nil {
					return ctrl.Result{}, condErr
				}

				return ctrl.Result{}, fmt.Errorf("failed to compute release RenderTask spec: %w", specErr)
			}

			rt = &solarv1alpha1.RenderTask{
				Name:        ri.rtName,
				Namespace:   target.Namespace,
				Annotations: signingKey.annotations(),
				Spec:        spec,
			}

			if err := r.Create(ctx, rt); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to create release RenderTask: %w", err)
			}

			log.V(1).Info("Created release RenderTask", "release", ri.name, "renderTask", ri.rtName)
			r.Recorder.Eventf(target, nil, corev1.EventTypeNormal, "Created", "Create",
				"Created release RenderTask %s for release %s", ri.rtName, ri.name)
		case err != nil:
			return ctrl.Result{}, fmt.Errorf("failed to get release RenderTask: %w", err)
		default:
			// RenderTask exists — check for spec drift (e.g. pull secrets
			// changed after a RegistryBinding was created/updated).
			desiredSpec, specErr := ri.renderSpec, ri.renderSpecErr
			if specErr != nil {
				if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonMissingRegistryBinding,
					specErr.Error()); condErr != nil {
					return ctrl.Result{}, condErr
				}

				return ctrl.Result{}, fmt.Errorf("failed to compute release RenderTask spec for comparison: %w", specErr)
			}

			// A task that failed under an older version of the signing key
			// Secret, such as with a wrong password, is created again too.
			if !apiequality.Semantic.DeepEqual(rt.Spec, desiredSpec) || signingKey.retries(rt) {
				// rt may come from a stale cache. The UID precondition keeps this from
				// deleting a task that an earlier reconcile already recreated; that
				// task's own update requeues the Target.
				err := r.Delete(ctx, rt, client.Preconditions{UID: &rt.UID})
				if apierrors.IsConflict(err) {
					allRendered = false

					continue
				}
				if client.IgnoreNotFound(err) != nil {
					return ctrl.Result{}, fmt.Errorf("failed to delete stale release RenderTask: %w", err)
				}

				rt = &solarv1alpha1.RenderTask{
					Name:        ri.rtName,
					Namespace:   target.Namespace,
					Annotations: signingKey.annotations(),
					Spec:        desiredSpec,
				}

				if err := r.Create(ctx, rt); err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to recreate release RenderTask: %w", err)
				}

				log.V(1).Info("Recreated release RenderTask (spec drift)", "release", ri.name, "renderTask", ri.rtName)
				r.Recorder.Eventf(target, nil, corev1.EventTypeNormal, "Updated", "Update",
					"Recreated release RenderTask %s for release %s (spec drift)", ri.rtName, ri.name)
			}
		}

		// Check if release RenderTask is complete
		if apimeta.IsStatusConditionTrue(rt.Status.Conditions, ConditionTypeJobFailed) {
			if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonReleaseFailed,
				fmt.Sprintf("Release %s rendering failed", ri.name)); condErr != nil {
				return ctrl.Result{}, condErr
			}

			return ctrl.Result{}, nil
		}

		if apimeta.IsStatusConditionTrue(rt.Status.Conditions, ConditionTypeJobSucceeded) && rt.Status.ChartURL != "" {
			releases[i].chartURL = rt.Status.ChartURL

			// Ensure a RenderArtifact object exists for the pushed OCI artifact, and
			// create a RenderBinding linking this Target to it.
			aName := renderArtifactName(target.Namespace, rt.Spec.BaseURL, rt.Spec.Repository, rt.Spec.Tag)
			bName := renderBindingName(aName, target.Name)
			// Create the RenderBinding before the RenderArtifact to avoid a race
			if err := r.ensureRenderBinding(ctx, target, aName, bName, target.Spec.RenderRegistryRef); err != nil {
				if errors.Is(err, errArtifactTerminating) {
					log.V(1).Info("RenderArtifact is terminating; deferring RenderBinding until it is gone",
						"renderArtifact", aName)

					return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
				}

				return ctrl.Result{}, fmt.Errorf("failed to ensure RenderBinding for release: %w", err)
			}
			if err := r.ensureRenderArtifact(ctx, aName, rt, target.Spec.RenderRegistryRef); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to ensure RenderArtifact for release: %w", err)
			}
			releases[i].artifactName = aName
			releases[i].artifactBindingName = bName
		} else {
			allRendered = false
		}
	}

	if pendingDeps {
		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonMissingDependencies,
			"One or more bound Releases or ComponentVersions not found"); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{RequeueAfter: requeueAfterForCondition(
			apimeta.FindStatusCondition(target.Status.Conditions, ConditionTypeReleasesRendered), time.Now())}, nil
	}

	if !allRendered {
		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonPending,
			"Waiting for release RenderTasks to complete"); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{RequeueAfter: requeueAfterForCondition(
			apimeta.FindStatusCondition(target.Status.Conditions, ConditionTypeReleasesRendered), time.Now())}, nil
	}

	if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionTrue, ReasonAllRendered,
		"All releases rendered successfully"); condErr != nil {
		return ctrl.Result{}, condErr
	}

	return r.reconcileBootstrap(ctx, target, releases, registry, signingKey)
}

// reconcileBootstrap renders and publishes the Target's bootstrap chart, which bundles
// its releases. Without releases it renders an empty bootstrap.
func (r *TargetReconciler) reconcileBootstrap(ctx context.Context, target *solarv1alpha1.Target, releases []releaseInfo, registry *solarv1alpha1.Registry, signingKey *signingKey) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// Determine if a new bootstrap render is needed by checking whether the
	// current bootstrapVersion's RenderTask still matches the desired release set.
	bootstrapVersion := target.Status.BootstrapVersion
	bootstrapRTName := targetRenderTaskName(target.Name, bootstrapVersion)
	bootstrapRT := &solarv1alpha1.RenderTask{}
	bootstrapRTKey := client.ObjectKey{Name: bootstrapRTName, Namespace: target.Namespace}

	err := r.Get(ctx, bootstrapRTKey, bootstrapRT)
	if apierrors.IsNotFound(err) {
		// A missing RenderTask leads to a new version below. Ask the API
		// server before believing the cache: the task of a version just
		// written to status may not have reached it yet.
		err = r.APIReader.Get(ctx, bootstrapRTKey, bootstrapRT)
	}

	var needsNewBootstrap bool

	switch {
	case apierrors.IsNotFound(err):
		// No RenderTask for the current version: the Target has never
		// rendered, its status was lost (recreated Target, etcd lost), or the
		// task is gone. The tag of that version may still be in the registry
		// with other content, so the render gets a new version, never the
		// old one again.
		needsNewBootstrap = true
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("failed to get bootstrap RenderTask: %w", err)
	default:
		// RenderTask exists — check if the desired bootstrap input
		// (release set, resolved refs/tags, userdata, or target public key Secret)
		// or the signing key changed. The key is compared on its own so a rotation
		// re-signs the bootstrap even if no release tag changed. A bootstrap that
		// failed under an older version of the key Secret is rendered again under
		// a new version.
		desiredInput, inputErr := buildBootstrapInput(target, releases, registry.Spec.TargetPullSecretName, registry.Spec.PlainHTTP)
		if inputErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to build desired bootstrap input for comparison: %w", inputErr)
		}

		existingInput := bootstrapRT.Spec.RendererConfig.BootstrapConfig.Input
		needsNewBootstrap = !apiequality.Semantic.DeepEqual(desiredInput, existingInput) ||
			signingKey.config().GetKeyID() != bootstrapRT.Spec.Signing.GetKeyID() ||
			signingKey.retries(bootstrapRT)
	}

	// A bootstrap that rendered is only ready while its chart is in the
	// registry. It is not after SolAr's etcd was restored from a backup: the
	// status then names a version whose tag was removed long ago.
	if !needsNewBootstrap && apimeta.IsStatusConditionTrue(bootstrapRT.Status.Conditions, ConditionTypeJobSucceeded) &&
		r.bootstrapChartGone(ctx, target, registry, bootstrapRT) {
		r.Recorder.Eventf(target, nil, corev1.EventTypeWarning, "BootstrapChartMissing", "Render",
			"Bootstrap chart %s:%s is not in the registry, rendering it again under a new version",
			bootstrapRT.Spec.Repository, bootstrapRT.Spec.Tag)

		needsNewBootstrap = true
	}

	if needsNewBootstrap {
		// The version must be above every tag in the repository, also above
		// those the status does not know. Without the list there is no safe
		// version: wait for the registry instead of guessing.
		tags, tagsErr := r.listBootstrapTags(ctx, target, registry)
		if tagsErr != nil {
			if condErr := r.setCondition(ctx, target, ConditionTypeBootstrapReady, metav1.ConditionFalse, ReasonRegistryUnavailable,
				"Waiting for the registry to choose the next bootstrap version: "+tagsErr.Error()); condErr != nil {
				return ctrl.Result{}, condErr
			}

			return ctrl.Result{}, tagsErr
		}

		nextVersion, versionErr := nextBootstrapVersion(bootstrapVersion, tags)
		if versionErr != nil {
			if condErr := r.setCondition(ctx, target, ConditionTypeBootstrapReady, metav1.ConditionFalse, ReasonFailed,
				"Cannot choose the next bootstrap version: "+versionErr.Error()); condErr != nil {
				return ctrl.Result{}, condErr
			}

			return ctrl.Result{}, versionErr
		}

		bootstrapVersion = nextVersion

		spec, specErr := r.computeBootstrapRenderTaskSpec(target, releases, registry, bootstrapVersion, signingKey)
		if specErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to compute bootstrap RenderTask spec: %w", specErr)
		}

		bootstrapRTName = targetRenderTaskName(target.Name, bootstrapVersion)

		// Persist the version before creating its RenderTask: if this write
		// fails, nothing has been rendered under the version. The condition
		// goes out in the same write, so the old version's Ready is never
		// read for the new one.
		target.Status.BootstrapVersion = bootstrapVersion
		apimeta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeBootstrapReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: target.Generation,
			Reason:             ReasonPending,
			Message:            "Waiting for bootstrap RenderTask " + bootstrapRTName + " to complete",
		})
		if err := r.Status().Update(ctx, target); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Target bootstrap status: %w", err)
		}

		bootstrapRT = &solarv1alpha1.RenderTask{
			Name:        bootstrapRTName,
			Namespace:   target.Namespace,
			Annotations: signingKey.annotations(),
			Spec:        spec,
		}

		// The version is new, so a task of that name is not this render's:
		// AlreadyExists is an error here. The next reconcile compares that
		// task's input and signing key and takes another version if they differ.
		if err := r.Create(ctx, bootstrapRT); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create bootstrap RenderTask: %w", err)
		}

		log.V(1).Info("Created bootstrap RenderTask", "renderTask", bootstrapRTName, "bootstrapVersion", bootstrapVersion)
		r.Recorder.Eventf(target, nil, corev1.EventTypeNormal, "Created", "Create",
			"Created bootstrap RenderTask %s (version %d)", bootstrapRTName, bootstrapVersion)
	}

	// Update target status from bootstrap RenderTask.
	failed := apimeta.IsStatusConditionTrue(bootstrapRT.Status.Conditions, ConditionTypeJobFailed)
	succeeded := !failed && apimeta.IsStatusConditionTrue(bootstrapRT.Status.Conditions, ConditionTypeJobSucceeded)
	cond := metav1.Condition{
		Type:               ConditionTypeBootstrapReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: target.Generation,
		Reason:             ReasonPending,
		Message:            "Waiting for bootstrap RenderTask " + bootstrapRTName + " to complete",
	}
	switch {
	case failed:
		cond.Reason, cond.Message = ReasonFailed, "Bootstrap rendering failed"
	case succeeded:
		cond.Status, cond.Reason = metav1.ConditionTrue, ReasonReady
		cond.Message = "Bootstrap rendered successfully: " + bootstrapRT.Status.ChartURL
	}

	versionChanged := bootstrapVersion != target.Status.BootstrapVersion
	target.Status.BootstrapVersion = bootstrapVersion
	if apimeta.SetStatusCondition(&target.Status.Conditions, cond) || versionChanged {
		if err := r.Status().Update(ctx, target); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Target bootstrap status: %w", err)
		}
	}

	if failed {
		return ctrl.Result{}, nil
	}

	if succeeded {
		// Ensure RenderArtifact + RenderBinding exist for the bootstrap chart.
		bootstrapArtifactName := renderArtifactName(target.Namespace, bootstrapRT.Spec.BaseURL, bootstrapRT.Spec.Repository, bootstrapRT.Spec.Tag)
		bootstrapBindingName := renderBindingName(bootstrapArtifactName, target.Name)
		// Create the RenderBinding before the RenderArtifact to avoid a race
		if err := r.ensureRenderBinding(ctx, target, bootstrapArtifactName, bootstrapBindingName, target.Spec.RenderRegistryRef); err != nil {
			if errors.Is(err, errArtifactTerminating) {
				log.V(1).Info("RenderArtifact is terminating; deferring RenderBinding until it is gone",
					"renderArtifact", bootstrapArtifactName)

				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}

			return ctrl.Result{}, fmt.Errorf("failed to ensure RenderBinding for bootstrap: %w", err)
		}
		if err := r.ensureRenderArtifact(ctx, bootstrapArtifactName, bootstrapRT, target.Spec.RenderRegistryRef); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to ensure RenderArtifact for bootstrap: %w", err)
		}

		// Clean up stale RenderTasks owned by this target (old versions)
		currentRTNames := map[string]struct{}{bootstrapRTName: {}}
		for _, ri := range releases {
			currentRTNames[ri.rtName] = struct{}{}
		}
		if err := r.deleteStaleRenderTasks(ctx, target, currentRTNames); err != nil {
			// Stale cleanup is best-effort: a failure here does not affect the desired state
			// that was just reconciled. The next reconcile will retry the cleanup.
			log.Error(err, "failed to clean up stale RenderTasks")
		}

		// Clean up stale RenderBindings owned by this target.
		currentBindingNames := map[string]struct{}{bootstrapBindingName: {}}
		for _, ri := range releases {
			if ri.artifactBindingName != "" {
				currentBindingNames[ri.artifactBindingName] = struct{}{}
			}
		}
		if err := r.deleteStaleRenderBindings(ctx, target, currentBindingNames); err != nil {
			// Stale cleanup is best-effort: a failure here does not affect the desired state
			// that was just reconciled. The next reconcile will retry the cleanup.
			log.Error(err, "failed to clean up stale RenderBindings")
		}

		return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
	}

	// Still running
	return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
}

func (r *TargetReconciler) setCondition(ctx context.Context, target *solarv1alpha1.Target, condType string, status metav1.ConditionStatus, reason, message string) error {
	changed := apimeta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: target.Generation,
		Reason:             reason,
		Message:            message,
	})
	if changed {
		if err := r.Status().Update(ctx, target); err != nil {
			return fmt.Errorf("failed to update Target status condition %s: %w", condType, err)
		}
	}

	return nil
}

// setResolvedCondition sets ReleasesResolved from the bindings the resolver filtered,
// with hint (see ungrantedBindingsHint) appended to the message.
func (r *TargetReconciler) setResolvedCondition(ctx context.Context, target *solarv1alpha1.Target, skipped []skippedRelease, hint string) error {
	if len(skipped) == 0 {
		return r.setCondition(ctx, target, ConditionTypeReleasesResolved, metav1.ConditionTrue, ReasonNoConflicts, hint)
	}

	messages := make([]string, len(skipped))
	for i, s := range skipped {
		messages[i] = s.message
	}

	return r.setCondition(ctx, target, ConditionTypeReleasesResolved, metav1.ConditionTrue, ReasonResolved, withHint(strings.Join(messages, "; "), hint))
}

// skip records ri as filtered by the resolver, with message.
func skip(ri releaseInfo, message string) skippedRelease {
	return skippedRelease{
		bindingNamespace: ri.bindingNamespace,
		bindingName:      ri.bindingName,
		uniqueName:       ri.uniqueName,
		message:          message,
	}
}

// resolvedBindings lists what became of each binding for status.resolvedBindings:
// the accepted releases, the filtered ones, and the unresolved ones. An accepted
// entry names the RenderArtifact of its chart in the Target's namespace.
func resolvedBindings(namespace string, accepted []releaseInfo, skipped []skippedRelease, unresolved []solarv1alpha1.ResolvedBinding) []solarv1alpha1.ResolvedBinding {
	entries := make([]solarv1alpha1.ResolvedBinding, 0, len(accepted)+len(skipped)+len(unresolved))
	for _, ri := range accepted {
		var artifact string
		if spec := ri.renderSpec; spec.Tag != "" {
			artifact = renderArtifactName(namespace, spec.BaseURL, spec.Repository, spec.Tag)
		}

		entries = append(entries, solarv1alpha1.ResolvedBinding{
			Namespace:       ri.bindingNamespace,
			Name:            ri.bindingName,
			UniqueName:      ri.uniqueName,
			DesiredRevision: ri.renderSpec.Tag,
			RenderArtifact:  artifact,
		})
	}
	for _, s := range skipped {
		entries = append(entries, solarv1alpha1.ResolvedBinding{
			Namespace:  s.bindingNamespace,
			Name:       s.bindingName,
			UniqueName: s.uniqueName,
			Filtered:   true,
			Message:    s.message,
		})
	}

	return append(entries, unresolved...)
}

// setResolvedBindings writes entries, sorted by namespace and name, to
// status.resolvedBindings if they differ from what is stored.
func (r *TargetReconciler) setResolvedBindings(ctx context.Context, target *solarv1alpha1.Target, entries []solarv1alpha1.ResolvedBinding) error {
	slices.SortFunc(entries, func(a, b solarv1alpha1.ResolvedBinding) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	if len(entries) == 0 {
		entries = nil
	}

	if apiequality.Semantic.DeepEqual(target.Status.ResolvedBindings, entries) {
		return nil
	}

	target.Status.ResolvedBindings = entries
	if err := r.Status().Update(ctx, target); err != nil {
		return fmt.Errorf("failed to update Target resolvedBindings: %w", err)
	}

	return nil
}

// resolveReleaseConflicts deduplicates releases by uniqueName (keeping the highest-priority
// binding) and filters releases that violate anti-affinity rules of already-accepted releases.
// Releases without a uniqueName are deduplicated using the OCM component name from the CV.
// It returns the accepted releases and the filtered ones, each with a human-readable message.
func resolveReleaseConflicts(releases []releaseInfo) ([]releaseInfo, []skippedRelease) {
	if len(releases) == 0 {
		return releases, nil
	}

	// Step A: uniqueName deduplication.
	// When UniqueName is empty, fall back to the OCM component name from the CV.
	namedGroups := map[string][]releaseInfo{}

	for i, ri := range releases {
		uname := effectiveUniqueName(ri.release, ri.cv)
		releases[i].uniqueName = uname
		namedGroups[uname] = append(namedGroups[uname], releases[i])
	}

	var accepted []releaseInfo

	var skipped []skippedRelease

	// byPriority sorts releases with highest priority first; bindingKey breaks ties.
	byPriority := func(a, b releaseInfo) bool {
		if a.release.Spec.Priority != b.release.Spec.Priority {
			return a.release.Spec.Priority > b.release.Spec.Priority
		}

		return a.bindingKey < b.bindingKey
	}

	uniqueNames := make([]string, 0, len(namedGroups))
	for k := range namedGroups {
		uniqueNames = append(uniqueNames, k)
	}

	sort.Strings(uniqueNames)

	for _, uniqueName := range uniqueNames {
		group := namedGroups[uniqueName]
		sort.Slice(group, func(i, j int) bool { return byPriority(group[i], group[j]) })

		accepted = append(accepted, group[0])

		for _, loser := range group[1:] {
			skipped = append(skipped, skip(loser, fmt.Sprintf(
				"binding %s filtered: uniqueName %q conflict, lower priority than %s",
				loser.bindingKey, uniqueName, group[0].bindingKey,
			)))
		}
	}

	// Step B: anti-affinity evaluation.
	// Walk in deterministic order (priority desc, bindingKey asc); accept each release only
	// if its AntiAffinity selector does not match any already-accepted release's labels.
	sort.Slice(accepted, func(i, j int) bool { return byPriority(accepted[i], accepted[j]) })

	resolved := make([]releaseInfo, 0, len(accepted))

	for _, ri := range accepted {
		// Parse ri's own anti-affinity selector once; bail early on invalid selector.
		var riSelector labels.Selector
		if ri.release.Spec.AntiAffinity != nil {
			sel, err := metav1.LabelSelectorAsSelector(ri.release.Spec.AntiAffinity)
			if err != nil {
				skipped = append(skipped, skip(ri, fmt.Sprintf(
					"binding %s filtered: invalid antiAffinity selector: %v",
					ri.bindingKey, err,
				)))

				continue
			}

			riSelector = sel
		}

		// Check both directions: ri's anti-affinity against already-resolved labels,
		// and already-resolved anti-affinities against ri's labels.
		conflict := ""
		for _, other := range resolved {
			if riSelector != nil && riSelector.Matches(labels.Set(other.release.Labels)) {
				conflict = other.bindingKey
				break
			}

			if other.release.Spec.AntiAffinity != nil {
				otherSel, err := metav1.LabelSelectorAsSelector(other.release.Spec.AntiAffinity)
				if err == nil && otherSel.Matches(labels.Set(ri.release.Labels)) {
					conflict = other.bindingKey
					break
				}
			}
		}

		if conflict != "" {
			skipped = append(skipped, skip(ri, fmt.Sprintf(
				"binding %s filtered: anti-affinity conflict with %s",
				ri.bindingKey, conflict,
			)))
		} else {
			resolved = append(resolved, ri)
		}
	}

	return resolved, skipped
}

// deleteStaleRenderTasks removes RenderTasks owned by this target that are no
// longer needed. Any owned RenderTask whose name is not in currentRTNames is
// deleted. This covers both old bootstrap versions and old release generations.
func (r *TargetReconciler) deleteStaleRenderTasks(ctx context.Context, target *solarv1alpha1.Target, currentRTNames map[string]struct{}) error {
	log := ctrl.LoggerFrom(ctx)

	rtList := &solarv1alpha1.RenderTaskList{}
	if err := r.List(ctx, rtList,
		client.InNamespace(target.Namespace),
		client.MatchingFields{indexOwnerKind: "Target"},
	); err != nil {
		return err
	}

	for i := range rtList.Items {
		rt := &rtList.Items[i]
		if rt.Spec.OwnerName != target.Name || rt.Spec.OwnerNamespace != target.Namespace {
			continue
		}

		if _, current := currentRTNames[rt.Name]; current {
			continue
		}

		log.V(1).Info("Deleting stale RenderTask", "renderTask", rt.Name)
		if err := r.Delete(ctx, rt, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return err
		}

		r.Recorder.Eventf(target, nil, corev1.EventTypeNormal, "Deleted", "Delete",
			"Deleted stale RenderTask %s", rt.Name)
	}

	return nil
}

func (r *TargetReconciler) deleteOwnedRenderTasks(ctx context.Context, target *solarv1alpha1.Target) error {
	rtList := &solarv1alpha1.RenderTaskList{}
	if err := r.List(ctx, rtList,
		client.InNamespace(target.Namespace),
		client.MatchingFields{indexOwnerKind: "Target"},
	); err != nil {
		return err
	}

	for i := range rtList.Items {
		rt := &rtList.Items[i]
		if rt.Spec.OwnerName == target.Name && rt.Spec.OwnerNamespace == target.Namespace {
			if err := r.Delete(ctx, rt, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}

	return nil
}

// deleteStaleRenderBindings removes RenderBindings owned by this target that are no
// longer needed (artifact is not in currentBindingNames).
func (r *TargetReconciler) deleteStaleRenderBindings(ctx context.Context, target *solarv1alpha1.Target, currentBindingNames map[string]struct{}) error {
	log := ctrl.LoggerFrom(ctx)

	bindingList := &solarv1alpha1.RenderBindingList{}
	if err := r.APIReader.List(ctx, bindingList, client.InNamespace(target.Namespace)); err != nil {
		return err
	}

	for i := range bindingList.Items {
		b := &bindingList.Items[i]
		if b.Spec.OwnerKind != "Target" || b.Spec.OwnerName != target.Name || b.Spec.OwnerNamespace != target.Namespace {
			continue
		}

		if _, current := currentBindingNames[b.Name]; current {
			continue
		}

		log.V(1).Info("Deleting stale RenderBinding", "renderBinding", b.Name)
		if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
			return err
		}
	}

	return nil
}

// deleteOwnedRenderBindings removes all RenderBindings owned by this target.
// Called during Target deletion to trigger GC of any associated RenderArtifacts.
func (r *TargetReconciler) deleteOwnedRenderBindings(ctx context.Context, target *solarv1alpha1.Target) error {
	bindingList := &solarv1alpha1.RenderBindingList{}
	if err := r.APIReader.List(ctx, bindingList, client.InNamespace(target.Namespace)); err != nil {
		return err
	}

	for i := range bindingList.Items {
		b := &bindingList.Items[i]
		if b.Spec.OwnerKind == "Target" && b.Spec.OwnerName == target.Name && b.Spec.OwnerNamespace == target.Namespace {
			if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}

	return nil
}

// deleteReleaseBindings removes all ReleaseBindings that reference this target, in its own
// namespace as well as cross-namespace ones. Cross-namespace bindings are deleted regardless
// of a ReferenceGrant: without the Target they are obsolete either way.
// A missed binding would outlive the Target once its finalizer is removed, so the list
// is uncached.
func (r *TargetReconciler) deleteReleaseBindings(ctx context.Context, target *solarv1alpha1.Target) error {
	bindings, err := r.referencingReleaseBindings(ctx, target)
	if err != nil {
		return err
	}

	for i := range bindings {
		rb := &bindings[i]
		if err := r.Delete(ctx, rb); client.IgnoreNotFound(err) != nil {
			return err
		}
		r.Recorder.Eventf(target, nil, corev1.EventTypeNormal, "Deleted", "Delete",
			"Deleted ReleaseBinding %s/%s", rb.Namespace, rb.Name)
	}

	return nil
}

// referencingReleaseBindings returns every ReleaseBinding in any namespace that names
// this Target and is not being deleted, granted or not. Lists via APIReader because
// the cache may lag on concurrent binding creates.
func (r *TargetReconciler) referencingReleaseBindings(ctx context.Context, target *solarv1alpha1.Target) ([]solarv1alpha1.ReleaseBinding, error) {
	bindingList := &solarv1alpha1.ReleaseBindingList{}
	if err := r.APIReader.List(ctx, bindingList); err != nil {
		return nil, err
	}

	return slices.DeleteFunc(bindingList.Items, func(rb solarv1alpha1.ReleaseBinding) bool {
		return rb.Spec.TargetRef.Name != target.Name ||
			cmp.Or(rb.Spec.TargetRef.Namespace, rb.Namespace) != target.Namespace ||
			!rb.DeletionTimestamp.IsZero()
	}), nil
}

// reconcileUnbound publishes an empty bootstrap for a Target with PruneWhenUnbound and no
// ReleaseBindings, so the cluster removes its releases. Zero bindings can be a moment in a
// delete and recreate, so it waits for the grace period and then confirms with an uncached
// read that no binding names the Target. A binding that names it without being visible,
// e.g. for lack of a ReferenceGrant, is a desired state that cannot be read, not an empty one.
func (r *TargetReconciler) reconcileUnbound(ctx context.Context, target *solarv1alpha1.Target, ungranted []solarv1alpha1.ReleaseBinding, registry *solarv1alpha1.Registry, signingKey *signingKey) (ctrl.Result, error) {
	grace := cmp.Or(r.UnboundGracePeriod, defaultUnboundGracePeriod)
	since, _ := r.unboundSince.LoadOrStore(client.ObjectKeyFromObject(target), time.Now())
	if wait := grace - time.Since(since.(time.Time)); wait > 0 {
		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonNoReleaseBindings,
			fmt.Sprintf("No ReleaseBindings found for this target, publishing an empty bootstrap unless one is added within %s", grace)); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{RequeueAfter: wait}, nil
	}

	referencing, err := r.referencingReleaseBindings(ctx, target)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to confirm that no ReleaseBinding references the target: %w", err)
	}
	if len(referencing) > 0 || len(ungranted) > 0 {
		if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionFalse, ReasonBindingsNotGranted,
			withHint("ReleaseBindings reference this target but none is visible to it, not publishing an empty bootstrap",
				ungrantedBindingsHint(ungranted))); condErr != nil {
			return ctrl.Result{}, condErr
		}

		return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
	}

	ctrl.LoggerFrom(ctx).V(1).Info("No ReleaseBindings for target, rendering an empty bootstrap")
	if condErr := r.setCondition(ctx, target, ConditionTypeReleasesResolved, metav1.ConditionTrue, ReasonNoReleaseBindings,
		"No ReleaseBindings for this target, nothing to resolve"); condErr != nil {
		return ctrl.Result{}, condErr
	}
	if condErr := r.setCondition(ctx, target, ConditionTypeReleasesRendered, metav1.ConditionTrue, ReasonNoReleaseBindings,
		"No ReleaseBindings for this target, rendering an empty bootstrap"); condErr != nil {
		return ctrl.Result{}, condErr
	}
	if err := r.setResolvedBindings(ctx, target, nil); err != nil {
		return ctrl.Result{}, err
	}

	return r.reconcileBootstrap(ctx, target, nil, registry, signingKey)
}

// retireBootstrapVersion moves status.bootstrapVersion past every bootstrap RenderTask of the
// Target before they are deleted, and removes BootstrapReady, which would name a chart that is
// gone. GC then removes the tags, and rendering one again would push different content under a
// tag that was already published. Listed live, a task whose version never reached status may
// not be cached yet.
func (r *TargetReconciler) retireBootstrapVersion(ctx context.Context, target *solarv1alpha1.Target) error {
	rtList := &solarv1alpha1.RenderTaskList{}
	if err := r.APIReader.List(ctx, rtList, client.InNamespace(target.Namespace)); err != nil {
		return fmt.Errorf("failed to list RenderTasks: %w", err)
	}

	nextVersion := target.Status.BootstrapVersion
	for i := range rtList.Items {
		spec := &rtList.Items[i].Spec
		if spec.Type != solarv1alpha1.RendererConfigTypeBootstrap || spec.OwnerKind != "Target" ||
			spec.OwnerName != target.Name || spec.OwnerNamespace != target.Namespace {
			continue
		}

		var version int64
		if _, err := fmt.Sscanf(spec.Tag, bootstrapTagFormat, &version); err == nil && version >= nextVersion {
			nextVersion = version + 1
		}
	}

	versionChanged := nextVersion != target.Status.BootstrapVersion
	target.Status.BootstrapVersion = nextVersion
	if apimeta.RemoveStatusCondition(&target.Status.Conditions, ConditionTypeBootstrapReady) || versionChanged {
		if err := r.Status().Update(ctx, target); err != nil {
			return fmt.Errorf("failed to reset Target bootstrap status: %w", err)
		}
	}

	return nil
}

// ensureRenderArtifact creates a RenderArtifact for the given RenderTask's OCI coordinates
// if one does not already exist. Idempotent: if it already exists (possibly created by
// another Target reconciling the same shared artifact), this is a no-op
// RegistryRef for an existing artifact is kept in sync separately, by RenderArtifactReconciler
// re-pinning from RenderBinding snapshots (see ensureRenderBinding below).
func (r *TargetReconciler) ensureRenderArtifact(ctx context.Context, name string, rt *solarv1alpha1.RenderTask, registryRef solarv1alpha1.ObjectReference) error {
	log := ctrl.LoggerFrom(ctx)

	artifact := &solarv1alpha1.RenderArtifact{}
	key := client.ObjectKey{Name: name, Namespace: rt.Namespace}
	if err := r.Get(ctx, key, artifact); err == nil {
		if !artifact.DeletionTimestamp.IsZero() {
			// The artifact is terminating (stuck in OCI cleanup). The RenderBinding pointing
			// at it has already been ensured, and a fresh artifact is created on a later
			// reconcile once deletion completes. Ignore it so a stuck finalizer cannot block
			// this Target from reconciling successfully.
			log.V(1).Info("RenderArtifact is terminating; ignoring", "renderArtifact", key)

			return nil
		}

		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	artifact = &solarv1alpha1.RenderArtifact{
		Name:      name,
		Namespace: rt.Namespace,
		Spec: solarv1alpha1.RenderArtifactSpec{
			BaseURL:       rt.Spec.BaseURL,
			Repository:    rt.Spec.Repository,
			Tag:           rt.Spec.Tag,
			RenderTaskRef: rt.Name,
			RegistryRef:   &registryRef,
		},
	}

	if err := r.Create(ctx, artifact); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

// errArtifactTerminating is returned by ensureRenderBinding when the RenderArtifact a
// Target wants to bind to is being deleted. Callers translate it into a clean requeue so no
// new RenderBinding can reference a terminating RenderArtifact, which would otherwise race
// with RenderArtifactReconciler's OCI tag cleanup (a binding created in the window between
// its bound-check and the tag delete could lose its tag).
var errArtifactTerminating = errors.New("renderartifact is terminating")

// ensureRenderBinding creates a RenderBinding linking this Target to the named
// RenderArtifact if one does not already exist, and keeps an existing binding's Registry
// snapshot in sync with the Target's current reference. Idempotent.
//
// The binding snapshots the Registry this Target currently resolves (registryRef) so
// RenderArtifactReconciler can re-pin the shared RenderArtifact's RegistryRef from a
// surviving binding whenever another binding referencing the same artifact is removed.
// A snapshot left behind after Target.Spec.RenderRegistryRef changes outlives the Registry
// it names: once that Registry or its Secret is gone, re-pinning hands the artifact a
// reference cleanup cannot resolve and the finalizer stays stuck. Patching here re-triggers
// RenderArtifactReconciler (it watches RenderBindings), which re-pins the artifact.
func (r *TargetReconciler) ensureRenderBinding(ctx context.Context, target *solarv1alpha1.Target, artifactName, bindingName string, registryRef solarv1alpha1.ObjectReference) error {
	binding := &solarv1alpha1.RenderBinding{}
	if err := r.Get(ctx, client.ObjectKey{Name: bindingName, Namespace: target.Namespace}, binding); err == nil {
		if registryRefEqual(binding.Spec.RegistryRef, &registryRef) {
			return nil
		}

		latest := binding.DeepCopy()
		latest.Spec.RegistryRef = &registryRef

		return r.Patch(ctx, latest, client.MergeFrom(binding))
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	// Refuse to create a binding that references a terminating RenderArtifact. The deletion
	// path only removes the OCI tag while no binding exists; creating one in that window
	// could lose the tag. The artifact normally does not exist yet (the binding is created
	// first), so this only fires when a shared artifact is mid-deletion.
	artifact := &solarv1alpha1.RenderArtifact{}
	if err := r.Get(ctx, client.ObjectKey{Name: artifactName, Namespace: target.Namespace}, artifact); err == nil {
		if !artifact.DeletionTimestamp.IsZero() {
			return errArtifactTerminating
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	binding = &solarv1alpha1.RenderBinding{
		Name:      bindingName,
		Namespace: target.Namespace,
		Spec: solarv1alpha1.RenderBindingSpec{
			RenderArtifactRef: corev1.LocalObjectReference{Name: artifactName},
			OwnerKind:         "Target",
			OwnerName:         target.Name,
			OwnerNamespace:    target.Namespace,
			RegistryRef:       &registryRef,
		},
	}

	if err := r.Create(ctx, binding); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

func (r *TargetReconciler) computeReleaseRenderTaskSpec(ctx context.Context, rel *solarv1alpha1.Release, cv *solarv1alpha1.ComponentVersion, registry *solarv1alpha1.Registry, target *solarv1alpha1.Target, pullSecretsByHost map[string]string, agentCred *corev1.Secret, signingKey *signingKey) (solarv1alpha1.RenderTaskSpec, error) {
	chartName := fmt.Sprintf("release-%s", rel.Name)
	repo := fmt.Sprintf("%s/%s/%s", target.Namespace, rel.Namespace, chartName)

	var targetNamespace string
	if rel.Spec.TargetNamespace != nil {
		targetNamespace = *rel.Spec.TargetNamespace
	}

	resolvedResources, err := resolveResources(cv.Spec.Resources, pullSecretsByHost, r.RegistryBindingStrict)
	if err != nil {
		return solarv1alpha1.RenderTaskSpec{}, fmt.Errorf("release %s: %w", rel.Name, err)
	}

	// The renderer uses this reference to fetch the component's helm values
	// template. An empty reference skips values template rendering.
	componentRef, sourceSecretRef, err := r.resolveComponentSource(ctx, cv, target.Namespace)
	if err != nil {
		return solarv1alpha1.RenderTaskSpec{}, fmt.Errorf("release %s: %w", rel.Name, err)
	}

	// See renderInputsTag for why these inputs are part of the chart tag.
	tag := fmt.Sprintf("v0.0.%d-%s", rel.GetGeneration(), renderInputsTag(componentRef, resolvedResources, pullSecretsByHost))

	// Each key gets its own tag: the chart repository is shared by all Targets in
	// the namespace, and a re-push under a shared tag breaks earlier signatures.
	var signingKeyRef *corev1.LocalObjectReference
	if signingKey != nil {
		tag += "-" + signingKey.tag()
		signingKeyRef = new(target.Spec.Signing.SolarPrivateKeySecretRef)
	}

	// A Release opted into the Target credential gets it by reference, and the
	// credential's tag in its chart tag: the chart repository is shared by all
	// Targets in the namespace, so each credential needs its own tag, and a
	// rotated one, or a changed apiserver URL or CA, must not hit the
	// renderer's "already pushed" shortcut.
	var credRef *corev1.LocalObjectReference
	var agentConfig *solarv1alpha1.AgentCredentialConfig
	if agentCred != nil && rel.Annotations[solaradmission.AnnotationTargetCredential] == "true" {
		// The credential tag stays last: reportShowsCredential matches on it.
		tag += "-" + agentConnectionTag(r.AgentAPIServerURL, r.AgentAPIServerCA) + "-" + credentialTag(agentCred)
		credRef = &corev1.LocalObjectReference{Name: agentCred.Name}
		agentConfig = &solarv1alpha1.AgentCredentialConfig{
			APIServerURL:    r.AgentAPIServerURL,
			CAData:          r.AgentAPIServerCA,
			TargetName:      target.Name,
			TargetNamespace: target.Namespace,
		}
	}

	return solarv1alpha1.RenderTaskSpec{
		Type: solarv1alpha1.RendererConfigTypeRelease,
		ReleaseConfig: solarv1alpha1.ReleaseConfig{
			Chart: solarv1alpha1.ChartConfig{
				Name:        chartName,
				Description: fmt.Sprintf("Release of %s", rel.Spec.ComponentVersionRef.Name),
				Version:     tag,
				AppVersion:  tag,
			},
			Input: solarv1alpha1.ReleaseInput{
				Component: solarv1alpha1.ReleaseComponent{
					Name: naming.SanitizeWithHash(cv.Spec.ComponentName),
					Ref:  componentRef,
				},
				Resources:   resolvedResources,
				Entrypoint:  cv.Spec.Entrypoint,
				PullSecrets: pullSecretsByHost,
			},
			Values:          rel.Spec.Values,
			TargetNamespace: targetNamespace,
			AgentCredential: agentConfig,
		},
		TargetCredentialSecretRef: credRef,
		SigningKeySecretRef:       signingKeyRef,
		Signing:                   signingKey.config(),
		Repository:                repo,
		Tag:                       tag,
		BaseURL:                   registry.Spec.Hostname,
		PlainHTTP:                 registry.Spec.PlainHTTP,
		PushSecretRef:             registry.Spec.SolarSecretRef,
		SourceSecretRef:           sourceSecretRef,
		FailedJobTTL:              rel.Spec.FailedJobTTL,
		OwnerName:                 target.Name,
		OwnerNamespace:            target.Namespace,
		OwnerKind:                 "Target",
	}, nil
}

// resolveComponentSource returns the OCM component version reference for cv and
// the Secret holding credentials to read it. A component from a registry SolAr
// has no Registry for is read anonymously. If cv has no OCM reference, an empty
// reference is returned, since values template rendering is optional.
//
// The source registry is matched by hostname against the Registry objects in
// renderNamespace — the namespace the RenderTask, and therefore the render Job,
// lives in. A SolarSecretRef is a LocalObjectReference resolved there, and a
// Pod cannot mount a Secret from another namespace, so looking the Registry up
// anywhere else would return a name that either does not resolve or, worse,
// resolves to an unrelated same-named Secret. This matters when cv lives in a
// different namespace than the Target (a ReferenceGrant-ed catalog namespace):
// such a component is read with the target namespace's own credentials for that
// host, or anonymously if it has none.
//
// The Registry list goes straight to the API server instead of the informer
// cache. What it returns is baked into the RenderTask spec and is also what
// the drift check compares against, so a cache that has not caught up yet
// produces a RenderTask without source credentials. No watch re-enqueues the
// Target for it: the Registry watch maps a Registry only to Targets whose
// renderRegistryRef names it, while the source registry here is matched by
// hostname.
func (r *TargetReconciler) resolveComponentSource(ctx context.Context, cv *solarv1alpha1.ComponentVersion, renderNamespace string) (string, *corev1.LocalObjectReference, error) {
	ref := cv.OCMRef()
	if ref == "" {
		return "", nil, nil
	}

	regList := &solarv1alpha1.RegistryList{}
	if err := r.APIReader.List(ctx, regList, client.InNamespace(renderNamespace)); err != nil {
		return "", nil, fmt.Errorf("failed to list Registries: %w", err)
	}

	for i := range regList.Items {
		if strings.EqualFold(regList.Items[i].Spec.Hostname, cv.Spec.Registry) {
			return ref, regList.Items[i].Spec.SolarSecretRef, nil
		}
	}

	return ref, nil, nil
}

// buildBootstrapInput constructs the desired BootstrapInput from the current
// target and resolved releases. Used for both comparison and spec construction.
func buildBootstrapInput(target *solarv1alpha1.Target, releases []releaseInfo, renderRegistryPullSecret string, insecure bool) (solarv1alpha1.BootstrapInput, error) {
	resolvedReleases := map[string]solarv1alpha1.ResolvedResourceAccess{}

	for _, ri := range releases {
		if ri.uniqueName == "" {
			return solarv1alpha1.BootstrapInput{}, fmt.Errorf("release %q has empty uniqueName; resolveReleaseConflicts must run before buildBootstrapInput", ri.name)
		}

		trimmedRef := strings.TrimPrefix(ri.chartURL, "oci://")
		ref, err := ociname.ParseReference(trimmedRef)
		if err != nil {
			return solarv1alpha1.BootstrapInput{}, fmt.Errorf("failed to parse chartURL %s: %w", ri.chartURL, err)
		}

		resolvedReleases[ri.uniqueName] = solarv1alpha1.ResolvedResourceAccess{
			Repository:     ref.Context().String(),
			Tag:            ref.Identifier(),
			PullSecretName: renderRegistryPullSecret,
			Insecure:       insecure,
		}
	}

	input := solarv1alpha1.BootstrapInput{
		Releases: resolvedReleases,
		Userdata: target.Spec.Userdata,
	}
	if target.Spec.Signing != nil {
		input.TargetPublicKeySecretName = target.Spec.Signing.TargetPublicKeySecretName
	}

	return input, nil
}

func (r *TargetReconciler) computeBootstrapRenderTaskSpec(target *solarv1alpha1.Target, releases []releaseInfo, registry *solarv1alpha1.Registry, bootstrapVersion int64, signingKey *signingKey) (solarv1alpha1.RenderTaskSpec, error) {
	input, err := buildBootstrapInput(target, releases, registry.Spec.TargetPullSecretName, registry.Spec.PlainHTTP)
	if err != nil {
		return solarv1alpha1.RenderTaskSpec{}, err
	}

	releaseNames := make([]string, 0, len(releases))
	for _, ri := range releases {
		releaseNames = append(releaseNames, ri.name)
	}

	sort.Strings(releaseNames)

	chartName := fmt.Sprintf("bootstrap-%s", target.Name)
	repo := bootstrapRepository(target)
	tag := bootstrapTag(bootstrapVersion)

	var signingKeyRef *corev1.LocalObjectReference
	if signingKey != nil {
		signingKeyRef = new(target.Spec.Signing.SolarPrivateKeySecretRef)
	}

	return solarv1alpha1.RenderTaskSpec{
		Type: solarv1alpha1.RendererConfigTypeBootstrap,
		BootstrapConfig: solarv1alpha1.BootstrapConfig{
			Chart: solarv1alpha1.ChartConfig{
				Name:        chartName,
				Description: fmt.Sprintf("Bootstrap of %v", releaseNames),
				Version:     tag,
				AppVersion:  tag,
			},
			Input: input,
		},
		Signing:             signingKey.config(),
		SigningKeySecretRef: signingKeyRef,
		Repository:          repo,
		Tag:                 tag,
		BaseURL:             registry.Spec.Hostname,
		PlainHTTP:           registry.Spec.PlainHTTP,
		PushSecretRef:       registry.Spec.SolarSecretRef,
		OwnerName:           target.Name,
		OwnerNamespace:      target.Namespace,
		OwnerKind:           "Target",
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TargetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&solarv1alpha1.Target{}).
		Watches(
			&solarv1alpha1.ReleaseBinding{},
			handler.EnqueueRequestsFromMapFunc(r.mapReleaseBindingToTarget),
			builder.WithPredicates(releaseBindingSpecChangedPredicate()),
		).
		Watches(
			&solarv1alpha1.RenderTask{},
			handler.EnqueueRequestsFromMapFunc(mapRenderTaskToOwner("Target")),
			builder.WithPredicates(renderTaskStatusChangePredicate()),
		).
		Watches(
			&solarv1alpha1.Registry{},
			handler.EnqueueRequestsFromMapFunc(r.mapRegistryToTargets),
		).
		Watches(
			&solarv1alpha1.RegistryBinding{},
			handler.EnqueueRequestsFromMapFunc(r.mapRegistryBindingToTarget),
		).
		Watches(
			&solarv1alpha1.ReferenceGrant{},
			handler.EnqueueRequestsFromMapFunc(r.mapReferenceGrantToTargets),
		).
		Watches(
			&solarv1alpha1.Release{},
			handler.EnqueueRequestsFromMapFunc(r.mapReleaseToTargets),
		).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(mapAgentCredentialSecretToTarget)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapSigningKeySecretToTargets)).
		Complete(r)
}

// registryGranted checks whether a ReferenceGrant in registryNamespace permits a
// resource of fromKind in fromNamespace to reference the named registry.
// fromKind is the kind that is actually resolving the reference: each kind needs its
// own grant subject, so a grant written for one kind never authorizes another.
func registryGranted(ctx context.Context, reader client.Reader, registryNamespace, fromKind, fromNamespace string) (bool, error) {
	grantList := &solarv1alpha1.ReferenceGrantList{}
	if err := reader.List(ctx, grantList, client.InNamespace(registryNamespace)); err != nil {
		return false, err
	}
	for i := range grantList.Items {
		grant := &grantList.Items[i]
		if grantPermitsRegistryAccess(grant, fromKind, fromNamespace) {
			return true, nil
		}
	}

	return false, nil
}

// grantPermitsRegistryAccess returns true if the ReferenceGrant allows a resource of
// fromKind in fromNamespace to reference Registry resources in the grant's namespace.
func grantPermitsRegistryAccess(grant *solarv1alpha1.ReferenceGrant, fromKind, fromNamespace string) bool {
	return grantPermits(grant, solarGroup, fromKind, fromNamespace, solarGroup, "Registry")
}

// mapRegistryToTargets maps a Registry event to reconcile requests for all
// Targets that reference it — either in the same namespace or cross-namespace.
func (r *TargetReconciler) mapRegistryToTargets(ctx context.Context, obj client.Object) []reconcile.Request {
	reg, ok := obj.(*solarv1alpha1.Registry)
	if !ok {
		return nil
	}

	// Same-namespace targets
	targetList := &solarv1alpha1.TargetList{}
	if err := r.List(ctx, targetList, client.InNamespace(reg.Namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list Targets for Registry", "registry", reg.Name)

		return nil
	}

	var requests []reconcile.Request
	for _, t := range targetList.Items {
		if t.Spec.RenderRegistryRef.Name == reg.Name &&
			(t.Spec.RenderRegistryRef.Namespace == "" || t.Spec.RenderRegistryRef.Namespace == reg.Namespace) {
			requests = append(requests, reconcile.Request{
				Name:      t.Name,
				Namespace: t.Namespace,
			})
		}
	}

	// Targets bound via RegistryBinding: hostname or targetPullSecretName changes
	// change their rendered pull secrets. The binding always lives in the
	// Registry's namespace, its Target may not.
	rbList := &solarv1alpha1.RegistryBindingList{}
	if err := r.List(ctx, rbList,
		client.InNamespace(reg.Namespace),
		client.MatchingFields{indexRegistryBindingByRegistryName: reg.Name},
	); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list RegistryBindings for Registry", "registry", reg.Name)
	} else {
		for i := range rbList.Items {
			key := registryBindingTargetKey(&rbList.Items[i])
			requests = append(requests, reconcile.Request{Namespace: key.Namespace, Name: key.Name})
		}
	}

	// Cross-namespace targets: find namespaces that have been granted access to
	// registries in reg.Namespace, then check their targets.
	grantList := &solarv1alpha1.ReferenceGrantList{}
	if err := r.List(ctx, grantList, client.InNamespace(reg.Namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ReferenceGrants for cross-namespace Registry mapping")
		return requests
	}

	for i := range grantList.Items {
		grant := &grantList.Items[i]
		if !grantsRegistryResource(grant) {
			continue
		}
		for _, from := range grant.Spec.From {
			if from.Kind != "Target" || from.Group != solarGroup || from.Namespace == "" {
				continue
			}
			crossTargets := &solarv1alpha1.TargetList{}
			if err := r.List(ctx, crossTargets, client.InNamespace(from.Namespace)); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "failed to list cross-namespace Targets", "namespace", from.Namespace)
				continue
			}
			for _, t := range crossTargets.Items {
				if t.Spec.RenderRegistryRef.Name == reg.Name && t.Spec.RenderRegistryRef.Namespace == reg.Namespace {
					requests = append(requests, reconcile.Request{
						Name:      t.Name,
						Namespace: t.Namespace,
					})
				}
			}
		}
	}

	return requests
}

// collectRegistryBindings returns the RegistryBindings that point at target: the
// ones in target's namespace plus cross-namespace ones authorized by a ReferenceGrant
// in target's namespace. Reads come from the cache because the lookups need field
// indexes. A stale read only renders without a pull secret, the RegistryBinding watch
// and the pull-secret tag drift correct it on the next reconcile.
func (r *TargetReconciler) collectRegistryBindings(ctx context.Context, target *solarv1alpha1.Target) ([]solarv1alpha1.RegistryBinding, error) {
	granted, err := grantedBindingNamespaces(ctx, r, target.Namespace, "RegistryBinding")
	if err != nil {
		return nil, err
	}

	// The target's own namespace needs no grant. Dropping it from the granted list
	// keeps a self-grant from listing the same bindings twice.
	namespaces := append([]string{target.Namespace}, slices.DeleteFunc(granted, func(ns string) bool {
		return ns == target.Namespace
	})...)

	var result []solarv1alpha1.RegistryBinding

	for _, ns := range namespaces {
		list := &solarv1alpha1.RegistryBindingList{}
		if err := r.List(ctx, list,
			client.InNamespace(ns),
			client.MatchingFields{indexRegistryBindingTargetName: target.Name},
		); err != nil {
			return nil, err
		}

		for _, rb := range list.Items {
			// The index matches on targetRef.name only, a binding for a same-named
			// Target in another namespace must not apply here.
			if registryBindingTargetKey(&rb).Namespace == target.Namespace {
				result = append(result, rb)
			}
		}
	}

	// The cache returns indexed lists in map order. Sort so conflict messages
	// stay stable across reconciles.
	slices.SortFunc(result, func(a, b solarv1alpha1.RegistryBinding) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})

	return result, nil
}

// buildPullSecretsLookup resolves the Registry of every RegistryBinding pointing at
// target and returns a map from registry hostname to targetPullSecretName. Registries
// without a targetPullSecretName are included with an empty string (anonymous pull).
// Bindings for the same host must agree on the pull secret.
func (r *TargetReconciler) buildPullSecretsLookup(ctx context.Context, target *solarv1alpha1.Target) (map[string]string, error) {
	bindings, err := r.collectRegistryBindings(ctx, target)
	if err != nil {
		return nil, err
	}

	secrets := make(map[string]string, len(bindings))
	owner := make(map[string]string, len(bindings))

	for _, rb := range bindings {
		bindingKey := rb.Namespace + "/" + rb.Name

		// registryRef is local: the Registry lives in the binding's namespace.
		reg := &solarv1alpha1.Registry{}
		if err := r.Get(ctx, client.ObjectKey{
			Name:      rb.Spec.RegistryRef.Name,
			Namespace: rb.Namespace,
		}, reg); err != nil {
			return nil, fmt.Errorf("failed to get Registry %s referenced by RegistryBinding %s: %w",
				rb.Spec.RegistryRef.Name, bindingKey, err)
		}

		host := strings.ToLower(reg.Spec.Hostname)
		if prev, ok := secrets[host]; ok && prev != reg.Spec.TargetPullSecretName {
			return nil, fmt.Errorf("%w for host %q: RegistryBinding %s (pull secret %q) vs RegistryBinding %s (pull secret %q)",
				errRegistryBindingConflict, host, owner[host], prev, bindingKey, reg.Spec.TargetPullSecretName)
		}

		secrets[host], owner[host] = reg.Spec.TargetPullSecretName, bindingKey
	}

	return secrets, nil
}

// mapRegistryBindingToTarget maps a RegistryBinding event to a reconcile request
// for the referenced Target, which may live in another namespace.
func (r *TargetReconciler) mapRegistryBindingToTarget(_ context.Context, obj client.Object) []reconcile.Request {
	rb, ok := obj.(*solarv1alpha1.RegistryBinding)
	if !ok || rb.Spec.TargetRef.Name == "" {
		return nil
	}

	return []reconcile.Request{{NamespacedName: registryBindingTargetKey(rb)}}
}

// mapReferenceGrantToTargets enqueues Targets affected by a ReferenceGrant change
// either because the grant controls Registry access (Target → Registry) or because
// it controls ComponentVersion access (Release → ComponentVersion).
func (r *TargetReconciler) mapReferenceGrantToTargets(ctx context.Context, obj client.Object) []reconcile.Request {
	grant, ok := obj.(*solarv1alpha1.ReferenceGrant)
	if !ok {
		return nil
	}

	var requests []reconcile.Request

	if grantsRegistryResource(grant) {
		for _, from := range grant.Spec.From {
			if from.Kind != "Target" || from.Group != solarGroup || from.Namespace == "" {
				continue
			}
			targets := &solarv1alpha1.TargetList{}
			if err := r.List(ctx, targets, client.InNamespace(from.Namespace)); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "failed to list Targets for ReferenceGrant mapping", "namespace", from.Namespace)
				continue
			}
			for _, t := range targets.Items {
				// Enqueue targets that reference a registry specifically in the grant's namespace
				if t.Spec.RenderRegistryRef.Namespace == grant.Namespace {
					requests = append(requests, reconcile.Request{
						Name:      t.Name,
						Namespace: t.Namespace,
					})
				}
			}
		}
	}

	if grantsComponentVersionResource(grant) {
		seen := map[string]struct{}{}
		for _, from := range grant.Spec.From {
			if from.Kind != "Release" || from.Group != solarGroup || from.Namespace == "" {
				continue
			}
			bindings := &solarv1alpha1.ReleaseBindingList{}
			if err := r.List(ctx, bindings, client.InNamespace(from.Namespace)); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "failed to list ReleaseBindings for ComponentVersion grant mapping", "namespace", from.Namespace)
				continue
			}
			for _, rb := range bindings.Items {
				if rb.Spec.TargetRef.Name == "" {
					continue
				}
				targetNs := cmp.Or(rb.Spec.TargetRef.Namespace, rb.Namespace)
				key := targetNs + "/" + rb.Spec.TargetRef.Name
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				requests = append(requests, reconcile.Request{
					Name:      rb.Spec.TargetRef.Name,
					Namespace: targetNs,
				})
			}
		}
	}

	if grantsBindingToTarget(grant, "ReleaseBinding") || grantsBindingToTarget(grant, "RegistryBinding") {
		// The grant lives in the Target's namespace and authorizes bindings from
		// other namespaces. Enqueue all Targets in the grant's namespace so they pick up
		// the new or removed cross-namespace bindings.
		targets := &solarv1alpha1.TargetList{}
		if err := r.List(ctx, targets, client.InNamespace(grant.Namespace)); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "failed to list Targets for binding grant mapping", "namespace", grant.Namespace)
		} else {
			for _, t := range targets.Items {
				requests = append(requests, reconcile.Request{
					Name:      t.Name,
					Namespace: t.Namespace,
				})
			}
		}
	}

	return requests
}

// grantsRegistryResource returns true if the ReferenceGrant includes Registry in its To list.
func grantsRegistryResource(grant *solarv1alpha1.ReferenceGrant) bool {
	for _, t := range grant.Spec.To {
		if t.Kind == "Registry" && t.Group == solarGroup {
			return true
		}
	}

	return false
}

// grantsBindingToTarget returns true if the ReferenceGrant authorizes bindings of kind
// (ReleaseBinding, RegistryBinding) in another namespace to reference Targets in the
// grant's namespace.
func grantsBindingToTarget(grant *solarv1alpha1.ReferenceGrant, kind string) bool {
	return slices.ContainsFunc(grant.Spec.From, func(f solarv1alpha1.ReferenceGrantFromSubject) bool {
		return f.Kind == kind && f.Group == solarGroup
	}) && slices.ContainsFunc(grant.Spec.To, func(t solarv1alpha1.ReferenceGrantToTarget) bool {
		return t.Kind == "Target" && t.Group == solarGroup
	})
}

// grantFromNamespaces returns the namespaces whose bindings of kind the ReferenceGrant
// authorizes to reference Targets in the grant's namespace. It is the single definition
// of "granted" for bindings: the Target, the ReleaseBinding's Granted condition and the
// ReferenceGrant watch all go through it.
func grantFromNamespaces(grant *solarv1alpha1.ReferenceGrant, kind string) []string {
	if !grantsBindingToTarget(grant, kind) {
		return nil
	}

	var namespaces []string
	for _, from := range grant.Spec.From {
		// An empty namespace would make a namespaced List span all namespaces.
		if from.Kind == kind && from.Group == solarGroup && from.Namespace != "" && !slices.Contains(namespaces, from.Namespace) {
			namespaces = append(namespaces, from.Namespace)
		}
	}

	return namespaces
}

// releaseBindingGranted checks whether a ReferenceGrant in targetNamespace permits
// ReleaseBindings in fromNamespace to reference Targets there.
func releaseBindingGranted(ctx context.Context, reader client.Reader, fromNamespace, targetNamespace string) (bool, error) {
	namespaces, err := grantedBindingNamespaces(ctx, reader, targetNamespace, "ReleaseBinding")
	if err != nil {
		return false, fmt.Errorf("failed to list ReferenceGrants: %w", err)
	}

	return slices.Contains(namespaces, fromNamespace), nil
}

// grantedBindingNamespaces returns the namespaces whose bindings of kind may reference
// Targets in targetNamespace, according to the ReferenceGrants there.
func grantedBindingNamespaces(ctx context.Context, reader client.Reader, targetNamespace, kind string) ([]string, error) {
	grantList := &solarv1alpha1.ReferenceGrantList{}
	if err := reader.List(ctx, grantList, client.InNamespace(targetNamespace)); err != nil {
		return nil, err
	}

	var namespaces []string
	for i := range grantList.Items {
		for _, ns := range grantFromNamespaces(&grantList.Items[i], kind) {
			if !slices.Contains(namespaces, ns) {
				namespaces = append(namespaces, ns)
			}
		}
	}

	return namespaces, nil
}

// localReleaseBindings returns bindings whose targetRef.name is target.Name
// and whose targetRef.namespace is empty or equal to target.Namespace.
func localReleaseBindings(target *solarv1alpha1.Target, bindings []solarv1alpha1.ReleaseBinding) []solarv1alpha1.ReleaseBinding {
	var result []solarv1alpha1.ReleaseBinding
	for _, rb := range bindings {
		if rb.Spec.TargetRef.Name == target.Name &&
			(rb.Spec.TargetRef.Namespace == "" || rb.Spec.TargetRef.Namespace == target.Namespace) {
			result = append(result, rb)
		}
	}

	return result
}

// collectReleaseBindings returns the ReleaseBindings that point at target: the ones
// in target's namespace plus the cross-namespace ones authorized by a ReferenceGrant
// in target's namespace. ungranted are the cross-namespace ones no grant authorizes.
// The target's own bindings are read straight from the API server so a stale cache
// cannot drop a just-created binding.
func (r *TargetReconciler) collectReleaseBindings(ctx context.Context, target *solarv1alpha1.Target) (bindings, ungranted []solarv1alpha1.ReleaseBinding, err error) {
	allBindings := &solarv1alpha1.ReleaseBindingList{}
	if err := r.APIReader.List(ctx, allBindings, client.InNamespace(target.Namespace)); err != nil {
		return nil, nil, fmt.Errorf("failed to list ReleaseBindings: %w", err)
	}

	crossNsBindings, ungranted, err := r.collectCrossNamespaceReleaseBindings(ctx, target)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to collect cross-namespace ReleaseBindings: %w", err)
	}

	return append(localReleaseBindings(target, allBindings.Items), crossNsBindings...), ungranted, nil
}

// collectCrossNamespaceReleaseBindings returns the ReleaseBindings from other namespaces
// that reference target via spec.targetRef.name + spec.targetRef.namespace, split into
// those a ReferenceGrant in target's namespace authorizes and those none does.
func (r *TargetReconciler) collectCrossNamespaceReleaseBindings(ctx context.Context, target *solarv1alpha1.Target) (granted, ungranted []solarv1alpha1.ReleaseBinding, err error) {
	namespaces, err := grantedBindingNamespaces(ctx, r, target.Namespace, "ReleaseBinding")
	if err != nil {
		return nil, nil, err
	}

	list := &solarv1alpha1.ReleaseBindingList{}
	if err := r.List(ctx, list, client.MatchingFields{indexReleaseBindingTargetName: target.Name}); err != nil {
		return nil, nil, err
	}

	for _, rb := range list.Items {
		// The target's own namespace is collected separately as "local" straight from
		// the API server; a self-grant naming it must not list the same bindings twice.
		if rb.Namespace == target.Namespace || rb.Spec.TargetRef.Namespace != target.Namespace {
			continue
		}
		if slices.Contains(namespaces, rb.Namespace) {
			granted = append(granted, rb)
		} else {
			ungranted = append(ungranted, rb)
		}
	}

	return granted, ungranted, nil
}

// ungrantedBindingsHint summarizes ungranted per namespace for the Target's condition
// messages, or returns "" if there are none. It names no bindings.
func ungrantedBindingsHint(ungranted []solarv1alpha1.ReleaseBinding) string {
	if len(ungranted) == 0 {
		return ""
	}

	counts := map[string]int{}
	for _, rb := range ungranted {
		counts[rb.Namespace]++
	}

	parts := make([]string, 0, len(counts))
	for _, ns := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%d from namespace %s", counts[ns], ns))
	}

	return "ReleaseBindings not granted by a ReferenceGrant: " + strings.Join(parts, ", ")
}

// withHint appends hint to message, separated by "; ", when hint is set.
func withHint(message, hint string) string {
	if hint == "" {
		return message
	}
	if message == "" {
		return hint
	}

	return message + "; " + hint
}

// mapReleaseToTargets maps a Release event to reconcile requests for all
// Targets that are bound to the release via ReleaseBindings.
func (r *TargetReconciler) mapReleaseToTargets(ctx context.Context, obj client.Object) []reconcile.Request {
	rel, ok := obj.(*solarv1alpha1.Release)
	if !ok {
		return nil
	}

	bindingList := &solarv1alpha1.ReleaseBindingList{}
	if err := r.List(ctx, bindingList,
		client.InNamespace(rel.Namespace),
		client.MatchingFields{indexReleaseBindingReleaseName: rel.Name},
	); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ReleaseBindings for Release", "release", rel.Name)

		return nil
	}

	seen := map[string]struct{}{}
	var requests []reconcile.Request

	for _, rb := range bindingList.Items {
		targetNs := cmp.Or(rb.Spec.TargetRef.Namespace, rb.Namespace)

		key := targetNs + "/" + rb.Spec.TargetRef.Name
		if _, ok := seen[key]; ok {
			continue
		}

		seen[key] = struct{}{}
		requests = append(requests, reconcile.Request{
			Name:      rb.Spec.TargetRef.Name,
			Namespace: targetNs,
		})
	}

	return requests
}

func (r *TargetReconciler) mapReleaseBindingToTarget(_ context.Context, obj client.Object) []reconcile.Request {
	rb, ok := obj.(*solarv1alpha1.ReleaseBinding)
	if !ok || rb.Spec.TargetRef.Name == "" {
		return nil
	}

	targetNs := cmp.Or(rb.Spec.TargetRef.Namespace, rb.Namespace)

	return []reconcile.Request{
		{
			Name:      rb.Spec.TargetRef.Name,
			Namespace: targetNs,
		},
	}
}
