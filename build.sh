#!/usr/bin/env bash
# Build script for Linux / macOS: builds the host binary.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

DIST="${ROOT}/dist"

VERSION="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go)"
if [ -z "$VERSION" ]; then
  echo "Error: failed to extract version from internal/version/version.go" >&2
  exit 1
fi
COMMIT="$(git rev-parse --short=6 HEAD 2>/dev/null || echo unknown)"

rm -rf "${DIST}"
mkdir -p "${DIST}"

# Build host binary
CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build \
  -trimpath \
  -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=${VERSION} -X github.com/tigerAgent/tigerAgent/internal/version.Commit=${COMMIT} -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=${COMMIT}" \
  -o "${DIST}/tigerAgent" .
echo "Built ${DIST}/tigerAgent"
