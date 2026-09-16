#!/usr/bin/env bash
# Build script for Linux / macOS.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

VERSION="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go)"
if [ -z "$VERSION" ]; then
  echo "Error: failed to extract version from internal/version/version.go" >&2
  exit 1
fi
COMMIT="$(git rev-parse --short=6 HEAD 2>/dev/null || echo unknown)"

# Build
CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build \
  -trimpath \
  -ldflags "-s -w -X github.com/admAgent/admAgent/internal/version.Version=${VERSION} -X github.com/admAgent/admAgent/internal/version.Commit=${COMMIT} -X github.com/admAgent/admAgent/internal/version.BuildID=${COMMIT}" \
  -o admAgent .
echo "Built ./admAgent"

# Generate completions and manpages
rm -rf completions manpages
mkdir -p completions manpages
go run . completion bash >./completions/admAgent.bash
go run . completion zsh >./completions/admAgent.zsh
go run . completion fish >./completions/admAgent.fish
go run . man | gzip -c >./manpages/admAgent.1.gz

# Detect OS/ARCH for package name
OS=$(go env GOOS)
ARCH=$(go env GOARCH)
case "$ARCH" in
  amd64) ARCH="x86_64" ;;
esac
# Capitalize OS name (darwin -> Darwin, linux -> Linux)
OS="$(tr '[:lower:]' '[:upper:]' <<< "${OS:0:1}")${OS:1}"

PKG_NAME="admAgent_${VERSION}_${OS}_${ARCH}"
PKG_FILE="${PKG_NAME}.tar.gz"

# Package
mkdir -p "${PKG_NAME}/completions" "${PKG_NAME}/manpages"
cp admAgent "${PKG_NAME}/"
cp LICENSE.md README.md "${PKG_NAME}/"
cp completions/* "${PKG_NAME}/completions/"
cp manpages/* "${PKG_NAME}/manpages/"
tar czf "${PKG_FILE}" "${PKG_NAME}/"
echo "Packaged ${PKG_FILE}"

# Copy to ../adm-binaries (binary repo shared with the ADM desktop app)
BINARIES_DIR="${ROOT}/../adm-binaries"
mkdir -p "${BINARIES_DIR}"
cp "${PKG_FILE}" "${BINARIES_DIR}/"
echo "Copied to ${BINARIES_DIR}/${PKG_FILE}"

# Cleanup temp files
rm -rf completions manpages "${PKG_NAME}"
