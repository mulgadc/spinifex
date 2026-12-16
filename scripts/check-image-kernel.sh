#!/bin/bash
# check-image-kernel.sh — fail unless an Alpine image's installed kernel is at
# or above the fixed version for its branch and is the only module tree.
# Usage: check-image-kernel.sh <image> <fixed>[,<fixed>...]  e.g. 6.12.122,6.18.68
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
set -euo pipefail
export LIBGUESTFS_BACKEND="${LIBGUESTFS_BACKEND:-direct}"

if [[ $# -ne 2 ]]; then
    echo "Usage: $0 <image> <fixed>[,<fixed>...]" >&2
    exit 2
fi
IMAGE=$1
IFS=, read -r -a FIXED <<< "$2"

PKG=$(virt-cat -a "$IMAGE" /lib/apk/db/installed | awk '/^P:linux-virt$/ {p=1; next} p && /^V:/ && !v {v = substr($0, 3)} END {print v}')
[[ -n "$PKG" ]] || { echo "FAIL: no linux-virt package in $IMAGE"; exit 1; }
VER=${PKG%-r*}
TREES=$(virt-ls -a "$IMAGE" /lib/modules | sort | tr '\n' ' ')
echo "$IMAGE: linux-virt $PKG, module trees: $TREES"

floor=""
for f in "${FIXED[@]}"; do
    [[ "${f%.*}" == "${VER%.*}" ]] && floor=$f
done
rc=0
if [[ -z "$floor" ]]; then
    echo "FAIL: no fixed version given for the ${VER%.*} branch"
    rc=1
elif [[ "$(printf '%s\n' "$floor" "$VER" | sort -V | head -1)" != "$floor" ]]; then
    echo "FAIL: linux-virt $VER is below the fixed version $floor"
    rc=1
fi
if [[ "$TREES" != "${VER}-${PKG##*-r}-virt " ]]; then
    echo "FAIL: /lib/modules must hold only ${VER}-${PKG##*-r}-virt"
    rc=1
fi
[[ $rc -ne 0 ]] || echo "ok: linux-virt $VER, fixed in $floor"
exit $rc
