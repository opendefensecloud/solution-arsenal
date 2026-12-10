// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
	"go.opendefense.cloud/solar/pkg/naming"
	"go.opendefense.cloud/solar/pkg/ociregistry"
)

const (
	// Field index keys for looking up RenderTasks by owner.
	indexOwnerKind      = "spec.ownerKind"
	indexOwnerName      = "spec.ownerName"
	indexOwnerNamespace = "spec.ownerNamespace"

	// Field index keys for looking up ReleaseBindings by target or release name.
	indexReleaseBindingTargetName      = "spec.targetRef.name"
	indexReleaseBindingTargetNamespace = "spec.targetRef.namespace"
	indexReleaseBindingReleaseName     = "spec.releaseRef.name"

	// Field index key for looking up RegistryBindings by target name.
	indexRegistryBindingTargetName = "spec.targetRef.name"

	// Field index key for looking up RenderBindings by the RenderArtifact they reference.
	indexRenderBindingArtifactName = "spec.renderArtifactRef.name"

	// Field index keys for looking up referrers by what they reference.
	// Release: composite "<cvNamespace>/<cvName>" resolving cross-namespace refs.
	indexReleaseByCVRef = "dp.spec.componentVersionRef"
	// RegistryBinding: same-namespace lookup by registry name.
	indexRegistryBindingByRegistryName = "dp.spec.registryRef.name"

	maxK8sObjectNameLen = 253
	maxK8sLabelValueLen = 63

	// Self-finalizers: added to the referencing resource so the controller can observe deletion.
	releaseFinalizer          = "solar.opendefense.cloud/release-finalizer"
	profileFinalizer          = "solar.opendefense.cloud/profile-finalizer"
	releaseBindingFinalizer   = "solar.opendefense.cloud/releasebinding-finalizer"
	componentVersionFinalizer = "solar.opendefense.cloud/componentversion-finalizer"
	registryBindingFinalizer  = "solar.opendefense.cloud/registrybinding-finalizer"
)

// truncateName truncates a name to maxLen characters. If truncation is needed,
// it appends a short hash suffix to preserve uniqueness.
func truncateName(name string, maxLen int) string {
	if maxLen < 10 {
		maxLen = 10
	}
	if len(name) <= maxLen {
		return name
	}
	hash := sha256.Sum256([]byte(name))
	hashStr := hex.EncodeToString(hash[:])[:8]

	return name[:maxLen-9] + "-" + hashStr
}

// mapRenderTaskToOwner returns a handler.MapFunc that maps RenderTask events
// to reconcile requests for the owning resource of the specified kind.
func mapRenderTaskToOwner(kind string) handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		rt, ok := obj.(*solarv1alpha1.RenderTask)
		if !ok {
			return nil
		}

		if rt.Spec.OwnerKind != kind || rt.Spec.OwnerName == "" || rt.Spec.OwnerNamespace == "" {
			return nil
		}

		return []reconcile.Request{
			{
				Name:      rt.Spec.OwnerName,
				Namespace: rt.Spec.OwnerNamespace,
			},
		}
	}
}

// registryBindingTargetKey returns the Target rb points at. An empty
// targetRef.namespace means the binding's own namespace.
func registryBindingTargetKey(rb *solarv1alpha1.RegistryBinding) client.ObjectKey {
	return client.ObjectKey{
		Namespace: cmp.Or(rb.Spec.TargetRef.Namespace, rb.Namespace),
		Name:      rb.Spec.TargetRef.Name,
	}
}

// effectiveUniqueName returns the deduplication key for a release: Spec.UniqueName
// when set, otherwise the sanitized component name of the referenced ComponentVersion.
// This mirrors the logic in the Release controller that writes Status.EffectiveUniqueName.
func effectiveUniqueName(rel *solarv1alpha1.Release, cv *solarv1alpha1.ComponentVersion) string {
	if rel.Spec.UniqueName != "" {
		return rel.Spec.UniqueName
	}

	return naming.SanitizeWithHash(cv.Spec.ComponentName)
}

