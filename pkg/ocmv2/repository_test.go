// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package ocmv2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/registry"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"

	testregistry "go.opendefense.cloud/solar/test/registry"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestAuthClientScopesBasicCredentials(t *testing.T) {
	const host = "registry.example.com:5000"
	client, err := authClient(host, &Credentials{Username: "user", Password: "password"})
	if err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{host, "other.example.com:5000", "registry.example.com", "registry.example.com:5001"} {
		t.Run(target, func(t *testing.T) {
			got, err := client.Credential(context.Background(), target)
			if err != nil {
				t.Fatal(err)
			}
			want := auth.EmptyCredential
			if target == host {
				want = auth.Credential{Username: "user", Password: "password"}
			}
			if got != want {
				t.Fatal("credentials did not match the expected host scope")
			}
		})
	}
}

func TestResourceContentRequestURL(t *testing.T) {
	for _, tt := range []struct {
		name                string
		componentRepository string
		resourceReference   string
		wantRequestURL      string
	}{
		{
			name:                "external resource uses HTTPS when component registry uses HTTP",
			componentRepository: "http://registry.example.com/copied",
			resourceReference:   "ghcr.io/upstream/chart:1.0",
			wantRequestURL:      "https://ghcr.io/v2/upstream/chart/manifests/1.0",
		},
		{
			name:                "external resource uses HTTPS when component registry uses HTTPS",
			componentRepository: "https://registry.example.com/copied",
			resourceReference:   "ghcr.io/upstream/chart:1.0",
			wantRequestURL:      "https://ghcr.io/v2/upstream/chart/manifests/1.0",
		},
		{
			name:                "chart in another registry uses HTTPS with HTTP component registry",
			componentRepository: "http://registry.example.com/copied",
			resourceReference:   "localhost:5000/copied/chart:1.0",
			wantRequestURL:      "https://localhost:5000/v2/copied/chart/manifests/1.0",
		},
		{
			name:                "chart in another registry uses HTTPS with HTTPS component registry",
			componentRepository: "https://registry.example.com/copied",
			resourceReference:   "localhost:5000/copied/chart:1.0",
			wantRequestURL:      "https://localhost:5000/v2/copied/chart/manifests/1.0",
		},
		{
			name:                "resource already in component registry inherits HTTP",
			componentRepository: "http://registry.example.com/copied",
			resourceReference:   "registry.example.com/copied/chart:1.0",
			wantRequestURL:      "http://registry.example.com/v2/copied/chart/manifests/1.0",
		},
		{
			name:                "resource already in component registry inherits HTTPS",
			componentRepository: "https://registry.example.com/copied",
			resourceReference:   "registry.example.com/copied/chart:1.0",
			wantRequestURL:      "https://registry.example.com/v2/copied/chart/manifests/1.0",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requestURL string
			errStopDownload := errors.New("stop download after capturing request")
			originalClient := retry.DefaultClient
			t.Cleanup(func() { retry.DefaultClient = originalClient })
			retry.DefaultClient = &http.Client{Transport: resourceTransportFunc(func(req *http.Request) (*http.Response, error) {
				requestURL = req.URL.String()

				return nil, errStopDownload
			})}

			repo, err := OpenRepository(tt.componentRepository, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := repo.Close(); err != nil {
					t.Error(err)
				}
			})
			access := &ociaccessv1.OCIImage{ImageReference: tt.resourceReference}
			access.Type = runtime.NewVersionedType(ociaccessv1.OCIImageType, ociaccessv1.Version)

			_, err = repo.resourceContent(t.Context(), nil, descruntime.Resource{Access: access})
			if !errors.Is(err, errStopDownload) {
				t.Fatalf("expected download to reach the capturing transport, got %v", err)
			}
			if requestURL != tt.wantRequestURL {
				t.Errorf("resource download URL = %q, want %q", requestURL, tt.wantRequestURL)
			}
		})
	}
}

var _ = Describe("ChartArchive", func() {
	It("extracts the chart archive from a signed Helm OCI artifact", func(ctx SpecContext) {
		const fixture = "../../test/fixtures/signing/charts"

		pkgAction := action.Package{
			Destination: GinkgoT().TempDir(),
			Sign:        true,
			Key:         "Test GPG Key",
			Keyring:     filepath.Join(fixture, "test.gpg"),
		}
		archive, err := pkgAction.Run(filepath.Join(fixture, "signed-chart"), nil)
		Expect(err).NotTo(HaveOccurred())
		chart, err := os.ReadFile(archive)
		Expect(err).NotTo(HaveOccurred())
		provenance, err := os.ReadFile(archive + ".prov")
		Expect(err).NotTo(HaveOccurred())

		server := httptest.NewServer(testregistry.New().HandleFunc())
		DeferCleanup(server.Close)
		ref := server.Listener.Addr().String() + "/charts/signed:0.1.0"
		client, err := registry.NewClient(registry.ClientOptPlainHTTP())
		Expect(err).NotTo(HaveOccurred())

		// push chart with provenance
		_, err = client.Push(chart, ref, registry.PushOptProvData(provenance))
		Expect(err).NotTo(HaveOccurred())

		repo, err := OpenRepository(server.URL+"/components", nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(repo.Close)

		// try to access chart via ocmv2
		access := &ociaccessv1.OCIImage{ImageReference: ref}
		access.Type = runtime.NewVersionedType(ociaccessv1.OCIImageType, ociaccessv1.Version)
		got, err := repo.ChartArchive(ctx, nil, resource("signed-chart", "0.1.0", access))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(chart))
	})
})

type resourceTransportFunc func(*http.Request) (*http.Response, error)

func (f resourceTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
