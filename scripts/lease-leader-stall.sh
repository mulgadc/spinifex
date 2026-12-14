#!/usr/bin/env bash
#
# lease-leader-stall.sh - hold the lease bucket leader's drive and count fences
#
# Puts the JetStream store of each of three in-process NATS servers on its own
# device-mapper device, then runs TestLeaseLeaderStall_DeviceSuspend. The test
# holds volume leases with production timers, finds the leader of the volume
# lease stream, suspends that server's device for STALL_SECONDS, and fails if a
# lease is surrendered. dmsetup suspend holds every I/O the way a stalled NVMe
# drive does, while the server's network traffic continues.
#
# Usage:  scripts/lease-leader-stall.sh
# Needs:  passwordless sudo (dmsetup, losetup, mkfs.ext4, mount)
#
# Environment:
#   STALL_WORK_ROOT   where each run makes its own directory, on a real disk
#                     (default ~/.cache/spinifex-lease-stall)
#   STALL_SECONDS     how long the leader's device is held (default 45)
#   STALL_KEEP_WORK   1 keeps the run directory and its server logs
#   STALL_PKG, STALL_RUN  another package and test on the same devices
set -euo pipefail

REPO_DIR="$(cd "$(dirname "$(readlink -f "$0")")/.." && pwd)"
ROOT="${STALL_WORK_ROOT:-$HOME/.cache/spinifex-lease-stall}"
mkdir -p "$ROOT"
WORK=$(mktemp -d "$ROOT/run.XXXXXX")
RUN_ID=$(basename "$WORK" | tr -c 'a-zA-Z0-9\n' '-' | tr '[:upper:]' '[:lower:]')
STALL_SECONDS="${STALL_SECONDS:-45}"

LOOPS=()
DEVICES=()
MOUNTS=()
# shellcheck disable=SC2317 # reached through the EXIT trap
cleanup() {
    set +e
    for name in "${DEVICES[@]}"; do
        sudo dmsetup resume "$name" 2> /dev/null
    done
    for mp in "${MOUNTS[@]}"; do
        sudo umount "$mp"
    done
    for name in "${DEVICES[@]}"; do
        sudo dmsetup remove "$name"
    done
    for loop in "${LOOPS[@]}"; do
        sudo losetup -d "$loop"
    done
    rm -f "$WORK"/n*.img
    if [ "${STALL_KEEP_WORK:-0}" = 1 ]; then
        echo "run directory: $WORK"
    else
        rm -rf "${WORK:?}"
    fi
}
trap cleanup EXIT

DIRS=()
for n in 1 2 3; do
    name="lstall-$RUN_ID-n$n"
    img="$WORK/n$n.img"
    mp="$WORK/store-n$n"
    truncate -s 512M "$img"
    loop=$(sudo losetup --direct-io=on --show -f "$img")
    LOOPS+=("$loop")
    sudo dmsetup create "$name" --table "0 $(sudo blockdev --getsz "$loop") linear $loop 0"
    DEVICES+=("$name")
    sudo mkfs.ext4 -q -F "/dev/mapper/$name"
    mkdir -p "$mp"
    sudo mount "/dev/mapper/$name" "$mp"
    MOUNTS+=("$mp")
    sudo chown "$(id -u):$(id -g)" "$mp"
    DIRS+=("$mp")
done
mkdir -p "$WORK/logs"

cd "$REPO_DIR"
SPX_LEASE_STALL_DIRS="$(IFS=,; echo "${DIRS[*]}")" \
    SPX_LEASE_STALL_DEVICES="$(IFS=,; echo "${DEVICES[*]}")" \
    SPX_LEASE_STALL_LOGS="$WORK/logs" \
    SPX_LEASE_STALL_SECONDS="$STALL_SECONDS" \
    go test "${STALL_PKG:-./spinifex/providers/ebs/viperblock/}" -run "${STALL_RUN:-^TestLeaseLeaderStall_DeviceSuspend\$}" \
    -count=1 -v -timeout 15m
