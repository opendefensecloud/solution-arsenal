// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	"k8s.io/apimachinery/pkg/runtime"
	orascontent "oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"sigs.k8s.io/yaml"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
	"go.opendefense.cloud/solar/pkg/naming"
	"go.opendefense.cloud/solar/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// namespace where the project is deployed in
const controllerNamespace = "solar-system"

const (
	keyPass = "e2e-signing-password"
	zotUser = "admin"
	zotPass = "admin"
)

var _ = Describe("solar", Ordered, func() {
	var controllerPodName string
	var testns string
	var deployns string
	var registryns string
	var imageTag string
	var imageRepo string
	var ciMode bool
	var solarValuesFile string
	testStart := time.Now()

	SetDefaultEventuallyTimeout(10 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)

	dir, err := getProjectDir()
	Expect(err).NotTo(HaveOccurred())

	// redeploySolar upgrades the solar Helm release and waits for the
	// controller-manager rollout to complete. Optional extra --set flags are
	// appended after the base args, e.g. "--set", "controller.args.registryBindingStrict=true".
	// Must only be called from within a Ginkgo node (BeforeAll, AfterAll, It)
	// because it reads imageTag, ciMode, and solarValuesFile which are set by the outer BeforeAll.
	redeploySolar := func(extraArgs ...string) {
		GinkgoHelper()
		args := []string{
			"upgrade", "--install",
			"--namespace", controllerNamespace, "solar", filepath.Join(dir, "charts", "solar"),
			"--values", solarValuesFile,
			"--set", "apiserver.image.tag=" + imageTag,
			"--set", "controller.image.tag=" + imageTag,
			"--set", "renderer.image.tag=" + imageTag,
			"--set", "controller.args.componentVersionAvailabilityInterval=5s",
			"--set", "controller.args.componentVersionAvailabilityGrace=10s",
			"--set", "controller.agent.apiserverURL=https://kubernetes.default.svc",
			"--set", "controller.agent.tokenTTL=2h",
		}
		if ciMode {
			args = append(args, "--set", "global.imagePullSecrets[0].name=ghcr-pull-secret")
		}
		args = append(args, extraArgs...)
		cmd := exec.Command(helmBinary, args...)
		_, err := run(cmd)
		Expect(err).NotTo(HaveOccurred())

		cmd = exec.Command(kubectlBinary, "rollout", "status",
			"deployment/solar-controller-manager",
			"-n", controllerNamespace, "--timeout", waitTimeout)
		_, err = run(cmd)
		Expect(err).NotTo(HaveOccurred())

		cmd = exec.Command(kubectlBinary, "wait", "apiservices/v1alpha1.solar.opendefense.cloud",
			"--for", "condition=Available",
			"--timeout", waitTimeout)
		_, err = run(cmd)
		Expect(err).NotTo(HaveOccurred())

		cmd = exec.Command(kubectlBinary, "get",
			"pods", "-l", "app.kubernetes.io/component=controller-manager",
			"-o", "go-template={{ range .items }}"+
				"{{ if not .metadata.deletionTimestamp }}"+
				"{{ .metadata.name }}"+
				"{{ \"\\n\" }}{{ end }}{{ end }}",
			"-n", controllerNamespace,
		)
		podOutput, err := run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
		podNames := getNonEmptyLines(podOutput)
		Expect(podNames).To(HaveLen(1), "expected 1 controller pod running after redeploy")
		controllerPodName = podNames[0]
	}

	// Before running the tests, set up the environment by creating the namespace,
	// enforce the restricted security policy to the namespace, installing CRDs,
	// and deploying the controller.
	BeforeAll(func() {
		By("creating solar-system namespace")
		cmd := exec.Command(kubectlBinary, "create", "ns", controllerNamespace)
		_, err := run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling solar-system namespace for trust-manager")
		cmd = exec.Command(kubectlBinary, "label", "ns", controllerNamespace, "trust=enabled", "--overwrite")
		_, err = run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace")

		Eventually(func() error {
			cmd := exec.Command(kubectlBinary, "get", "configmap", "-n", controllerNamespace, "root-bundle")
			_, err := run(cmd)

			return err
		}).Should(Succeed())

		// NOTE: etcd runs as root uid, so unfortunately we can not enforce this yet
		// By("labeling the namespace to enforce the restricted security policy")
		// cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
		// 	"pod-security.kubernetes.io/enforce=restricted")
		// _, err = run(cmd)
		// Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("deploying renderer secret")
		applyResource(controllerNamespace, filepath.Join(dir, "test", "fixtures", "e2e", "zot-deploy-auth.yaml"))

		imageTag = os.Getenv("IMAGE_TAG")
		imageRepo = os.Getenv("REGISTRY")
		ciMode = os.Getenv("E2E_IMAGE_SOURCE") == "ghcr"

		solarValuesFile = filepath.Join(dir, "test", "fixtures", "solar.values.yaml")
		if ciMode {
			solarValuesFile = filepath.Join(dir, "test", "fixtures", "solar-ci.values.yaml")
		}

		if ciMode {
			By("creating ghcr.io imagePullSecret in " + controllerNamespace)
			Expect(createPullSecret(controllerNamespace)).To(Succeed())
		}

		By("deploying apiserver and controller-manager")
		redeploySolar()

		By("creating test namespaces")
		testns = setupTestNS()
		deployns = fmt.Sprintf("%s-deploy", testns)
		cmd = exec.Command(kubectlBinary, "create", "namespace", deployns)
		_, err = run(cmd)
		Expect(err).NotTo(HaveOccurred())
		registryns = fmt.Sprintf("%s-registry", testns)
		cmd = exec.Command(kubectlBinary, "create", "ns", registryns)
		_, err = run(cmd)
		Expect(err).NotTo(HaveOccurred())

		if ciMode {
			By("creating ghcr.io imagePullSecret in " + testns)
			Expect(createPullSecret(testns)).To(Succeed())
		}

		By("deploying registry credentials to test namespace for per-task push auth")
		applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "zot-deploy-auth.yaml"))

		By("deploying discovery credentials secret")
		applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "zot-discovery-auth.yaml"))

		By("creating discovery Registry object (webhook mode)")
		applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "zot-discovery-registry-webhook.yaml"))

		By("deploying solar-discovery (webhook mode)")
		discoveryArgs := []string{
			"upgrade", "--install",
			"--namespace", testns, "solar-discovery", filepath.Join(dir, "charts", "solar-discovery"),
			"--values", filepath.Join(dir, "test", "fixtures", "solar-discovery-webhook.values.yaml"),
			"--set", "namespace=" + testns,
			"--set", "image.repository=" + imageRepo + "/solar-discovery",
			"--set", "image.tag=" + imageTag,
		}
		if ciMode {
			discoveryArgs = append(discoveryArgs, "--set", "imagePullSecrets[0].name=ghcr-pull-secret")
		}
		cmd = exec.Command(helmBinary, discoveryArgs...)
		_, err = run(cmd)
		Expect(err).NotTo(HaveOccurred())

		// #623: a solar-discovery release installed without .Values.registries
		// must not own any Registry CR. Together with the "should create and
		// delete a Helm-managed Registry from .Values.registries" spec below,
		// this fixes the invariant "chart owns exactly the registries the
		// caller declared".
		By("verifying no Helm-managed Registry CR exists in an empty-registries install")
		regCmd := exec.Command(kubectlBinary, "get", "registry",
			"-n", testns,
			"-l", "app.kubernetes.io/instance=solar-discovery,app.kubernetes.io/managed-by=Helm",
			"-o", "name")
		out, err := run(regCmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(),
			"solar-discovery release without .Values.registries must not own any Registry CR")

		// update discovery webhook pointer service to point to the Helm-deployed discovery service
		svc := patchYAMLFile(
			filepath.Join(dir, "test", "fixtures", "discovery-webhook-ptr-svc.yaml"),
			fmt.Sprintf(`[{"op": "replace", "path": "/spec/externalName", "value":"solar-discovery.%s.svc.cluster.local"}]`, testns),
		)
		defer func() { _ = os.Remove(svc) }()
		applyResource("zot", svc)
	})

	// After all tests have been executed, clean up by undeploying the controller, uninstalling CRDs,
	// and deleting the namespaces.
	AfterAll(func() {
		By("undeploying solar-discovery")
		cmd := exec.Command(helmBinary, "uninstall", "-n", testns, "solar-discovery")
		_, _ = run(cmd)
		cmd = exec.Command(helmBinary, "uninstall", "-n", testns, "solar-discovery-scan")
		_, _ = run(cmd)

		By("deleting test namespaces")
		cmd = exec.Command(kubectlBinary, "delete", "ns", "--timeout", "2m", testns)
		_, _ = run(cmd)
		cmd = exec.Command(kubectlBinary, "delete", "ns", "--timeout", "2m", deployns)
		_, _ = run(cmd)
		cmd = exec.Command(kubectlBinary, "delete", "ns", "--timeout", "2m", registryns)
		_, _ = run(cmd)

		By("undeploying the apiserver and controller-manager")
		cmd = exec.Command(helmBinary, "uninstall", "-n", controllerNamespace, "solar")
		_, _ = run(cmd)

		By("removing manager namespace")
		cmd = exec.Command(kubectlBinary, "delete", "ns", controllerNamespace)
		_, _ = run(cmd)
	})

	BeforeEach(func() {
		testStart = time.Now()
	})

	// After each test, check for failures and collect logs, events,
	// and pod descriptions for debugging.
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			By("Fetching controller manager pod logs")
			cmd := exec.Command(kubectlBinary, "logs", controllerPodName, "-n", controllerNamespace, "--since", time.Since(testStart).String())
			controllerLogs, err := run(cmd)
			if err == nil {
				logf("Controller logs:\n %s", controllerLogs)
			} else {
				logf("Failed to get Controller logs: %s", err)
			}

			By("Fetching Kubernetes events")
			cmd = exec.Command(kubectlBinary, "get", "events", "-n", controllerNamespace, "--sort-by=.lastTimestamp")
			eventsOutput, err := run(cmd)
			if err == nil {
				logf("Kubernetes events:\n%s", eventsOutput)
			} else {
				logf("Failed to get Kubernetes events: %s", err)
			}

			By("Fetching controller manager pod description")
			cmd = exec.Command(kubectlBinary, "describe", "pod", controllerPodName, "-n", controllerNamespace)
			podDescription, err := run(cmd)
			if err == nil {
				fmt.Println("Pod description:\n", podDescription)
			} else {
				fmt.Println("Failed to describe controller pod")
			}
		}
	})

	// ------------------------------- E2E Test -------------------------------------

	Context("SolAr E2E", func() {
		It("should start api extension server and controller-manager successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			Expect(controllerPodName).To(ContainSubstring("controller-manager"))
		})

		It("should discover components via webhook", func() {
			By("waiting for discovery deployment to be ready")
			Eventually(func() error {
				cmd := exec.Command(kubectlBinary, "wait", "deployment/solar-discovery",
					"-n", testns, "--for=condition=Available", "--timeout="+waitTimeout)
				_, err := run(cmd)

				return err
			}).Should(Succeed())

			By("pushing OCM package to zot-discovery")

			// OCM credentials must match the address recorded in resource accesses.
			tmp := GinkgoT().TempDir()
			ocmconfig, err := test.WriteOCMConfig(tmp,
				zotDiscoveryHost, "admin", "admin")
			Expect(err).NotTo(HaveOccurred())

			// OCM v2 has no rootcerts config type, so Zot's self-signed
			// certificate is trusted through SSL_CERT_FILE instead.
			caPath := filepath.Join(tmp, "zot-ca.crt")
			Expect(os.WriteFile(caPath, zotCACert(), 0o600)).To(Succeed())

			ocmDemoCtf := filepath.Join(dir, "test", "fixtures", "ocm-demo-ctf")
			_, err = test.TransferDemo(GinkgoT().Context(), ocmDemoCtf,
				zotDiscoveryHost+"/test", ocmconfig, caPath)
			Expect(err).NotTo(HaveOccurred())

			verifyCompVers := func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "cv", "-n", testns, "opendefense-cloud-ocm-demo-0-1-0", "-o", "jsonpath={.spec.componentName} {.spec.registry}")
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("opendefense.cloud/ocm-demo " + zotDiscoveryHost))

				cmd = exec.Command(kubectlBinary, "get", "cv", "-n", testns, "opendefense-cloud-ocm-demo-0-1-0",
					"-o", "jsonpath={range .spec.resources.*}{.repository}{\"\\n\"}{end}")
				output, err = run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				repositories := getNonEmptyLines(output)
				g.Expect(repositories).NotTo(BeEmpty())
				for _, repository := range repositories {
					g.Expect(repository).To(HavePrefix(zotDiscoveryHost + "/test/"))
				}
			}

			By("verifying ComponentVersion was created via webhook discovery")
			Eventually(func(g Gomega) {
				verifyCompVers(g)
			}).Should(Succeed())

			// --- Delete test: remove OCI tag while webhook discovery is active ---
			By("deleting the OCI tag from zot-discovery")
			zotDiscovery := newZotClient(zotDiscoveryHost)
			ociRepoPath := "test/component-descriptors/opendefense.cloud/ocm-demo"
			deleteCtx := GinkgoT().Context()
			deleteRepo, repoErr := zotDiscovery.Repository(deleteCtx, ociRepoPath)
			Expect(repoErr).NotTo(HaveOccurred())
			desc, resolveErr := deleteRepo.Resolve(deleteCtx, "0.1.0")
			Expect(resolveErr).NotTo(HaveOccurred())
			Expect(deleteRepo.Delete(deleteCtx, desc)).To(Succeed())

			By("verifying the ComponentVersion is kept and turns red instead of being deleted")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "cv", "-n", testns, "opendefense-cloud-ocm-demo-0-1-0",
					"-o", `jsonpath={.status.conditions[?(@.type=="Available")].status}/{.status.conditions[?(@.type=="Available")].reason}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("False/DescriptorMissing"))
			}).Should(Succeed())

			By("checking that the delete webhook requested an availability re-check")
			cmd := exec.Command(kubectlBinary, "get", "cv", "-n", testns, "opendefense-cloud-ocm-demo-0-1-0",
				"-o", `jsonpath={.metadata.annotations.solar\.opendefense\.cloud/availability-recheck}`)
			recheck, err := run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(recheck)).NotTo(BeEmpty())

			By("deleting the red ComponentVersion by operator intent, so scan discovery can re-create it")
			cmd = exec.Command(kubectlBinary, "delete", "cv", "-n", testns, "opendefense-cloud-ocm-demo-0-1-0", "--wait=true")
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())

			// --- Scan mode test: uninstall webhook, deploy scan, re-push, verify ---
			By("uninstalling webhook discovery")
			cmd = exec.Command(helmBinary, "uninstall", "-n", testns, "solar-discovery")
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("removing webhook discovery Registry object")
			cmd = exec.Command(kubectlBinary, "delete", "registry",
				"-n", testns, "--selector", "app=zot-discovery-webhook")
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating discovery Registry object (scan mode)")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "zot-discovery-registry-scan.yaml"))

			By("deploying solar-discovery (scan mode)")
			discoveryScanArgs := []string{
				"upgrade", "--install",
				"--namespace", testns, "solar-discovery-scan", filepath.Join(dir, "charts", "solar-discovery"),
				"--values", filepath.Join(dir, "test", "fixtures", "solar-discovery-scan.values.yaml"),
				"--set", "namespace=" + testns,
				"--set", "image.repository=" + imageRepo + "/solar-discovery",
				"--set", "image.tag=" + imageTag,
			}
			if ciMode {
				discoveryScanArgs = append(discoveryScanArgs, "--set", "imagePullSecrets[0].name=ghcr-pull-secret")
			}
			cmd = exec.Command(helmBinary, discoveryScanArgs...)
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("waiting for scan discovery deployment to be ready")
			Eventually(func() error {
				cmd := exec.Command(kubectlBinary, "wait", "deployment/solar-discovery-scan",
					"-n", testns, "--for=condition=Available", "--timeout="+waitTimeout)
				_, err := run(cmd)

				return err
			}).Should(Succeed())

			By("re-pushing the OCM package for scan discovery")
			_, err = test.TransferDemo(GinkgoT().Context(), ocmDemoCtf,
				zotDiscoveryHost+"/test", ocmconfig, caPath)
			Expect(err).NotTo(HaveOccurred())

			By("verifying ComponentVersion was created via scan discovery")
			Eventually(func(g Gomega) {
				verifyCompVers(g)
			}).Should(Succeed())

			By("verifying the scan-discovered ComponentVersion records its digest and is available")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "cv", "-n", testns, "opendefense-cloud-ocm-demo-0-1-0",
					"-o", `jsonpath={.status.conditions[?(@.type=="Available")].status} {.spec.digest}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(MatchRegexp(`True sha256:[0-9a-f]{64}`))
			}).Should(Succeed())
		})

		// #623 / #644: the discovery chart's .Values.registries used to be a
		// dangling reference — mentioned in NOTES.txt but no template rendered
		// anything. This spec exercises the completed implementation:
		// setting the value produces a Registry CR labelled as Helm-managed,
		// and `helm uninstall` removes it (the lifecycle coupling documented
		// under "Registry lifecycle: embedded vs standalone").
		It("should create and delete a Helm-managed Registry from .Values.registries (#623)", func() {
			embeddedRelease := "solar-discovery-embedded-test"
			embeddedNs := testns
			// A probe registry that no worker needs to actually reach — this
			// spec exercises the chart template, not the discovery loop.
			registriesJSON := `[{"hostname":"probe.example.local","scanInterval":"1h"}]`

			// Register cleanup before the install so a mid-install failure
			// still triggers it, and defensively delete the ClusterRole the
			// chart renders — it's cluster-scoped and survives namespace
			// deletion, so a prior run's aborted install can leave it
			// orphaned with stale Helm-ownership annotations that block a
			// reinstall.
			DeferCleanup(func() {
				cmd := exec.Command(helmBinary, "uninstall", "-n", embeddedNs, embeddedRelease)
				_, _ = run(cmd)
				cmd = exec.Command(kubectlBinary, "delete", "clusterrole",
					embeddedRelease, "--ignore-not-found")
				_, _ = run(cmd)
				cmd = exec.Command(kubectlBinary, "delete", "clusterrolebinding",
					embeddedRelease, "--ignore-not-found")
				_, _ = run(cmd)
			})

			By("preflight: remove any orphan cluster-scoped resources from prior runs")
			// Same cleanup as DeferCleanup above but proactive — protects
			// against a previous run's DeferCleanup that didn't fire (e.g.
			// aborted with Ctrl-C).
			cmd := exec.Command(kubectlBinary, "delete", "clusterrole",
				embeddedRelease, "--ignore-not-found")
			_, _ = run(cmd)
			cmd = exec.Command(kubectlBinary, "delete", "clusterrolebinding",
				embeddedRelease, "--ignore-not-found")
			_, _ = run(cmd)

			By("installing solar-discovery with an embedded registry entry")
			embeddedArgs := []string{
				"upgrade", "--install",
				"--namespace", embeddedNs, embeddedRelease,
				filepath.Join(dir, "charts", "solar-discovery"),
				"--set", "namespace=" + embeddedNs,
				"--set", "image.repository=" + imageRepo + "/solar-discovery",
				"--set", "image.tag=" + imageTag,
				"--set-json", "registries=" + registriesJSON,
			}
			if ciMode {
				embeddedArgs = append(embeddedArgs, "--set", "imagePullSecrets[0].name=ghcr-pull-secret")
			}
			cmd = exec.Command(helmBinary, embeddedArgs...)
			_, err := run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Registry CR exists with Helm ownership labels")
			// Name defaults to the sanitised hostname (non-alnum chars → `-`)
			// per templates/registries.yaml, so "probe.example.local" becomes
			// "probe-example-local".
			expectedName := "probe-example-local"
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "registry",
					"-n", embeddedNs,
					"-l", "app.kubernetes.io/instance="+embeddedRelease+",app.kubernetes.io/managed-by=Helm",
					"-o", "jsonpath={.items[*].metadata.name}")
				out, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.Fields(out)).To(ContainElement(expectedName),
					"expected Registry named %q labelled as owned by release %q, got: %q", expectedName, embeddedRelease, out)
			}).Should(Succeed())

			By("uninstalling and verifying the Registry is deleted with the release")
			cmd = exec.Command(helmBinary, "uninstall", "-n", embeddedNs, embeddedRelease)
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "registry",
					"-n", embeddedNs, expectedName, "--ignore-not-found",
					"-o", "name")
				out, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(out)).To(BeEmpty(),
					"chart-managed Registry must be deleted on helm uninstall")
			}).Should(Succeed())
		})

		It("should surface the required-check message when a registry entry omits hostname (#700)", func() {
			// Regression guard for the review on #700: a missing .hostname
			// used to crash line 2 of registries.yaml with a lower/wrong-type
			// error before our required-check could fire. The template now
			// extracts $hostname with `required` at the top of the range.
			cmd := exec.Command(helmBinary, "template", "probe",
				filepath.Join(dir, "charts", "solar-discovery"),
				"--set", "namespace="+testns,
				"--set-json", `registries=[{"scanInterval":"1h"}]`,
			)
			out, err := run(cmd)
			Expect(err).To(HaveOccurred(),
				"helm template must fail when registries[].hostname is missing")
			Expect(out).To(ContainSubstring("registries[].hostname is required"),
				"failure must surface our required-check message, not an internal type error")
		})

		It("should render a Helm chart when a Release is created for a ComponentVersion", func() {
			By("creating a Release for the ComponentVersion")
			release := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
				fmt.Sprintf(`[{"op": "replace", "path": "/spec/targetNamespace", "value":"%s"}]`, deployns),
			)
			defer func() { _ = os.Remove(release) }()
			applyResource(testns, release)

			By("waiting for ComponentVersionResolved condition to be set")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "release", "-n", testns,
					"test-opendefense-cloud-ocm-demo-0-1-0-release",
					"-o", `jsonpath={.status.conditions[?(@.type=="ComponentVersionResolved")].status}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"))
			}).Should(Succeed())
		})

		It("should resolve a cross-namespace ComponentVersion via ReferenceGrant", func() {
			By("creating a catalog namespace to hold the shared ComponentVersion")
			catalogNs := fmt.Sprintf("%s-catalog", testns)
			cmd := exec.Command(kubectlBinary, "create", "ns", catalogNs)
			_, err := run(cmd)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				cmd := exec.Command(kubectlBinary, "delete", "ns", "--timeout", "2m", catalogNs)
				_, _ = run(cmd)
			})

			By("creating a Component and ComponentVersion in the catalog namespace")
			applyResource(catalogNs, filepath.Join(dir, "test", "fixtures", "e2e", "componentversion.yaml"))

			By("creating a Release with a cross-namespace ComponentVersion reference (no grant yet)")
			crossRelease := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
				fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": "cross-ns-cv-release"},
					{"op": "replace", "path": "/spec/componentVersionRef/name", "value": "test-opendefense-cloud-ocm-demo-0-1-0"},
					{"op": "replace", "path": "/spec/targetNamespace", "value": %q},
					{"op": "add", "path": "/spec/componentVersionRef/namespace", "value": %q}
				]`, deployns, catalogNs),
			)
			defer func() { _ = os.Remove(crossRelease) }()
			applyResource(testns, crossRelease)
			DeferCleanup(func() {
				cmd := exec.Command(kubectlBinary, "delete", "release", "cross-ns-cv-release", "-n", testns, "--ignore-not-found")
				_, _ = run(cmd)
			})

			By("verifying ComponentVersionResolved=False reason=NotGranted without a ReferenceGrant")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "release", "cross-ns-cv-release", "-n", testns,
					"-o", `jsonpath={.status.conditions[?(@.type=="ComponentVersionResolved")].reason}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("NotGranted"))
			}).Should(Succeed())

			By("creating a ReferenceGrant in the catalog namespace permitting testns Releases")
			grantFile := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "cross-ns-cv-grant.yaml"),
				fmt.Sprintf(`[{"op": "replace", "path": "/spec/from/0/namespace", "value": %q}]`, testns),
			)
			defer func() { _ = os.Remove(grantFile) }()
			applyResource(catalogNs, grantFile)

			By("verifying ComponentVersionResolved=True once the ReferenceGrant is in place")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "release", "cross-ns-cv-release", "-n", testns,
					"-o", `jsonpath={.status.conditions[?(@.type=="ComponentVersionResolved")].status}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"))
			}).Should(Succeed())

			By("deleting the ReferenceGrant and verifying access is revoked")
			cmd = exec.Command(kubectlBinary, "delete", "referencegrant", "allow-release-cv-access", "-n", catalogNs)
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "release", "cross-ns-cv-release", "-n", testns,
					"-o", `jsonpath={.status.conditions[?(@.type=="ComponentVersionResolved")].reason}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("NotGranted"))
			}).Should(Succeed())
		})

		It("should render a target when a target gets registered", func() {
			By("creating registry")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "registry.yaml"))

			By("creating RegistryBindings for pull credentials")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "registrybinding.yaml"))

			// Wait for RegistryBindings to be visible so the informer cache
			// is warm before the ReleaseBinding triggers rendering.
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "rb", "-n", testns,
					"cluster-1-deploy-registry", "cluster-1-discovery-registry",
					"-o", "jsonpath={.items[*].metadata.name}")
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("cluster-1-deploy-registry"))
				g.Expect(output).To(ContainSubstring("cluster-1-discovery-registry"))
			}).Should(Succeed())

			By("creating target")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"))

			// Verify Target creation
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "targets", "-n", testns, "cluster-1", "-o", "jsonpath={.spec.renderRegistryRef.name}")
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("deploy-registry"))
			}).Should(Succeed())

			By("creating a ReleaseBinding to bind the release to the target")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"))

			By("verifying release RenderTask gets created for this target")
			Eventually(func(g Gomega) {
				// Use jsonpath to find render-rel-* RenderTasks owned by our target
				cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
					`jsonpath={range .items[?(@.spec.ownerName=="cluster-1")]}{.metadata.name}{"\n"}{end}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).NotTo(BeEmpty(), "expected at least one RenderTask owned by target cluster-1")
				g.Expect(output).To(ContainSubstring("render-rel-"))
			}).Should(Succeed())

			By("verifying the rendered bootstrap Helm chart exists in the OCI registry")

			zotDeploy := newZotClient(zotDeployHost)

			ctx := GinkgoT().Context()
			Eventually(func() error {
				repo, err := zotDeploy.Repository(ctx, fmt.Sprintf("%s/bootstrap-cluster-1", testns))
				if err != nil {
					return err
				}
				_, _, err = repo.FetchReference(ctx, "v0.0.0")

				return err
			}).Should(Succeed())
		})

		It("should create ReleaseBindings when a matching profile exists", func() {
			By("creating a second release for the profile to reference")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "profile-release.yaml"))

			By("creating the profile that matches the target")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "profile.yaml"))

			By("verifying the profile controller created a ReleaseBinding for cluster-1 referencing the profile's release")
			Eventually(func(g Gomega) {
				// Find the ReleaseBinding targeting cluster-1 and verify its releaseRef in one query
				cmd := exec.Command(kubectlBinary, "get", "releasebindings", "-n", testns, "-o",
					`jsonpath={range .items[?(@.spec.targetRef.name=="cluster-1")]}{.spec.releaseRef.name}{"\n"}{end}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("profile-ocm-demo-release"),
					"expected a ReleaseBinding for cluster-1 referencing profile-ocm-demo-release")
			}).Should(Succeed())

			By("verifying the renderer pushed the updated bootstrap chart (v0.0.1) to zot-deploy")
			zotProfileDeploy := newZotClient(zotDeployHost)
			profileCtx := GinkgoT().Context()
			Eventually(func() error {
				repo, err := zotProfileDeploy.Repository(profileCtx, fmt.Sprintf("%s/bootstrap-cluster-1", testns))
				if err != nil {
					return err
				}
				_, _, err = repo.FetchReference(profileCtx, "v0.0.1")

				return err
			}).Should(Succeed())
		})

		It("should garbage-collect a deleted Profile's ReleaseBindings", func() {
			// The Profile matches no Target and the binding names none, so nothing is rendered.
			// The owner reference is not a controller reference, so the Profile controller
			// leaves the binding alone and only the garbage collector can delete it.
			const profile, binding = "gc-probe", "gc-probe-binding"
			DeferCleanup(func() {
				_, _ = run(exec.Command(kubectlBinary, "delete", "-n", testns, "--ignore-not-found",
					"profile/"+profile, "releasebinding/"+binding))
			})

			By("creating a Profile that matches no Target")
			cmd := exec.Command(kubectlBinary, "apply", "-n", testns, "-f", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`apiVersion: solar.opendefense.cloud/v1alpha1
kind: Profile
metadata:
  name: %s
spec:
  releaseRef:
    name: gc-probe-release
  targetSelector:
    matchLabels:
      e2e: gc-probe
`, profile))
			_, err := run(cmd)
			Expect(err).NotTo(HaveOccurred())

			uid, err := run(exec.Command(kubectlBinary, "get", "profile", profile, "-n", testns, "-o", "jsonpath={.metadata.uid}"))
			Expect(err).NotTo(HaveOccurred())

			By("creating a ReleaseBinding owned by the Profile")
			cmd = exec.Command(kubectlBinary, "apply", "-n", testns, "-f", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`apiVersion: solar.opendefense.cloud/v1alpha1
kind: ReleaseBinding
metadata:
  name: %s
  ownerReferences:
  - apiVersion: solar.opendefense.cloud/v1alpha1
    kind: Profile
    name: %s
    uid: %s
spec:
  releaseRef:
    name: gc-probe-release
  targetRef:
    name: gc-probe-target
`, binding, profile, uid))
			_, err = run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("deleting the Profile")
			_, err = run(exec.Command(kubectlBinary, "delete", "profile", profile, "-n", testns, "--wait=true", "--timeout=1m"))
			Expect(err).NotTo(HaveOccurred())

			By("verifying the garbage collector deleted the ReleaseBinding")
			Eventually(func(g Gomega) {
				output, err := run(exec.Command(kubectlBinary, "get", "releasebinding", binding, "-n", testns, "--ignore-not-found", "-o", "name"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(BeEmpty())
			}).Should(Succeed())
		})

		It("should match a Target in another namespace via ReferenceGrant", func() {
			By("creating a secondary namespace to host the cross-namespace target")
			crossNs := fmt.Sprintf("%s-cross", testns)
			cmd := exec.Command(kubectlBinary, "create", "ns", crossNs)
			_, err := run(cmd)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				cmd := exec.Command(kubectlBinary, "delete", "ns", "--timeout", "2m", crossNs)
				_, _ = run(cmd)
			})

			By("deploying registry credentials into the secondary namespace")
			applyResource(crossNs, filepath.Join(dir, "test", "fixtures", "e2e", "zot-deploy-auth.yaml"))

			By("creating a Registry in the secondary namespace — cluster-2's renderRegistryRef has no namespace set, so it resolves locally")
			applyResource(crossNs, filepath.Join(dir, "test", "fixtures", "e2e", "registry.yaml"))

			By("creating a target with env=prod in the secondary namespace")
			applyResource(crossNs, filepath.Join(dir, "test", "fixtures", "e2e", "cross-ns-target.yaml"))

			By("creating a ReferenceGrant in the secondary namespace granting testns Profile and ReleaseBinding access to Targets")
			grantFile := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "cross-ns-referencegrant.yaml"),
				fmt.Sprintf(`[
					{"op": "replace", "path": "/spec/from/0/namespace", "value": %q},
					{"op": "replace", "path": "/spec/from/1/namespace", "value": %q}
				]`, testns, testns),
			)
			defer func() { _ = os.Remove(grantFile) }()
			applyResource(crossNs, grantFile)

			By("verifying the profile controller created a ReleaseBinding in testns for cluster-2 from the secondary namespace")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "releasebindings", "-n", testns, "-o",
					`jsonpath={range .items[?(@.spec.targetRef.name=="cluster-2")]}{.spec.targetRef.namespace}{"\n"}{end}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring(crossNs),
					"expected a ReleaseBinding for cluster-2 with targetNamespace=%s", crossNs)
			}).Should(Succeed())

			By("verifying the target controller found the cross-namespace ReleaseBinding and created a RenderTask for cluster-2")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", crossNs, "-o",
					`jsonpath={range .items[?(@.spec.ownerName=="cluster-2")]}{.metadata.name}{"\n"}{end}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).NotTo(BeEmpty(),
					"expected at least one RenderTask owned by cluster-2 in %s", crossNs)
			}).Should(Succeed())
		})

		It("should bootstrap a cluster using a Registry in another namespace via ReferenceGrant", func() {
			By("deploying registry credentials into the registry namespace")
			applyResource(registryns, filepath.Join(dir, "test", "fixtures", "e2e", "zot-deploy-auth.yaml"))

			By("creating the shared Registry in the registry namespace")
			applyResource(registryns, filepath.Join(dir, "test", "fixtures", "e2e", "cross-ns-registry.yaml"))

			By("creating a ReferenceGrant in the registry namespace to allow Targets from testns")
			grantFile := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "cross-ns-registry-grant.yaml"),
				fmt.Sprintf(`[
					{"op": "replace", "path": "/spec/from/0/namespace", "value": %q},
					{"op": "replace", "path": "/spec/from/1/namespace", "value": %q}
				]`, testns, testns),
			)
			defer func() { _ = os.Remove(grantFile) }()
			applyResource(registryns, grantFile)

			By("creating a Target referencing the cross-namespace Registry")
			targetFile := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
				fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": "cluster-cross-reg"},
					{"op": "add", "path": "/spec/renderRegistryRef/namespace", "value": %q},
					{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": "shared-deploy-registry"}
				]`, registryns),
			)
			defer func() { _ = os.Remove(targetFile) }()
			applyResource(testns, targetFile)
			DeferCleanup(func() {
				cmd := exec.Command(kubectlBinary, "delete", "target", "cluster-cross-reg", "-n", testns, "--ignore-not-found")
				_, _ = run(cmd)
				cmd = exec.Command(kubectlBinary, "delete", "releasebinding", "cluster-cross-reg-binding", "-n", testns, "--ignore-not-found")
				_, _ = run(cmd)
			})

			By("verifying the Target has RegistryResolved=True")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "target", "cluster-cross-reg", "-n", testns,
					"-o", `jsonpath={.status.conditions[?(@.type=="RegistryResolved")].status}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"),
					"expected RegistryResolved=True for target using cross-namespace registry")
			}).Should(Succeed())

			By("creating a ReleaseBinding to trigger rendering via the cross-namespace registry")
			bindingFile := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
				`[
					{"op": "replace", "path": "/metadata/name", "value": "cluster-cross-reg-binding"},
					{"op": "replace", "path": "/spec/targetRef/name", "value": "cluster-cross-reg"}
				]`,
			)
			defer func() { _ = os.Remove(bindingFile) }()
			applyResource(testns, bindingFile)

			By("verifying a RenderTask is created for the cross-namespace registry target")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
					`jsonpath={range .items[?(@.spec.ownerName=="cluster-cross-reg")]}{.metadata.name}{"\n"}{end}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).NotTo(BeEmpty(),
					"expected at least one RenderTask owned by cluster-cross-reg")
			}).Should(Succeed())

			By("verifying the RenderTask uses the shared registry hostname")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
					`jsonpath={range .items[?(@.spec.ownerName=="cluster-cross-reg")]}{.spec.baseURL}{"\n"}{end}`)
				output, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("zot-deploy.zot.svc.cluster.local"),
					"expected RenderTask to use the shared registry hostname")
			}).Should(Succeed())

			By("verifying the bootstrap chart is pushed to the shared OCI registry")

			zotDeploy := newZotClient(zotDeployHost)
			ctx := GinkgoT().Context()
			Eventually(func() error {
				repo, err := zotDeploy.Repository(ctx, fmt.Sprintf("%s/bootstrap-cluster-cross-reg", testns))
				if err != nil {
					return err
				}
				_, _, err = repo.FetchReference(ctx, "v0.0.0")

				return err
			}).Should(Succeed())
		})

		It("should bootstrap a cluster successfully", func() {
			By("creating regcred secret, ocirepository and helmrelease")
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "regcred.yaml"))
			applyResource(deployns, filepath.Join(dir, "test", "fixtures", "e2e", "regcred.yaml"))
			ocirepo := patchYAMLFile(
				filepath.Join(dir, "test", "fixtures", "e2e", "bootstrap-ocirepository.yaml"),
				fmt.Sprintf(`[{"op": "replace", "path": "/spec/url", "value":"oci://zot-deploy.zot.svc.cluster.local/%s/bootstrap-cluster-1"}]`, testns),
			)
			defer func() { _ = os.Remove(ocirepo) }()
			applyResource(testns, ocirepo)
			applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "bootstrap-helmrelease.yaml"))

			By("verifying successful reconciliation of flux resources")
			Eventually(func() bool {
				return getStatusCondition(
					testns,
					"ocirepositories.source.toolkit.fluxcd.io/solar-bootstrap",
					"Ready")
			}).Should(BeTrue())

			By("waiting for the OCI repository to pick up the latest bootstrap chart version")
			// The profile test already waited for v0.0.1 to be pushed by the renderer.
			// Force FluxCD to reconcile so it picks up v0.0.1 instead of v0.0.0.
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "annotate", "ocirepository", "solar-bootstrap",
					"-n", testns, "reconcile.fluxcd.io/requestedAt="+time.Now().Format(time.RFC3339Nano),
					"--overwrite")
				_, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				cmd = exec.Command(kubectlBinary, "get", "ocirepository", "solar-bootstrap",
					"-n", testns, "-o", "jsonpath={.status.artifact.revision}")
				out, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("v0.0.1"), "OCI repository has not picked up v0.0.1 yet: %s", out)
			}).Should(Succeed())

			Eventually(func() bool {
				return getStatusCondition(
					testns,
					"helmreleases.helm.toolkit.fluxcd.io/solar-bootstrap",
					"Ready")
			}).Should(BeTrue())

			By("verifying inner releases were rolled out")
			// The bootstrap chart creates one inner HelmRelease per bound release.
			// We expect two: one from the directly assigned ReleaseBinding and one
			// from the Profile-created ReleaseBinding.
			innerSelector := "helm.toolkit.fluxcd.io/name=solar-bootstrap"
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "-n", testns,
					"helmreleases.helm.toolkit.fluxcd.io",
					"-l", innerSelector,
					"-o", "jsonpath={.items[*].metadata.name}")
				out, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				names := strings.Fields(out)
				g.Expect(names).To(HaveLen(2), "expected 2 inner HelmReleases (direct + profile), got: %v", names)
			}).Should(Succeed())

			By("verifying inner releases reach ready")
			Eventually(func(g Gomega) {
				cmd := exec.Command(kubectlBinary, "get", "-n", testns,
					"helmreleases.helm.toolkit.fluxcd.io",
					"-l", innerSelector,
					"-o", "jsonpath={.items[*].status.conditions[?(@.type=='Ready')].status}")
				out, err := run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				statuses := strings.Fields(out)
				g.Expect(statuses).To(HaveLen(2), "expected 2 ready statuses, got: %v", statuses)
				for _, status := range statuses {
					g.Expect(status).To(Equal("True"))
				}
			}).Should(Succeed())

			By("verifying workload deployments from both releases become available")
			// Each inner HelmRelease deploys its own workload. We expect two
			// deployments: one from the directly assigned release and one from
			// the profile-assigned release.

			// Get the HelmReleases created by the ocm-demo component
			cmd := exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns,
				"-l", "solar.opendefense.cloud/component=opendefense-cloud-ocm-demo",
				"-o", "jsonpath={.items[*].metadata.name}")
			out, err := run(cmd)
			Expect(err).NotTo(HaveOccurred())

			deploymentHelmReleases := strings.Fields(out)
			Expect(deploymentHelmReleases).To(HaveLen(2),
				"did not find expected 2 HelmReleases, got %d", len(deploymentHelmReleases))

			type foundDeployment struct {
				Name      string
				Namespace string
			}

			foundDeployments := make(map[string]foundDeployment)
			Eventually(func(g Gomega) {
				for _, helmrelease := range deploymentHelmReleases {
					// Determine in which namespace to look for the deployment
					cmd := exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns, helmrelease,
						"-o", "jsonpath={.spec.targetNamespace}")
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())

					// `.spec.targetNamespace` is an optional field used to specify the namespace to which the Helm release is made.
					// It defaults to the namespace of the HelmRelease.
					// Source: <https://fluxcd.io/flux/components/helm/helmreleases/#target-namespace>
					targetns := out
					if targetns == "" {
						targetns = testns
					}

					// Get the deployment from the target namespace
					deploySelector := fmt.Sprintf("helm.toolkit.fluxcd.io/name=%s", helmrelease)
					cmd = exec.Command(kubectlBinary, "get", "deployments", "-n", targetns,
						"-l", deploySelector,
						"-o", "jsonpath={.items[*].metadata.name}")
					out, err = run(cmd)
					g.Expect(err).NotTo(HaveOccurred())

					deployments := strings.Fields(out)
					g.Expect(deployments).To(HaveLen(1),
						"did not find exactly one deployment for %s, got %d", helmrelease, len(deployments))

					foundDeployments[helmrelease] = foundDeployment{
						Name:      deployments[0],
						Namespace: targetns,
					}
				}
				g.Expect(foundDeployments).To(HaveLen(2), "did not find expected 2 deployments, got %d", len(foundDeployments))
			}).Should(Succeed())

			// Verify Deployments become available
			for _, deploy := range foundDeployments {
				cmd := exec.Command(kubectlBinary, "wait", "deployments",
					"-n", deploy.Namespace, deploy.Name,
					"--for=condition=Available", "--timeout=5m")
				_, err := run(cmd)
				Expect(err).NotTo(HaveOccurred(), "workload deployment %s/%s did not become Available", deploy.Namespace, deploy.Name)
			}
		})

		// ------ solar-agent e2e ------
		// These ordered specs deliver the released solar-agent component to a
		// Target the way SolAr delivers any release, through its bootstrap chart
		// and Flux, and verify the agent reports for that Target.
		Context("solar-agent", Ordered, func() {
			const (
				agentRelease = "solar-agent"
				agentTarget  = "agent-target"
			)

			var agentToken, agentAsKubeconfig string

			BeforeAll(func() {
				agentVersion := os.Getenv("OCM_AGENT_VERSION")
				Expect(agentVersion).NotTo(BeEmpty(), "OCM_AGENT_VERSION must be set, run the suite via make test-e2e")
				agentSource := cmp.Or(os.Getenv("OCM_AGENT_REPO"), "ghcr.io/opendefensecloud")

				By("transferring the released solar-agent component into zot-discovery")

				tmp := GinkgoT().TempDir()
				ocmconfig, err := test.WriteOCMConfig(tmp, zotDiscoveryHost, "admin", "admin")
				Expect(err).NotTo(HaveOccurred())
				caPath := filepath.Join(tmp, "zot-ca.crt")
				Expect(os.WriteFile(caPath, zotCACert(), 0o600)).To(Succeed())
				_, err = test.TransferAgent(GinkgoT().Context(), agentSource, agentVersion,
					zotDiscoveryHost+"/test", ocmconfig, caPath)
				Expect(err).NotTo(HaveOccurred())

				componentVersion := naming.ComponentVersionName(test.AgentComponent, agentVersion)
				By("waiting for scan discovery to add " + componentVersion)
				Eventually(func() error {
					_, err := run(exec.Command(kubectlBinary, "get", "cv", componentVersion, "-n", testns))

					return err
				}).Should(Succeed())

				By("ensuring the deploy Registry and pull credentials exist for the agent Target")
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "zot-deploy-auth.yaml"))
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "registry.yaml"))
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "regcred.yaml"))

				By("creating the Target the agent reports for")
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "agent-target.yaml"))

				ca, err := run(exec.Command(kubectlBinary, "config", "view",
					"--minify", "--raw", "-o", "jsonpath={.clusters[0].cluster.certificate-authority-data}"))
				Expect(err).NotTo(HaveOccurred())

				By("waiting for the controller to mint the agent credential")
				Eventually(func(g Gomega) {
					out, err := run(exec.Command(kubectlBinary, "get", "secret", "solar-agent-"+agentTarget+"-1",
						"-n", testns, "-o", "jsonpath={.data.token}"))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty())
					raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
					g.Expect(err).NotTo(HaveOccurred())
					agentToken = string(raw)
				}, waitTimeout).Should(Succeed())

				// Token-only kubeconfig for asking the apiserver what the agent may do
				// (see the fixture for why --token is not enough).
				hostServer, err := run(exec.Command(kubectlBinary, "config", "view",
					"--minify", "-o", "jsonpath={.clusters[0].cluster.server}"))
				Expect(err).NotTo(HaveOccurred())
				agentAsKubeconfig = renderFixture(filepath.Join(dir, "test", "fixtures", "e2e", "agent-test-kubeconfig.yaml.tmpl"),
					"SERVER", strings.TrimSpace(hostServer), "CA_DATA", strings.TrimSpace(ca), "TOKEN", agentToken)

				By("delivering the agent Release to the Target and bootstrapping it with Flux")
				pullSecret := "regcred"
				if ciMode {
					pullSecret = "ghcr-pull-secret"
				}
				delivery := renderFixture(filepath.Join(dir, "test", "fixtures", "e2e", "agent-delivery.yaml.tmpl"),
					"COMPONENT_VERSION", componentVersion,
					"IMAGE_REPOSITORY", imageRepo+"/solar-agent",
					"IMAGE_TAG", imageTag,
					"PULL_SECRET", pullSecret,
					"NAMESPACE", testns)
				defer func() { _ = os.Remove(delivery) }()
				applyResource(testns, delivery)
			})

			AfterAll(func() {
				if agentAsKubeconfig != "" {
					_ = os.Remove(agentAsKubeconfig)
				}

				// Deleting the bootstrap HelmRelease first lets Flux uninstall the
				// agent while the Target and its credential still exist.
				By("removing the agent bootstrap and its Release")
				for _, res := range [][]string{
					{"helmreleases.helm.toolkit.fluxcd.io", "agent-bootstrap"},
					{"ocirepositories.source.toolkit.fluxcd.io", "agent-bootstrap"},
					{"releasebinding", "agent-target-solar-agent"},
					{"registrybinding", "agent-target-deploy-registry"},
					{"registrybinding", "agent-target-discovery-registry"},
					{"release", agentRelease},
					{"target", agentTarget},
				} {
					_, _ = run(exec.Command(kubectlBinary, "delete", res[0], res[1],
						"-n", testns, "--ignore-not-found", "--timeout", waitTimeout))
				}

				// The chart renders cluster-scoped RBAC that survives namespace
				// deletion; delete it defensively so an aborted uninstall cannot
				// leave stale Helm-ownership annotations behind (same pattern as
				// the embedded-registry cleanup above).
				for _, res := range [][]string{
					{"clusterrole", agentRelease},
					{"clusterrolebinding", agentRelease},
				} {
					_, _ = run(exec.Command(kubectlBinary, "delete", res[0], res[1], "--ignore-not-found"))
				}

				_, _ = run(exec.Command(kubectlBinary, "delete", "-n", testns, "--ignore-not-found", "-f",
					filepath.Join(dir, "test", "fixtures", "e2e", "agent-target-bindings.yaml")))
			})

			It("deploys the agent reporting for its Target", func() {
				By("waiting for Flux to install the agent and pass its helm test")
				Eventually(func(g Gomega) {
					out, err := run(exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io",
						"-n", testns, "-l", "helm.toolkit.fluxcd.io/name=agent-bootstrap",
						"-o", `jsonpath={.items[*].status.conditions[?(@.type=="Ready")].status}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.Fields(out)).To(Equal([]string{"True"}), "the agent's HelmRelease is not Ready")
				}, waitTimeout).Should(Succeed())

				By("waiting for the deployment to become available")
				_, err := run(exec.Command(kubectlBinary, "wait", "deployment/"+agentRelease,
					"-n", testns, "--for=condition=Available", "--timeout", waitTimeout))
				Expect(err).NotTo(HaveOccurred())

				By("verifying the agent resolved its Target on startup")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "logs", "deployment/"+agentRelease, "-n", testns)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(ContainSubstring("target resolved"))
					g.Expect(output).To(ContainSubstring(agentTarget))
				}).Should(Succeed())
			})

			It("generates a TargetReport for the target", func() {
				By("waiting for TargetReport to be generated")
				Eventually(func() error {
					cmd := exec.Command(kubectlBinary, "get", "targetreport", agentTarget, "-n", testns)
					_, err := run(cmd)

					return err
				}).WithTimeout(120 * time.Second).WithPolling(2 * time.Second).Should(Succeed())

				By("verifying TargetReport has preflight checks")
				output, err := run(exec.Command(kubectlBinary, "get", "targetreport", agentTarget, "-n", testns, "-o", "jsonpath={.spec.preflight.checks}"))
				Expect(err).NotTo(HaveOccurred())
				Expect(output).NotTo(BeEmpty())
			})

			It("continuously updates the TargetReport", func() {
				By("initially getting a TargetReport")
				lastReportTime, err := run(exec.Command(
					kubectlBinary, "get", "targetreport", agentTarget,
					"-n", testns, "-o", "jsonpath={.spec.lastReportTime}",
				))
				Expect(err).NotTo(HaveOccurred())
				Expect(lastReportTime).NotTo(BeEmpty())

				By("comparing the latest lastReportTime to our first copy")
				Eventually(func(g Gomega) {
					t, err := run(exec.Command(
						kubectlBinary, "get", "targetreport", agentTarget,
						"-n", testns, "-o", "jsonpath={.spec.lastReportTime}",
					))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(t).NotTo(BeEmpty())
					g.Expect(t).NotTo(Equal(lastReportTime))
				}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
			})

			It("shows the agent as reporting on the Target", func() {
				Eventually(func(g Gomega) {
					out, err := run(exec.Command(kubectlBinary, "get", "target", agentTarget, "-n", testns, "-o",
						`jsonpath={.status.conditions[?(@.type=="AgentReporting")].status}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("True"))
				}).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
			})

			It("reports a bound release as deployed", func() {
				By("binding the agent's Target to the release cluster-1 runs")
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "agent-target-bindings.yaml"))

				By("waiting for the binding to be Deployed with the rendered chart's digest")
				Eventually(func(g Gomega) {
					out, err := run(exec.Command(kubectlBinary, "get", "releasebinding", "agent-target-test-release",
						"-n", testns, "-o", `jsonpath={.status.conditions[?(@.type=="Deployed")].status}/{.status.conditions[?(@.type=="Deployed")].message}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(HavePrefix("True/"))

					digest, err := run(exec.Command(kubectlBinary, "get", "releasebinding", "agent-target-test-release",
						"-n", testns, "-o", "jsonpath={.status.deployment.desiredDigest}"))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(digest)).To(HavePrefix("sha256:"))
				}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			})

			It("rolls up deployed releases onto the Target", func() {
				Eventually(func(g Gomega) {
					out, err := run(exec.Command(kubectlBinary, "get", "target", agentTarget, "-n", testns, "-o",
						`jsonpath={.status.conditions[?(@.type=="ReleasesDeployed")].status}/{.status.conditions[?(@.type=="ReleasesDeployed")].message}`))
					g.Expect(err).NotTo(HaveOccurred())
					// The agent's own Release counts too, next to the test release.
					g.Expect(strings.TrimSpace(out)).To(Equal("True/2 of 2 ready"))
				}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
			})

			It("denies the agent's token on another Target's report", func() {
				const other = "agent-other-target"
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "agent-other-target.yaml"))
				DeferCleanup(func() {
					_, _ = run(exec.Command(kubectlBinary, "delete", "target", other, "-n", testns, "--ignore-not-found"))
				})

				out, _ := run(exec.Command(kubectlBinary, "--kubeconfig="+agentAsKubeconfig,
					"auth", "can-i", "update", "targetreports.solar.opendefense.cloud/"+other, "-n", testns))
				Expect(strings.TrimSpace(out)).To(Equal("no"))

				out, _ = run(exec.Command(kubectlBinary, "--kubeconfig="+agentAsKubeconfig,
					"auth", "can-i", "update", "targetreports.solar.opendefense.cloud/"+agentTarget, "-n", testns))
				Expect(strings.TrimSpace(out)).To(Equal("yes"))
			})

			It("stops the agent's updates after revoking", func() {
				canI := func() string {
					// run captures stdout and stderr together (CombinedOutput).
					out, _ := run(exec.Command(kubectlBinary, "--kubeconfig="+agentAsKubeconfig,
						"auth", "can-i", "update", "targetreports.solar.opendefense.cloud/"+agentTarget, "-n", testns))

					return strings.TrimSpace(out)
				}

				By("confirming the token works before revoking")
				Expect(canI()).To(Equal("yes"))

				_, err := run(exec.Command(kubectlBinary, "annotate", "target", agentTarget, "-n", testns,
					"solar.opendefense.cloud/agent-credential=revoked"))
				Expect(err).NotTo(HaveOccurred())

				By("waiting until the apiserver rejects the revoked token")
				Eventually(canI, 2*time.Minute).Should(Or(
					ContainSubstring("Unauthorized"),
					ContainSubstring("You must be logged in"),
				))
			})
		})

		// ------ RenderArtifact / RenderBinding lifecycle ------
		// These ordered specs verify the entire artifact ref-counting and GC cycle:
		//   target-1 release -> rendered -> 1 artifact + 1 binding
		//   target-2 same release -> same artifact + 2 bindings
		//   remove binding-1 -> artifact alive, 1 binding remains
		//   remove target-2 -> 0 bindings -> artifact GC'd + OCI tag deleted

		Context("RenderArtifact and RenderBinding lifecycle", Ordered, func() {
			// artName is the deterministic RenderArtifact name discovered after the first render.
			// artTag is the OCI tag captured before the last cleanup, used for the OCI assertion.
			var artName string
			var artTag string

			// releaseRepo is the OCI repository path for the art-lifecycle-release chart.
			// Evaluated lazily because testns is only set during test execution.
			releaseRepo := func() string {
				return fmt.Sprintf("%s/%s/release-art-lifecycle-release", testns, testns)
			}

			AfterAll(func() {
				// cleanup
				for _, res := range [][]string{
					{"releasebinding", "art-rb-1"},
					{"releasebinding", "art-rb-2"},
					{"releasebinding", "art-rb-3"},
					{"target", "art-tgt-1"},
					{"target", "art-tgt-2"},
					{"target", "art-tgt-3"},
					{"release", "art-lifecycle-release"},
					{"registry", "art-deploy-registry"},
				} {
					cmd := exec.Command(kubectlBinary, "delete", res[0], res[1],
						"-n", testns, "--ignore-not-found", "--timeout=2m")
					_, _ = run(cmd)
				}
			})

			It("should create 1 RenderArtifact and 1 RenderBinding when a Release renders for the first target", func() {
				By("creating art-deploy-registry Registry backed by zot-deploy")
				artRegFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "registry.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-deploy-registry"},
						{"op": "replace", "path": "/spec/solarSecretRef/name", "value": "zot-deploy-auth"}
					]`,
				)
				defer func() { _ = os.Remove(artRegFile) }()
				applyResource(testns, artRegFile)

				By("creating art-lifecycle-release pointing to the already-discovered ComponentVersion")
				artRelFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
					fmt.Sprintf(`[
						{"op": "replace", "path": "/metadata/name", "value": "art-lifecycle-release"},
						{"op": "replace", "path": "/spec/uniqueName", "value": "art-lifecycle"},
						{"op": "replace", "path": "/spec/targetNamespace", "value": %q}
					]`, testns),
				)
				defer func() { _ = os.Remove(artRelFile) }()
				applyResource(testns, artRelFile)

				By("creating art-tgt-1 Target using art-deploy-registry")
				tgt1File := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-tgt-1"},
						{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": "art-deploy-registry"}
					]`,
				)
				defer func() { _ = os.Remove(tgt1File) }()
				applyResource(testns, tgt1File)

				By("creating art-rb-1 ReleaseBinding (art-tgt-1 -> art-lifecycle-release)")
				rb1File := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-rb-1"},
						{"op": "replace", "path": "/spec/targetRef/name", "value": "art-tgt-1"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "art-lifecycle-release"}
					]`,
				)
				defer func() { _ = os.Remove(rb1File) }()
				applyResource(testns, rb1File)

				By("waiting for the release RenderTask for art-tgt-1 to succeed (renderer pushes chart)")
				// The jsonpath query selects RenderTasks owned by art-tgt-1 and emits
				// "repository=condition_status" so we can match the right task.
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="art-tgt-1")]}{.spec.repository}{"="}{.status.conditions[?(@.type=="JobSucceeded")].status}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(ContainSubstring("release-art-lifecycle-release=True"),
						"release RenderTask for art-tgt-1 not yet succeeded; output: %s", output)
				}).Should(Succeed())

				By("verifying exactly 1 RenderArtifact exists for the art-lifecycle-release chart")
				Eventually(func(g Gomega) {
					arts := getRenderArtifactsByRepo(testns, releaseRepo())
					g.Expect(arts).To(HaveLen(1),
						"expected 1 RenderArtifact for %s, got: %v", releaseRepo(), arts)
					artName = arts[0]
				}).Should(Succeed())

				By("verifying exactly 1 RenderBinding references the artifact (art-tgt-1's binding)")
				Eventually(func(g Gomega) {
					bindings := getRenderBindingsByArtifact(testns, artName)
					g.Expect(bindings).To(HaveLen(1),
						"expected 1 RenderBinding for artifact %s, got: %v", artName, bindings)
				}).Should(Succeed())

				By("verifying the RenderArtifact carries a populated status.chartURL")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "renderartifact", artName,
						"-n", testns, "-o", "jsonpath={.status.chartURL}")
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(HavePrefix("oci://"),
						"expected chartURL to start with oci://, got: %s", output)
				}).Should(Succeed())
			})

			It("should reuse the same RenderArtifact and add a second RenderBinding for a second target", func() {
				By("creating art-tgt-2 Target using art-deploy-registry")
				tgt2File := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-tgt-2"},
						{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": "art-deploy-registry"}
					]`,
				)
				defer func() { _ = os.Remove(tgt2File) }()
				applyResource(testns, tgt2File)

				By("creating art-rb-2 ReleaseBinding (art-tgt-2 -> same art-lifecycle-release)")
				rb2File := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-rb-2"},
						{"op": "replace", "path": "/spec/targetRef/name", "value": "art-tgt-2"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "art-lifecycle-release"}
					]`,
				)
				defer func() { _ = os.Remove(rb2File) }()
				applyResource(testns, rb2File)

				By("waiting for the release RenderTask for art-tgt-2 to succeed")
				// The renderer detects the chart already exists in the registry (same coordinates
				// as art-tgt-1's render) and skips the actual push, marking JobSucceeded quickly.
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="art-tgt-2")]}{.spec.repository}{"="}{.status.conditions[?(@.type=="JobSucceeded")].status}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(ContainSubstring("release-art-lifecycle-release=True"),
						"release RenderTask for art-tgt-2 not yet succeeded; output: %s", output)
				}).Should(Succeed())

				By("verifying the artifact is shared: still exactly 1 RenderArtifact")
				Eventually(func(g Gomega) {
					arts := getRenderArtifactsByRepo(testns, releaseRepo())
					g.Expect(arts).To(HaveLen(1),
						"expected 1 shared RenderArtifact, but got: %v", arts)
					g.Expect(arts[0]).To(Equal(artName),
						"expected the same artifact %s to be reused, got %s", artName, arts[0])
				}).Should(Succeed())

				By("verifying 2 RenderBindings now reference the shared artifact (one per target)")
				Eventually(func(g Gomega) {
					bindings := getRenderBindingsByArtifact(testns, artName)
					g.Expect(bindings).To(HaveLen(2),
						"expected 2 RenderBindings for artifact %s (art-tgt-1 + art-tgt-2), got: %v",
						artName, bindings)
				}).Should(Succeed())
			})

			It("should retain the RenderArtifact when only one binding is removed", func() {
				By("deleting art-rb-1 — target controller should clean up art-tgt-1's stale RenderBinding")
				cmd := exec.Command(kubectlBinary, "delete", "releasebinding", "art-rb-1", "-n", testns)
				_, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())

				By("waiting for art-tgt-1's RenderBinding to be removed (stale binding GC by target reconciler)")
				Eventually(func(g Gomega) {
					bindings := getRenderBindingsByArtifact(testns, artName)
					g.Expect(bindings).To(HaveLen(1),
						"expected 1 remaining RenderBinding after art-rb-1 deletion, got: %v", bindings)
				}).Should(Succeed())

				By("verifying the RenderArtifact persists — art-tgt-2's binding keeps it alive")
				Consistently(func(g Gomega) {
					arts := getRenderArtifactsByRepo(testns, releaseRepo())
					g.Expect(arts).To(ContainElement(artName),
						"RenderArtifact %s should still exist while art-tgt-2 holds a binding", artName)
				}, "15s", "3s").Should(Succeed())
			})

			It("should GC the RenderArtifact and remove the OCI tag when the last binding is gone", func() {
				By("capturing the artifact's OCI tag before cleanup")
				cmd := exec.Command(kubectlBinary, "get", "renderartifact", artName,
					"-n", testns, "-o", "jsonpath={.spec.tag}")
				output, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				Expect(output).NotTo(BeEmpty(), "artifact spec.tag must not be empty")
				artTag = output

				By("deleting art-tgt-2 (exercises Target finalizer path: deleteOwnedRenderBindings)")
				cmd = exec.Command(kubectlBinary, "delete", "target", "art-tgt-2", "-n", testns)
				_, err = run(cmd)
				Expect(err).NotTo(HaveOccurred())

				By("waiting for all RenderBindings to be removed (finalizer cleans them up)")
				Eventually(func(g Gomega) {
					bindings := getRenderBindingsByArtifact(testns, artName)
					g.Expect(bindings).To(BeEmpty(),
						"all RenderBindings should be gone after art-tgt-2 deletion, remaining: %v", bindings)
				}).Should(Succeed())

				// The RenderArtifactReconciler sees 0 bindings -> calls Delete on the artifact
				// (sets DeletionTimestamp) -> finalizer path runs cleanupOCIArtifact -> removes
				// the OCI tag -> removes the finalizer -> k8s deletes the object.
				By("waiting for the RenderArtifact to be fully deleted from k8s (finalizer + OCI GC complete)")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "wait", "renderartifact", artName,
						"-n", testns, "--for=delete", "--timeout=0")
					_, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred(),
						"RenderArtifact %s should be deleted; if stuck check OCICleanup=False condition "+
							"which indicates a registry auth/TLS issue in the controller-manager", artName)
				}).Should(Succeed())

				By("verifying the OCI tag is gone from the registry (belt-and-suspenders check)")
				zotClient := newZotClient(zotDeployHost)
				ociCtx := GinkgoT().Context()
				Eventually(func(g Gomega) {
					repo, err := zotClient.Repository(ociCtx, releaseRepo())
					g.Expect(err).NotTo(HaveOccurred(), "should connect to zot-deploy")
					_, _, err = repo.FetchReference(ociCtx, artTag)
					g.Expect(errors.Is(err, errdef.ErrNotFound)).To(BeTrue(),
						"OCI tag %s in %s should no longer exist after GC", artTag, releaseRepo())
				}).Should(Succeed())
			})

			It("should GC the RenderArtifact when the last ReleaseBinding is deleted directly (stale-binding path)", func() {
				// This exercises the alternative GC entry point: deleteStaleRenderBindings, called
				// during the normal reconcile loop when a Target's ReleaseBindings drop to zero.
				// This is distinct from the Target-finalizer path (deleteOwnedRenderBindings) tested
				// in the previous spec.
				var artName3 string
				var artTag3 string

				DeferCleanup(func() {
					for _, res := range [][]string{
						{"releasebinding", "art-rb-3"},
						{"target", "art-tgt-3"},
					} {
						cmd := exec.Command(kubectlBinary, "delete", res[0], res[1],
							"-n", testns, "--ignore-not-found", "--timeout=2m")
						_, _ = run(cmd)
					}
				})

				By("creating art-tgt-3 Target using art-deploy-registry")
				tgt3File := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-tgt-3"},
						{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": "art-deploy-registry"}
					]`,
				)
				defer func() { _ = os.Remove(tgt3File) }()
				applyResource(testns, tgt3File)

				By("creating art-rb-3 ReleaseBinding (art-tgt-3 -> art-lifecycle-release)")
				rb3File := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-rb-3"},
						{"op": "replace", "path": "/spec/targetRef/name", "value": "art-tgt-3"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "art-lifecycle-release"}
					]`,
				)
				defer func() { _ = os.Remove(rb3File) }()
				applyResource(testns, rb3File)

				By("waiting for art-tgt-3's release RenderTask to succeed (renderer pushes or detects existing chart)")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="art-tgt-3")]}{.spec.repository}{"="}{.status.conditions[?(@.type=="JobSucceeded")].status}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(ContainSubstring("release-art-lifecycle-release=True"),
						"release RenderTask for art-tgt-3 not yet succeeded; output: %s", output)
				}).Should(Succeed())

				By("capturing the RenderArtifact name created for art-tgt-3")
				Eventually(func(g Gomega) {
					arts := getRenderArtifactsByRepo(testns, releaseRepo())
					g.Expect(arts).To(HaveLen(1),
						"expected 1 RenderArtifact for %s, got: %v", releaseRepo(), arts)
					artName3 = arts[0]
				}).Should(Succeed())

				By("capturing the OCI tag for the post-GC registry assertion")
				cmd := exec.Command(kubectlBinary, "get", "renderartifact", artName3,
					"-n", testns, "-o", "jsonpath={.spec.tag}")
				output, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				Expect(output).NotTo(BeEmpty(), "artifact spec.tag must not be empty")
				artTag3 = output

				By("verifying exactly 1 RenderBinding exists for art-tgt-3")
				Eventually(func(g Gomega) {
					bindings := getRenderBindingsByArtifact(testns, artName3)
					g.Expect(bindings).To(HaveLen(1),
						"expected 1 RenderBinding for artifact %s, got: %v", artName3, bindings)
				}).Should(Succeed())

				By("deleting art-rb-3 directly (exercises deleteStaleRenderBindings in target reconciler)")
				cmd = exec.Command(kubectlBinary, "delete", "releasebinding", "art-rb-3", "-n", testns)
				_, err = run(cmd)
				Expect(err).NotTo(HaveOccurred())

				By("waiting for the target reconciler to remove the now-stale RenderBinding for art-tgt-3")
				Eventually(func(g Gomega) {
					bindings := getRenderBindingsByArtifact(testns, artName3)
					g.Expect(bindings).To(BeEmpty(),
						"stale RenderBinding should be removed when all ReleaseBindings are deleted, remaining: %v", bindings)
				}).Should(Succeed())

				By("waiting for the RenderArtifact to be fully GC'd (0 bindings -> OCI cleanup -> k8s deletion)")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "wait", "renderartifact", artName3,
						"-n", testns, "--for=delete", "--timeout=0")
					_, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred(),
						"RenderArtifact %s should be deleted after last stale binding removed", artName3)
				}).Should(Succeed())

				By("verifying the OCI tag is gone from the registry")
				zotClient := newZotClient(zotDeployHost)
				ociCtx := GinkgoT().Context()
				Eventually(func(g Gomega) {
					repo, err := zotClient.Repository(ociCtx, releaseRepo())
					g.Expect(err).NotTo(HaveOccurred(), "should connect to zot-deploy")
					_, _, err = repo.FetchReference(ociCtx, artTag3)
					g.Expect(errors.Is(err, errdef.ErrNotFound)).To(BeTrue(),
						"OCI tag %s in %s should no longer exist after GC via stale-binding path", artTag3, releaseRepo())
				}).Should(Succeed())
			})

			It("(edge case) should surface MissingDependencies when a Release references a non-existent ComponentVersion", func() {
				DeferCleanup(func() {
					for _, res := range [][]string{
						{"releasebinding", "art-edge-rb"},
						{"target", "art-edge-tgt"},
						{"release", "art-edge-release"},
					} {
						cmd := exec.Command(kubectlBinary, "delete", res[0], res[1],
							"-n", testns, "--ignore-not-found", "--timeout=2m")
						_, _ = run(cmd)
					}
				})

				By("creating art-edge-release pointing to a ComponentVersion that does not exist")
				edgeRelFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-edge-release"},
						{"op": "replace", "path": "/spec/componentVersionRef/name", "value": "cv-does-not-exist"},
						{"op": "replace", "path": "/spec/uniqueName", "value": "art-edge"}
					]`,
				)
				defer func() { _ = os.Remove(edgeRelFile) }()
				applyResource(testns, edgeRelFile)

				// Use env=edge label so the existing 'production' Profile (env=prod) does not
				// create an additional ReleaseBinding that would obscure the condition check.
				By("creating art-edge-tgt Target (env=edge, not matched by the production Profile)")
				edgeTgtFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-edge-tgt"},
						{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": "art-deploy-registry"},
						{"op": "replace", "path": "/metadata/labels/env", "value": "edge"}
					]`,
				)
				defer func() { _ = os.Remove(edgeTgtFile) }()
				applyResource(testns, edgeTgtFile)

				By("creating art-edge-rb ReleaseBinding (art-edge-tgt -> art-edge-release)")
				edgeRbFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "art-edge-rb"},
						{"op": "replace", "path": "/spec/targetRef/name", "value": "art-edge-tgt"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "art-edge-release"}
					]`,
				)
				defer func() { _ = os.Remove(edgeRbFile) }()
				applyResource(testns, edgeRbFile)

				By("verifying Target art-edge-tgt gets ReleasesRendered=False reason=MissingDependencies")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", "art-edge-tgt",
						"-n", testns,
						"-o", `jsonpath={.status.conditions[?(@.type=="ReleasesRendered")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal("MissingDependencies"),
						"expected ReleasesRendered reason=MissingDependencies, got: %q", output)
				}).Should(Succeed())

				By("verifying no RenderTask for the art-edge-release chart was created")
				Consistently(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="art-edge-tgt")]}{.spec.repository}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).NotTo(ContainSubstring("art-edge-release"),
						"expected no RenderTask for art-edge-release to be created, but found: %s", output)
				}, "30s", "5s").Should(Succeed())
			})
		})

		Context("registry-binding relaxed mode (default)", Ordered, func() {
			AfterAll(func() {
				for _, res := range [][]string{
					{"releasebinding", "relax-rb"},
					{"release", "relax-release"},
					{"target", "relax-tgt"},
					{"componentversion", "strict-source-cv"},
				} {
					cmd := exec.Command(kubectlBinary, "delete", res[0], res[1],
						"-n", testns, "--ignore-not-found", "--timeout=2m")
					_, _ = run(cmd)
				}
			})

			It("should create a RenderTask even when no RegistryBinding exists for a source host", func() {
				By("creating a ComponentVersion whose resources reference an unbound source registry")
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "strict-mode-cv.yaml"))

				By("creating a Release referencing strict-source-cv")
				relaxRelFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
					fmt.Sprintf(`[
						{"op": "replace", "path": "/metadata/name", "value": "relax-release"},
						{"op": "replace", "path": "/spec/componentVersionRef/name", "value": "strict-source-cv"},
						{"op": "replace", "path": "/spec/uniqueName", "value": "relax-unique"},
						{"op": "replace", "path": "/spec/targetNamespace", "value": %q}
					]`, testns),
				)
				defer os.Remove(relaxRelFile)
				applyResource(testns, relaxRelFile)

				By("creating a Target with env=relax (not matched by any Profile)")
				relaxTgtFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "relax-tgt"},
						{"op": "replace", "path": "/metadata/labels/env", "value": "relax"}
					]`,
				)
				defer os.Remove(relaxTgtFile)
				applyResource(testns, relaxTgtFile)

				By("creating a ReleaseBinding from relax-tgt to relax-release (no RegistryBinding added)")
				relaxRbFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "relax-rb"},
						{"op": "replace", "path": "/spec/targetRef/name", "value": "relax-tgt"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "relax-release"}
					]`,
				)
				defer os.Remove(relaxRbFile)
				applyResource(testns, relaxRbFile)

				By("verifying a RenderTask is created without any RegistryBinding in relaxed mode")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="relax-tgt")]}{.spec.repository}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(ContainSubstring("release-relax-release"),
						"expected a RenderTask for relax-tgt in relaxed mode, got: %s", output)
				}).Should(Succeed())

				By("verifying rendering succeeds and MissingRegistryBinding is never set in relaxed mode")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", "relax-tgt",
						"-n", testns,
						"-o", `jsonpath={.status.conditions[?(@.type=="ReleasesRendered")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal("AllRendered"),
						"expected ReleasesRendered reason=AllRendered in relaxed mode, got: %q", output)
				}).Should(Succeed())
				Consistently(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", "relax-tgt",
						"-n", testns,
						"-o", `jsonpath={.status.conditions[?(@.type=="ReleasesRendered")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal("AllRendered"),
						"ReleasesRendered must stay AllRendered in relaxed mode, got: %q", output)
				}, "20s", "3s").Should(Succeed())
			})
		})

		Context("with --registry-binding-strict enabled", Ordered, func() {
			BeforeAll(func() {
				By("redeploying controller-manager with --registry-binding-strict")
				redeploySolar("--set", "controller.args.registryBindingStrict=true")
			})

			AfterAll(func() {
				for _, res := range [][]string{
					{"releasebinding", "strict-rb"},
					{"release", "strict-release"},
					{"target", "strict-tgt"},
					{"componentversion", "strict-source-cv"},
					{"registrybinding", "strict-rb-source"},
					{"registry", "strict-source-registry"},
				} {
					cmd := exec.Command(kubectlBinary, "delete", res[0], res[1],
						"-n", testns, "--ignore-not-found", "--timeout=2m")
					_, _ = run(cmd)
				}

				By("restoring controller-manager to relaxed registry binding mode")
				redeploySolar()
			})

			It("should block rendering and set MissingRegistryBinding when no binding exists for a source host", func() {
				By("creating a ComponentVersion whose resources reference an unbound source registry")
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "strict-mode-cv.yaml"))

				By("creating a Release referencing strict-source-cv")
				strictRelFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
					fmt.Sprintf(`[
						{"op": "replace", "path": "/metadata/name", "value": "strict-release"},
						{"op": "replace", "path": "/spec/componentVersionRef/name", "value": "strict-source-cv"},
						{"op": "replace", "path": "/spec/uniqueName", "value": "strict-unique"},
						{"op": "replace", "path": "/spec/targetNamespace", "value": %q}
					]`, testns),
				)
				defer os.Remove(strictRelFile)
				applyResource(testns, strictRelFile)

				By("creating a Target with env=strict (not matched by any Profile)")
				strictTgtFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "target.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "strict-tgt"},
						{"op": "replace", "path": "/metadata/labels/env", "value": "strict"}
					]`,
				)
				defer os.Remove(strictTgtFile)
				applyResource(testns, strictTgtFile)

				By("creating a ReleaseBinding from strict-tgt to strict-release")
				strictRbFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					`[
						{"op": "replace", "path": "/metadata/name", "value": "strict-rb"},
						{"op": "replace", "path": "/spec/targetRef/name", "value": "strict-tgt"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "strict-release"}
					]`,
				)
				defer os.Remove(strictRbFile)
				applyResource(testns, strictRbFile)

				By("verifying Target strict-tgt gets ReleasesRendered=False reason=MissingRegistryBinding")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", "strict-tgt",
						"-n", testns,
						"-o", `jsonpath={.status.conditions[?(@.type=="ReleasesRendered")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal("MissingRegistryBinding"),
						"expected ReleasesRendered reason=MissingRegistryBinding, got: %q", output)
				}).Should(Succeed())

				By("verifying no RenderTask for strict-tgt was created while binding is absent")
				Consistently(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="strict-tgt")]}{.spec.repository}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(BeEmpty(),
						"expected no RenderTask for strict-tgt in strict mode, got: %s", output)
				}, "30s", "5s").Should(Succeed())

				By("adding the missing RegistryBinding for strict-source.example.com")
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "strict-mode-source-registry.yaml"))
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "strict-mode-registrybinding.yaml"))

				By("verifying the MissingRegistryBinding condition clears after RegistryBinding is added")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", "strict-tgt",
						"-n", testns,
						"-o", `jsonpath={.status.conditions[?(@.type=="ReleasesRendered")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).NotTo(Equal("MissingRegistryBinding"),
						"MissingRegistryBinding condition should be cleared once RegistryBinding is present")
				}).Should(Succeed())

				By("verifying a RenderTask for strict-release is created once the binding is in place")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[?(@.spec.ownerName=="strict-tgt")]}{.spec.repository}{"\n"}{end}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(ContainSubstring("release-strict-release"),
						"expected a RenderTask referencing release-strict-release, got: %s", output)
				}).Should(Succeed())
			})
		})

		// solar-renderer resolving the OCM component from the real registry, with
		// real credentials, and rendering the values template it ships. Relies on
		// the deployed state left behind by the bootstrap spec above.
		Context("helm values templating", Ordered, func() {
			var helmReleases []string

			BeforeAll(func() {
				By("locating the inner HelmReleases created for the ocm-demo component")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns,
						"-l", "solar.opendefense.cloud/component=opendefense-cloud-ocm-demo",
						"-o", "jsonpath={.items[*].metadata.name}")
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					helmReleases = strings.Fields(out)
					g.Expect(helmReleases).NotTo(BeEmpty(), "no inner HelmReleases found for the ocm-demo component")
				}).Should(Succeed())
			})

			It("should emit a values ConfigMap wired into the HelmRelease via valuesFrom", func() {
				for _, hr := range helmReleases {
					By(fmt.Sprintf("verifying %s reads values from its rendered ConfigMap", hr))
					cmd := exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns, hr,
						"-o", "jsonpath={.spec.valuesFrom[0].name}")
					out, err := run(cmd)
					Expect(err).NotTo(HaveOccurred())
					Expect(out).To(Equal(hr+"-values"),
						"HelmRelease %s should reference its rendered values ConfigMap", hr)

					cmd = exec.Command(kubectlBinary, "get", "configmap", "-n", testns, hr+"-values",
						"-o", `jsonpath={.data.values\.yaml}`)
					out, err = run(cmd)
					Expect(err).NotTo(HaveOccurred())
					Expect(out).NotTo(BeEmpty(), "values ConfigMap for %s is empty", hr)
				}
			})

			It("should render the component's image repository", func() {
				// The ocm-demo values template resolves .OCIResources into an
				// image repository. A host-less "repository: /" means the
				// renderer failed to resolve the component's own resources.
				hr := helmReleases[0]

				cmd := exec.Command(kubectlBinary, "get", "configmap", "-n", testns, hr+"-values",
					"-o", `jsonpath={.data.values\.yaml}`)
				values, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())

				Expect(values).To(ContainSubstring("nginx"),
					"rendered values should carry the component's nginx image, got: %s", values)
				Expect(values).NotTo(ContainSubstring("repository: /"),
					"image repository rendered without a registry host, got: %s", values)

				renderedRepo := valueOfKey(values, "repository")
				Expect(renderedRepo).NotTo(BeEmpty(), "no repository key in rendered values: %s", values)

				// Rejecting only "repository: /" would still accept a host-less
				// value or an unrelated registry. Derive the expected host from
				// the ComponentVersion rather than hardcoding it, so the assertion
				// cannot drift from the fixtures.
				cmd = exec.Command(kubectlBinary, "get", "cv", "-n", testns,
					"opendefense-cloud-ocm-demo-0-1-0", "-o", "jsonpath={.spec.registry}")
				discoveryHost, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				Expect(discoveryHost).NotTo(BeEmpty())

				Expect(renderedRepo).To(HavePrefix(discoveryHost+"/"),
					"rendered repository %q does not use the discovery registry %q", renderedRepo, discoveryHost)

				By("verifying the deployed workload actually pulls the rendered image")
				cmd = exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns, hr,
					"-o", "jsonpath={.spec.targetNamespace}")
				targetns, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				if targetns == "" {
					targetns = testns
				}

				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "deployments", "-n", targetns,
						"-l", fmt.Sprintf("helm.toolkit.fluxcd.io/name=%s", hr),
						"-o", "jsonpath={.items[*].spec.template.spec.containers[*].image}")
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(ContainSubstring(renderedRepo),
						"deployed image %q does not use the rendered repository %q", out, renderedRepo)
				}).Should(Succeed())
			})
		})

		// A component whose values template calls pullSecretFor gets imagePullSecrets on
		// its workloads without the user writing them into Release.spec.values.
		Context("pull secrets for chart workloads", Ordered, func() {
			const (
				psComponent = "opendefense-cloud-pullsecret-demo"
				psCV        = "opendefense-cloud-pullsecret-demo-v1-0-0"
				psRelease   = "pullsecret-release"
			)

			BeforeAll(func() {
				By("using the discovery registry LoadBalancer address")
				psTmp := GinkgoT().TempDir()
				ocmconfig, err := test.WriteOCMConfig(psTmp, zotDiscoveryHost, "admin", "admin")
				Expect(err).NotTo(HaveOccurred())

				// See above: v2 trusts a private CA via SSL_CERT_FILE.
				psCAPath := filepath.Join(psTmp, "zot-ca.crt")
				Expect(os.WriteFile(psCAPath, zotCACert(), 0o600)).To(Succeed())
				fixtures := filepath.Join(dir, "test", "fixtures", "pullsecret-demo")

				By("materialising a component constructor pointing at the LoadBalancer address")
				work, err := os.MkdirTemp("", "pullsecret-demo")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(work) })

				raw, err := os.ReadFile(filepath.Join(fixtures, "component-constructor.yaml"))
				Expect(err).NotTo(HaveOccurred())

				constructor := filepath.Join(work, "component-constructor.yaml")
				Expect(os.WriteFile(constructor,
					[]byte(strings.ReplaceAll(string(raw), "REGISTRY_HOST", zotDiscoveryHost)), 0o600)).To(Succeed())

				// The template is referenced by a path relative to the
				// constructor, so it has to sit beside the generated copy.
				tpl, err := os.ReadFile(filepath.Join(fixtures, "values.yaml.tpl"))
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(filepath.Join(work, "values.yaml.tpl"), tpl, 0o600)).To(Succeed())

				By("building the CTF")
				ctf := filepath.Join(work, "ctf")
				cmd := exec.Command(ocmBinary, "--config", ocmconfig, "add", "component-version",
					"--repository", "ctf::"+ctf, "--constructor", constructor)
				// The helm and file input methods resolve their paths against the
				// process working directory, not the constructor's, so the build
				// runs from the directory holding the generated constructor.
				cmd.Dir = work
				_, err = runWithEnv(cmd, "SSL_CERT_FILE="+psCAPath)
				Expect(err).NotTo(HaveOccurred())

				By("transferring it into the discovery registry, copying resources")
				// The uploader configuration publishes each image and chart as a
				// real tagged artifact so workloads can pull it; without it a
				// resource records a referenceName but nothing is published at
				// it.
				cmd = exec.Command(ocmBinary,
					"--config", filepath.Join(dir, test.DemoUploaders),
					"--config", ocmconfig, "transfer", "cv",
					fmt.Sprintf("ctf::%s//opendefense.cloud/pullsecret-demo:v1.0.0", ctf),
					fmt.Sprintf("%s/test", zotDiscoveryHost))
				_, err = runWithEnv(cmd, "SSL_CERT_FILE="+psCAPath)
				Expect(err).NotTo(HaveOccurred())

				By("waiting for scan discovery to create the ComponentVersion")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "cv", "-n", testns, psCV,
						"-o", "jsonpath={.metadata.labels.solar\\.opendefense\\.cloud/component}")
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(Equal(psComponent))
				}, "3m", "5s").Should(Succeed())
			})

			It("should record the raw OCM component name for the renderer to resolve", func() {
				// The renderer needs the unsanitized name to build the OCM reference.
				cmd := exec.Command(kubectlBinary, "get", "cv", "-n", testns, psCV,
					"-o", "jsonpath={.spec.componentName}")
				out, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal("opendefense.cloud/pullsecret-demo"))
			})

			It("should supply imagePullSecrets without the user setting Release values", func() {
				By("creating a Release that sets no values whatsoever")
				relFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "release.yaml"),
					fmt.Sprintf(`[
						{"op": "replace", "path": "/metadata/name", "value": "%s"},
						{"op": "replace", "path": "/spec/componentVersionRef/name", "value": "%s"},
						{"op": "replace", "path": "/spec/uniqueName", "value": "%s"},
						{"op": "replace", "path": "/spec/targetNamespace", "value": "%s"},
						{"op": "remove", "path": "/spec/values"}
					]`, psRelease, psCV, psComponent, deployns),
				)
				defer func() { _ = os.Remove(relFile) }()
				applyResource(testns, relFile)

				By("binding the Release to cluster-1")
				bindFile := patchYAMLFile(
					filepath.Join(dir, "test", "fixtures", "e2e", "releasebinding.yaml"),
					fmt.Sprintf(`[
						{"op": "replace", "path": "/metadata/name", "value": "cluster-1-%s"},
						{"op": "replace", "path": "/spec/releaseRef/name", "value": "%s"}
					]`, psRelease, psRelease),
				)
				defer func() { _ = os.Remove(bindFile) }()
				applyResource(testns, bindFile)

				By("waiting for the release RenderTask to be created")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						`jsonpath={range .items[*]}{.spec.repository}{"\n"}{end}`)
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(ContainSubstring("release-"+psRelease),
						"expected a RenderTask for %s, got: %s", psRelease, out)
				}, "3m", "5s").Should(Succeed())

				By("forcing Flux to pick up the new bootstrap chart version")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "annotate", "ocirepository", "solar-bootstrap",
						"-n", testns, "reconcile.fluxcd.io/requestedAt="+time.Now().Format(time.RFC3339Nano),
						"--overwrite")
					_, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())

					cmd = exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns,
						"-l", "solar.opendefense.cloud/component="+psComponent,
						"-o", "jsonpath={.items[*].metadata.name}")
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.Fields(out)).To(HaveLen(1),
						"expected an inner HelmRelease for %s, got: %s", psComponent, out)
				}, "5m", "10s").Should(Succeed())

				By("verifying SolAr rendered the pull secret into the values ConfigMap")
				cmd := exec.Command(kubectlBinary, "get", "helmreleases.helm.toolkit.fluxcd.io", "-n", testns,
					"-l", "solar.opendefense.cloud/component="+psComponent,
					"-o", "jsonpath={.items[0].metadata.name}")
				innerHR, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())

				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "configmap", "-n", testns, innerHR+"-values",
						"-o", `jsonpath={.data.values\.yaml}`)
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(ContainSubstring("imagePullSecrets"),
						"rendered values carry no imagePullSecrets block: %s", out)
					g.Expect(out).To(ContainSubstring("regcred"),
						"rendered values do not name the target's pull secret: %s", out)
				}, "3m", "5s").Should(Succeed())

				By("verifying the workload Deployment actually carries the pull secret")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "deployments", "-n", deployns,
						"-l", fmt.Sprintf("helm.toolkit.fluxcd.io/name=%s", innerHR),
						"-o", "jsonpath={.items[*].spec.template.spec.imagePullSecrets[*].name}")
					out, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(ContainSubstring("regcred"),
						"deployment has no imagePullSecrets; SolAr did not supply them: %q", out)
				}, "5m", "10s").Should(Succeed())
			})
		})

		// Signing driven from the Target: the controller hands the Target's key to
		// the render Job, and the pushed charts are checked with the cosign CLI.
		Context("Target signing", Ordered, func() {
			const (
				signRegistry    = "sign-registry"
				signRelease     = "sign-release"
				signTarget1     = "sign-tgt-1"
				signTarget2     = "sign-tgt-2"
				invalidKey      = "sign-tgt-invalid"
				wrongPwKey      = "sign-tgt-wrongpw"
				dockerTarget    = "sign-tgt-docker"
				dockerPush      = "sign-docker-registry"
				publicKeySecret = "sign-pub"
				verifyFlux      = "bootstrap-" + signTarget1
				lateTarget      = "sign-tgt-late"
				latePub         = "sign-late-pub"
				lateFlux        = "bootstrap-" + lateTarget
			)

			var (
				workDir  string
				caPath   string
				pub1     string
				pub2     string
				otherPub string
			)

			applyPatched := func(fixture, patch string) {
				GinkgoHelper()

				file := patchYAMLFile(filepath.Join(dir, "test", "fixtures", "e2e", fixture), patch)
				defer func() { _ = os.Remove(file) }()
				applyResource(testns, file)
			}

			// createKeySecret creates the signing key Secret from keyPath and, if
			// writeKeyPair wrote one next to it, its public key.
			createKeySecret := func(name, keyPath string) {
				GinkgoHelper()

				args := []string{"create", "secret", "generic", name, "-n", testns,
					"--from-file=cosign.key=" + keyPath, "--from-literal=cosign.password=" + keyPass}
				if pubPath := publicKeyPath(keyPath); fileExists(pubPath) {
					args = append(args, "--from-file=cosign.pub="+pubPath)
				}
				cmd := exec.Command(kubectlBinary, args...)
				_, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
			}

			// createSignedTarget creates a Target that signs with the private key in the
			// Secret privateKeySecret and that Flux verifies with the public keys in the
			// Secret publicKeySecret, and binds it to the shared Release. It removes the
			// fixture's labels, since their env: prod would let the "production" Profile
			// bind a second Release.
			createSignedTarget := func(name, registry, privateKeySecret string) {
				GinkgoHelper()

				applyPatched("target.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "remove", "path": "/metadata/labels"},
					{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": %q},
					{"op": "add", "path": "/spec/signing", "value": {"solarPrivateKeySecretRef": {"name": %q}, "targetPublicKeySecretName": %q}}
				]`, name, registry, privateKeySecret, publicKeySecret))
				applyPatched("releasebinding.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/targetRef/name", "value": %q},
					{"op": "replace", "path": "/spec/releaseRef/name", "value": %q}
				]`, name, name, signRelease))
			}

			expectKeyCondition := func(target, status, reason string) {
				GinkgoHelper()

				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", target, "-n", testns, "-o",
						`jsonpath={.status.conditions[?(@.type=="SigningKeyResolved")].status}/{.status.conditions[?(@.type=="SigningKeyResolved")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal(status + "/" + reason))
				}).Should(Succeed())
			}

			expectNoRenderTasks := func(target string) {
				GinkgoHelper()

				Consistently(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						fmt.Sprintf(`jsonpath={.items[?(@.spec.ownerName==%q)].metadata.name}`, target))
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(BeEmpty())
				}, "15s", "3s").Should(Succeed())
			}

			expectBootstrapReady := func(target string) {
				GinkgoHelper()

				Eventually(func() bool {
					return getStatusCondition(testns, "target/"+target, "BootstrapReady")
				}).Should(BeTrue())
			}

			// renderedRefs returns the release and bootstrap chart references of a
			// Target's RenderTasks.
			renderedRefs := func(target string) (string, string) {
				GinkgoHelper()

				cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
					fmt.Sprintf(`jsonpath={range .items[?(@.spec.ownerName==%q)]}{.spec.repository}{":"}{.spec.tag}{"\n"}{end}`, target))
				output, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())

				var release, bootstrap string
				for _, repoTag := range getNonEmptyLines(output) {
					ref := zotDeployHost + "/" + repoTag
					switch {
					case strings.Contains(repoTag, "/release-"+signRelease+":"):
						release = ref
					case strings.Contains(repoTag, "/bootstrap-"+target+":"):
						bootstrap = ref
					}
				}
				Expect(release).NotTo(BeEmpty(), "no release RenderTask for %s: %s", target, output)
				Expect(bootstrap).NotTo(BeEmpty(), "no bootstrap RenderTask for %s: %s", target, output)

				return release, bootstrap
			}

			// expectSignedBy verifies both charts of a Target with its public key.
			// The unrelated key has to fail, or the check would pass for any signature.
			expectSignedBy := func(target, pubPath string) {
				GinkgoHelper()

				release, bootstrap := renderedRefs(target)
				for _, ref := range []string{release, bootstrap} {
					verified, err := cosignVerify(ref, pubPath, caPath)
					Expect(err).NotTo(HaveOccurred(), "cosign could not verify %s: %s", ref, verified)

					verified, err = cosignVerify(ref, otherPub, caPath)
					Expect(err).To(HaveOccurred(), "cosign accepted an unrelated key for %s: %s", ref, verified)
					Expect(verified).To(ContainSubstring("no matching signatures"), "unrelated key failed for another reason on %s", ref)
				}
			}

			BeforeAll(func() {
				var err error
				workDir, err = os.MkdirTemp("", "target-signing-e2e")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(workDir) })

				_, otherPub = writeKeyPair(workDir, "other")

				caPath = filepath.Join(workDir, "zot-ca.crt")
				Expect(os.WriteFile(caPath, zotCACert(), 0o600)).To(Succeed())

				applyPatched("registry.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q}
				]`, signRegistry))
				applyPatched("release.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/uniqueName", "value": %q},
					{"op": "replace", "path": "/spec/targetNamespace", "value": %q}
				]`, signRelease, signRelease, testns))
			})

			AfterAll(func() {
				for _, res := range [][]string{
					{"releasebinding", signTarget1},
					{"releasebinding", signTarget2},
					{"releasebinding", invalidKey},
					{"releasebinding", wrongPwKey},
					{"releasebinding", dockerTarget},
					{"helmrelease.helm.toolkit.fluxcd.io", lateFlux},
					{"ocirepository.source.toolkit.fluxcd.io", lateFlux},
					{"releasebinding", lateTarget},
					{"target", lateTarget},
					{"secret", lateTarget},
					{"secret", latePub},
					{"target", signTarget1},
					{"target", signTarget2},
					{"target", invalidKey},
					{"target", wrongPwKey},
					{"target", dockerTarget},
					{"release", signRelease},
					{"registry", signRegistry},
					{"registry", dockerPush},
					{"secret", signTarget1},
					{"secret", signTarget2},
					{"secret", invalidKey},
					{"secret", wrongPwKey},
					{"secret", dockerTarget},
					{"secret", dockerPush},
					{"helmrelease.helm.toolkit.fluxcd.io", verifyFlux},
					{"ocirepository.source.toolkit.fluxcd.io", verifyFlux},
					{"secret", publicKeySecret},
				} {
					cmd := exec.Command(kubectlBinary, "delete", res[0], res[1],
						"-n", testns, "--ignore-not-found", "--timeout=2m")
					_, _ = run(cmd)
				}
			})

			It("reports a missing key, then signs once the Secret exists", func() {
				createSignedTarget(signTarget1, signRegistry, signTarget1)

				expectKeyCondition(signTarget1, "False", "NotFound")
				expectNoRenderTasks(signTarget1)

				var keyPath string
				keyPath, pub1 = writeKeyPair(workDir, signTarget1)
				createKeySecret(signTarget1, keyPath)

				expectKeyCondition(signTarget1, "True", "Resolved")
				expectBootstrapReady(signTarget1)
			})

			It("signs the release and the bootstrap chart with the Target's key", func() {
				expectSignedBy(signTarget1, pub1)
			})

			It("keeps both signatures when two Targets with different keys share a Release", func() {
				var keyPath string
				keyPath, pub2 = writeKeyPair(workDir, signTarget2)
				createKeySecret(signTarget2, keyPath)
				createSignedTarget(signTarget2, signRegistry, signTarget2)
				expectBootstrapReady(signTarget2)

				release1, _ := renderedRefs(signTarget1)
				release2, _ := renderedRefs(signTarget2)
				Expect(release1).NotTo(Equal(release2))

				expectSignedBy(signTarget1, pub1)
				expectSignedBy(signTarget2, pub2)
			})

			It("reports an invalid key", func() {
				garbage := filepath.Join(workDir, "garbage.key")
				Expect(os.WriteFile(garbage, []byte("not a cosign key"), 0o600)).To(Succeed())
				createKeySecret(invalidKey, garbage)
				createSignedTarget(invalidKey, signRegistry, invalidKey)

				expectKeyCondition(invalidKey, "False", "InvalidSigningKey")
				expectNoRenderTasks(invalidKey)
			})

			It("reports a wrong password as a failed render and pushes nothing", func() {
				keyPath, pubPath := writeKeyPair(workDir, wrongPwKey)
				cmd := exec.Command(kubectlBinary, "create", "secret", "generic", wrongPwKey, "-n", testns,
					"--from-file=cosign.key="+keyPath, "--from-literal=cosign.password=not-the-password",
					"--from-file=cosign.pub="+pubPath)
				_, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				createSignedTarget(wrongPwKey, signRegistry, wrongPwKey)

				// The controller only checks the key's shape, the renderer finds the
				// password wrong before it pushes. JobFailed is set on the first failed pod.
				expectKeyCondition(wrongPwKey, "True", "Resolved")
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "target", wrongPwKey, "-n", testns, "-o",
						`jsonpath={.status.conditions[?(@.type=="ReleasesRendered")].reason}`)
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal("ReleaseFailed"))
				}, "5m", "5s").Should(Succeed())

				cmd = exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
					fmt.Sprintf(`jsonpath={range .items[?(@.spec.ownerName==%q)]}{.spec.repository}{":"}{.spec.tag}{"\n"}{end}`, wrongPwKey))
				output, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
				lines := getNonEmptyLines(output)
				Expect(lines).To(HaveLen(1), "want one RenderTask for %s: %s", wrongPwKey, output)
				repository, tag, _ := strings.Cut(lines[0], ":")

				repo, err := newZotClient(zotDeployHost).Repository(GinkgoT().Context(), repository)
				Expect(err).NotTo(HaveOccurred())
				_, err = repo.Resolve(GinkgoT().Context(), tag)
				Expect(errors.Is(err, errdef.ErrNotFound)).To(BeTrue(), "chart %s:%s must not be pushed: %v", repository, tag, err)

				cmd = exec.Command(kubectlBinary, "patch", "secret", wrongPwKey, "-n", testns, "--type=merge",
					"-p", fmt.Sprintf(`{"stringData":{"cosign.password":%q}}`, keyPass))
				_, err = run(cmd)
				Expect(err).NotTo(HaveOccurred())

				expectBootstrapReady(wrongPwKey)

				// The failed release task is created again under its old name.
				Eventually(func(g Gomega) {
					cmd := exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						fmt.Sprintf(`jsonpath={range .items[?(@.spec.ownerName==%q)]}{.spec.repository}{"\n"}{end}`, wrongPwKey))
					output, err := run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					releases := 0
					for _, repo := range getNonEmptyLines(output) {
						if strings.HasSuffix(repo, "/release-"+signRelease) {
							releases++
						}
					}
					g.Expect(releases).To(Equal(1))
				}, "2m", "5s").Should(Succeed())
				expectSignedBy(wrongPwKey, pubPath)
			})

			It("signs through a dockerconfigjson push Secret", func() {
				cmd := exec.Command(kubectlBinary, "create", "secret", "docker-registry", dockerPush, "-n", testns,
					"--docker-server=zot-deploy.zot.svc.cluster.local",
					"--docker-username="+zotUser, "--docker-password="+zotPass)
				_, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())

				applyPatched("registry.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/solarSecretRef/name", "value": %q}
				]`, dockerPush, dockerPush))

				// A key of its own gives a new tag, so the renderer really pushes and signs.
				keyPath, pubPath := writeKeyPair(workDir, dockerTarget)
				createKeySecret(dockerTarget, keyPath)
				createSignedTarget(dockerTarget, dockerPush, dockerTarget)
				expectBootstrapReady(dockerTarget)

				expectSignedBy(dockerTarget, pubPath)
			})

			createPubSecret := func(name, pubPath string) {
				GinkgoHelper()

				cmd := exec.Command(kubectlBinary, "create", "secret", "generic", name, "-n", testns,
					"--from-file=cosign.pub="+pubPath)
				_, err := run(cmd)
				Expect(err).NotTo(HaveOccurred())
			}

			innerSelector := "helm.toolkit.fluxcd.io/name=" + verifyFlux

			// requestReconcile asks Flux to reconcile the bootstrap OCIRepository
			// named bootstrap and the one it rendered for the Release.
			requestReconcile := func(g Gomega, bootstrap string) {
				now := "reconcile.fluxcd.io/requestedAt=" + time.Now().Format(time.RFC3339Nano)
				for _, sel := range [][]string{{bootstrap}, {"-l", "helm.toolkit.fluxcd.io/name=" + bootstrap}} {
					args := append([]string{"annotate", "ocirepositories.source.toolkit.fluxcd.io", "-n", testns, "--overwrite"}, sel...)
					args = append(args, now)
					_, err := run(exec.Command(kubectlBinary, args...))
					g.Expect(err).NotTo(HaveOccurred())
				}
			}

			// expectInnerSource waits until the OCIRepository the bootstrap chart
			// rendered for the Release references publicKeySecret and reports verified.
			expectInnerSource := func(verified string) {
				GinkgoHelper()

				Eventually(func(g Gomega) {
					requestReconcile(g, verifyFlux)
					output, err := run(exec.Command(kubectlBinary, "get", "ocirepositories.source.toolkit.fluxcd.io",
						"-n", testns, "-l", innerSelector, "-o",
						`jsonpath={range .items[*]}{.spec.verify.provider}/{.spec.verify.secretRef.name}/{.status.conditions[?(@.type=="SourceVerified")].status}{"\n"}{end}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(getNonEmptyLines(output)).To(Equal([]string{"cosign/" + publicKeySecret + "/" + verified}))
				}, "5m", "5s").Should(Succeed())
			}

			// innerSource returns a field of the OCIRepository the bootstrap chart
			// rendered for the Release.
			innerSource := func(jsonPath string) string {
				GinkgoHelper()

				output, err := run(exec.Command(kubectlBinary, "get", "ocirepositories.source.toolkit.fluxcd.io",
					"-n", testns, "-l", innerSelector, "-o", "jsonpath={.items[*]"+jsonPath+"}"))
				Expect(err).NotTo(HaveOccurred())

				return strings.TrimSpace(output)
			}

			It("lets Flux verify the rendered charts with the Target's public key", func() {
				createPubSecret(publicKeySecret, pub1)

				_, bootstrap := renderedRefs(signTarget1)
				repository := strings.TrimPrefix(bootstrap[:strings.LastIndex(bootstrap, ":")], zotDeployHost+"/")

				// The operator-managed bootstrap OCIRepository verifies the bootstrap chart itself.
				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "regcred.yaml"))
				applyPatched("bootstrap-ocirepository.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/url", "value": "oci://zot-deploy.zot.svc.cluster.local/%s"},
					{"op": "add", "path": "/spec/verify", "value": {"provider": "cosign", "secretRef": {"name": %q}}}
				]`, verifyFlux, repository, publicKeySecret))
				applyPatched("bootstrap-helmrelease.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/chartRef/name", "value": %q},
					{"op": "add", "path": "/spec/install/disableWait", "value": true},
					{"op": "add", "path": "/spec/upgrade/disableWait", "value": true}
				]`, verifyFlux, verifyFlux))

				Eventually(func() bool {
					return getStatusCondition(testns, "ocirepositories.source.toolkit.fluxcd.io/"+verifyFlux, "SourceVerified")
				}).Should(BeTrue())
				Eventually(func() bool {
					return getStatusCondition(testns, "helmreleases.helm.toolkit.fluxcd.io/"+verifyFlux, "Ready")
				}, "5m").Should(BeTrue())

				expectInnerSource("True")
			})

			It("lets Flux reject an unsigned chart under the signed tag", func() {
				By("replacing the release chart's manifest with an unsigned copy under the same tag")
				release, _ := renderedRefs(signTarget1)
				repoTag := strings.TrimPrefix(release, zotDeployHost+"/")
				repository, tag := repoTag[:strings.LastIndex(repoTag, ":")], repoTag[strings.LastIndex(repoTag, ":")+1:]

				verifiedRevision := innerSource(".status.artifact.revision")
				Expect(verifiedRevision).NotTo(BeEmpty())

				ctx := GinkgoT().Context()
				repo, err := newZotClient(zotDeployHost).Repository(ctx, repository)
				Expect(err).NotTo(HaveOccurred())
				desc, err := repo.Resolve(ctx, tag)
				Expect(err).NotTo(HaveOccurred())
				rc, err := repo.Fetch(ctx, desc)
				Expect(err).NotTo(HaveOccurred())
				raw, err := io.ReadAll(rc)
				Expect(err).NotTo(HaveOccurred())
				Expect(rc.Close()).To(Succeed())

				var manifest ocispec.Manifest
				Expect(json.Unmarshal(raw, &manifest)).To(Succeed())
				if manifest.Annotations == nil {
					manifest.Annotations = map[string]string{}
				}
				manifest.Annotations["e2e.solar.opendefense.cloud/tampered"] = "true"
				tampered, err := json.Marshal(manifest)
				Expect(err).NotTo(HaveOccurred())
				tamperedDesc := orascontent.NewDescriptorFromBytes(desc.MediaType, tampered)
				Expect(tamperedDesc.Digest).NotTo(Equal(desc.Digest))
				Expect(repo.PushReference(ctx, tamperedDesc, bytes.NewReader(tampered), tag)).To(Succeed())

				expectInnerSource("False")

				By("checking that Flux rejected the signature and kept the verified artifact")
				Expect(innerSource(`.status.conditions[?(@.type=="SourceVerified")].message`)).
					To(MatchRegexp(`no (matching )?signatures`))
				revision := innerSource(".status.artifact.revision")
				Expect(revision).To(Equal(verifiedRevision))
				Expect(revision).NotTo(ContainSubstring(tamperedDesc.Digest.String()))
			})

			// Follows "Turn on signing for a running Target" in the operator guide.
			It("turns on signing for a Target that already runs unsigned charts", func() {
				lateSelector := "helm.toolkit.fluxcd.io/name=" + lateFlux

				// tag returns the tag of a renderedRefs reference.
				tag := func(ref string) string { return ref[strings.LastIndex(ref, ":")+1:] }

				By("running the Target unsigned, with a bootstrap OCIRepository that does not verify")
				applyPatched("target.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "remove", "path": "/metadata/labels"},
					{"op": "replace", "path": "/spec/renderRegistryRef/name", "value": %q}
				]`, lateTarget, signRegistry))
				applyPatched("releasebinding.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/targetRef/name", "value": %q},
					{"op": "replace", "path": "/spec/releaseRef/name", "value": %q}
				]`, lateTarget, lateTarget, signRelease))
				expectBootstrapReady(lateTarget)
				unsignedRelease, unsignedBootstrap := renderedRefs(lateTarget)

				applyResource(testns, filepath.Join(dir, "test", "fixtures", "e2e", "regcred.yaml"))
				applyPatched("bootstrap-ocirepository.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/url", "value": "oci://zot-deploy.zot.svc.cluster.local/%s"}
				]`, lateFlux, strings.TrimPrefix(unsignedBootstrap[:strings.LastIndex(unsignedBootstrap, ":")], zotDeployHost+"/")))
				applyPatched("bootstrap-helmrelease.yaml", fmt.Sprintf(`[
					{"op": "replace", "path": "/metadata/name", "value": %q},
					{"op": "replace", "path": "/spec/chartRef/name", "value": %q},
					{"op": "add", "path": "/spec/install/disableWait", "value": true},
					{"op": "add", "path": "/spec/upgrade/disableWait", "value": true}
				]`, lateFlux, lateFlux))

				// expectSources waits until the bootstrap OCIRepository, and the one it
				// rendered for the Release, each report "<verify Secret>/<SourceVerified>/<tag>".
				expectSources := func(bootstrap, release string) {
					GinkgoHelper()

					fields := `{.spec.verify.secretRef.name}/{.status.conditions[?(@.type=="SourceVerified")].status}/{.status.artifact.revision}`
					Eventually(func(g Gomega) {
						requestReconcile(g, lateFlux)
						var lines []string
						for _, args := range [][]string{
							{lateFlux, "-o", "jsonpath=" + fields},
							{"-l", lateSelector, "-o", "jsonpath={range .items[*]}" + fields + "{\"\\n\"}{end}"},
						} {
							output, err := run(exec.Command(kubectlBinary,
								append([]string{"get", "ocirepositories.source.toolkit.fluxcd.io", "-n", testns}, args...)...))
							g.Expect(err).NotTo(HaveOccurred())
							lines = append(lines, getNonEmptyLines(output)...)
						}
						g.Expect(lines).To(HaveLen(2), "unexpected sources %q", lines)
						g.Expect(lines[0]).To(HavePrefix(bootstrap+"@"), "bootstrap source")
						g.Expect(lines[1]).To(HavePrefix(release+"@"), "release source")
					}, "5m", "5s").Should(Succeed())
				}

				expectSources("//"+tag(unsignedBootstrap), "//"+tag(unsignedRelease))
				Eventually(func() bool {
					return getStatusCondition(testns, "helmreleases.helm.toolkit.fluxcd.io/"+lateFlux, "Ready")
				}, "5m").Should(BeTrue())

				// patchVerify sets spec.verify of the bootstrap OCIRepository.
				patchVerify := func(verify string) {
					GinkgoHelper()

					_, err := run(exec.Command(kubectlBinary, "patch", "ocirepositories.source.toolkit.fluxcd.io", lateFlux,
						"-n", testns, "--type=merge", "-p", `{"spec":{"verify":`+verify+`}}`))
					Expect(err).NotTo(HaveOccurred())
				}
				verifySpec := fmt.Sprintf(`{"provider":"cosign","secretRef":{"name":%q}}`, latePub)

				// Step 1 of the guide.
				By("creating the public key Secret")
				keyPath, pubPath := writeKeyPair(workDir, lateTarget)
				createPubSecret(latePub, pubPath)

				By("adding verify too early: Flux rejects the unsigned bootstrap chart and keeps the last one")
				patchVerify(verifySpec)
				expectSources(latePub+"/False/"+tag(unsignedBootstrap), "//"+tag(unsignedRelease))
				output, err := run(exec.Command(kubectlBinary, "get", "ocirepositories.source.toolkit.fluxcd.io", lateFlux, "-n", testns,
					"-o", `jsonpath={.status.conditions[?(@.type=="SourceVerified")].message}`))
				Expect(err).NotTo(HaveOccurred())
				Expect(output).To(MatchRegexp(`no (matching )?signatures`))
				Expect(getStatusCondition(testns, "helmreleases.helm.toolkit.fluxcd.io/"+lateFlux, "Ready")).To(BeTrue())
				patchVerify("null")
				expectSources("//"+tag(unsignedBootstrap), "//"+tag(unsignedRelease))

				// Step 2 of the guide.
				By("creating the private key Secret and spec.signing")
				createKeySecret(lateTarget, keyPath)
				_, err = run(exec.Command(kubectlBinary, "patch", "target", lateTarget, "-n", testns, "--type=merge", "-p",
					fmt.Sprintf(`{"spec":{"signing":{"solarPrivateKeySecretRef":{"name":%q},"targetPublicKeySecretName":%q}}}`,
						lateTarget, latePub)))
				Expect(err).NotTo(HaveOccurred())

				By("waiting for SolAr to sign all charts again under new tags")
				Eventually(func(g Gomega) {
					output, err := run(exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						fmt.Sprintf(`jsonpath={range .items[?(@.spec.ownerName==%q)]}{.spec.repository}{":"}{.spec.tag}{"\n"}{end}`, lateTarget)))
					g.Expect(err).NotTo(HaveOccurred())
					tasks := getNonEmptyLines(output)
					g.Expect(tasks).To(HaveLen(2), "want one release and one bootstrap task: %s", output)
					for _, old := range []string{unsignedRelease, unsignedBootstrap} {
						g.Expect(tasks).NotTo(ContainElement(strings.TrimPrefix(old, zotDeployHost+"/")))
					}

					msg, err := run(exec.Command(kubectlBinary, "get", "target", lateTarget, "-n", testns, "-o",
						`jsonpath={.status.conditions[?(@.type=="BootstrapReady")].status}/{.status.conditions[?(@.type=="BootstrapReady")].message}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(msg).To(HavePrefix("True/"))
					g.Expect(msg).NotTo(ContainSubstring(tag(unsignedBootstrap)))
				}, "5m", "5s").Should(Succeed())
				expectSignedBy(lateTarget, pubPath)
				signedRelease, signedBootstrap := renderedRefs(lateTarget)

				By("letting Flux pull the signed charts, the release chart already verified")
				expectSources("//"+tag(signedBootstrap), latePub+"/True/"+tag(signedRelease))

				// Step 3 of the guide.
				By("adding verify to the bootstrap OCIRepository")
				patchVerify(verifySpec)
				expectSources(latePub+"/True/"+tag(signedBootstrap), latePub+"/True/"+tag(signedRelease))

				// The release HelmRelease waits for the component's own chart, which
				// does not depend on signing, so only the bootstrap is checked.
				Eventually(func() bool {
					return getStatusCondition(testns, "helmreleases.helm.toolkit.fluxcd.io/"+lateFlux, "Ready")
				}, "5m").Should(BeTrue())
			})

			// Runs last: it needs the Flux objects above and recovers the tampered
			// release chart by moving the Target to new tags.
			It("re-signs everything with a rotated key and garbage-collects the old tags", func() {
				ctx := GinkgoT().Context()
				zot := newZotClient(zotDeployHost)

				// splitRef turns a renderedRefs reference into repository and tag.
				splitRef := func(ref string) (string, string) {
					repoTag := strings.TrimPrefix(ref, zotDeployHost+"/")
					i := strings.LastIndex(repoTag, ":")

					return repoTag[:i], repoTag[i+1:]
				}

				bootstrapVersion := func(g Gomega) int64 {
					output, err := run(exec.Command(kubectlBinary, "get", "target", signTarget1, "-n", testns,
						"-o", "jsonpath={.status.bootstrapVersion}"))
					g.Expect(err).NotTo(HaveOccurred())
					// The first bootstrap is version 0, which omitempty leaves out.
					output = strings.TrimSpace(output)
					if output == "" {
						return 0
					}
					v, err := strconv.ParseInt(output, 10, 64)
					g.Expect(err).NotTo(HaveOccurred())

					return v
				}

				replaceSecret := func(name string, from ...string) {
					GinkgoHelper()

					args := append([]string{"create", "secret", "generic", name, "-n", testns, "--dry-run=client", "-o", "yaml"}, from...)
					manifest, err := run(exec.Command(kubectlBinary, args...))
					Expect(err).NotTo(HaveOccurred())
					file := filepath.Join(workDir, name+"-secret.yaml")
					Expect(os.WriteFile(file, []byte(manifest), 0o600)).To(Succeed())
					_, err = run(exec.Command(kubectlBinary, "apply", "-n", testns, "-f", file))
					Expect(err).NotTo(HaveOccurred())
				}

				By("recording the state before the rotation")
				oldRelease, oldBootstrap := renderedRefs(signTarget1)
				otherRelease, otherBootstrap := renderedRefs(signTarget2)
				version := bootstrapVersion(Default)
				_, oldReleaseTag := splitRef(oldRelease)
				oldKeySuffix := oldReleaseTag[strings.LastIndex(oldReleaseTag, "-"):]
				nextBootstrapTag := fmt.Sprintf("v0.0.%d", version+1)

				By("adding the new public key, then swapping the private key in place")
				newKeyPath, newPub := writeKeyPair(workDir, signTarget1+"-rotated")
				replaceSecret(publicKeySecret, "--from-file=cosign.pub="+pub1, "--from-file=cosign-new.pub="+newPub)
				replaceSecret(signTarget1, "--from-file=cosign.key="+newKeyPath, "--from-literal=cosign.password="+keyPass,
					"--from-file=cosign.pub="+newPub)

				By("waiting for the Target to re-render under new tags")
				Eventually(func(g Gomega) {
					output, err := run(exec.Command(kubectlBinary, "get", "rendertasks", "-n", testns, "-o",
						fmt.Sprintf(`jsonpath={range .items[?(@.spec.ownerName==%q)]}{.spec.repository}{":"}{.spec.tag}{"\n"}{end}`, signTarget1)))
					g.Expect(err).NotTo(HaveOccurred())
					var releases, bootstraps []string
					for _, repoTag := range getNonEmptyLines(output) {
						switch {
						case strings.Contains(repoTag, "/release-"+signRelease+":"):
							releases = append(releases, repoTag)
						case strings.Contains(repoTag, "/bootstrap-"+signTarget1+":"):
							bootstraps = append(bootstraps, repoTag)
						}
					}
					g.Expect(releases).To(HaveLen(1), "release tasks: %s", output)
					g.Expect(releases[0]).NotTo(HaveSuffix(oldKeySuffix))
					g.Expect(bootstraps).To(Equal([]string{fmt.Sprintf("%s/bootstrap-%s:%s", testns, signTarget1, nextBootstrapTag)}))
					g.Expect(bootstrapVersion(g)).To(Equal(version + 1))

					// BootstrapReady was already True, so it only counts with the new version.
					msg, err := run(exec.Command(kubectlBinary, "get", "target", signTarget1, "-n", testns, "-o",
						`jsonpath={.status.conditions[?(@.type=="BootstrapReady")].status}/{.status.conditions[?(@.type=="BootstrapReady")].message}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(msg).To(HavePrefix("True/"))
					g.Expect(msg).To(ContainSubstring(nextBootstrapTag))
				}, "5m", "5s").Should(Succeed())

				By("verifying the new charts with the new key only")
				expectSignedBy(signTarget1, newPub)
				newRelease, newBootstrap := renderedRefs(signTarget1)
				for _, ref := range []string{newRelease, newBootstrap} {
					verified, err := cosignVerify(ref, pub1, caPath)
					Expect(err).To(HaveOccurred(), "cosign accepted the old key for %s: %s", ref, verified)
					Expect(verified).To(ContainSubstring("no matching signatures"))
				}

				By("waiting for the old tags to be garbage-collected")
				Eventually(func(g Gomega) {
					for _, ref := range []string{oldRelease, oldBootstrap} {
						repository, tag := splitRef(ref)
						repo, err := zot.Repository(ctx, repository)
						g.Expect(err).NotTo(HaveOccurred())
						_, err = repo.Resolve(ctx, tag)
						g.Expect(errors.Is(err, errdef.ErrNotFound)).To(BeTrue(), "%s still exists: %v", ref, err)
					}

					output, err := run(exec.Command(kubectlBinary, "get", "renderartifacts", "-n", testns, "-o",
						`jsonpath={range .items[*]}{.spec.repository}{":"}{.spec.tag}{"\n"}{end}`))
					g.Expect(err).NotTo(HaveOccurred())
					for _, ref := range []string{oldRelease, oldBootstrap} {
						repository, tag := splitRef(ref)
						g.Expect(getNonEmptyLines(output)).NotTo(ContainElement(repository+":"+tag), "RenderArtifact for %s still exists", ref)
					}
				}, "2m", "5s").Should(Succeed())

				By("leaving the other Target on its own key")
				release2, bootstrap2 := renderedRefs(signTarget2)
				Expect(release2).To(Equal(otherRelease))
				Expect(bootstrap2).To(Equal(otherBootstrap))
				expectSignedBy(signTarget2, pub2)

				By("letting Flux verify the new charts while both public keys are present")
				Eventually(func(g Gomega) {
					requestReconcile(g, verifyFlux)
					output, err := run(exec.Command(kubectlBinary, "get", "ocirepositories.source.toolkit.fluxcd.io", verifyFlux,
						"-n", testns, "-o", `jsonpath={.status.conditions[?(@.type=="SourceVerified")].status}/{.status.artifact.revision}`))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(HavePrefix("True/" + nextBootstrapTag + "@"))
				}, "5m", "5s").Should(Succeed())
				// The inner source still reports the old artifact as verified until the
				// HelmRelease upgrades to the new bootstrap chart, so wait for its revision.
				_, newReleaseTag := splitRef(newRelease)
				Eventually(func(g Gomega) {
					requestReconcile(g, verifyFlux)
					output, err := run(exec.Command(kubectlBinary, "get", "ocirepositories.source.toolkit.fluxcd.io",
						"-n", testns, "-l", innerSelector, "-o", "jsonpath={.items[*].status.artifact.revision}"))
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(output)).To(HavePrefix(newReleaseTag + "@"))
				}, "5m", "5s").Should(Succeed())
				expectInnerSource("True")

				By("dropping the old public key")
				replaceSecret(publicKeySecret, "--from-file=cosign-new.pub="+newPub)

				// Flux 2.10 and later verify an unchanged revision again when the Secret
				// changes, earlier versions only on a spec change. Bumping the generation
				// forces it on either, and lets the check wait for it. The inner
				// source belongs to the bootstrap HelmRelease, whose drift correction
				// may undo the patch; that bumps the generation again, so the check
				// still converges.
				for _, name := range []string{verifyFlux, innerSource(".metadata.name")} {
					_, err := run(exec.Command(kubectlBinary, "patch", "ocirepositories.source.toolkit.fluxcd.io", name,
						"-n", testns, "--type=merge", "-p", `{"spec":{"interval":"9m59s"}}`))
					Expect(err).NotTo(HaveOccurred())
				}
				for _, sel := range [][]string{{verifyFlux}, {"-l", innerSelector}} {
					Eventually(func(g Gomega) {
						args := append([]string{"get", "ocirepositories.source.toolkit.fluxcd.io", "-n", testns}, sel...)
						// A named get returns the object, a selector a list.
						fields := `{.metadata.generation}/{.status.conditions[?(@.type=="SourceVerified")].observedGeneration}/{.status.conditions[?(@.type=="SourceVerified")].status}`
						if sel[0] == "-l" {
							fields = `{range .items[*]}{.metadata.generation}/{.status.conditions[?(@.type=="SourceVerified")].observedGeneration}/{.status.conditions[?(@.type=="SourceVerified")].status}{"\n"}{end}`
						}
						args = append(args, "-o", "jsonpath="+fields)
						output, err := run(exec.Command(kubectlBinary, args...))
						g.Expect(err).NotTo(HaveOccurred())
						lines := getNonEmptyLines(output)
						g.Expect(lines).To(HaveLen(1), "unexpected sources %q", output)
						for _, line := range lines {
							parts := strings.Split(line, "/")
							g.Expect(parts).To(HaveLen(3), "unexpected status line %q", line)
							g.Expect(parts[1]).To(Equal(parts[0]), "not verified since the patch: %q", line)
							g.Expect(parts[2]).To(Equal("True"), "not verified with the new key only: %q", line)
						}
					}, "2m", "5s").Should(Succeed())
				}
			})
		})
	})

	Context("renderer signing", Ordered, func() {
		const (
			chartName = "renderer-signing-chart"
			chartTag  = "1.0.0"
			chartRef  = zotDeployHost + "/" + chartName + ":" + chartTag
		)

		var (
			rendererBin string
			caPath      string
			workDir     string
		)

		// writeConfigFor writes a renderer config that signs with keyPath under
		// the key ID of idKeyPath, as the controller would for a task created for
		// that key.
		writeConfigFor := func(name, keyPath, idKeyPath string) string {
			GinkgoHelper()

			config := solarv1alpha1.RendererConfig{
				Type: solarv1alpha1.RendererConfigTypeRelease,
				ReleaseConfig: solarv1alpha1.ReleaseConfig{
					Chart: solarv1alpha1.ChartConfig{
						Name:        chartName,
						Description: "Renderer signing e2e chart",
						Version:     chartTag,
						AppVersion:  chartTag,
					},
					Input: solarv1alpha1.ReleaseInput{
						Component: solarv1alpha1.ReleaseComponent{Name: "signing-component"},
						Resources: map[string]solarv1alpha1.ResolvedResourceAccess{
							"chart": {Repository: "oci://example.com/chart", Tag: "v1.0.0"},
						},
						Entrypoint: solarv1alpha1.Entrypoint{
							ResourceName: "chart",
							Type:         solarv1alpha1.EntrypointTypeHelm,
						},
					},
					Values: runtime.RawExtension{},
				},
			}

			if keyPath != "" {
				// A missing key gets a placeholder ID: the renderer rejects the
				// key before it compares IDs.
				keyID := "absent"
				if pubPath := publicKeyPath(idKeyPath); fileExists(pubPath) {
					keyID = signingKeyID(pubPath)
				}
				config.Signing = &solarv1alpha1.SigningConfig{KeyPath: keyPath, KeyID: keyID}
			}

			data, err := yaml.Marshal(config)
			Expect(err).NotTo(HaveOccurred())

			path := filepath.Join(workDir, name+".yaml")
			Expect(os.WriteFile(path, data, 0o600)).To(Succeed())

			return path
		}

		// writeConfig writes a renderer config that signs with keyPath.
		writeConfig := func(name, keyPath string) string {
			GinkgoHelper()

			return writeConfigFor(name, keyPath, keyPath)
		}

		runRenderer := func(configPath string) (string, error) {
			cmd := exec.Command(rendererBin, configPath,
				"--url=oci://"+chartRef,
				"--username="+zotUser,
				"--password="+zotPass,
			)

			return runWithEnv(cmd, "SSL_CERT_FILE="+caPath, "COSIGN_PASSWORD="+keyPass)
		}

		BeforeAll(func() {
			var err error
			workDir, err = os.MkdirTemp("", "renderer-signing-e2e")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(workDir) })

			By("building the solar-renderer binary")
			rendererBin = filepath.Join(workDir, "solar-renderer")
			_, err = run(exec.Command("go", "build", "-o", rendererBin, "./cmd/solar-renderer"))
			Expect(err).NotTo(HaveOccurred())

			By("trusting the cluster CA so the renderer and cosign can reach Zot")
			caPath = filepath.Join(workDir, "zot-ca.crt")
			Expect(os.WriteFile(caPath, zotCACert(), 0o600)).To(Succeed())
		})

		It("signs a chart it pushed, and cosign verifies the signature", func() {
			keyPath, pubPath := writeKeyPair(workDir, "signer")

			output, err := runRenderer(writeConfig("signed", keyPath))
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("Pushed result to"))
			Expect(output).To(ContainSubstring("Signed"))

			By("verifying the signature with the cosign CLI")
			verified, err := cosignVerify(chartRef, pubPath, caPath)
			Expect(err).NotTo(HaveOccurred(), "cosign could not verify the signature: %s", verified)
		})

		It("produces a signature that a different public key rejects", func() {
			// Without this the verification above would pass for any signature,
			// signed or not.
			_, otherPub := writeKeyPair(workDir, "other")

			verified, err := cosignVerify(chartRef, otherPub, caPath)
			Expect(err).To(HaveOccurred(), "cosign accepted an unrelated key: %s", verified)
		})

		It("skips a chart already signed with the same key", func() {
			keyPath, _ := writeKeyPair(workDir, "repeat")
			configPath := writeConfig("repeat", keyPath)

			first, err := runRenderer(configPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(first).To(ContainSubstring("Signed"))

			second, err := runRenderer(configPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(second).To(ContainSubstring("already exists"))
			Expect(second).NotTo(ContainSubstring("Signed"))
		})

		It("re-renders a chart that carries no signature from this key", func() {
			// A second target signs with its own key, so the existing-chart
			// short-circuit must not apply.
			keyPath, pubPath := writeKeyPair(workDir, "second-target")

			output, err := runRenderer(writeConfig("second-target", keyPath))
			Expect(err).NotTo(HaveOccurred())
			Expect(output).NotTo(ContainSubstring("already exists"))
			Expect(output).To(ContainSubstring("Signed"))

			verified, err := cosignVerify(chartRef, pubPath, caPath)
			Expect(err).NotTo(HaveOccurred(), "cosign could not verify the second key's signature: %s", verified)
		})

		It("fails when the signing key is missing", func() {
			configPath := writeConfig("absent", filepath.Join(workDir, "absent.key"))

			output, err := runRenderer(configPath)
			Expect(err).To(HaveOccurred())
			Expect(output).To(ContainSubstring("invalid signing key"))
			Expect(output).NotTo(ContainSubstring("Pushed result to"))
		})

		It("refuses to push with a key other than the task's", func() {
			// A task named for one key whose pod mounts another, as after a key
			// rotation. The chart exists from earlier specs, so neither a push nor
			// the existing-chart shortcut may happen.
			keyPath, pubPath := writeKeyPair(workDir, "rotated")
			otherPath, _ := writeKeyPair(workDir, "named")

			output, err := runRenderer(writeConfigFor("mismatch", keyPath, otherPath))
			Expect(err).To(HaveOccurred())
			Expect(output).To(ContainSubstring("is not the key"))
			Expect(output).NotTo(ContainSubstring("Pushed result to"))
			Expect(output).NotTo(ContainSubstring("already exists"))

			verified, err := cosignVerify(chartRef, pubPath, caPath)
			Expect(err).To(HaveOccurred(), "the mismatched key signed the chart: %s", verified)
			Expect(verified).To(ContainSubstring("no matching signatures"))
		})
	})
})

// writeKeyPair generates a cosign keypair in dir and returns the private and
// public key paths.
func writeKeyPair(dir, name string) (string, string) {
	GinkgoHelper()

	keys, err := cosign.GenerateKeyPair(func(bool) ([]byte, error) { return []byte(keyPass), nil })
	Expect(err).NotTo(HaveOccurred())

	keyPath := filepath.Join(dir, name+".key")
	pubPath := filepath.Join(dir, name+".pub")
	Expect(os.WriteFile(keyPath, keys.PrivateBytes, 0o600)).To(Succeed())
	Expect(os.WriteFile(pubPath, keys.PublicBytes, 0o600)).To(Succeed())

	return keyPath, pubPath
}

// publicKeyPath is where writeKeyPair puts the public half of keyPath.
func publicKeyPath(keyPath string) string {
	return strings.TrimSuffix(keyPath, ".key") + ".pub"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// signingKeyID returns the key ID of the public key at pubPath, as the
// controller computes it from cosign.pub.
func signingKeyID(pubPath string) string {
	GinkgoHelper()

	data, err := os.ReadFile(pubPath)
	Expect(err).NotTo(HaveOccurred())
	block, _ := pem.Decode(data)
	Expect(block).NotTo(BeNil())
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	Expect(err).NotTo(HaveOccurred())
	id, err := solarv1alpha1.SigningKeyID(pub)
	Expect(err).NotTo(HaveOccurred())

	return id
}

// cosignVerify checks the signature of ref against the public key, trusting the
// Zot CA at caPath.
func cosignVerify(ref, pubPath, caPath string) (string, error) {
	cmd := exec.Command(cosignBinary, "verify",
		"--key="+pubPath,
		"--insecure-ignore-tlog=true",
		"--registry-username="+zotUser,
		"--registry-password="+zotPass,
		ref,
	)

	return runWithEnv(cmd, "SSL_CERT_FILE="+caPath)
}

// valueOfKey returns the value of the first `<key>: <value>` line in a rendered
// YAML document, or "" when the key is absent.
func valueOfKey(yaml, key string) string {
	for line := range strings.SplitSeq(yaml, "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), ":")
		if found && name == key {
			return strings.TrimSpace(value)
		}
	}

	return ""
}
