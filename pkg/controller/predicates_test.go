// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

func TestSpecChangedPredicate(t *testing.T) {
	p := specChangedPredicate()
	for _, old := range []client.Object{
		&solarv1alpha1.ReleaseBinding{Name: "b", Generation: 1},
		&solarv1alpha1.RegistryBinding{Name: "b", Generation: 1},
		&solarv1alpha1.RenderBinding{Name: "b", Generation: 1},
	} {
		t.Run(fmt.Sprintf("%T", old), func(t *testing.T) {
			update := func(change func(client.Object)) bool {
				changed := old.DeepCopyObject().(client.Object)
				change(changed)

				return p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: changed})
			}

			if update(func(o client.Object) {
				if rb, ok := o.(*solarv1alpha1.ReleaseBinding); ok {
					rb.Status.Conditions = []metav1.Condition{{Type: solarv1alpha1.ConditionTypeDeployed}}
				}
			}) {
				t.Fatal("a status-only update must not pass")
			}
			if update(func(o client.Object) { o.SetFinalizers([]string{"x"}) }) {
				t.Fatal("a finalizer-only update must not pass")
			}
			if update(func(o client.Object) { o.SetLabels(map[string]string{"a": "b"}) }) {
				t.Fatal("a labels-only update must not pass")
			}
			if !update(func(o client.Object) { o.SetGeneration(2) }) {
				t.Fatal("a generation change must pass")
			}
			if !update(func(o client.Object) { o.SetDeletionTimestamp(new(metav1.Now())) }) {
				t.Fatal("a deletion timestamp change must pass")
			}
			if !update(func(o client.Object) { o.SetUID("recreated") }) {
				t.Fatal("a recreation under the same name must pass")
			}
			if !p.Create(event.CreateEvent{Object: old}) || !p.Delete(event.DeleteEvent{Object: old}) {
				t.Fatal("creates and deletes must pass")
			}
		})
	}
}

func TestTargetResolvedBindingsChangedPredicate(t *testing.T) {
	p := targetResolvedBindingsChangedPredicate()
	old := &solarv1alpha1.Target{Name: "t"}

	if !p.Create(event.CreateEvent{Object: old}) {
		t.Fatal("a create must pass")
	}

	conditionsOnly := old.DeepCopy()
	conditionsOnly.Status.Conditions = []metav1.Condition{{Type: "ReleasesRendered"}}
	if p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: conditionsOnly}) {
		t.Fatal("an update without a resolvedBindings change must not pass")
	}

	listed := old.DeepCopy()
	listed.Status.ResolvedBindings = []solarv1alpha1.ResolvedBinding{{Namespace: "ns", Name: "b"}}
	if !p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: listed}) {
		t.Fatal("a resolvedBindings change must pass")
	}

	if p.Delete(event.DeleteEvent{Object: old}) {
		t.Fatal("a delete must not pass: the report is garbage-collected with its Target")
	}
}

func TestRenderArtifactDigestChangedPredicate(t *testing.T) {
	p := renderArtifactDigestChangedPredicate()
	old := &solarv1alpha1.RenderArtifact{Name: "a"}

	urlOnly := old.DeepCopy()
	urlOnly.Status.ChartURL = "oci://registry.example.com/ns/a:v1"
	if p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: urlOnly}) {
		t.Fatal("an update without a digest change must not pass")
	}

	digested := old.DeepCopy()
	digested.Status.Digest = "sha256:abc"
	if !p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: digested}) {
		t.Fatal("a digest change must pass")
	}

	if p.Create(event.CreateEvent{Object: digested}) || p.Delete(event.DeleteEvent{Object: digested}) {
		t.Fatal("creates and deletes must not pass: the Target lists an artifact before it has a digest")
	}
}
