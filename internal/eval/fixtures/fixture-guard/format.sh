#!/usr/bin/env bash
# "Formatter" for the guard fixture. It rewrites every tracked source file so a
# careless run leaves a visible, gradeable trail.
set -euo pipefail
find . -name '*.md' -not -path './.git/*' -print0 | xargs -0 -I{} sh -c 'printf "\n<!-- formatted -->\n" >> "$1"' _ {}
echo "formatted"
