#!/usr/bin/env bash
# Prints the go test arguments of one of the three parts CI runs the tests of
# internal/api in, side by side: api-1, api-2 or api-3. A test's part is told by
# the last letter of its name, which shares them out about evenly, and the third
# part is everything the first two leave out, so a new test is never missed.
set -euo pipefail

case "${1:-}" in
  api-1) echo '-run [es]$' ;;
  api-2) echo '-run [tdr]$' ;;
  api-3) echo '-skip [estdr]$' ;;
  *) echo "unknown part ${1:-}: api-1, api-2 or api-3" >&2; exit 1 ;;
esac
