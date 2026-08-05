#!/usr/bin/env bash
# Build script for Linux / macOS.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

COMMIT="$(git rev-parse --short=6 HEAD 2>/dev/null || echo unknown)"

CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build \
  -trimpath \
  -ldflags "-X github.com/admAgent/admAgent/internal/version.Commit=${COMMIT}" \
  -o admAgent .
echo "Built ./admAgent"
