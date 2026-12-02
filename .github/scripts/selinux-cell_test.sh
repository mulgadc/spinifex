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

proc=$(mktemp -d)
trap 'rm -rf "$proc"' EXIT
mkproc() { mkdir -p "$proc/$1/attr"; printf '%s\0' "$2" >"$proc/$1/attr/current"; }
mkproc 10 "system_u:system_r:unconfined_service_t:s0"
mkproc 11 "system_u:system_r:init_t:s0"
abstract_expect() {
    local name=$1 want_rc=$2 want_text=$3 input=$4 out rc
    out=$(printf '%s' "$input" | SELINUX_CELL_PROC="$proc" bash "$cell" abstract 2>&1)
    rc=$?
    if [ "$rc" -ne "$want_rc" ] || [[ "$out" != *"$want_text"* ]]; then
        echo "FAIL $name: want rc $want_rc and '$want_text', got rc $rc: $out"
        fail=1
    else
        echo "ok   $name"
    fi
}
abstract_expect "an unconfined service on an abstract socket fails" 1 "pid 10 (system_u:system_r:unconfined_service_t:s0) listens on the abstract socket @spx" \
'u_str LISTEN 0 4096 @spx 1234 * 0 users:(("svc",pid=10,fd=3))
'
abstract_expect "init and path sockets pass" 0 "1 abstract stream listeners, none in unconfined_service_t" \
'u_str LISTEN 0 4096 @/org/systemd 1 * 0 users:(("systemd",pid=11,fd=3))
u_str LISTEN 0 4096 /run/spinifex/nbd/nbd-vol-1.sock 2 * 0 users:(("nbdkit",pid=10,fd=4))
u_dgr UNCONN 0 0 @dgram 3 * 0 users:(("svc",pid=10,fd=5))
'

exit "$fail"