// releaseRenderTaskName returns a deterministic name for a per-release RenderTask
// scoped to a specific target. Each target creates its own release RenderTasks;
// the renderer job handles deduplication by skipping rendering if the chart
// already exists in the registry.
func releaseRenderTaskName(releaseNamespace, releaseName, targetName string, generation int64) string {
	input := fmt.Sprintf("%s/%s-%s-%d", releaseNamespace, releaseName, targetName, generation)
	hash := sha256.Sum256([]byte(input))
	hashStr := hex.EncodeToString(hash[:])[:8]

	return truncateName(fmt.Sprintf("render-rel-%s-%s", releaseName, hashStr), maxK8sObjectNameLen)
}

// bootstrapTagPrefix precedes the bootstrap version in a bootstrap chart's tag.
const bootstrapTagPrefix = "v0.0."

// bootstrapTag returns the chart tag of a bootstrap version.
func bootstrapTag(version int64) string {
	return fmt.Sprintf("%s%d", bootstrapTagPrefix, version)
}

// nextBootstrapVersion returns the version of the next bootstrap render: one
// above prev and above every bootstrap tag in tags, the tags of the Target's
// bootstrap repository.
//
// Targets pull the highest tag. What the status remembers is not enough to stay
// above it: the status is lost when the Target is created again or SolAr's etcd
// is lost or restored from a backup, while the tags stay in the registry.
// Tags that are not a bootstrap tag are ignored. A bootstrap tag that leaves no
// int64 above it is an error: skipping it would put the render below it.
func nextBootstrapVersion(prev int64, tags []string) (int64, error) {
	highest := prev

	for _, tag := range tags {
		digits, ok := strings.CutPrefix(tag, bootstrapTagPrefix)
		if !ok {
			continue
		}

		// ParseInt accepts a sign; a tag is digits only.
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			continue
		}

		v, err := strconv.ParseInt(digits, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("no bootstrap version above tag %s", tag)
		}

		highest = max(highest, v)
	}

	if highest == math.MaxInt64 {
		return 0, fmt.Errorf("no bootstrap version above %d", highest)
	}

	return highest + 1, nil
}

// targetRenderTaskName returns a deterministic name for a per-target bootstrap RenderTask.
// The bootstrapVersion changes each time the bootstrap needs re-rendering.
func targetRenderTaskName(targetName string, bootstrapVersion int64) string {
	return truncateName(fmt.Sprintf("render-tgt-%s-%d", targetName, bootstrapVersion), maxK8sObjectNameLen)
}

// renderArtifactName returns a deterministic name for a RenderArtifact based on the
// artifact's registry coordinates. Multiple RenderTasks that push to the same (namespace,
// baseURL, repository, tag) tuple will resolve to the same artifact name, enabling sharing.
func renderArtifactName(namespace, baseURL, repository, tag string) string {
	input := fmt.Sprintf("%s/%s/%s/%s", namespace, baseURL, repository, tag)
	hash := sha256.Sum256([]byte(input))
	hashStr := hex.EncodeToString(hash[:])[:8]

	return "render-art-" + hashStr
}

// renderBindingName returns a deterministic name for a RenderBinding linking a Target
// to a RenderArtifact.
func renderBindingName(artifactName, ownerName string) string {
	input := fmt.Sprintf("%s/Target/%s", artifactName, ownerName)
	hash := sha256.Sum256([]byte(input))
	hashStr := hex.EncodeToString(hash[:])[:8]

	return "render-bind-" + hashStr
}

// renderChartURL constructs the fully-qualified OCI chart URL from push coordinates.
func renderChartURL(baseURL, repository, tag string) string {
	base := baseURL
	if !strings.HasPrefix(base, "oci://") {
		base = "oci://" + base
	}

	return strings.TrimSuffix(base, "/") + "/" + repository + ":" + tag
}

