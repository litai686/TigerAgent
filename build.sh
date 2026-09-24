#!/usr/bin/env bash
# Build script for Linux / macOS: builds the host package and cross-compiles the Windows package.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

VERSION="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go)"
if [ -z "$VERSION" ]; then
  echo "Error: failed to extract version from internal/version/version.go" >&2
  exit 1
fi
COMMIT="$(git rev-parse --short=6 HEAD 2>/dev/null || echo unknown)"

# Build host binary
CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build \
  -trimpath \
  -ldflags "-s -w -X github.com/admAgent/admAgent/internal/version.Version=${VERSION} -X github.com/admAgent/admAgent/internal/version.Commit=${COMMIT} -X github.com/admAgent/admAgent/internal/version.BuildID=${COMMIT}" \
  -o admAgent .
echo "Built ./admAgent"

# Cross-compile the Windows binary
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 GOEXPERIMENT=greenteagc go build \
  -trimpath \
  -ldflags "-s -w -X github.com/admAgent/admAgent/internal/version.Version=${VERSION} -X github.com/admAgent/admAgent/internal/version.Commit=${COMMIT} -X github.com/admAgent/admAgent/internal/version.BuildID=${COMMIT}" \
  -o admAgent.exe .
echo "Built ./admAgent.exe"

# Generate completions and manpages (shared by both packages)
rm -rf completions manpages
mkdir -p completions manpages
go run . completion bash >./completions/admAgent.bash
go run . completion zsh >./completions/admAgent.zsh
go run . completion fish >./completions/admAgent.fish
go run . man | gzip -c >./manpages/admAgent.1.gz

# Package host (darwin -> Darwin, amd64 -> x86_64)
OS="$(go env GOOS)"
ARCH="$(go env GOARCH)"
case "$ARCH" in
  amd64) ARCH="x86_64" ;;
esac
OS="$(tr '[:lower:]' '[:upper:]' <<< "${OS:0:1}")${OS:1}"

HOST_PKG="admAgent_${VERSION}_${OS}_${ARCH}"
HOST_FILE="${HOST_PKG}.tar.gz"

rm -f "${HOST_FILE}"
mkdir -p "${HOST_PKG}/completions" "${HOST_PKG}/manpages"
cp admAgent "${HOST_PKG}/"
cp LICENSE.md README.md "${HOST_PKG}/"
cp completions/* "${HOST_PKG}/completions/"
cp manpages/* "${HOST_PKG}/manpages/"
tar czf "${HOST_FILE}" "${HOST_PKG}/"
echo "Packaged ${HOST_FILE}"

# Package Windows (files at archive root, same layout as build.ps1)
WIN_PKG="admAgent_${VERSION}_Windows_x86_64"
WIN_FILE="${WIN_PKG}.zip"

rm -f "${WIN_FILE}"
mkdir -p "${WIN_PKG}/completions" "${WIN_PKG}/manpages"
cp admAgent.exe "${WIN_PKG}/"
cp LICENSE.md README.md "${WIN_PKG}/"
cp completions/* "${WIN_PKG}/completions/"
cp manpages/* "${WIN_PKG}/manpages/"
(cd "${WIN_PKG}" && zip -qrD "../${WIN_FILE}" admAgent.exe LICENSE.md README.md completions manpages)
echo "Packaged ${WIN_FILE}"

# Copy to ../adm-binaries (binary repo shared with the ADM desktop app)
BINARIES_DIR="${ROOT}/../adm-binaries"
mkdir -p "${BINARIES_DIR}"
cp "${HOST_FILE}" "${WIN_FILE}" "${BINARIES_DIR}/"
echo "Copied to ${BINARIES_DIR}"

# Cleanup temp files
rm -rf completions manpages "${HOST_PKG}" "${WIN_PKG}"
