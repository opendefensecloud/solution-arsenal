// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package chart_test

import (
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// allEnabled turns on every optional object of the solar chart.
var allEnabled = []string{
	"ui.enabled=true",
	"controller.metrics.enabled=true",
	"controller.metrics.serviceMonitor.enabled=true",
	"caBundle.enabled=true",
	"caBundle.configMapName=my-ca-bundle",
	"createNamespace=true",
}

var _ = Describe("solar chart", func() {
	It("renders valid manifests with default values", func(ctx SpecContext) {
		out, objs := render(ctx, "solar", "")
		Expect(kindNames(objs)).To(ContainElements(
			"Deployment/solar-apiserver",
			"Deployment/solar-controller-manager",
			"StatefulSet/solar-etcd",
			"APIService/v1alpha1.solar.opendefense.cloud",
			"Certificate/solar-apiserver-cert",
			"Issuer/solar-apiserver-selfsigned-issuer",
		))
		Expect(out).To(ContainSubstring("cert-manager.io/inject-ca-from: default/solar-apiserver-cert"))
		Expect(out).To(ContainSubstring("--tls-cert-file="))
		Expect(out).NotTo(ContainSubstring("SSL_CERT_FILE"))
		apiserver := podSpec(objs, "solar-apiserver")
		Expect(apiserver.Volumes).To(ContainElement(HaveField("Name", "serving-cert")))
		Expect(apiserver.Containers[0].VolumeMounts).To(ContainElement(HaveField("Name", "serving-cert")))
	})

	It("renders valid manifests with every optional object enabled", func(ctx SpecContext) {
		_, objs := render(ctx, "solar", "", allEnabled...)
		Expect(kindNames(objs)).To(ContainElements(
			"Namespace/default",
			"Deployment/solar-ui",
			"ClusterRole/solar-ui",
			"ClusterRoleBinding/solar-controller-manager",
			"RoleBinding/solar-controller-manager-leader-election",
			"ClusterRole/solar-target-credential-injector",
			"Service/solar-controller-manager-metrics",
			"ServiceMonitor/solar-controller-manager",
		))
	})

	Describe("caBundle", func() {
		DescribeTable("mounts the bundle and points SSL_CERT_FILE at it",
			func(ctx SpecContext, deployment string) {
				_, objs := render(ctx, "solar", "",
					"ui.enabled=true", "caBundle.enabled=true", "caBundle.configMapName=my-ca-bundle")
				expectCABundle(objs, deployment, "my-ca-bundle")
			},
			Entry("in the controller", "solar-controller-manager"),
			Entry("in the UI", "solar-ui"),
		)

		// Each entry renders only one of the two templates that need the
		// bundle, so the other template's required check cannot satisfy it.
		DescribeTable("fails without the ConfigMap reference",
			func(ctx SpecContext, message string, sets ...string) {
				out, err := helmTemplate(ctx, "solar", "", append([]string{"caBundle.enabled=true"}, sets...)...)
				Expect(err).To(HaveOccurred())
				Expect(out).To(ContainSubstring(message))
			},
			Entry("controller without configMapName",
				"caBundle.configMapName must be set when caBundle.enabled=true"),
			Entry("controller without key",
				"caBundle.key must be set when caBundle.enabled=true",
				"caBundle.configMapName=my-ca-bundle", "caBundle.key="),
			Entry("UI without configMapName",
				"caBundle.configMapName must be set when caBundle.enabled=true",
				"controller.enabled=false", "ui.enabled=true"),
			Entry("UI without key",
				"caBundle.key must be set when caBundle.enabled=true",
				"controller.enabled=false", "ui.enabled=true", "caBundle.configMapName=my-ca-bundle", "caBundle.key="),
		)
	})

	DescribeTable("UI ClusterRole",
		func(ctx SpecContext, authMode string, impersonate bool) {
			_, objs := render(ctx, "solar", "templates/ui/clusterrole.yaml",
				"ui.enabled=true",
				"ui.oidc.issuer=https://dex.example.com",
				"ui.oidc.redirectURL=https://solar.example.com/api/auth/callback",
				"ui.args.authMode="+authMode,
			)
			grantsImpersonate := ContainElement(HaveKeyWithValue("verbs", ContainElement("impersonate")))
			if impersonate {
				Expect(field(single(objs), "rules")).To(grantsImpersonate)
			} else {
				Expect(field(single(objs), "rules")).NotTo(grantsImpersonate)
			}
		},
		Entry("grants impersonation in impersonate mode", "impersonate", true),
		Entry("grants no impersonation in token mode", "token", false),
	)

	It("renders no cert-manager objects with certManager.enabled=false", func(ctx SpecContext) {
		out, objs := render(ctx, "solar", "", "certManager.enabled=false")
		Expect(kindNames(objs)).NotTo(ContainElement(Or(HavePrefix("Certificate/"), HavePrefix("Issuer/"))))
		Expect(out).NotTo(ContainSubstring("cert-manager.io/inject-ca-from"))
		Expect(out).NotTo(ContainSubstring("--tls-cert-file="))
		Expect(out).NotTo(ContainSubstring("serving-cert"))
	})

	Describe("certManager.issuer", func() {
		DescribeTable("renders the selected issuer type",
			func(ctx SpecContext, typ string, sets ...string) {
				_, objs := render(ctx, "solar", "templates/apiserver/issuer.yaml", sets...)
				Expect(field(single(objs), "spec")).To(And(HaveLen(1), HaveKey(typ)))
			},
			Entry("self-signed by default", "selfSigned"),
			Entry("CA", "ca",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.ca.enabled=true",
				"certManager.issuer.ca.secretName=my-ca"),
			Entry("CA with selfSigned unset", "ca",
				"certManager.issuer.selfSigned=null",
				"certManager.issuer.ca.enabled=true",
				"certManager.issuer.ca.secretName=my-ca"),
			Entry("ACME", "acme",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.acme.enabled=true",
				"certManager.issuer.acme.server=https://acme.example.com/directory",
				"certManager.issuer.acme.privateKeySecretRef=acme-key"),
		)

		DescribeTable("fails on an incomplete or contradictory issuer",
			func(ctx SpecContext, message string, sets ...string) {
				out, err := helmTemplate(ctx, "solar", "", sets...)
				Expect(err).To(HaveOccurred())
				Expect(out).To(ContainSubstring(message))
			},
			Entry("with no issuer type",
				"certManager.issuer.create=true needs one of",
				"certManager.issuer.selfSigned=false"),
			// selfSigned defaults to true and used to win silently.
			Entry("CA while selfSigned is still on",
				"set only one of",
				"certManager.issuer.ca.enabled=true",
				"certManager.issuer.ca.secretName=my-ca"),
			Entry("CA and ACME",
				"set only one of",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.ca.enabled=true",
				"certManager.issuer.acme.enabled=true"),
			Entry("CA without secretName",
				"certManager.issuer.ca.secretName is required",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.ca.enabled=true"),
			Entry("ACME without server",
				"certManager.issuer.acme.server is required",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.acme.enabled=true",
				"certManager.issuer.acme.privateKeySecretRef=acme-key"),
			Entry("ACME without privateKeySecretRef",
				"certManager.issuer.acme.privateKeySecretRef is required",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.acme.enabled=true",
				"certManager.issuer.acme.server=https://acme.example.com/directory"),
			Entry("an existing issuer without its name",
				"certManager.issuer.name is required when certManager.issuer.create=false",
				"certManager.issuer.create=false"),
		)

		It("references an existing issuer with create=false", func(ctx SpecContext) {
			_, objs := render(ctx, "solar", "",
				"certManager.issuer.create=false",
				"certManager.issuer.selfSigned=false",
				"certManager.issuer.kind=ClusterIssuer",
				"certManager.issuer.name=corp-ca",
			)
			Expect(kindNames(objs)).NotTo(ContainElement(Or(HavePrefix("Issuer/"), HavePrefix("ClusterIssuer/"))))
			Expect(field(find(objs, "Certificate", "solar-apiserver-cert"), "spec", "issuerRef")).To(Equal(
				map[string]any{"kind": "ClusterIssuer", "name": "corp-ca"}))
		})
	})

	DescribeTable("disabling a component renders none of its objects",
		func(ctx SpecContext, component, toggle string) {
			_, objs := render(ctx, "solar", "", allEnabled...)
			Expect(componentKindNames(objs, component)).NotTo(BeEmpty())

			_, objs = render(ctx, "solar", "", append(allEnabled, toggle)...)
			Expect(componentKindNames(objs, component)).To(BeEmpty())
		},
		Entry("apiserver", "apiserver", "apiserver.enabled=false"),
		Entry("controller", "controller-manager", "controller.enabled=false"),
		Entry("etcd", "etcd", "etcd.enabled=false"),
		Entry("UI", "ui", "ui.enabled=false"),
	)

	// The ClusterRole carries no component label, so the table above misses it.
	It("drops the target credential ClusterRole with the apiserver", func(ctx SpecContext) {
		_, objs := render(ctx, "solar", "", "apiserver.enabled=false")
		Expect(kindNames(objs)).NotTo(ContainElement("ClusterRole/solar-target-credential-injector"))
	})

	It("renders no RBAC with rbac.create=false", func(ctx SpecContext) {
		_, objs := render(ctx, "solar", "", append(allEnabled, "rbac.create=false")...)
		for _, o := range objs {
			Expect(o.GetAPIVersion()).NotTo(HavePrefix("rbac.authorization.k8s.io/"), o.GetKind()+"/"+o.GetName())
		}
		Expect(kindNames(objs)).To(ContainElements(
			"ServiceAccount/solar-apiserver",
			"ServiceAccount/solar-controller-manager",
			"ServiceAccount/solar-ui",
		))
	})

	DescribeTable("<component>.serviceAccount",
		func(ctx SpecContext, component, fullname string, create bool, name, want string) {
			_, objs := render(ctx, "solar", "", "ui.enabled=true",
				component+".serviceAccount.create="+strconv.FormatBool(create),
				component+".serviceAccount.name="+name,
			)
			labeled := find(objs, "Deployment", fullname).GetLabels()["app.kubernetes.io/component"]
			if create {
				Expect(componentKindNames(objs, labeled)).To(ContainElement("ServiceAccount/" + want))
			} else {
				Expect(componentKindNames(objs, labeled)).NotTo(ContainElement(HavePrefix("ServiceAccount/")))
				Expect(kindNames(objs)).NotTo(ContainElement(BeElementOf("ServiceAccount/"+fullname, "ServiceAccount/"+want)))
			}
			Expect(field(find(objs, "Deployment", fullname), "spec", "template", "spec", "serviceAccountName")).
				To(Equal(want))
			Expect(field(find(objs, "ClusterRoleBinding", fullname), "subjects")).
				To(ConsistOf(HaveKeyWithValue("name", want)))
		},
		Entry("apiserver: create=false falls back to default", "apiserver", "solar-apiserver", false, "", "default"),
		Entry("apiserver: create=false uses the given name", "apiserver", "solar-apiserver", false, "existing", "existing"),
		Entry("apiserver: create=true uses the given name", "apiserver", "solar-apiserver", true, "custom", "custom"),
		Entry("controller: create=false falls back to default", "controller", "solar-controller-manager", false, "", "default"),
		Entry("controller: create=false uses the given name", "controller", "solar-controller-manager", false, "existing", "existing"),
		Entry("controller: create=true uses the given name", "controller", "solar-controller-manager", true, "custom", "custom"),
		Entry("UI: create=false falls back to default", "ui", "solar-ui", false, "", "default"),
		Entry("UI: create=false uses the given name", "ui", "solar-ui", false, "existing", "existing"),
		Entry("UI: create=true uses the given name", "ui", "solar-ui", true, "custom", "custom"),
	)

	Describe("etcd persistence", func() {
		const template = "templates/etcd/statefulset.yaml"

		It("keeps data in an emptyDir when disabled", func(ctx SpecContext) {
			_, objs := render(ctx, "solar", template, "etcd.persistence.enabled=false")
			Expect(field(single(objs), "spec", "volumeClaimTemplates")).To(BeNil())
			Expect(field(single(objs), "spec", "template", "spec", "volumes")).To(ConsistOf(
				map[string]any{"name": "data", "emptyDir": map[string]any{}}))
		})

		DescribeTable("storage class",
			func(ctx SpecContext, want any, sets ...string) {
				_, objs := render(ctx, "solar", template, sets...)
				Expect(field(single(objs), "spec", "template", "spec", "volumes")).To(BeNil())
				claims := field(single(objs), "spec", "volumeClaimTemplates")
				Expect(claims).To(HaveLen(1))
				spec := claims.([]any)[0].(map[string]any)["spec"]
				if want == nil {
					Expect(spec).NotTo(HaveKey("storageClassName"))
				} else {
					Expect(spec).To(HaveKeyWithValue("storageClassName", want))
				}
			},
			Entry("uses the cluster default when unset", nil),
			Entry("uses the named class", "fast", "etcd.persistence.storageClass=fast"),
			Entry(`disables dynamic provisioning with "-"`, "", "etcd.persistence.storageClass=-"),
			Entry("falls back to global.storageClass", "shared", "global.storageClass=shared"),
			Entry("prefers its own class over global.storageClass", "fast",
				"etcd.persistence.storageClass=fast", "global.storageClass=shared"),
		)
	})

	DescribeTable("controller metrics",
		func(ctx SpecContext, metrics, serviceMonitor bool) {
			out, objs := render(ctx, "solar", "",
				"controller.metrics.enabled="+strconv.FormatBool(metrics),
				"controller.metrics.serviceMonitor.enabled="+strconv.FormatBool(serviceMonitor),
			)
			metricsObjs := []string{
				"Service/solar-controller-manager-metrics",
				"ClusterRole/solar-controller-manager-metrics-auth",
				"ClusterRole/solar-controller-manager-metrics-reader",
				"ClusterRoleBinding/solar-controller-manager-metrics-auth",
			}
			if metrics {
				Expect(kindNames(objs)).To(ContainElements(metricsObjs))
				Expect(out).To(ContainSubstring("--metrics-secure="))
			} else {
				Expect(kindNames(objs)).NotTo(ContainElement(BeElementOf(metricsObjs)))
				Expect(out).NotTo(ContainSubstring("--metrics-secure="))
			}
			if metrics && serviceMonitor {
				Expect(kindNames(objs)).To(ContainElement("ServiceMonitor/solar-controller-manager"))
			} else {
				Expect(kindNames(objs)).NotTo(ContainElement(HavePrefix("ServiceMonitor/")))
			}
		},
		Entry("off", false, false),
		Entry("ServiceMonitor without metrics", false, true),
		Entry("metrics without ServiceMonitor", true, false),
		Entry("metrics with ServiceMonitor", true, true),
	)

	DescribeTable("merges a component's imagePullSecrets with the global ones",
		func(ctx SpecContext, template, component string) {
			pullSecrets := func(sets ...string) any {
				_, objs := render(ctx, "solar", template, append([]string{"ui.enabled=true"}, sets...)...)

				return field(single(objs), "spec", "template", "spec", "imagePullSecrets")
			}
			global := "global.imagePullSecrets[0].name=global"
			own := component + ".imagePullSecrets[0].name=own"

			Expect(pullSecrets()).To(BeNil())
			Expect(pullSecrets(global)).To(ConsistOf(HaveKeyWithValue("name", "global")))
			Expect(pullSecrets(own)).To(ConsistOf(HaveKeyWithValue("name", "own")))
			Expect(pullSecrets(global, own)).To(Equal([]any{
				map[string]any{"name": "own"},
				map[string]any{"name": "global"},
			}))
		},
		Entry("apiserver", "templates/apiserver/deployment.yaml", "apiserver"),
		Entry("controller", "templates/controller/deployment.yaml", "controller"),
		Entry("etcd", "templates/etcd/statefulset.yaml", "etcd"),
		Entry("UI", "templates/ui/deployment.yaml", "ui"),
	)

	It("merges global and renderer pull secrets for the renderer", func(ctx SpecContext) {
		out, _ := render(ctx, "solar", "templates/controller/deployment.yaml",
			"global.imagePullSecrets[0].name=global",
			"renderer.imagePullSecrets[0].name=renderer",
		)
		Expect(out).To(ContainSubstring("--renderer-image-pull-secrets=global,renderer\n"))
	})
})
