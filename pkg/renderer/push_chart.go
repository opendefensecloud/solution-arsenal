// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package renderer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	ociname "github.com/google/go-containerregistry/pkg/name"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/registry"
	"sigs.k8s.io/yaml"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

// chartEpoch is the timestamp of every pushed chart: of the files in its archive
// and of its OCI manifest. A tag is derived from the render inputs, so the same
// inputs have to produce the same digest, also when the tag is pushed again
// after garbage collection deleted it.
var chartEpoch = time.Unix(0, 0).UTC()

// PushChart packages a rendered helm chart and pushes it to an OCI registry.
// The RenderResult directory should contain a valid Helm chart (Chart.yaml, values.yaml, templates/).
// The chart is packaged into a .tgz file, then pushed to the specified OCI registry.
//
// Parameters:
//   - result: the RenderResult from RenderRelease containing the chart directory
//   - opts: configuration for the push operation, including OCI reference and credentials
//
// Returns:
//   - PushResult: contains the reference and digest of the pushed chart
//   - error: if packaging or pushing fails
func PushChart(result *solarv1alpha1.RenderResult, opts PushOptions) (*solarv1alpha1.PushResult, error) {
	if result == nil || result.Dir == "" {
		return nil, fmt.Errorf("invalid RenderResult: directory is empty")
	}

	if opts.Reference == "" {
		return nil, fmt.Errorf("registry reference is required")
	}

	// Verify the chart directory exists and contains Chart.yaml
	chartYamlPath := filepath.Join(result.Dir, "Chart.yaml")
	if _, err := os.Stat(chartYamlPath); err != nil {
		return nil, fmt.Errorf("chart directory is invalid: Chart.yaml not found: %w", err)
	}

	// Read Chart.yaml to extract the version
	chartYamlData, err := os.ReadFile(chartYamlPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read Chart.yaml: %w", err)
	}

	var chartMeta map[string]any
	if err := yaml.Unmarshal(chartYamlData, &chartMeta); err != nil {
		return nil, fmt.Errorf("failed to parse Chart.yaml: %w", err)
	}

	version, ok := chartMeta["version"].(string)
	if !ok || version == "" {
		return nil, fmt.Errorf("chart version not found in Chart.yaml")
	}

	// Create a temporary directory for the packaged chart
	tmpDir, err := os.MkdirTemp("", "helm-package")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	// Package the chart using helm package
	packagePath, err := packageChart(result.Dir, tmpDir, version)
	if err != nil {
		return nil, fmt.Errorf("failed to package chart: %w", err)
	}

	// Push the packaged chart to the OCI registry
	ref, err := pushChartToRegistry(packagePath, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to push chart to registry: %w", err)
	}

	return &solarv1alpha1.PushResult{
		Ref: ref,
	}, nil
}

// packageChart packages a helm chart directory into a .tgz file.
// The chart version from Chart.yaml is used during packaging.
func packageChart(chartDir string, outputDir string, version string) (string, error) {
	client := action.NewPackage()
	client.Destination = outputDir
	client.Version = version
	client.SourceDateEpoch = &chartEpoch

	packagedPath, err := client.Run(chartDir, nil)
	if err != nil {
		return "", fmt.Errorf("helm package failed: %w", err)
	}

	return packagedPath, nil
}

// ChartExists checks whether the chart reference in opts already exists in the
// OCI registry by listing tags. Returns true if the tag is already present.
func ChartExists(opts PushOptions) (bool, error) {
	if opts.Reference == "" {
		return false, fmt.Errorf("registry reference is required")
	}

	// Parse "oci://host/repo:tag" into repo ref and tag
	trimmedRef := strings.TrimPrefix(opts.Reference, "oci://")
	ref, err := ociname.ParseReference(trimmedRef)
	if err != nil {
		return false, fmt.Errorf("failed to parse reference %s: %w", opts.Reference, err)
	}

	tag := ref.Identifier()
	repoRef := ref.Context().String()

	client, err := registry.NewClient(opts.ClientOptions...)
	if err != nil {
		return false, fmt.Errorf("failed to create registry client: %w", err)
	}

	tags, err := client.Tags(repoRef)
	if err != nil {
		// Repository may not exist yet — chart doesn't exist
		return false, nil //nolint:nilerr // missing repo means chart doesn't exist
	}

	return slices.Contains(tags, tag), nil
}

// pushChartToRegistry pushes a packaged helm chart to an OCI registry.
// It handles authentication and registry configuration based on PushOptions.
func pushChartToRegistry(packagePath string, opts PushOptions) (string, error) {
	var registryClient *registry.Client
	var err error

	// Create the registry client
	registryClient, err = registry.NewClient(opts.ClientOptions...)
	if err != nil {
		return "", fmt.Errorf("failed to create registry client: %w", err)
	}

	return performPush(registryClient, packagePath, opts)
}

// performPush performs the actual push operation to the registry.
func performPush(registryClient *registry.Client, packagePath string, opts PushOptions) (string, error) {
	// Read the packaged chart file
	chartData, err := os.ReadFile(packagePath)
	if err != nil {
		return "", fmt.Errorf("failed to read packaged chart: %w", err)
	}

	// Push the chart to the registry
	pushResult, err := registryClient.Push(chartData, opts.Reference,
		registry.PushOptCreationTime(chartEpoch.Format(time.RFC3339)))
	if err != nil {
		return "", fmt.Errorf("failed to push to registry: %w", err)
	}

	return pushResult.Ref, nil
}
