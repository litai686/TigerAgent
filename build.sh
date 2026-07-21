#!/usr/bin/env bash
# Build script for Linux / macOS.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build -o admAgent .
echo "Built ./admAgent"
