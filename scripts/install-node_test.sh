#!/usr/bin/env bash
# Tests remote_join_cmd and init_env from install-node.sh: the join token reaches spx only on
# stdin, so sudo's log never holds it; other values arrive as plain arguments even when they
# hold shell syntax; a SPINIFEX_EBS_PROVIDER that is not a provider name is refused; and the
# OVN Northbound member check polls until 3 servers are listed.
# preflight runs this with sh
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
cd "$work"

cat > "$work/bin/sudo" <<'SH'
#!/bin/sh
echo "$*" >> "$FAKE_SUDO_LOG"
exec "$@"
SH
cat > "$work/bin/spx" <<'SH'
#!/bin/sh
for a in "$@"; do printf '<%s>' "$a"; done > "$FAKE_SPX_ARGV"
SH
chmod +x "$work/bin/sudo" "$work/bin/spx"
export FAKE_SUDO_LOG="$work/sudo.log" FAKE_SPX_ARGV="$work/spx.argv" PATH="$work/bin:$PATH"

eval "$(sed -n '/^remote_join_cmd()/,/^}/p' "$here/install-node.sh")"

fails=0
check() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: want '$3' got '$2'"; fails=$((fails + 1)); fi; }

TOKEN=spx_join_FAKETOKEN-abc_1
cmd="$(remote_join_cmd node2 10.0.0.2 203.0.113.2 '10.0.0.1:4432;touch PWNED' us-east-1 'az $(touch PWNED2)')"
bash -c "$cmd" <<<"$TOKEN"

check "the token is not in the command" "$(printf '%s' "$cmd" | grep -c FAKETOKEN || true)" 0
check "the token is not in sudo's log" "$(grep -c FAKETOKEN "$FAKE_SUDO_LOG" || true)" 0
check "spx got the token" "$(grep -o '<--token><[^>]*>' "$FAKE_SPX_ARGV")" "<--token><$TOKEN>"
check "spx got the other values as given" "$(cat "$FAKE_SPX_ARGV")" "<admin><join><--force><--node><node2><--bind><10.0.0.2><--cluster-bind><10.0.0.2><--advertise><203.0.113.2><--host><10.0.0.1:4432;touch PWNED><--token><$TOKEN><--region><us-east-1><--az><az \$(touch PWNED2)>"
check "no value was run as a command" "$(find "$work" -maxdepth 1 -name 'PWNED*' | wc -l | tr -d ' ')" 0

# init_env: its value is joined into a remote sh -c unquoted, so anything beyond
# a provider name's characters is refused, not passed on.
eval "$(sed -n '/^init_env()/,/^}/p' "$here/install-node.sh")"
check "no provider sets nothing" "$(init_env "")" ""
check "a provider is carried to init" "$(init_env viperblockd)" "env SPINIFEX_EBS_PROVIDER=viperblockd "
check "a provider with shell syntax is refused" \
    "$(init_env 'ocibsd;touch PWNED3' >/dev/null 2>&1 && echo accepted || echo refused)" refused
check "a provider with a space is refused" \
    "$(init_env 'ocibsd $(touch PWNED4)' >/dev/null 2>&1 && echo accepted || echo refused)" refused
check "no refused value was run as a command" "$(find "$work" -maxdepth 1 -name 'PWNED*' | wc -l | tr -d ' ')" 0

# wait_nb_members: the last Northbound server can be missing for a moment, so
# the check polls until 3 are listed. The clock is a file that sleep and stalled
# reads move forward, and each read records the ovn-appctl timeout it was given.
eval "$(sed -n '/^fail()/p; /^wait_nb_members()/,/^}/p' "$here/install-node.sh")"
HOSTS=(host1)
NB_POLL_SLEEP=5 NB_MEMBERS_TIMEOUT=60
nb_two=$'Role: leader\nServers:\n    a1 (a1 at tcp:10.0.0.1:6643) (self)\n    b2 (b2 at tcp:10.0.0.2:6643)'
nb_three="$nb_two"$'\n    c3 (c3 at tcp:10.0.0.3:6643)'
nb_now() { cat "$work/nb.clock"; }
sleep() { echo $(($(nb_now) + $1)) > "$work/nb.clock"; }
out() {
    local t reads
    t=$(grep -o -- '--timeout=[0-9]*' <<<"$2" | cut -d= -f2)
    echo "$t" >> "$work/nb.timeouts"
    echo $(($(nb_now) + (NB_STALL < t ? NB_STALL : t))) > "$work/nb.clock"
    reads=$(wc -l < "$work/nb.timeouts")
    if [ "$reads" -ge "$NB_FULL_AT" ]; then echo "$nb_three"; else echo "$nb_two"; fi
}
nb_run() {
    echo 0 > "$work/nb.clock"; : > "$work/nb.timeouts"
    NB_FULL_AT=$1 NB_STALL=$2
    rc=0; ( wait_nb_members ) >/dev/null 2>"$work/nb.err" || rc=$?
}

nb_run 3 0
check "a late third server passes" "$rc" 0
check "the status is read until 3 servers are listed" "$(wc -l < "$work/nb.timeouts")" 3

nb_run 999 0
check "a missing third server fails" "$rc" 1
check "the wait ends at the deadline" "$(nb_now)" 60
check "the failure prints the last status" "$(grep -c 'b2 at tcp' "$work/nb.err")" 1
check "the failure names the member count" "$(grep -c 'reports 2 cluster members' "$work/nb.err")" 1

nb_run 999 50
check "a stalled read fails" "$rc" 1
check "each read is capped at the time left" "$(tr '\n' ' ' < "$work/nb.timeouts")" "60 5 "
check "stalled reads do not pass the deadline" "$(nb_now)" 60

[ "$fails" -eq 0 ]