// resolveResources converts ResourceAccess entries from a ComponentVersion into
// ResolvedResourceAccess for the renderer. PullSecretName is looked up from
// pullSecretsByHost by extracting the registry host from each resource's repository.
// In strict mode, an error is returned if any resource's host has no matching
// RegistryBinding.
func resolveResources(resources map[string]solarv1alpha1.ResourceAccess, pullSecretsByHost map[string]string, strict bool) (map[string]solarv1alpha1.ResolvedResourceAccess, error) {
	resolved := make(map[string]solarv1alpha1.ResolvedResourceAccess, len(resources))
	for name, ra := range resources {
		host := ociregistry.Host(ra.Repository)
		pullSecret, found := pullSecretsByHost[host]
		if strict && !found {
			return nil, fmt.Errorf("no RegistryBinding for host %q (resource %q); create a RegistryBinding or use relaxed mode", host, name)
		}

		resolved[name] = solarv1alpha1.ResolvedResourceAccess{
			Repository:     ra.Repository,
			Insecure:       ra.Insecure,
			Tag:            ra.Tag,
			Helm:           ra.Helm,
			PullSecretName: pullSecret,
		}
	}

	return resolved, nil
}

// renderInputsTag returns a short hash of the inputs that influence a rendered
// chart but not the Release generation. It is appended to the chart tag so that
// a change in them gets a new OCI tag, preventing the renderer's exists-check
// from skipping a necessary re-push.
//
// The component ref and the resource tags carry the digest pins (#874), so a
// ComponentVersion pinned after a chart was rendered from its tags is rendered
// again. Repository and insecure flag drive the OCIRepository URL and TLS
// setting. The per-resource pull-secret names drive OCIRepository.spec.secretRef,
// and the full host lookup drives the values template's pullSecretFor, which can
// reference hosts that no resource in this component uses.
func renderInputsTag(componentRef string, resolved map[string]solarv1alpha1.ResolvedResourceAccess, pullSecretsByHost map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "ref:%s;", componentRef)

	keys := make([]string, 0, len(resolved))
	for k := range resolved {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, k := range keys {
		r := resolved[k]
		fmt.Fprintf(h, "%s=%s|%s|%s|%t;", k, r.PullSecretName, r.Repository, r.Tag, r.Insecure)
	}

	hosts := make([]string, 0, len(pullSecretsByHost))
	for k := range pullSecretsByHost {
		hosts = append(hosts, k)
	}

	sort.Strings(hosts)

	for _, k := range hosts {
		fmt.Fprintf(h, "host:%s=%s;", k, pullSecretsByHost[k])
	}

	return hex.EncodeToString(h.Sum(nil))[:8]
}

// IndexFields registers field indexers on the manager for efficient lookups.
// Must be called once before any controller that uses these indexes is set up.
func IndexFields(ctx context.Context, mgr ctrl.Manager) error {
	if err := indexReleaseBindingFields(ctx, mgr); err != nil {
		return err
	}

	if err := indexRenderTaskOwnerFields(ctx, mgr); err != nil {
		return err
	}

	if err := indexRegistryBindingFields(ctx, mgr); err != nil {
		return err
	}

	if err := indexRenderBindingFields(ctx, mgr); err != nil {
		return err
	}

	return indexDeletionProtectionFields(ctx, mgr)
}

// indexDeletionProtectionFields registers the field indexers that map a referenced object
// to its referrers.
func indexDeletionProtectionFields(ctx context.Context, mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()

	// Release → ComponentVersion: composite "<cvNamespace>/<cvName>" to handle cross-namespace refs.
	if err := indexer.IndexField(ctx, &solarv1alpha1.Release{}, indexReleaseByCVRef, func(obj client.Object) []string {
		rel := obj.(*solarv1alpha1.Release)
		if rel.Spec.ComponentVersionRef.Name == "" {
			return nil
		}
		cvNs := rel.Namespace
		if rel.Spec.ComponentVersionRef.Namespace != "" {
			cvNs = rel.Spec.ComponentVersionRef.Namespace
		}

		return []string{cvNs + "/" + rel.Spec.ComponentVersionRef.Name}
	}); err != nil {
		return err
	}

	// RegistryBinding → Registry: same-namespace, index by registry name.
	return indexer.IndexField(ctx, &solarv1alpha1.RegistryBinding{}, indexRegistryBindingByRegistryName, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.RegistryBinding)
		if rb.Spec.RegistryRef.Name == "" {
			return nil
		}

		return []string{rb.Spec.RegistryRef.Name}
	})
}

