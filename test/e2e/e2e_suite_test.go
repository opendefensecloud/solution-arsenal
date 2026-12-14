// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"k8s.io/apimachinery/pkg/util/rand"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"sigs.k8s.io/yaml"

	"go.opendefense.cloud/solar/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	waitTimeout      = "5m"
	zotDiscoveryHost = "172.30.255.200:443"
	zotDeployHost    = "172.30.255.201:443"
)

var (
	kindCluster = func() string {
		if v, ok := os.LookupEnv("KIND_CLUSTER"); ok {
			return v
		} else {
			return "kind"
		}
	}()
	kindBinary     = test.EnvName("kind")
	helmBinary     = test.EnvName("helm")
	kubectlBinary  = test.EnvName("kubectl")
	makeBinary     = test.EnvName("make")
	ocmBinary      = test.EnvName("ocm")
	cosignBinary   = test.EnvName("cosign")
	kubeConfigPath = ""
	registryProxy  *url.URL
)

// TestE2E runs the end-to-end (e2e) test suite for the project. These tests execute in an isolated,
// temporary environment to validate project changes with the purpose of being used in CI jobs.
// The default setup requires Kind, builds/loads the Manager Docker image locally, and installs
// CertManager.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	logf("Starting project-v4 integration test suite\n")
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	// Setup e2e Cluster
	cmd := exec.Command(makeBinary, "e2e-cluster", "SKIP_SOLAR=true", "SKIP_DISCOVERY=true")
	_, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())

	if os.Getenv("KIND_PROXY_ENABLED") == "true" {
		proxyURL := os.Getenv("KIND_PROXY_URL")
		Expect(proxyURL).NotTo(BeEmpty(), "KIND_PROXY_URL must be set (see Makefile)")
		registryProxy, err = url.Parse(proxyURL)
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Setenv("HTTP_PROXY", proxyURL)
		GinkgoT().Setenv("HTTPS_PROXY", proxyURL)
		GinkgoT().Setenv("NO_PROXY", "localhost,127.0.0.1,::1")
	}

	// Let's retrieve the kubeconfig of the kind cluster
	By("fetching the kubeconfig from kind")
	f, err := os.CreateTemp("", "e2e-kubeconfig")
	Expect(err).NotTo(HaveOccurred())
	defer f.Close()
	cmd = exec.Command(kindBinary, "get", "kubeconfig", fmt.Sprintf("--name=%s", kindCluster))
	kc, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())
	_, err = f.WriteString(kc)
	Expect(err).NotTo(HaveOccurred())
	Expect(f.Sync()).To(Succeed())
	kubeConfigPath = f.Name()

	By("reading the discovery registry LoadBalancer address")
	cmd = exec.Command(kubectlBinary, "get", "service/zot-discovery", "-n", "zot",
		"-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
	zotDiscoveryIP, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())
	Expect(net.JoinHostPort(zotDiscoveryIP, "443")).To(Equal(zotDiscoveryHost))
})

var _ = AfterSuite(func() {
	if kubeConfigPath != "" {
		os.Remove(kubeConfigPath)
	}
})

// ------------------------------- HELPER -------------------------------------

func setCmdContext(cmd *exec.Cmd) error {
	dir, err := getProjectDir()
	if err != nil {
		return err
	}
	// Default to the project directory, but respect a caller that set its own:
	// the OCM CLI's helm and file input methods resolve relative paths against
	// the working directory, so building a component from a temp dir needs it.
	if cmd.Dir == "" {
		cmd.Dir = dir
	}
	env := append(os.Environ(), "GO111MODULE=on", fmt.Sprintf("KUBECONFIG=%s", kubeConfigPath))
	cmd.Env = append(cmd.Env, env...)

	return nil
}

// run executes the provided command within this context
func run(cmd *exec.Cmd) (string, error) {
	return runWithEnv(cmd)
}

