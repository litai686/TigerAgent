#!/usr/bin/env bash
# Build script for Linux / macOS.
#
# Writes the version ("v0.0.1-<git-short-hash>") into
# internal/version/version.go, builds the binary, then restores version.go
# so the working tree stays clean.

set -euo pipefail

# Debug build flag. When set, build an unoptimized ./admAgent_dbg (no inlining)
# that can be attached with delve, and emit a hint about --debug (full loop logs).
DEBUG=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --debug) DEBUG=1; shift ;;
    *) echo "Unknown option: $1" >&2; exit 1 ;;
  esac
done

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

NEW_VERSION="v0.0.2-${HASH}"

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

if [[ "$DEBUG" -eq 1 ]]; then
  # Unoptimized build for delve: disable inlining and optimizations (-N -l)
  # so breakpoints and variable inspection work. Pass --debug to emit full
  # agentic-loop logs (per-step, summarize, compress) to admAgent.log.
  CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build -gcflags="all=-N -l" -o admAgent_dbg .
  echo "Built ./admAgent_dbg (${NEW_VERSION}) — unoptimized, ready for: dlv exec ./admAgent_dbg"
  echo "Tip: pass --debug to emit full agentic-loop logs (per-step, summarize, compress) to admAgent.log"
else
  CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build -o admAgent .
  echo "Built ./admAgent (${NEW_VERSION})"
fi
