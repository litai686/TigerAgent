#!/usr/bin/env bash
# Build script for Linux / macOS: builds the host package and cross-compiles the Windows package.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

DIST="${ROOT}/dist"
STAGE="${DIST}/.stage"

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

# Cross-compile the Windows binary
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 GOEXPERIMENT=greenteagc go build \
  -trimpath \
  -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=${VERSION} -X github.com/tigerAgent/tigerAgent/internal/version.Commit=${COMMIT} -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=${COMMIT}" \
  -o "${DIST}/tigerAgent.exe" .
echo "Built ${DIST}/tigerAgent.exe"

# Generate completions and manpages (shared by both packages)
mkdir -p "${STAGE}/completions" "${STAGE}/manpages"
go run . completion bash >"${STAGE}/completions/tigerAgent.bash"
go run . completion zsh >"${STAGE}/completions/tigerAgent.zsh"
go run . completion fish >"${STAGE}/completions/tigerAgent.fish"
go run . man | gzip -c >"${STAGE}/manpages/tigerAgent.1.gz"

# Package host (darwin -> Darwin, amd64 -> x86_64)
OS="$(go env GOOS)"
ARCH="$(go env GOARCH)"
case "$ARCH" in
  amd64) ARCH="x86_64" ;;
esac
OS="$(tr '[:lower:]' '[:upper:]' <<< "${OS:0:1}")${OS:1}"

HOST_PKG="tigerAgent_${VERSION}_${OS}_${ARCH}"
HOST_FILE="${HOST_PKG}.tar.gz"

mkdir -p "${DIST}/${HOST_PKG}/completions" "${DIST}/${HOST_PKG}/manpages"
cp "${DIST}/tigerAgent" "${DIST}/${HOST_PKG}/"
cp LICENSE.md README.md "${DIST}/${HOST_PKG}/"
cp "${STAGE}/completions/"* "${DIST}/${HOST_PKG}/completions/"
cp "${STAGE}/manpages/"* "${DIST}/${HOST_PKG}/manpages/"
tar czf "${DIST}/${HOST_FILE}" -C "${DIST}" "${HOST_PKG}/"
echo "Packaged ${DIST}/${HOST_FILE}"

# Package Windows (files at archive root, same layout as build.ps1)
WIN_PKG="tigerAgent_${VERSION}_Windows_x86_64"
WIN_FILE="${WIN_PKG}.zip"

mkdir -p "${DIST}/${WIN_PKG}/completions" "${DIST}/${WIN_PKG}/manpages"
cp "${DIST}/tigerAgent.exe" "${DIST}/${WIN_PKG}/"
cp LICENSE.md README.md "${DIST}/${WIN_PKG}/"
cp "${STAGE}/completions/"* "${DIST}/${WIN_PKG}/completions/"
cp "${STAGE}/manpages/"* "${DIST}/${WIN_PKG}/manpages/"
(cd "${DIST}/${WIN_PKG}" && zip -qrD "../${WIN_FILE}" tigerAgent.exe LICENSE.md README.md completions manpages)
echo "Packaged ${DIST}/${WIN_FILE}"

# Cleanup temp files
rm -rf "${STAGE}" "${DIST}/${HOST_PKG}" "${DIST}/${WIN_PKG}"
