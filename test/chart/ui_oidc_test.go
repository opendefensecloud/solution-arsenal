// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package chart_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// uiDeployment renders the solar chart's UI deployment with the UI enabled and
// the given --set overrides.
func uiDeployment(ctx context.Context, sets ...string) (string, error) {
	return helmTemplate(ctx, "solar", "templates/ui/deployment.yaml", append([]string{"ui.enabled=true"}, sets...)...)
}

// validUIDeployment is uiDeployment for overrides that must render, checked
// like every render.
func validUIDeployment(ctx context.Context, sets ...string) string {
	GinkgoHelper()

	out, _ := render(ctx, "solar", "templates/ui/deployment.yaml", append([]string{"ui.enabled=true"}, sets...)...)

	return out
}

var _ = Describe("UI deployment OIDC arguments", func() {
	Context("without an OIDC issuer", func() {
		It("renders without requiring any OIDC value", func(ctx SpecContext) {
			out := validUIDeployment(ctx)
			Expect(out).NotTo(ContainSubstring("--oidc-"))
			// --auth-mode only reaches the OIDC provider; the noop provider ignores it.
			Expect(out).NotTo(ContainSubstring("--auth-mode"))
		})

		It("omits the client secret env var even if a secret is configured", func(ctx SpecContext) {
			out := validUIDeployment(ctx, "ui.oidc.existingSecret=solar-ui-oidc",
				"caBundle.enabled=true", "caBundle.configMapName=my-ca-bundle")
			Expect(out).To(ContainSubstring("SSL_CERT_FILE"))
			Expect(out).NotTo(ContainSubstring("SOLAR_UI_OIDC_CLIENT_SECRET"))
		})

		It("rejects impersonate mode, which would grant impersonate RBAC to an unauthenticated BFF", func(ctx SpecContext) {
			out, err := uiDeployment(ctx, "ui.args.authMode=impersonate")
			Expect(err).To(HaveOccurred())
			Expect(out).To(ContainSubstring("ui.args.authMode=impersonate needs ui.oidc.issuer"))
		})
	})

	Context("with an OIDC issuer", func() {
		It("renders the OIDC arguments", func(ctx SpecContext) {
			out := validUIDeployment(ctx,
				"ui.oidc.issuer=https://dex.example.com",
				"ui.oidc.redirectURL=https://solar.example.com/api/auth/callback",
			)
			Expect(out).To(ContainSubstring("--oidc-issuer=https://dex.example.com"))
			Expect(out).To(ContainSubstring("--oidc-client-id=solar-ui"))
			Expect(out).To(ContainSubstring("--oidc-redirect-url=https://solar.example.com/api/auth/callback"))
			Expect(out).To(ContainSubstring("--auth-mode=token"))
		})

		It("requires a redirect URL", func(ctx SpecContext) {
			out, err := uiDeployment(ctx, "ui.oidc.issuer=https://dex.example.com")
			Expect(err).To(HaveOccurred())
			Expect(out).To(ContainSubstring("ui.oidc.redirectURL is required"))
		})

		It("wires the client secret from the existing secret", func(ctx SpecContext) {
			out := validUIDeployment(ctx,
				"ui.oidc.issuer=https://dex.example.com",
				"ui.oidc.redirectURL=https://solar.example.com/api/auth/callback",
				"ui.oidc.existingSecret=solar-ui-oidc",
			)
			Expect(out).To(ContainSubstring("--oidc-client-secret=$(SOLAR_UI_OIDC_CLIENT_SECRET)"))
			Expect(out).To(ContainSubstring("name: SOLAR_UI_OIDC_CLIENT_SECRET"))
		})
	})
})
