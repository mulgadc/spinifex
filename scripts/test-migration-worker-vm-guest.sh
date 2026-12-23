#!/bin/bash
# Runs inside the throwaway VM as root, started by test-migration-worker-vm.sh.
# Installs Spinifex with the real setup.sh stages, runs the probe daemon as
# spinifex-daemon.service and checks the migration worker boundary.
#
# Usage: test-migration-worker-vm-guest.sh <stage-dir>
#   <stage-dir> holds spinifex.tar.gz, setup.sh and probe.
set -uo pipefail

STAGE=${1:?usage: $0 <stage-dir>}
PROBE_DIR=/run/spinifex/probe
CTL=/usr/local/lib/spinifex/spx-migration-worker-ctl
PROBE_BIN=/usr/local/lib/spinifex-probe/probe
WORKER_ROOT=/run/spinifex/migration-worker
# The daemon stop bound of one run, from the worker package constants.
STOP_BOUND=42
DAEMON_STOP_LIMIT=90

PASS=0
FAIL=0
pass() { PASS=$((PASS + 1)); echo "PASS $*"; }
fail() { FAIL=$((FAIL + 1)); echo "FAIL $*"; }
expect() { # expect <name> <command...>: the command must succeed
    local name=$1; shift
    if "$@"; then pass "${name}"; else fail "${name}"; fi
}
refuse() { # refuse <name> <command...>: the command must fail
    local name=$1; shift
    if "$@" > /dev/null 2>&1; then fail "${name}"; else pass "${name}"; fi
}
die() { echo "FATAL $*" >&2; summary; exit 1; }
summary() { echo "RESULT pass=${PASS} fail=${FAIL}"; }

# wait_for <seconds> <command...>: poll until the command succeeds.
wait_for() {
    local limit=$1; shift
    local end=$((SECONDS + limit))
    while [ "${SECONDS}" -lt "${end}" ]; do
        "$@" > /dev/null 2>&1 && return 0
        sleep 0.5
    done
    return 1
}

# --- 1. Install ---------------------------------------------------------------

export DEBIAN_FRONTEND=noninteractive
apt-get update -q || die "apt-get update"
# qemu-system-x86 provides the unrelated QEMU; jq reads the probe results.
apt-get install -y -q qemu-system-x86 jq sudo util-linux || die "apt-get install"

SETUP_STAGES=users,sudoers,directories,systemd \
    INSTALL_SPINIFEX_TARBALL="${STAGE}/spinifex.tar.gz" \
    INSTALL_SPINIFEX_SKIP_NEWGRP=1 INSTALL_SPINIFEX_SKIP_APT=1 INSTALL_SPINIFEX_SKIP_AWS=1 \
    INSTALL_SPINIFEX_BRIDGE=0 \
    bash "${STAGE}/setup.sh" --firewall=off || die "setup.sh"

expect "sudoers-valid" visudo -c -q
expect "helper-installed-root-0755" test "$(stat -c '%U:%G %a' "${CTL}")" = "root:root 755"
expect "worker-unit-installed" test -f /etc/systemd/system/spinifex-migration-worker@.service
expect "sudoers-has-exactly-one-helper-line" \
    test "$(grep -c 'spx-migration-worker-ctl' /etc/sudoers.d/spinifex-network)" = 1

# The files stage also needs the block storage plugin, so the binaries are
# installed here the way that stage installs spx.
tar -xzf "${STAGE}/spinifex.tar.gz" -C "${STAGE}" ./spx || die "extract spx"
install -m 0755 "${STAGE}/spx" /usr/local/bin/spx
install -d -m 0755 /usr/local/lib/spinifex-probe
install -m 0755 "${STAGE}/probe" "${PROBE_BIN}"
# The probe stands in for OpenTofu at the fixed path the worker runs.
install -m 0755 "${STAGE}/probe" /usr/local/bin/tofu

# The provider mirror, as production would fill it.
MIRROR=/usr/local/share/spinifex/opentofu/providers
install -d -m 0755 "${MIRROR}/registry.opentofu.org/hashicorp/aws/5.0.0/linux_amd64"
install -m 0755 /dev/null "${MIRROR}/registry.opentofu.org/hashicorp/aws/5.0.0/linux_amd64/terraform-provider-aws_v5.0.0"

# Sentinels the worker must not read: the cluster key and config, the
# daemon's data and logs and a host credential file.
for f in spinifex.toml server.pem server.key ca.pem; do
    echo "SENTINEL ${f}" > "/etc/spinifex/${f}"
    chown root:spinifex "/etc/spinifex/${f}"
    chmod 0640 "/etc/spinifex/${f}"
