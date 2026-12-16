#!/bin/bash
# check-image-kernel_test.sh — the kernel check passes a fixed kernel that is
# the only module tree, and fails a kernel below its branch's fixed version, a
# stale extra module tree, and a branch with no fixed version given.
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- check-image-kernel.sh"

# Stubs: virt-cat prints an apk db with STUB_PKG; virt-ls prints STUB_TREES.
mkdir -p "$TMP/bin"
cat > "$TMP/bin/virt-cat" <<'STUB'
#!/bin/sh
printf 'P:busybox\nV:1.37.0-r34\n\nP:linux-virt\nV:%s\n\nP:musl\nV:1.2.6-r3\n' "$STUB_PKG"
STUB
cat > "$TMP/bin/virt-ls" <<'STUB'
#!/bin/sh
for t in $STUB_TREES; do echo "$t"; done
STUB
chmod +x "$TMP/bin/"*

# check <want rc> <pkg> <trees> <fixed> <name>
check() {
    local rc=0
    STUB_PKG=$2 STUB_TREES=$3 PATH="$TMP/bin:$PATH" bash "$SCRIPT_DIR/check-image-kernel.sh" img "$4" > "$TMP/out" 2>&1 || rc=$?
    if [[ $rc -eq $1 ]]; then pass "$5"; else fail "$5 (exit $rc)"; cat "$TMP/out"; fi
}

FIXED=6.12.122,6.18.68
check 0 6.18.68-r0 "6.18.68-0-virt" "$FIXED" "passes the fixed version"
check 0 6.18.70-r1 "6.18.70-1-virt" "$FIXED" "passes a newer kernel on the same branch"
check 1 6.12.120-r0 "6.12.120-0-virt" "$FIXED" "fails a kernel below its branch's fixed version"
check 1 6.18.68-r0 "6.18.35-0-virt 6.18.68-0-virt" "$FIXED" "fails a stale extra module tree"
check 1 6.6.170-r0 "6.6.170-0-virt" "$FIXED" "fails a branch with no fixed version"
check 1 6.18.9-r0 "6.18.9-0-virt" "$FIXED" "compares versions, not strings"

[[ $fails -eq 0 ]] || { echo "$fails failure(s)"; exit 1; }
