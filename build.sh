#!/usr/bin/env bash
# Build script for Linux / macOS.
#
# Writes the version ("v0.0.1-<git-short-hash>") into
# internal/version/version.go, builds the binary, then restores version.go
# so the working tree stays clean.

set -euo pipefail

# Resolve repo root (directory of this script).
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

VERSION_FILE="internal/version/version.go"
BACKUP="${VERSION_FILE}.bak"

# Determine the short git hash (6 chars). Fall back when not in a git repo.
if command -v git >/dev/null 2>&1 && HASH=$(git rev-parse --short=6 HEAD 2>/dev/null); then
  HASH="${HASH}"
else
  HASH="000000"
fi

NEW_VERSION="v0.0.1-${HASH}"

echo "Building version ${NEW_VERSION}"

# Back up, inject the version, build, then restore the original file.
cp "$VERSION_FILE" "$BACKUP"
awk -v v="var Version = \"${NEW_VERSION}\"" \
  'BEGIN { done=0 } /^var Version = / { if (!done) { print v; done=1; next } } { print }' \
  "$BACKUP" > "$VERSION_FILE"

cleanup() {
  mv "$BACKUP" "$VERSION_FILE"
}
trap cleanup EXIT

CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build -o crush .

echo "Built ./crush (${NEW_VERSION})"
