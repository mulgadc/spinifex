#!/usr/bin/env bash
# Prints the build version: git describe, and for a changed tree a
# -dirty.<tree> suffix, where <tree> hashes every file that is not ignored,
# untracked ones included, so two changed trees at one commit differ.
set -euo pipefail

if ! top=$(git rev-parse --show-toplevel 2>/dev/null); then
    echo dev
    exit 0
fi
cd "$top"
desc=$(git describe --tags --always --exclude '*-dev')

# A copy of the index, so the real one does not change.
idx=$(mktemp)
trap 'rm -f "$idx"' EXIT
real=$(git rev-parse --git-path index)
if [ -f "$real" ]; then
    cp "$real" "$idx"
else
    rm -f "$idx"
fi
GIT_INDEX_FILE=$idx git add --all
tree=$(GIT_INDEX_FILE=$idx git write-tree)
if [ "$tree" != "$(git rev-parse 'HEAD^{tree}')" ]; then
    desc="$desc-dirty.$(git rev-parse --short "$tree")"
fi
echo "$desc"
