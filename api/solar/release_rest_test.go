// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package solar_test

import (
	"context"
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.opendefense.cloud/solar/api/solar"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Release REST", func() {
	Describe("Validate (create path)", func() {
		It("rejects an empty componentVersionRef.name", func() {
			r := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: ""},
					UniqueName:          "kyverno",
				},
			}
			errs := r.Validate(context.Background())
			Expect(errs).NotTo(BeEmpty())
			Expect(errs[0].Field).To(Equal("spec.componentVersionRef.name"))
		})

		DescribeTable("rejects names the renderer would print into manifests",
			func(field string, mutate func(*solar.ReleaseSpec)) {
				r := &solar.Release{
					Spec: solar.ReleaseSpec{ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"}},
				}
				mutate(&r.Spec)
				errs := r.Validate(context.Background())
				Expect(errs).NotTo(BeEmpty())
				Expect(errs[0].Field).To(Equal(field))
			},
			Entry("targetNamespace", "spec.targetNamespace", func(s *solar.ReleaseSpec) {
				s.TargetNamespace = new("apps\n---\nkind: Namespace")
			}),
			Entry("uniqueName", "spec.uniqueName", func(s *solar.ReleaseSpec) { s.UniqueName = "Kyverno" }),
			Entry("componentVersionRef.name", "spec.componentVersionRef.name", func(s *solar.ReleaseSpec) {
				s.ComponentVersionRef.Name = "kyverno\nv1"
			}),
		)

		It("accepts a targetNamespace", func() {
			r := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
					TargetNamespace:     new("kyverno"),
				},
			}
			Expect(r.Validate(context.Background())).To(BeEmpty())
		})

		It("accepts a non-empty UniqueName", func() {
			r := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
					UniqueName:          "kyverno",
				},
			}
			Expect(r.Validate(context.Background())).To(BeEmpty())
		})

		// Each entry is also a selector the release resolver fails to parse, so
		// the API rejects what would otherwise only show as a filtered binding.
		DescribeTable("rejects an invalid antiAffinity selector",
			func(field string, selector *metav1.LabelSelector) {
				_, err := metav1.LabelSelectorAsSelector(selector)
				Expect(err).To(HaveOccurred())

				r := &solar.Release{
					Spec: solar.ReleaseSpec{
						ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
						AntiAffinity:        selector,
					},
				}
				errs := r.Validate(context.Background())
				Expect(errs).NotTo(BeEmpty())
				Expect(errs[0].Field).To(Equal(field))
			},
			Entry("label value", "spec.antiAffinity.matchLabels", &metav1.LabelSelector{
				MatchLabels: map[string]string{"a": "has space"},
			}),
			Entry("label key", "spec.antiAffinity.matchLabels", &metav1.LabelSelector{
				MatchLabels: map[string]string{"has space": "a"},
			}),
			Entry("expression key", "spec.antiAffinity.matchExpressions[0].key", &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "has space", Operator: metav1.LabelSelectorOpExists}},
			}),
			Entry("expression value", "spec.antiAffinity.matchExpressions[0].values[0]", &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: metav1.LabelSelectorOpIn, Values: []string{"has space"}}},
			}),
			Entry("unknown operator", "spec.antiAffinity.matchExpressions[0].operator", &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Near"}},
			}),
			Entry("In without values", "spec.antiAffinity.matchExpressions[0].values", &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: metav1.LabelSelectorOpIn}},
			}),
			Entry("Exists with values", "spec.antiAffinity.matchExpressions[0].values", &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: metav1.LabelSelectorOpExists, Values: []string{"b"}}},
			}),
		)

		DescribeTable("rejects an empty antiAffinity selector, which would match every Release",
			func(selector *metav1.LabelSelector) {
				r := &solar.Release{
					Spec: solar.ReleaseSpec{
						ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
						AntiAffinity:        selector,
					},
				}
				errs := r.Validate(context.Background())
				Expect(errs).To(HaveLen(1))
				Expect(errs[0].Field).To(Equal("spec.antiAffinity"))
			},
			Entry("no fields", &metav1.LabelSelector{}),
			Entry("empty matchLabels", &metav1.LabelSelector{MatchLabels: map[string]string{}}),
			Entry("empty matchExpressions", &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{}}),
		)

		DescribeTable("accepts a valid antiAffinity selector",
			func(selector *metav1.LabelSelector) {
				r := &solar.Release{
					Spec: solar.ReleaseSpec{
						ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
						AntiAffinity:        selector,
					},
				}
				Expect(r.Validate(context.Background())).To(BeEmpty())
			},
			Entry("none", nil),
			Entry("labels and expressions", &metav1.LabelSelector{
				MatchLabels: map[string]string{"app.kubernetes.io/name": "kyverno"},
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "tier", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"edge"}},
				},
			}),
		)
	})

	Describe("ValidateUpdate (update path)", func() {
		It("rejects an empty UniqueName", func() {
			old := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
					UniqueName:          "kyverno",
				},
			}
			updated := old.DeepCopy()
			updated.Spec.UniqueName = ""
			errs := updated.ValidateUpdate(context.Background(), old)
			Expect(errs).NotTo(BeEmpty())
			Expect(errs[0].Field).To(Equal("spec.uniqueName"))
		})

		It("rejects a changed UniqueName", func() {
			old := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
					UniqueName:          "kyverno",
				},
			}
			updated := old.DeepCopy()
			updated.Spec.UniqueName = "kyverno-renamed"
			errs := updated.ValidateUpdate(context.Background(), old)
			Expect(errs).NotTo(BeEmpty())
			Expect(errs[0].Field).To(Equal("spec.uniqueName"))
		})

		It("accepts an unchanged UniqueName", func() {
			r := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
					UniqueName:          "kyverno",
				},
			}
			Expect(r.ValidateUpdate(context.Background(), r.DeepCopy())).To(BeEmpty())
		})

		It("rejects a change to an invalid antiAffinity selector", func() {
			old := &solar.Release{
				Spec: solar.ReleaseSpec{ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"}},
			}
			updated := old.DeepCopy()
			updated.Spec.AntiAffinity = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "has space"}}
			errs := updated.ValidateUpdate(context.Background(), old)
			Expect(errs).NotTo(BeEmpty())
			Expect(errs[0].Field).To(Equal("spec.antiAffinity.matchLabels"))
		})

		It("accepts an update that leaves a stored invalid antiAffinity selector alone", func() {
			old := &solar.Release{
				Spec: solar.ReleaseSpec{
					ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
					AntiAffinity:        &metav1.LabelSelector{MatchLabels: map[string]string{"a": "has space"}},
				},
			}
			updated := old.DeepCopy()
			updated.Spec.Priority = 5
			Expect(updated.ValidateUpdate(context.Background(), old)).To(BeEmpty())
		})
	})

	Describe("ReleaseSpec JSON", func() {
		It("serializes UniqueName", func() {
			spec := solar.ReleaseSpec{
				ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
				UniqueName:          "kyverno",
			}
			data, err := json.Marshal(spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(ContainSubstring(`"uniqueName":"kyverno"`))
		})

		It("deserializes UniqueName", func() {
			data := []byte(`{"componentVersionRef":{"name":"kyverno-v1"},"uniqueName":"kyverno"}`)
			var spec solar.ReleaseSpec
			Expect(json.Unmarshal(data, &spec)).To(Succeed())
			Expect(spec.UniqueName).To(Equal("kyverno"))
		})

		It("round-trips UniqueName through JSON", func() {
			original := solar.ReleaseSpec{
				ComponentVersionRef: solar.ObjectReference{Name: "kyverno-v1"},
				UniqueName:          "kyverno",
			}
			data, err := json.Marshal(original)
			Expect(err).NotTo(HaveOccurred())
			var restored solar.ReleaseSpec
			Expect(json.Unmarshal(data, &restored)).To(Succeed())
			Expect(restored.UniqueName).To(Equal(original.UniqueName))
		})
	})
})
