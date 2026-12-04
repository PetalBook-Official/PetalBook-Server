#!/usr/bin/env bash
# Puts the source of the Core version the server builds against into a
# writable directory, for what needs Core's files and not only its Go
# packages: the web app that "make release" builds and embeds, and the
# contract suite that "make contract" runs against the server.
#
# The source is the module petalbook.app/core as the Go command fetched it,
# checked against go.sum, so the web app comes from exactly the Core the Go
# code does. The module cache is read-only, and npm writes into the tree
# (node_modules, dist), so the tree is a copy: made in a temporary directory
# beside the target and renamed into place, so a tree that exists is whole. It
# is never changed afterwards; a new version gets a directory of its own.
#
# A directory that already exists is used as it is: an earlier copy, or a
# checkout of Core named by CORE_DIR (see CONTRIBUTING.md).
#
# Usage: scripts/core-tree.sh DIR
set -euo pipefail

cd "$(dirname "$0")/.."
dir="${1:?usage: scripts/core-tree.sh DIR}"
module=petalbook.app/core

if [ -e "$dir" ]; then
  [ -f "$dir/go.mod" ] || { echo "$dir exists but holds no go.mod; remove it, or name a checkout of Core" >&2; exit 2; }
  exit 0
fi

go mod download "$module"
src="$(go list -m -f '{{.Dir}}' "$module")"
if [ -z "$src" ] || [ ! -f "$src/go.mod" ]; then
  echo "go list -m $module gave no directory with a go.mod (got '$src')" >&2
  exit 1
fi

parent="$(dirname "$dir")"
mkdir -p "$parent"
tmp="$(mktemp -d "$parent/.core-tree.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
cp -R "$src/." "$tmp/"
chmod -R u+w "$tmp"
# Another run may have made it meanwhile; its copy is the same files.
if [ -e "$dir" ]; then
  exit 0
fi
mv "$tmp" "$dir"
trap - EXIT
echo "Core from $src copied to $dir" >&2
