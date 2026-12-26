#!/bin/sh
# setup_firstboot_marker_test.sh — tests that setup.sh writes the firstboot done
# marker on an ISO node already formed into a cluster, and nowhere else.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- setup.sh firstboot marker repair"

# case <name> <unit present 0|1> <toml content or -> — runs the repair in a
# fresh root and prints "written" or "absent".
run_case() {
    root="$TMP/$1"
    mkdir -p "$root/etc" "$root/data"
    [ "$2" = 1 ] && : > "$root/firstboot.service"
    [ "$3" != - ] && printf '%b' "$3" > "$root/etc/spinifex.toml"
    INSTALL_SPINIFEX_LIB_ONLY=1 FIRSTBOOT_UNIT="$root/firstboot.service" \
        FIRSTBOOT_TOML="$root/etc/spinifex.toml" FIRSTBOOT_MARKER="$root/data/.firstboot-done" \
        bash -c '. "$1"; SUDO=""; info() { :; }; mark_formed_firstboot_done' _ "$SCRIPT_DIR/setup.sh"
    if [ -e "$root/data/.firstboot-done" ]; then echo written; else echo absent; fi
}
expect() {
    if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi
}

two='[nodes.node1]\nhost = "a"\n\n[nodes.node1.viperblock]\nx = 1\n\n[nodes.node2]\nhost = "b"\n'
commented='[nodes.node1]  # primary\nhost = "a"\n\n[ nodes.node2 ]\nhost = "b"\n'
one='[nodes.node1]\nhost = "a"\n\n[nodes.node1.viperblock]\nx = 1\n'

expect "writes the marker on a formed ISO node" "$(run_case formed 1 "$two")" written
expect "reads node tables with spaces and comments" "$(run_case commented 1 "$commented")" written
expect "leaves a single-node ISO install to retry firstboot" "$(run_case single 1 "$one")" absent
expect "leaves a first boot that has not formed to retry" "$(run_case unformed 1 -)" absent
expect "does nothing on a node with no firstboot unit" "$(run_case package 0 "$two")" absent

if [ "$fails" -gt 0 ]; then
    echo "$fails failure(s)"
    exit 1
fi
