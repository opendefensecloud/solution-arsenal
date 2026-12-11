// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package chart_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("solar-discovery chart", func() {
	It("renders valid manifests with default values", func(ctx SpecContext) {
		out, objs := render(ctx, "solar-discovery", "")
		Expect(kindNames(objs)).To(ContainElements(
			"Deployment/solar-solar-discovery",
			"Service/solar-solar-discovery",
			"ServiceAccount/solar-solar-discovery",
			"ClusterRole/solar-solar-discovery",
			"Role/solar-solar-discovery",
		))
		Expect(kindNames(objs)).NotTo(ContainElement(HavePrefix("Registry/")))
		Expect(out).NotTo(ContainSubstring("SSL_CERT_FILE"))
	})

	It("renders one Registry per registries entry", func(ctx SpecContext) {
		_, objs := render(ctx, "solar-discovery", "templates/registries.yaml",
			"registries[0].hostname=Zot.example.com:5000",
			"registries[1].hostname=ghcr.io/opendefensecloud",
			"registries[1].name=ghcr",
		)
		Expect(kindNames(objs)).To(Equal([]string{"Registry/zot-example-com-5000", "Registry/ghcr"}))
		Expect(field(objs[0], "spec")).To(Equal(map[string]any{"hostname": "Zot.example.com:5000"}))
		Expect(field(objs[1], "spec")).To(Equal(map[string]any{"hostname": "ghcr.io/opendefensecloud"}))
	})

	It("renders every optional Registry field", func(ctx SpecContext) {
		_, objs := render(ctx, "solar-discovery", "templates/registries.yaml",
			"registries[0].hostname=zot.example.com",
			"registries[0].plainHTTP=true",
			"registries[0].solarSecretRef=zot-auth",
			"registries[0].targetPullSecretName=regcred",
			"registries[0].flavor=zot",
			"registries[0].webhookPath=events",
			"registries[0].scanInterval=5m",
		)
		Expect(field(single(objs), "spec")).To(Equal(map[string]any{
			"hostname":             "zot.example.com",
			"plainHTTP":            true,
			"solarSecretRef":       map[string]any{"name": "zot-auth"},
			"targetPullSecretName": "regcred",
			"flavor":               "zot",
			"webhookPath":          "events",
			"scanInterval":         "5m",
		}))
	})

	It("requires a hostname per registries entry", func(ctx SpecContext) {
		out, err := helmTemplate(ctx, "solar-discovery", "", "registries[0].name=zot")
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("registries[].hostname is required"))
	})

	It("mounts the CA bundle and points SSL_CERT_FILE at it", func(ctx SpecContext) {
		_, objs := render(ctx, "solar-discovery", "",
			"caBundle.enabled=true", "caBundle.configMapName=my-ca-bundle")
		expectCABundle(objs, "solar-solar-discovery", "my-ca-bundle")
	})

	DescribeTable("fails without the CA bundle's ConfigMap reference",
		func(ctx SpecContext, message string, sets ...string) {
			out, err := helmTemplate(ctx, "solar-discovery", "", append([]string{"caBundle.enabled=true"}, sets...)...)
			Expect(err).To(HaveOccurred())
			Expect(out).To(ContainSubstring(message))
		},
		Entry("without configMapName", "caBundle.configMapName must be set when caBundle.enabled=true"),
		Entry("without key", "caBundle.key must be set when caBundle.enabled=true",
			"caBundle.configMapName=my-ca-bundle", "caBundle.key="),
	)

	It("renders no Service with service.enabled=false", func(ctx SpecContext) {
		_, objs := render(ctx, "solar-discovery", "", "service.enabled=false")
		Expect(kindNames(objs)).NotTo(ContainElement(HavePrefix("Service/")))
		Expect(kindNames(objs)).To(ContainElement("Deployment/solar-solar-discovery"))
	})

	It("renders no RBAC with rbac.create=false", func(ctx SpecContext) {
		_, objs := render(ctx, "solar-discovery", "", "rbac.create=false")
		for _, o := range objs {
			Expect(o.GetAPIVersion()).NotTo(HavePrefix("rbac.authorization.k8s.io/"), o.GetKind()+"/"+o.GetName())
		}
		Expect(kindNames(objs)).To(ContainElement("ServiceAccount/solar-solar-discovery"))
	})

	DescribeTable("serviceAccount.create=false",
		func(ctx SpecContext, name, want string) {
			_, objs := render(ctx, "solar-discovery", "", "serviceAccount.create=false", "serviceAccount.name="+name)
			Expect(kindNames(objs)).NotTo(ContainElement(HavePrefix("ServiceAccount/")))
			Expect(field(find(objs, "Deployment", "solar-solar-discovery"), "spec", "template", "spec", "serviceAccountName")).
				To(Equal(want))
			Expect(field(find(objs, "ClusterRoleBinding", "solar-solar-discovery"), "subjects")).
				To(ConsistOf(HaveKeyWithValue("name", want)))
		},
		Entry("falls back to default", "", "default"),
		Entry("uses the given name", "existing", "existing"),
	)
})
