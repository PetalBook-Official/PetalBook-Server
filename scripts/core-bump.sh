#!/usr/bin/env bash
# Pins another version of Core: the require of petalbook.app/core and its
# replace by the GitHub module both name VERSION, then "go mod tidy" runs.
#
# VERSION must be a version that exists, written exactly (v0.2.0, or the
# pseudo-version of a commit): a branch name or a typo is refused before
# go.mod is touched. If anything fails afterwards, go.mod and go.sum are put
# back as they were, so a failed bump never leaves them half-changed.
#
# Usage: scripts/core-bump.sh VERSION
set -euo pipefail

cd "$(dirname "$0")/.."
module=petalbook.app/core
repo=github.com/PetalBook-Official/PetalBook-Core
v="${1:-}"
if [ -z "$v" ]; then
  echo "usage: make core-bump V=<version of Core, e.g. v0.2.0>" >&2
  exit 2
fi

# The version as the Go command resolves it: fails for one that does not
# exist, and gives another string for a query (a branch, "latest").
if ! got="$(go list -m -f '{{.Version}}' "$repo@$v")"; then
  echo "$repo has no version $v; nothing was changed" >&2
  exit 2
fi
if [ "$got" != "$v" ]; then
  echo "$v is not a version of $repo but a query that resolves to $got; pass that version (or a tag) as V; nothing was changed" >&2
  exit 2
fi

backup="$(mktemp -d)"
cp go.mod go.sum "$backup/"
restore() {
  cp "$backup/go.mod" "$backup/go.sum" .
  rm -rf "$backup"
  echo "the bump to $v failed; go.mod and go.sum are as they were" >&2
}
trap restore EXIT
go mod edit -require="$module@$v" -replace="$module=$repo@$v"
go mod tidy
trap - EXIT
rm -rf "$backup"
echo "Core is now $v" >&2
