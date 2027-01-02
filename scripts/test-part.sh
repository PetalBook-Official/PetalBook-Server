#!/usr/bin/env bash
# Prints the go test arguments of one of the parts CI runs the tests of
# internal/api (api-1 to api-4) and internal/spaces (spaces-1, spaces-2) in, side by
# side. A test's part is told by the last letter of its name, which shares them out
# about evenly, and the last part is everything the others leave out, so a new test
# is never missed.
set -euo pipefail

case "${1:-}" in
  api-1) echo '-run [srg]$' ;;
  api-2) echo '-run [ey]$' ;;
  api-3) echo '-run [td]$' ;;
  api-4) echo '-skip [srgeytd]$' ;;
  spaces-1) echo '-run [estg]$' ;;
  spaces-2) echo '-skip [estg]$' ;;
  *) echo "unknown part ${1:-}: api-1 to api-4, spaces-1 or spaces-2" >&2; exit 1 ;;
esac
