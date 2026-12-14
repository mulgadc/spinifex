#!/usr/bin/env bash
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
# Tests for the guest pair check in selinux-cell.sh.
set -uo pipefail

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
cell="$here/selinux-cell.sh"

fail=0
expect() {
    local name=$1 want_rc=$2 want_text=$3 input=$4 out rc
    out=$(printf '%s' "$input" | bash "$cell" pairs 2>&1)
    rc=$?
    if [ "$rc" -ne "$want_rc" ] || [[ "$out" != *"$want_text"* ]]; then
        echo "FAIL $name: want rc $want_rc and '$want_text', got rc $rc: $out"
        fail=1
    else
        echo "ok   $name"
    fi
}

A="system_u:system_r:svirt_t:s0:c10,c20"
B="system_u:system_r:svirt_t:s0:c11,c20"

expect "distinct pairs pass" 0 "2 samples, 3 guest QEMU observations" \
"100 -
100 $A qemu-kvm
100 $B qemu-kvm
105 -
105 $A qemu-kvm
"
expect "a pair shared at one time fails" 1 "two guest QEMUs share the pair s0:c10,c20" \
"100 -
100 $A qemu-kvm
100 $A qemu-system-x86
"
expect "one pair at two times passes" 0 "2 guest QEMU observations" \
"100 -
100 $A qemu-kvm
105 -
105 $A qemu-kvm
"
expect "a guest outside svirt_t fails" 1 "runs as system_u:system_r:unconfined_service_t:s0, not svirt_t" \
"100 -
100 system_u:system_r:unconfined_service_t:s0 qemu-kvm
"
expect "a guest with the full range fails" 1 "not svirt_t with a category pair" \
"100 -
100 system_u:system_r:svirt_t:s0:c0.c1023 qemu-kvm
"
expect "a sampler that never ran fails" 1 "the guest label sampler never ran" ""
expect "samples with no guest fail" 1 "no guest QEMU was running in any of 2 samples" \
"100 -
105 -
"

exit "$fail"
