#!/usr/bin/env bash
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
# Tests for hv-lock.sh: host parsing, exclusion between envs sharing a
# hypervisor, independence of envs that share none, and the timeout.
set -uo pipefail

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
lock="$here/hv-lock.sh"
tmp=$(mktemp -d)
trap 'touch "$tmp/release"; wait; rm -rf "$tmp"' EXIT
export HV_LOCK_DIR="$tmp/locks"

fail=0
check() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: want '$3', got '$2'"; fail=1; fi; }

cat >"$tmp/a.tfvars" <<'EOF'
cluster_name = "envA"
nodes = [
  { name = "casuarina", wan_ip = "192.168.0.22", storage_pool = "drive2-pool" },
  # { name = "banksia", wan_ip = "192.168.0.99", storage_pool = "drive1-pool" },
  { name = "bottlebrush", wan_ip = "192.168.0.23", storage_pool = "drive2-pool" },
]
EOF
cat >"$tmp/b.tfvars" <<'EOF'
nodes = [
  { name = "bottlebrush", wan_ip = "192.168.0.40", storage_pool = "drive1-pool" },
]
EOF
cat >"$tmp/c.tfvars" <<'EOF'
nodes = [
  { name = "wattle", wan_ip = "192.168.0.50", storage_pool = "drive1-pool" },
]
EOF
printf 'cluster_name = "empty"\n' >"$tmp/empty.tfvars"

out=$("$lock" "$tmp/a.tfvars" -- echo ran)
check "runs the command" "$(tail -n1 <<<"$out")" "ran"
check "locks named hosts, skips commented ones" "$(ls "$HV_LOCK_DIR" | tr '\n' ' ')" "bottlebrush.lock casuarina.lock "

"$lock" "$tmp/a.tfvars" -- false
check "returns the command's status" "$?" "1"

"$lock" "$tmp/empty.tfvars" -- true 2>/dev/null
check "refuses a file with no nodes" "$?" "2"

"$lock" "$tmp/a.tfvars" true 2>/dev/null
check "requires the -- separator" "$?" "2"

# Each holder keeps its locks until release creates $tmp/release, so no check
# depends on how long a holder sleeps or how fast this runner is.
# shellcheck disable=SC2016 # $1 expands in the holder's shell.
hold='until [ -e "$1" ]; do sleep 0.05; done'
release() { touch "$tmp/release"; wait "$1"; rm -f "$tmp/release"; }

# await <file> <pattern> <pid>: polls until the file has a matching line, and
# returns 1 if the process exits without writing one or 30s pass.
await() {
  local end=$(( SECONDS + 30 ))
  while kill -0 "$3" 2>/dev/null && (( SECONDS < end )); do grep -q "$2" "$1" 2>/dev/null && return 0; sleep 0.05; done
  grep -q "$2" "$1" 2>/dev/null
}

# Sourced: the lock is held by the calling shell until it exits.
# shellcheck source=hv-lock.sh
( . "$lock"; hv_lock_acquire "$tmp/c.tfvars" && bash -c "$hold" _ "$tmp/release" ) >"$tmp/held" &
holder=$!
await "$tmp/held" '^hv-lock: holding' "$holder"
check "a sourced acquire takes the lock" "$?" "0"
HV_LOCK_TIMEOUT_S=1 "$lock" "$tmp/c.tfvars" -- true >/dev/null 2>&1
check "a sourced acquire holds the lock in its shell" "$?" "1"
release "$holder"
"$lock" "$tmp/c.tfvars" -- true >/dev/null
check "and releases it when that shell exits" "$?" "0"

# A holds bottlebrush; B shares it and finds it locked, C shares nothing.
"$lock" "$tmp/a.tfvars" -- bash -c "$hold" _ "$tmp/release" >"$tmp/held" &
holder=$!
await "$tmp/held" '^hv-lock: holding' "$holder"
check "the holder takes the lock" "$?" "0"
HV_LOCK_TIMEOUT_S=0 "$lock" "$tmp/c.tfvars" -- true >/dev/null 2>&1
check "a disjoint env does not wait" "$?" "0"
HV_LOCK_TIMEOUT_S=1 "$lock" "$tmp/b.tfvars" -- true >/dev/null 2>&1
check "gives up after the timeout" "$?" "1"
HV_LOCK_TIMEOUT_S=30 "$lock" "$tmp/b.tfvars" -- true >"$tmp/waiter" &
waiter=$!
await "$tmp/waiter" '^hv-lock: waiting for bottlebrush' "$waiter"
check "a shared hypervisor is found locked" "$?" "0"
release "$holder"
wait "$waiter"
check "and the waiter runs once the holder releases it" "$?" "0"

exit "$fail"