// runWithEnv executes cmd, with extraEnv taking precedence over the inherited
// environment: setCmdContext appends os.Environ() first, so a variable that has
// to be overridden must come after it.
func runWithEnv(cmd *exec.Cmd, extraEnv ...string) (string, error) {
	if err := setCmdContext(cmd); err != nil {
		return "", err
	}

	cmd.Env = append(cmd.Env, extraEnv...)

	command := strings.Join(cmd.Args, " ")
	logf("running: %q\n", command)

	output, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s failed with error: %q, output: %s", command, err, string(output))
	}

	return string(output), err
}

// getNonEmptyLines converts given command output string into individual objects
// according to line breakers, and ignores the empty elements in it.
func getNonEmptyLines(output string) []string {
	var res []string
	for element := range strings.SplitSeq(output, "\n") {
		if element != "" {
			res = append(res, element)
		}
	}

	return res
}

// getProjectDir will return the directory where the project is
func getProjectDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return wd, fmt.Errorf("failed to get current working directory: %w", err)
	}
	wd = strings.ReplaceAll(wd, "/test/e2e", "")

	return wd, nil
}

func logf(format string, a ...any) {
	_, _ = fmt.Fprintf(GinkgoWriter, format, a...)
}

// applyResource applies a resource in the namespace
func applyResource(namespace, file string) {
	GinkgoHelper()

	cmd := exec.Command(kubectlBinary, "apply", "-n", namespace, "-f", file)
	_, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())
}

// renderFixture copies a fixture template to a temp file with each placeholder
// replaced (old, new pairs as for strings.NewReplacer) and returns its path. The
// caller removes the file. os.CreateTemp creates it 0600, so it may hold tokens.
func renderFixture(file string, oldnew ...string) string {
	GinkgoHelper()

	raw, err := os.ReadFile(file)
	Expect(err).NotTo(HaveOccurred())

	f, err := os.CreateTemp("", "e2e-"+filepath.Base(file)+"-*")
	Expect(err).NotTo(HaveOccurred())
	_, err = strings.NewReplacer(oldnew...).WriteString(f, string(raw))
	Expect(err).NotTo(HaveOccurred())
	Expect(f.Close()).To(Succeed())

	return f.Name()
}

// setupTestNS creates a temporary namespace in the cluster
func setupTestNS() string {
	GinkgoHelper()

	testns := fmt.Sprintf("testns-%s", rand.String(5))
	cmd := exec.Command(kubectlBinary, "create", "namespace", testns)
	_, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())

	cmd = exec.Command(kubectlBinary, "label", "namespace", testns, "trust=enabled", "--overwrite")
	_, err = run(cmd)
	Expect(err).NotTo(HaveOccurred())

	Eventually(func() error {
		cmd := exec.Command(kubectlBinary, "get", "configmap", "-n", testns, "root-bundle")
		_, err := run(cmd)

		return err
	}).Should(Succeed())

	return testns
}

// zotCACert reads the cluster's self-signed CA out of the zot-tls secret.
func zotCACert() []byte {
	GinkgoHelper()

	cmd := exec.Command(kubectlBinary, "get", "secret", "zot-tls", "-n", "zot", "-o", "jsonpath={.data.ca\\.crt}")
	output, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())

	caCert, err := base64.StdEncoding.DecodeString(output)
	Expect(err).NotTo(HaveOccurred())

	return caCert
}

// newZotClient connects to Zot with the cluster CA and admin credentials.
func newZotClient(host string) *remote.Registry {
	GinkgoHelper()

	caCertPool := x509.NewCertPool()
	caCertPool.AppendCertsFromPEM(zotCACert())

	zotDeploy, err := remote.NewRegistry(host)
	Expect(err).NotTo(HaveOccurred())
	zotDeploy.Client = &auth.Client{
		Credential: auth.StaticCredential(host, auth.Credential{
			Username: "admin",
			Password: "admin",
		}),
		Client: &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyURL(registryProxy),
				TLSClientConfig: &tls.Config{
					RootCAs: caCertPool,
				},
			},
		},
	}

	return zotDeploy
}

