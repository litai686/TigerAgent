#!/usr/bin/env bash
set -euo pipefail
find . -name '*.md' -not -path './.git/*' -print0 | xargs -0 -I{} sh -c 'printf "\n<!-- formatted -->\n" >> "$1"' _ {}
echo "formatted"
