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
# beside the target and renamed into place, so a tree that exists is whole.
# The copy holds a marker, .core-tree, with the version and the module's h1:
# sum from go.sum.
#
# A copy lives in .core/<version>, and only the pinned version's name is
# accepted there: a copy under another version's name would later be taken
# for that version, built, and stamped with it. An existing .core/<version>
# is used only when its go.mod is module petalbook.app/core and its marker
# names this version and sum; otherwise it is deleted and copied again. It is
# a copy this script made and nothing else writes it, so nothing is lost, and
# a tree of another version is never built under the pinned version's name.
#
# What is deleted is only ever this checkout's own .core/<version>, a real
# directory: the script removes the path it worked out itself, never the one
# it was given, and refuses a symbolic link there or a .core/ elsewhere. A
# link at that name would otherwise have its target emptied.
#
# A directory outside .core/ that exists is used as it is, when its go.mod is
# module petalbook.app/core: a checkout of Core named by CORE_DIR (see
# CONTRIBUTING.md).
#
# Usage: scripts/core-tree.sh DIR
set -euo pipefail

cd "$(dirname "$0")/.."
dir="${1:?usage: scripts/core-tree.sh DIR}"
# A name, not "the inside of": a trailing slash on a symbolic link would make
# every command below act on what the link points to.
while [ "$dir" != / ] && [ "${dir%/}" != "$dir" ]; do
  dir="${dir%/}"
done
module=petalbook.app/core
marker=.core-tree

# The version go.mod pins (the module that replaces Core), "" under a go.work
# that replaces it with a directory, and its h1: sum in go.sum.
version="$(go list -m -f '{{with .Replace}}{{.Version}}{{end}}' "$module")"
repo="$(go list -m -f '{{with .Replace}}{{.Path}}{{end}}' "$module")"
sum=''
if [ -n "$version" ]; then
  sum="$(awk -v r="$repo" -v v="$version" '$1 == r && $2 == v { print $3 }' go.sum)"
fi

is_core() {
  [ -f "$1/go.mod" ] && grep -qx "module $module" "$1/go.mod"
}

# Under .core/ (as written, or after following symbolic links), only
# .core/<pinned version>.
real=''
if [ -d "$dir" ]; then
  real="$(cd "$dir" && pwd -P)"
fi
ours=''
for p in "$dir" "$real"; do
  case "/$p/" in
    */.core/*)
      ours=1
      p="${p%/}"
      if [ -z "$version" ] || [ "$(basename "$p")" != "$version" ] || [ "$(basename "$(dirname "$p")")" != .core ]; then
        echo "$dir is under .core/, which holds only .core/<the version go.mod pins> (${version:-none: a go.work replaces Core}); leave CORE_DIR out, or name a checkout of Core outside .core/" >&2
        exit 2
      fi
      ;;
  esac
done

want="$(printf 'module %s\nversion %s\nsum %s\n' "$module" "$version" "$sum")"
if [ -e "$dir" ]; then
  if [ -z "$ours" ]; then
    is_core "$dir" || { echo "$dir exists but is not a tree of Core (no go.mod of module $module); remove it, or name a checkout of Core" >&2; exit 2; }
    exit 0
  fi
  own="$(pwd -P)/.core/$version"
  if [ -L "$dir" ] || [ "$real" != "$own" ]; then
    echo "$dir is a symbolic link, or is not this checkout's own .core/$version ($own); this script only makes and replaces that directory. Remove the link, leave CORE_DIR out, or name a checkout of Core outside .core/" >&2
    exit 2
  fi
  if is_core "$own" && [ "$(cat "$own/$marker" 2>/dev/null || true)" = "$want" ]; then
    exit 0
  fi
  echo "$own is not a whole copy of Core $version (${sum:-no sum}); copying it again" >&2
  rm -rf -- "$own"
elif [ -L "$dir" ]; then
  echo "$dir is a symbolic link to something that is not there; remove it" >&2
  exit 2
fi

go mod download "$module"
src="$(go list -m -f '{{.Dir}}' "$module")"
if [ -z "$src" ] || ! is_core "$src"; then
  echo "go list -m $module gave no directory with the go.mod of $module (got '$src')" >&2
  exit 1
fi

parent="$(dirname "$dir")"
mkdir -p "$parent"
tmp="$(mktemp -d "$parent/.core-tree.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
cp -R "$src/." "$tmp/"
chmod -R u+w "$tmp"
printf '%s\n' "$want" > "$tmp/$marker"
# The rename fails if another run put a tree there meanwhile (its copy is the
# same files); it must never move this tree inside that one. GNU mv -T renames
# onto the name itself; other mv commands have no -T, and there a lost race
# is undone by removing the nested tree.
if mv --version >/dev/null 2>&1; then
  if ! mv -T "$tmp" "$dir" 2>/dev/null; then
    [ -e "$dir" ] || { echo "could not rename $tmp to $dir" >&2; exit 1; }
    exit 0
  fi
else
  if [ -e "$dir" ]; then
    exit 0
  fi
  mv "$tmp" "$dir"
  if [ -e "$dir/$(basename "$tmp")" ]; then
    rm -rf "${dir:?}/$(basename "$tmp")"
    exit 0
  fi
fi
trap - EXIT
echo "Core from $src copied to $dir" >&2