func indexReleaseBindingFields(ctx context.Context, mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()

	if err := indexer.IndexField(ctx, &solarv1alpha1.ReleaseBinding{}, indexReleaseBindingTargetName, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.ReleaseBinding)
		if rb.Spec.TargetRef.Name == "" {
			return nil
		}

		return []string{rb.Spec.TargetRef.Name}
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &solarv1alpha1.ReleaseBinding{}, indexReleaseBindingTargetNamespace, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.ReleaseBinding)
		// Empty namespace is intentionally indexed as "" — the same-namespace collection
		// in target_controller.go treats "" as the binding's own namespace and also
		// accepts an explicit namespace equal to the target's own namespace.
		return []string{rb.Spec.TargetRef.Namespace}
	}); err != nil {
		return err
	}

	return indexer.IndexField(ctx, &solarv1alpha1.ReleaseBinding{}, indexReleaseBindingReleaseName, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.ReleaseBinding)
		if rb.Spec.ReleaseRef.Name == "" {
			return nil
		}

		return []string{rb.Spec.ReleaseRef.Name}
	})
}

func indexRegistryBindingFields(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &solarv1alpha1.RegistryBinding{}, indexRegistryBindingTargetName, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.RegistryBinding)
		if rb.Spec.TargetRef.Name == "" {
			return nil
		}

		return []string{rb.Spec.TargetRef.Name}
	})
}

// indexRenderTaskOwnerFields registers field indexers on the manager for
// looking up RenderTasks by owner kind, name, and namespace.
func indexRenderTaskOwnerFields(ctx context.Context, mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()

	if err := indexer.IndexField(ctx, &solarv1alpha1.RenderTask{}, indexOwnerKind, func(obj client.Object) []string {
		rt := obj.(*solarv1alpha1.RenderTask)
		if rt.Spec.OwnerKind == "" {
			return nil
		}

		return []string{rt.Spec.OwnerKind}
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &solarv1alpha1.RenderTask{}, indexOwnerName, func(obj client.Object) []string {
		rt := obj.(*solarv1alpha1.RenderTask)
		if rt.Spec.OwnerName == "" {
			return nil
		}

		return []string{rt.Spec.OwnerName}
	}); err != nil {
		return err
	}

	return indexer.IndexField(ctx, &solarv1alpha1.RenderTask{}, indexOwnerNamespace, func(obj client.Object) []string {
		rt := obj.(*solarv1alpha1.RenderTask)
		if rt.Spec.OwnerNamespace == "" {
			return nil
		}

		return []string{rt.Spec.OwnerNamespace}
	})
}

// indexRenderBindingFields registers field indexers for RenderBinding lookups.
// The same owner field key names as RenderTask are used; controller-runtime
// indexes are keyed per object type, so there is no conflict.
func indexRenderBindingFields(ctx context.Context, mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()

	if err := indexer.IndexField(ctx, &solarv1alpha1.RenderBinding{}, indexOwnerKind, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.RenderBinding)
		if rb.Spec.OwnerKind == "" {
			return nil
		}

		return []string{rb.Spec.OwnerKind}
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &solarv1alpha1.RenderBinding{}, indexOwnerName, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.RenderBinding)
		if rb.Spec.OwnerName == "" {
			return nil
		}

		return []string{rb.Spec.OwnerName}
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &solarv1alpha1.RenderBinding{}, indexOwnerNamespace, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.RenderBinding)
		if rb.Spec.OwnerNamespace == "" {
			return nil
		}

		return []string{rb.Spec.OwnerNamespace}
	}); err != nil {
		return err
	}

	return indexer.IndexField(ctx, &solarv1alpha1.RenderBinding{}, indexRenderBindingArtifactName, func(obj client.Object) []string {
		rb := obj.(*solarv1alpha1.RenderBinding)
		if rb.Spec.RenderArtifactRef.Name == "" {
			return nil
		}

		return []string{rb.Spec.RenderArtifactRef.Name}
	})
}
