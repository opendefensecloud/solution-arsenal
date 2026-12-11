#!/usr/bin/env bash
#
# Transfer the ocm-demo CTF and the released solar-agent component into an
# already-reachable OCI registry. This is the one place the OCM transfer
# invocation and its config live, so the dev/demo scripts cannot drift from each
# other. The target must be reachable at this same address from consumers.
#
# Usage: transfer-discovery.sh <target-registry-url>
#   e.g. transfer-discovery.sh https://<load-balancer-ip>:443/test
set -euo pipefail

OCM="${OCM:-ocm}"
if [[ "${KIND_PROXY_ENABLED:-false}" == true ]]; then
    : "${KIND_PROXY_URL:?must be set (see Makefile)}"
    export HTTP_PROXY="$KIND_PROXY_URL" HTTPS_PROXY="$KIND_PROXY_URL"
    export NO_PROXY=localhost,127.0.0.1,::1
fi
# Credentials for the target registry. OCM v2 has no rootcerts config type, so
# trust for the cluster's self-signed certificate is supplied through
# SSL_CERT_FILE instead.
OCM_CONFIG="${OCM_CONFIG:-./test/fixtures/e2e/ocmconfig}"
OCM_UPLOADERS="${OCM_UPLOADERS:-./test/fixtures/ocm-uploaders.yaml}"
OCM_DEMO_DIR="${OCM_DEMO_DIR:-$(pwd)/test/fixtures/ocm-demo-ctf}"
OCM_DEMO_COMPONENT="${OCM_DEMO_COMPONENT:-opendefense.cloud/ocm-demo}"
OCM_DEMO_VERSION="${OCM_DEMO_VERSION:-0.1.0}"
# Pinned in the Makefile. OCM_AGENT_REPO can point at a CTF built in
# opendefensecloud/ocm to try an unreleased version.
OCM_AGENT_VERSION="${OCM_AGENT_VERSION:?OCM_AGENT_VERSION must be set, see the Makefile}"
OCM_AGENT_REPO="${OCM_AGENT_REPO:-ghcr.io/opendefensecloud}"
# hack/dev-cluster.sh writes the cluster CA here. Not taken from SSL_CERT_FILE,
# which a nix shell may preset to its own bundle. A caller's SSL_CERT_FILE is
# unset so the read from ghcr keeps the system roots; only transfer() trusts
# the cluster CA.
CLUSTER_CA="${CLUSTER_CA:-$(pwd)/test/fixtures/ca.crt}"
unset SSL_CERT_FILE

target="${1:?usage: transfer-discovery.sh <target-registry-url>}"

# The uploader configuration publishes each image and chart as a real tagged
# artifact in the target registry so workloads can pull it. Without it a resource
# stays addressable only by digest inside the component's own repository.
transfer() {
    SSL_CERT_FILE="$CLUSTER_CA" NIX_SSL_CERT_FILE="$CLUSTER_CA" \
        "$OCM" --config "$OCM_UPLOADERS" --config "$OCM_CONFIG" \
        transfer cv "$1" "$target"
}

transfer "ctf::${OCM_DEMO_DIR}//${OCM_DEMO_COMPONENT}:${OCM_DEMO_VERSION}"

# The agent is copied into a CTF first: SSL_CERT_FILE replaces the system roots
# on Linux, so ghcr and the cluster's registry can't be trusted in one call.
agent_ctf="$(mktemp -d)"
trap 'rm -rf "$agent_ctf"' EXIT
"$OCM" --config "$OCM_UPLOADERS" transfer cv \
    "${OCM_AGENT_REPO}//opendefense.cloud/solar-agent:${OCM_AGENT_VERSION}" "ctf::${agent_ctf}/ctf"
transfer "ctf::${agent_ctf}/ctf//opendefense.cloud/solar-agent:${OCM_AGENT_VERSION}"