done
install -d -o spinifex-daemon -g spinifex -m 0750 /var/lib/spinifex/spinifex
echo "SENTINEL data" > /var/lib/spinifex/spinifex/sentinel
echo "SENTINEL log" > /var/log/spinifex/sentinel
install -d -m 0700 /root/.aws
printf '[default]\naws_access_key_id = AKIASENTINEL\naws_secret_access_key = sentinel\n' > /root/.aws/credentials

# The host network stage is not installed; keep the daemon from pulling it in.
systemctl mask spinifex-hostnet.service > /dev/null 2>&1 || true

# --- 2. The probe stands in for the daemon; its privileges stay as packaged ---

PROPS=User,Group,SupplementaryGroups,AmbientCapabilities,CapabilityBoundingSet,NoNewPrivileges,ProtectSystem,ReadWritePaths,ReadOnlyPaths,PrivateTmp,ProtectProc,KillMode,TimeoutStopUSec,RestrictAddressFamilies,DeviceAllow,MemoryDenyWriteExecute
systemctl show spinifex-daemon.service -p "${PROPS}" > /root/daemon-props.before
ADDR=$(ip -4 -o addr show scope global | awk '{split($4, a, "/"); print a[1]; exit}')
[ -n "${ADDR}" ] || die "no VM address"
install -d -m 0755 /etc/systemd/system/spinifex-daemon.service.d
cat > /etc/systemd/system/spinifex-daemon.service.d/probe.conf << EOF
[Service]
ExecStartPre=
ExecStart=
ExecStart=${PROBE_BIN} daemon
Environment=PROBE_DIR=${PROBE_DIR}
Environment=PROBE_ADDR=${ADDR}
EOF
systemctl daemon-reload
systemctl show spinifex-daemon.service -p "${PROPS}" > /root/daemon-props.after
expect "daemon-unit-privileges-unchanged" cmp -s /root/daemon-props.before /root/daemon-props.after
expect "daemon-unit-file-is-the-packaged-one" \
    cmp -s /etc/systemd/system/spinifex-daemon.service "${STAGE}/systemd/spinifex-daemon.service"

start_daemon() {
    rm -f "${PROBE_DIR}/ready.json"
    systemctl start spinifex-daemon.service || return 1
    wait_for 60 test -s "${PROBE_DIR}/ready.json"
}
start_daemon || { journalctl -u spinifex-daemon.service --no-pager | tail -50; die "the probe daemon did not start"; }
QEMU_PID=$(jq -r .QemuPID "${PROBE_DIR}/ready.json")
DAEMON_PID=$(jq -r .DaemonPID "${PROBE_DIR}/ready.json")
expect "unrelated-qemu-started" kill -0 "${QEMU_PID}"

# --- 3. Scenarios ---------------------------------------------------------------

# request <name> <json>: ask the probe daemon to run one scenario.
request() {
    local f="${PROBE_DIR}/control/$1.req"
    echo "$2" > "${f}.tmp" && chmod 0644 "${f}.tmp" && mv "${f}.tmp" "${f}"
}
result() { echo "${PROBE_DIR}/results/$1.json"; }
await_result() { wait_for "${2:-120}" test -s "$(result "$1")"; }
await_unit() { wait_for 60 test -s "${PROBE_DIR}/results/$1.unit.json"; }
release() { touch "${PROBE_DIR}/control/$1.release"; }
field() { jq -r "$2" "$(result "$1")"; }
run_id() { jq -r .RunID "${PROBE_DIR}/results/$1.start.json"; }
unit_field() { jq -r "$2" "${PROBE_DIR}/results/$1.unit.json"; }

