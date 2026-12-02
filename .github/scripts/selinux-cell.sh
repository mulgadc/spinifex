#!/usr/bin/env bash
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
# SELinux evidence for an Oracle Linux e2e cell. Runs as root on each node.
#
#   start   Assert enforcing, record the cell start (the node's first boot),
#           and sample the label of each guest QEMU every few seconds.
#   gate    Assert enforcing, stop the sampler, require no AVC, USER_AVC or
#           SELINUX_ERR record from the cell start to now, and check the samples.
#   pairs   Read samples on stdin. Each guest QEMU must run in svirt_t with a
#           category pair that no other guest holds at the same time.
#   abstract  Read `ss -xlpH` on stdin. No unconfined_service_t process may
#           listen on an abstract stream socket: the policy lets svirt_t
#           connect to any such socket, and an abstract one has no file check.
#   sample  One sample (the sampler loop calls this).
set -uo pipefail

STATE_DIR="${SELINUX_CELL_DIR:-/var/lib/spinifex-ci}"
SAMPLES="$STATE_DIR/svirt-samples.log"
SAMPLER_PID="$STATE_DIR/svirt-sampler.pid"
CELL_START="$STATE_DIR/selinux-cell-start"
PROC_ROOT="${SELINUX_CELL_PROC:-/proc}"
INTERVAL="${SELINUX_CELL_INTERVAL:-5}"

die() { echo "selinux-cell: $*" >&2; exit 1; }

assert_enforcing() {
    local mode
    mode=$(getenforce 2>&1) || die "getenforce failed: $mode"
    [ "$mode" = "Enforcing" ] || die "$(hostname) runs SELinux in mode '$mode', not Enforcing"
}

# One line per guest QEMU, "<epoch> <label> <comm>", and a "<epoch> -" line
# so the check can tell a sampler that ran from one that never did.
sample() {
    local now
    now=$(date +%s)
    echo "$now -"
    ps -eo label=,comm= | awk -v t="$now" '$2 == "qemu-kvm" || $2 ~ /^qemu-system-/ { print t, $1, $2 }'
}

pairs() {
    awk '
        $2 == "-" { samples++; next }
        {
            guests++
            if ($2 !~ /^system_u:system_r:svirt_t:s0:c[0-9]+,c[0-9]+$/) {
                printf "at %s a guest QEMU (%s) runs as %s, not svirt_t with a category pair\n", $1, $3, $2
                bad = 1
                next
            }
            n = split($2, f, ":")
            level = f[4] ":" f[5]
            if (seen[$1, level]++) {
                printf "at %s two guest QEMUs share the pair %s\n", $1, level
                bad = 1
            }
        }
        END {
            if (samples == 0) { print "the guest label sampler never ran"; exit 1 }
            if (guests == 0) { printf "no guest QEMU was running in any of %d samples\n", samples; exit 1 }
            printf "%d samples, %d guest QEMU observations, all svirt_t with a pair of their own\n", samples, guests
            exit bad
        }'
}

abstract() {
    local netid addr pid label rc=0 n=0
    while read -r netid _ _ _ addr _ _ _ procs; do
        case "$netid" in u_str | u_seq) ;; *) continue ;; esac
        [[ "$addr" == @* ]] || continue
        while read -r pid; do
            label=$(tr -d '\0' <"$PROC_ROOT/$pid/attr/current" 2>/dev/null) || continue
            n=$((n + 1))
            if [[ "$label" == *:unconfined_service_t:* ]]; then
                echo "pid $pid ($label) listens on the abstract socket $addr, which any guest may connect to"
                rc=1
            fi
        done < <(grep -o 'pid=[0-9]*' <<<"$procs" | cut -d= -f2)
    done
    [ "$rc" -eq 0 ] && echo "$n abstract stream listeners, none in unconfined_service_t"
    return "$rc"
}

start() {
    assert_enforcing
    mkdir -p "$STATE_DIR" || die "cannot create $STATE_DIR"
    # The node was booted for this cell, so its first boot is the cell start.
    # A later reboot keeps the first value.
    if [ ! -s "$CELL_START" ]; then
        date -d "$(uptime -s)" +%s >"$CELL_START" || die "cannot record the cell start"
    fi
    if [ -s "$SAMPLER_PID" ] && kill -0 "$(cat "$SAMPLER_PID")" 2>/dev/null; then
        return 0
    fi
    # shellcheck disable=SC2016  # the inner shell expands its own arguments
    setsid bash -c 'while :; do bash "$0" sample >>"$1"; sleep "$2"; done' \
        "$(readlink -f "$0")" "$SAMPLES" "$INTERVAL" </dev/null >/dev/null 2>&1 &
    echo $! >"$SAMPLER_PID"
    echo "$(hostname): Enforcing; cell start $(date -d "@$(cat "$CELL_START")" -u +%FT%TZ); sampler pid $!"
}

gate() {
    local rc=0 since until out
    assert_enforcing || rc=1
    [ -s "$SAMPLER_PID" ] && kill "$(cat "$SAMPLER_PID")" 2>/dev/null
    [ -s "$CELL_START" ] || die "no cell start was recorded; the start step did not run"
    systemctl is-active --quiet auditd || die "auditd is not running, so no denial would be logged"

    since=$(LC_ALL=C date -d "@$(cat "$CELL_START")" '+%m/%d/%Y %H:%M:%S')
    until=$(LC_ALL=C date '+%m/%d/%Y %H:%M:%S')
    # Without --input-logs, ausearch over SSH reads the channel and never returns.
    # shellcheck disable=SC2086  # each timestamp is a date word and a time word
    out=$(LC_ALL=C ausearch --input-logs -m AVC,USER_AVC,SELINUX_ERR -ts $since -te $until 2>&1)
    case $? in
        0)
            echo "$(hostname): SELinux denials between $since and $until:"
            echo "$out"
            rc=1
            ;;
        *)
            if [[ "$out" == *"<no matches>"* ]]; then
                echo "$(hostname): no AVC, USER_AVC or SELINUX_ERR record between $since and $until"
            else
                echo "$(hostname): ausearch failed: $out"
                rc=1
            fi
            ;;
    esac

    out=$({ cat "$SAMPLES" 2>/dev/null || true; } | pairs 2>&1) || rc=1
    echo "$(hostname): $out"
    out=$(ss -xlpH | abstract 2>&1) || rc=1
    echo "$(hostname): $out"
    return "$rc"
}

case "${1:-}" in
    start) start ;;
    gate) gate ;;
    pairs) pairs ;;
    abstract) abstract ;;
    sample) sample ;;
    *) die "usage: $0 start|gate|pairs|abstract|sample" ;;
esac
