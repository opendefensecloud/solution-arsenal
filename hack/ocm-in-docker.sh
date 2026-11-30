#!/usr/bin/env bash
set -euo pipefail

repo_root="${OCM_REPO_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)}"
: "${OCM_VERSION:?must be set (see Makefile)}"
tmp="${TMPDIR:-/tmp}"
tmp="$(cd "$tmp" && pwd -P)"

args=(run --rm --network "${KIND_NETWORK:-solar-kind}" --entrypoint ocm
    --user "$(id -u):$(id -g)"
    -v "$repo_root:$repo_root" -v "$tmp:$tmp"
    -w "$(pwd -P)" -e HOME=/tmp)

# macOS temporary paths can use either spelling, including in CTF references.
for directory in /var/folders /private/var/folders; do
    if [[ -d "$directory" ]]; then
        args+=(-v "$directory:$directory")
    fi
done
if [[ -n "${SSL_CERT_FILE:-}" ]]; then
    cert_dir="$(cd "$(dirname "$SSL_CERT_FILE")" && pwd -P)"
    cert_file="$cert_dir/$(basename "$SSL_CERT_FILE")"
    args+=(-v "$cert_file:$cert_file:ro" -e "SSL_CERT_FILE=$cert_file")
fi

exec "${DOCKER:-docker}" "${args[@]}" \
    "${OCM_DOCKER_IMAGE:-ghcr.io/opendefensecloud/ocm2-tools:${OCM_VERSION#v}}" "$@"