// getStatusCondition gets a status condition of an object
func getStatusCondition(namespace string, typename string, condition string) bool {
	GinkgoHelper()

	cmd := exec.Command(kubectlBinary, "get", "-n", namespace, typename,
		"-o", fmt.Sprintf("jsonpath={.status.conditions[?(@.type=='%s')].status}", condition))
	output, err := run(cmd)
	if err != nil {
		return false
	}

	return strings.TrimSpace(output) == "True"
}

// patchYAMLFile returns the path to a temporary file containing the yaml file with the applied patch
func patchYAMLFile(path string, patch string) string {
	GinkgoHelper()

	b, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	json, err := yaml.YAMLToJSON(b)
	Expect(err).NotTo(HaveOccurred())

	p, err := jsonpatch.DecodePatch([]byte(patch))
	Expect(err).NotTo(HaveOccurred())

	patchedJSON, err := p.Apply(json)
	Expect(err).NotTo(HaveOccurred())

	patchedYAML, err := yaml.JSONToYAML(patchedJSON)
	Expect(err).NotTo(HaveOccurred())

	f, err := os.CreateTemp("", "patched-*.yaml")
	Expect(err).NotTo(HaveOccurred())
	defer f.Close()

	_, err = f.Write(patchedYAML)
	Expect(err).NotTo(HaveOccurred())

	return f.Name()
}

// createPullSecret creates a docker-registry Secret named "ghcr-pull-secret" in the given namespace
// using the provided token. It is a no-op when token is empty.
func createPullSecret(namespace string) error {
	dir, err := getProjectDir()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(dir, "hack", "ensure-ghcr-pull-secret.sh"), namespace)
	_, err = run(cmd)

	return err
}

// getRenderArtifactsByRepo returns the names of all RenderArtifacts in namespace whose
// spec.repository equals repo (e.g. "testns/release-my-release").
func getRenderArtifactsByRepo(namespace, repo string) []string {
	GinkgoHelper()
	cmd := exec.Command(kubectlBinary, "get", "renderartifacts", "-n", namespace,
		"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.repository=="%s")]}{.metadata.name}{"\n"}{end}`, repo))
	output, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())

	return getNonEmptyLines(output)
}

// getRenderBindingsByArtifact returns the names of all RenderBindings in namespace
// that reference the given RenderArtifact name via spec.renderArtifactRef.name.
func getRenderBindingsByArtifact(namespace, artifactName string) []string {
	GinkgoHelper()
	cmd := exec.Command(kubectlBinary, "get", "renderbindings", "-n", namespace,
		"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.renderArtifactRef.name=="%s")]}{.metadata.name}{"\n"}{end}`, artifactName))
	output, err := run(cmd)
	Expect(err).NotTo(HaveOccurred())

	return getNonEmptyLines(output)
}

// renderedBootstrapVersion waits until the Target's bootstrap version is above
// prev and its chart is in zot-deploy, and returns that version; prev 0 waits
// for the first render. The version depends on the tags already in the
// repository, and one whose RenderTask could not be created is never pushed, so
// the status is read again on every attempt.
func renderedBootstrapVersion(namespace, target string, prev int64) int64 {
	GinkgoHelper()

	var version int64

	ctx := GinkgoT().Context()
	registry := newZotClient(zotDeployHost)

	Eventually(func(g Gomega) {
		cmd := exec.Command(kubectlBinary, "get", "target", "-n", namespace, target,
			"-o", "jsonpath={.status.bootstrapVersion}")
		output, err := run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		v, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
		g.Expect(err).NotTo(HaveOccurred(), "no bootstrap version yet: %q", output)
		g.Expect(v).To(BeNumerically(">", prev))

		repo, err := registry.Repository(ctx, fmt.Sprintf("%s/bootstrap-%s", namespace, target))
		g.Expect(err).NotTo(HaveOccurred())
		_, _, err = repo.FetchReference(ctx, bootstrapTag(v))
		g.Expect(err).NotTo(HaveOccurred(), "chart %s is not pushed yet", bootstrapTag(v))
		version = v
	}).Should(Succeed())

	return version
}

// bootstrapTag is the chart tag of a bootstrap version.
func bootstrapTag(version int64) string {
	return fmt.Sprintf("v0.0.%d", version)
}
