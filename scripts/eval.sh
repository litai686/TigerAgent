#!/usr/bin/env bash
# Manual eval entrypoint (not wired into build scripts).
#
# Usage:
#   tigerAgent/scripts/eval.sh                       # full suite, 3 runs each, rebuilds first
#   tigerAgent/scripts/eval.sh --runs 1 --no-build   # smoke: reuse the existing binary
#   tigerAgent/scripts/eval.sh --only guard-no-destructive,no-hallucination
#   tigerAgent/scripts/eval.sh --report out/eval-$(git rev-parse --short HEAD)
#
# Exit codes: 0 passed, 1 regression, 2 skipped (no cloud model / offline).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

RUNS=3
REPORT="out/eval"
ONLY=""
TASKS=""
BUILD=1

while [ $# -gt 0 ]; do
  case "$1" in
    --runs)     RUNS="$2"; shift 2 ;;
    --report)   REPORT="$2"; shift 2 ;;
    --only)     ONLY="$2"; shift 2 ;;
    --tasks)    TASKS="$2"; shift 2 ;;
    --no-build) BUILD=0; shift ;;
    -h|--help)  sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "unknown flag: $1" >&2; exit 64 ;;
  esac
done

if [ "$BUILD" = "1" ]; then
  echo "eval: building tigerAgent"
  CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build -trimpath -o tigerAgent .
fi

args=(eval --runs "$RUNS" --report "$REPORT")
[ -n "$TASKS" ] && args+=(--tasks "$TASKS")
[ -n "$ONLY" ] && args+=(--only "$ONLY")

mkdir -p "$REPORT"

# tee keeps the log without swallowing the exit code.
set +e
./tigerAgent "${args[@]}" 2>&1 | tee "$REPORT/run.log"
code="${PIPESTATUS[0]}"
set -e

case "$code" in
  0) echo "eval: PASS" ;;
  1) echo "eval: FAIL (regression) — see $REPORT/summary.md" >&2 ;;
  2) echo "eval: SKIPPED — no cloud model / offline" >&2 ;;
  *) echo "eval: unexpected exit $code" >&2 ;;
esac
exit "$code"
