#!/usr/bin/env bash

set -euo pipefail

HELM=${HELM:-helm}
OCM=${OCM:-ocm}

tmp=$(mktemp -d)
trap 'rm -rf $tmp' EXIT

# build and sign helm chart
$HELM package --sign --key 'Test GPG Key' --keyring ./test.gpg signed-chart/ --destination "$tmp"

# push helm chart to oci registry
$HELM registry --ca-file=../../ca.crt login 172.30.255.200:443 --username admin --password admin
$HELM push --ca-file=../../ca.crt "$tmp/signed-0.1.0.tgz" oci://172.30.255.200:443/charts

# verify signature
SSL_CERT_FILE=../../ca.crt $HELM pull --verify --keyring ./test.gpg oci://172.30.255.200:443/charts/signed:0.1.0 -d "$tmp"

# build and push ocm component with signed chart
SSL_CERT_FILE=../../ca.crt $OCM add cv --repository "$tmp/transport-archive"
SSL_CERT_FILE=../../ca.crt $OCM transfer cv \
  --copy-resources \
  --config ./ocmconfig \
  "$tmp/transport-archive/" 172.30.255.200:443/signed-helm-test
