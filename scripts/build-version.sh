#!/usr/bin/env bash
# Prints the build version: git describe, and a -dirty.<hash> suffix for a
# build that is not the commit alone: a changed tree, untracked files included,
# or an active Go workspace, whose modules' trees and go.work enter the hash.
set -euo pipefail

if ! top=$(git rev-parse --show-toplevel 2>/dev/null); then
    echo dev
    exit 0
fi
cd "$top"
desc=$(git describe --tags --always --exclude '*-dev')

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# tree prints the tree of directory $1 as it is on disk, every file that is not
# ignored included, through a copy of its repository's index.
tree() {
    local dir=$1 repo prefix real idx
    repo=$(git -C "$dir" rev-parse --show-toplevel)
    prefix=$(git -C "$dir" rev-parse --show-prefix)
    idx=$(mktemp -p "$tmp")
    real=$(git -C "$repo" rev-parse --path-format=absolute --git-path index)
    if [ -f "$real" ]; then
        cp "$real" "$idx"
    else
        rm -f "$idx"
    fi
    GIT_INDEX_FILE=$idx git -C "$repo" add --all -- "${prefix:-.}"
    if [ -n "$prefix" ]; then
        GIT_INDEX_FILE=$idx git -C "$repo" write-tree --prefix="$prefix"
    else
        GIT_INDEX_FILE=$idx git -C "$repo" write-tree
    fi
}

own=$(tree "$top")
work=$(go env GOWORK 2>/dev/null || true)
if [ -n "$work" ] && [ "$work" != off ]; then
    {
        echo "spinifex $own"
        git hash-object "$work"
        while read -r dir; do
            echo "$dir $(tree "$(dirname "$work")/$dir")"
        done < <(go work edit -json "$work" | sed -n 's/.*"DiskPath": "\(.*\)".*/\1/p' | sort)
    } >"$tmp/work"
    desc="$desc-dirty.$(git hash-object "$tmp/work" | cut -c1-9)"
elif [ "$own" != "$(git rev-parse 'HEAD^{tree}')" ]; then
    desc="$desc-dirty.$(git rev-parse --short "$own")"
fi
echo "$desc"
