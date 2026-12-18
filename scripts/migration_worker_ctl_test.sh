#!/bin/sh
# migration_worker_ctl_test.sh — tests for the argument checks of the
# migration worker helper that setup.sh installs.
#
# The helper is cut out of setup.sh's heredoc and run against a stub
# systemctl that records each call, so nothing here touches systemd.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SETUP="$SCRIPT_DIR/setup.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- migration worker helper: argument checks"

HELPER="$TMP/helper"
awk '/tee "\$\{MIGRATION_WORKER_CTL_HELPER\}"/ { on = 1; next } on && /^HELPER$/ { exit } on { print }' "$SETUP" |
    sed "s#/usr/bin/systemctl#$TMP/systemctl#g" > "$HELPER"
chmod +x "$HELPER"
grep -q '^unit="spinifex-migration-worker@' "$HELPER" || { echo "could not extract the helper from setup.sh" >&2; exit 1; }

cat > "$TMP/systemctl" <<EOF
#!/bin/sh
echo "\$*" >> "$TMP/calls"
case "\$*" in *" stop "*) [ -e "$TMP/stop-fails" ] && exit 5 ;; esac
exit 0
EOF
chmod +x "$TMP/systemctl"

ID=0123456789abcdef
UNIT="spinifex-migration-worker@$ID.service"

reset() { rm -f "$TMP/calls" "$TMP/stop-fails"; touch "$TMP/calls"; }

# refuses <description> <args...> — exit 2 and no systemctl call at all.
refuses() {
    desc=$1
    shift
    reset
    rc=0
    "$HELPER" "$@" > /dev/null 2>&1 || rc=$?
    if [ "$rc" = 2 ] && [ ! -s "$TMP/calls" ]; then
        pass "refuses $desc"
    else
        fail "refuses $desc (exit $rc, calls: $(cat "$TMP/calls"))"
    fi
}

reset
"$HELPER" start "$ID" && rc=0 || rc=$?
if [ "$rc" = 0 ] && [ "$(cat "$TMP/calls")" = "--no-ask-password start -- $UNIT" ]; then
    pass "start runs systemctl start on the one instance"
else
    fail "start (exit $rc, calls: $(cat "$TMP/calls"))"
fi

reset
"$HELPER" stop "$ID" && rc=0 || rc=$?
want="--no-ask-password stop -- $UNIT
--no-ask-password reset-failed -- $UNIT"
if [ "$rc" = 0 ] && [ "$(cat "$TMP/calls")" = "$want" ]; then
    pass "stop runs systemctl stop, then reset-failed on the same instance"
else
    fail "stop (exit $rc, calls: $(cat "$TMP/calls"))"
fi

reset
touch "$TMP/stop-fails"
"$HELPER" stop "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
if [ "$rc" = 5 ] && grep -q "reset-failed -- $UNIT" "$TMP/calls"; then
    pass "a failed stop keeps its exit status and still clears the failed state"
else
    fail "failed stop (exit $rc, calls: $(cat "$TMP/calls"))"
fi

refuses "no arguments"
refuses "one argument" start
refuses "a third argument" start "$ID" extra
for verb in restart kill edit set-property show reset-failed enable mask Start ""; do
    refuses "the verb '$verb'" "$verb" "$ID"
done
refuses "a path in the ID" start ../x
refuses "a unit name as the ID" start "$UNIT"
refuses "a 15-character ID" start 0123456789abcde
refuses "a 17-character ID" start 0123456789abcdef0
refuses "an upper-case ID" start 0123456789ABCDEF
refuses "a glob in the ID" start '0123456789abcde*'
refuses "a space in the ID" start '0123456789 abcde'
refuses "an empty ID" start ""
refuses "an option as the ID" start --no-block

line='spinifex-daemon ALL=(root) NOPASSWD: ${MIGRATION_WORKER_CTL_HELPER}'
if grep -qxF "$line" "$SETUP" &&
    grep -qx 'MIGRATION_WORKER_CTL_HELPER="/usr/local/lib/spinifex/spx-migration-worker-ctl"' "$SETUP"; then
    pass "sudoers grants the daemon the helper by its fixed path"
else
    fail "sudoers line for the helper is missing or changed"
fi
if grep -n 'NOPASSWD:.*systemctl' "$SETUP" > /dev/null; then
    fail "setup.sh grants systemctl itself"
else
    pass "setup.sh grants no systemctl rule"
fi

if [ "$fails" -ne 0 ]; then
    echo "$fails failure(s)"
    exit 1
fi
echo "  all passed"
