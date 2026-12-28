#!/usr/bin/env bash
# prepare-release-bundle.sh - Write the OLM bundle for one release.
#
# Both catalog submissions and the scorecard in CI use this script, so CI
# checks the same files that a release submits.
#
# Usage:
#   bash hack/prepare-release-bundle.sh VERSION IMAGE_REF OUTPUT_DIR
#
#   VERSION     release version without the leading v, for example 0.40.0
#   IMAGE_REF   operator image to write into the CSV
#   OUTPUT_DIR  directory that receives manifests/ and metadata/

set -euo pipefail

if [[ $# -ne 3 ]]; then
    echo "Usage: $0 VERSION IMAGE_REF OUTPUT_DIR" >&2
    exit 2
fi

VERSION="$1"
IMG_REF="$2"
BUNDLE_DIR="$3"
BUNDLE_SRC="$(cd "$(dirname "$0")/.." && pwd)/bundle"

mkdir -p "${BUNDLE_DIR}/manifests" "${BUNDLE_DIR}/metadata"

# Copy and version the CSV. The operator image is rewritten to IMG_REF in
# spec.install (deployment), spec.relatedImages and the containerImage annotation.
sed -E \
    -e "s/openclaw-operator\.v[0-9]+\.[0-9]+\.[0-9]+/openclaw-operator.v${VERSION}/g" \
    -e "s|ghcr.io/paperclipinc/openclaw-operator:v[0-9]+\.[0-9]+\.[0-9]+|${IMG_REF}|g" \
    -e "s/createdAt: .*/createdAt: \"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"/" \
    -e "s/^  version: [0-9]+\.[0-9]+\.[0-9]+/  version: ${VERSION}/" \
    "${BUNDLE_SRC}"/manifests/openclaw-operator.v*.clusterserviceversion.yaml \
    > "${BUNDLE_DIR}/manifests/openclaw-operator.v${VERSION}.clusterserviceversion.yaml"

# Copy CRDs and metadata as-is (all owned CRDs, not just one)
cp "${BUNDLE_SRC}"/manifests/openclaw.rocks_*.yaml "${BUNDLE_DIR}/manifests/"
cp "${BUNDLE_SRC}/metadata/annotations.yaml" "${BUNDLE_DIR}/metadata/"

echo "Bundle prepared at ${BUNDLE_DIR}:"
find "${BUNDLE_DIR}" -type f