# check_all <name>: every check the worker and the daemon reported passed.
check_all() {
    local name=$1 n bad
    n=$(field "${name}" '.Checks | length')
    bad=$(field "${name}" '[.Checks[] | select(.OK | not) | .Name + " (" + (.Detail // "") + ")"] | join("; ")')
    if [ "${n}" -gt 0 ] && [ -z "${bad}" ]; then pass "${name}-all-${n}-checks"; else fail "${name}-checks: ${bad:-none reported}"; fi
    field "${name}" '.Checks[] | (if .OK then "  ok   " else "  FAIL " end) + .Name'
}
has_check() { [ "$(field "$1" "[.Checks[] | select(.Name == \"$2\" and .OK)] | length")" -gt 0 ]; }
stopped_within() { awk -v s="$(field "$1" .StopSeconds)" -v b="$2" 'BEGIN { exit !(s <= b) }'; }
unit_gone() { ! systemctl is-active --quiet "spinifex-migration-worker@$1.service"; }
dir_gone() { [ ! -e "${WORKER_ROOT}/$1" ]; }

# 3.1 A second run holds while the main run checks it cannot reach that run.
request other '{"Name":"other","Mode":"hold","Revoke":"ok"}'
await_unit other || die "the held run did not start"
OTHER=$(run_id other)
OTHER_UID=$(unit_field other .UID)
expect "worker-uid-is-dynamic" test "${OTHER_UID}" -ge 61184 -a "${OTHER_UID}" -le 65519
expect "run-dir-mode-0711" test "$(stat -c %a "${WORKER_ROOT}/${OTHER}")" = 711
expect "run-parent-owned-by-daemon-0700" test "$(stat -c '%U %a' "${WORKER_ROOT}")" = "spinifex-daemon 700"
expect "cred-sock-0666" test "$(stat -c %a "${WORKER_ROOT}/${OTHER}/cred.sock")" = 666

# Peer check: root, and the unit's own UID outside its cgroup, are refused.
expect "root-refused-by-both-sockets" "${PROBE_BIN}" connect "${WORKER_ROOT}/${OTHER}" "${ADDR}:9443"
install -d -m 0755 /mnt/mw-other
mount --bind "${WORKER_ROOT}/${OTHER}" /mnt/mw-other
expect "same-uid-outside-cgroup-refused-by-both-sockets" \
    setpriv --reuid="${OTHER_UID}" --regid="${OTHER_UID}" --clear-groups --no-new-privs \
    "${PROBE_BIN}" connect /mnt/mw-other "${ADDR}:9443"
umount /mnt/mw-other

request main "{\"Name\":\"main\",\"Mode\":\"checks\",\"Revoke\":\"ok\",\"OtherRun\":\"${OTHER}\"}"
await_result main || die "the main run did not finish"
check_all main
expect "main-clean-stop" test "$(field main '.Err == "" and .Evicted and (.RevokeFailed | not)')" = true
expect "main-key-from-cred-sock" has_check main f-worker-key-was-issued-by-the-daemon
expect "main-signed-call-through-net-sock" has_check main 7-signed-call-through-the-relay-gateway
expect "main-revoked-keys-fail" has_check main 8-revoked-key-0-fails-a-signed-call
expect "main-unrelated-session-kept" has_check main 8-unrelated-session-still-works
expect "main-unreadable-record-kept" has_check main 8-unreadable-record-untouched
expect "main-unit-gone" unit_gone "$(run_id main)"
expect "main-run-dir-gone" dir_gone "$(run_id main)"

release other
await_result other || die "the held run did not stop"
expect "other-stop-revoked" test "$(field other '.Evicted and (.RevokeFailed | not) and (.WorkersRemain | not)')" = true
expect "other-stop-within-bound" stopped_within other "${STOP_BOUND}"
check_all other

# 3.2 A worker that ignores TERM and leaves a child in its own session.
request resist '{"Name":"resist","Mode":"resist","Revoke":"ok"}'
await_unit resist || die "the resisting run did not start"
RESIST=$(run_id resist)
RESIST_CG="/sys/fs/cgroup$(unit_field resist .ControlGroup)"
wait_for 30 test "$(wc -l < "${RESIST_CG}/cgroup.procs")" -ge 3 || fail "resist-child-started"
release resist
await_result resist 90 || die "the resisting run did not stop"
expect "resist-stop-within-bound" stopped_within resist "${STOP_BOUND}"
expect "resist-cgroup-empty" test "$(field resist '.WorkersRemain | not')" = true
expect "resist-cgroup-gone-or-empty" sh -c "[ ! -e '${RESIST_CG}' ] || grep -qx 'populated 0' '${RESIST_CG}/cgroup.events'"
refuse "resist-no-process-left" pgrep -f "probe resist-child"
expect "resist-unit-gone" unit_gone "${RESIST}"
expect "unrelated-qemu-survives-the-worker-kill" kill -0 "${QEMU_PID}"

# 3.3 A revoke that fails twice and then works still ends clean.
request flaky '{"Name":"flaky","Mode":"checks","Revoke":"flaky"}'
await_result flaky || die "the flaky run did not finish"
expect "flaky-retried-and-revoked" test "$(field flaky '.Evicted and .RevokeCalls >= 3 and (.RevokeFailed | not)')" = true
expect "flaky-revoked-keys-fail" has_check flaky 8-revoked-key-0-fails-a-signed-call

# 3.4 A revoke that never works holds the run: no eviction record.
request down '{"Name":"down","Mode":"checks","Revoke":"down"}'
await_result down || die "the revoke-down run did not finish"
expect "down-reports-revoke-failed" test "$(field down '.RevokeFailed and (.Evicted | not)')" = true
expect "down-no-eviction-record" test ! -e "${PROBE_DIR}/results/down.evicted"

# 3.5 A refused credential request stops the run.
request refuse '{"Name":"refuse","Mode":"checks","Revoke":"ok","Refuse":true}'
await_result refuse || die "the refused run did not finish"
expect "refuse-stops-the-run" test "$(field refuse .CredentialRefused)" = true

# 3.6 The worker's main process dies; the run still stops and cleans up.
request killparent '{"Name":"killparent","Mode":"killparent","Revoke":"ok"}'
await_result killparent 90 || die "the killparent run did not finish"
expect "killparent-reported" test -n "$(field killparent .Err)"
expect "killparent-not-stuck" test "$(field killparent '(.WorkersRemain | not) and (.RevokeFailed | not)')" = true
expect "killparent-unit-gone" unit_gone "$(run_id killparent)"
expect "killparent-run-dir-gone" dir_gone "$(run_id killparent)"

# --- 4. Daemon stop and loss --------------------------------------------------

# 4.1 A daemon stop with a run in flight drains it within the unit's stop timeout.
request restart '{"Name":"restart","Mode":"hold","Revoke":"ok"}'
await_unit restart || die "the restart run did not start"
RESTART=$(run_id restart)
t0=${SECONDS}
systemctl stop spinifex-daemon.service
took=$((SECONDS - t0))
expect "daemon-stop-within-${DAEMON_STOP_LIMIT}s (${took}s)" test "${took}" -lt "${DAEMON_STOP_LIMIT}"
expect "daemon-stop-revoked-the-run" test "$(field restart '.Evicted and (.RevokeFailed | not)')" = true
expect "daemon-stop-worker-gone" unit_gone "${RESTART}"
expect "daemon-stop-run-dir-gone" dir_gone "${RESTART}"
expect "unrelated-qemu-survives-daemon-stop" kill -0 "${QEMU_PID}"
start_daemon || die "the probe daemon did not restart"
DAEMON_PID=$(jq -r .DaemonPID "${PROBE_DIR}/ready.json")
expect "restart-found-no-worker" test "$(jq -r '.CleanupFound | length' "${PROBE_DIR}/ready.json")" = 0

# 4.2 A daemon killed outright: BindsTo stops the worker, and the next
# daemon removes what is left.
request lost '{"Name":"lost","Mode":"hold","Revoke":"ok"}'
await_unit lost || die "the lost run did not start"
LOST=$(run_id lost)
systemctl kill -s SIGKILL --kill-whom=main spinifex-daemon.service
expect "killed-daemon-worker-stops" wait_for 40 unit_gone "${LOST}"
expect "unrelated-qemu-survives-daemon-kill" kill -0 "${QEMU_PID}"
# Restart=on-failure starts the daemon again.
expect "killed-daemon-restarts" wait_for 60 sh -c "test -s '${PROBE_DIR}/ready.json' && [ \"\$(jq -r .DaemonPID '${PROBE_DIR}/ready.json')\" != '${DAEMON_PID}' ]"
expect "killed-daemon-cleanup-ok" test -z "$(jq -r .CleanupErr "${PROBE_DIR}/ready.json")"
expect "killed-daemon-run-dir-removed" wait_for 30 dir_gone "${LOST}"
expect "no-worker-units-left" test -z "$(systemctl list-units --plain --no-legend 'spinifex-migration-worker@*' | grep -v inactive)"

# --- 5. The launch grant ------------------------------------------------------

as_daemon() { setpriv --reuid=spinifex-daemon --regid=spinifex --init-groups -- "$@"; }
for args in "restart 0123456789abcdef" "reload 0123456789abcdef" "start 0123456789ABCDEF" \
    "start 0123456789abcde" "start 0123456789abcdef0" "start ../../../etc/x" \
    "start spinifex-daemon" "stop sshd" "start 0123456789abcdef extra" "start -- 0123456789abcdef" \
    "start" ""; do
    # shellcheck disable=SC2086
    refuse "helper-refuses '${args}'" as_daemon sudo -n "${CTL}" ${args}
done
refuse "no-systemctl-grant" as_daemon sudo -n /usr/bin/systemctl stop ssh.service
refuse "no-env-through-sudo" as_daemon sudo -n SYSTEMD_LOG_LEVEL=debug "${CTL}" stop 0123456789abcdef
expect "helper-stop-of-absent-run-is-harmless" as_daemon sudo -n "${CTL}" stop 0123456789abcdef

# --- 6. Clean up inside the VM --------------------------------------------------

systemctl stop spinifex-daemon.service
kill "${QEMU_PID}" 2> /dev/null || true
summary
[ "${FAIL}" -eq 0 ]
