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
ID=0123456789abcdef
awk '/tee "\$\{MIGRATION_WORKER_CTL_HELPER\}"/ { on = 1; next } on && /^HELPER$/ { exit } on { print }' "$SETUP" |
    sed -e "s#/usr/bin/systemctl#$TMP/systemctl#g" -e "s#\"/var/lib/#\"$TMP/var/lib/#g" > "$HELPER"
chmod +x "$HELPER"
grep -q '^unit="spinifex-migration-worker@' "$HELPER" || { echo "could not extract the helper from setup.sh" >&2; exit 1; }

# The stub answers show with the state in $TMP/active, and clean removes the
# state directories unless $TMP/clean-keeps exists. Like systemd, clean refuses
# a failed unit, and reset-failed makes a failed unit inactive.
cat > "$TMP/systemctl" <<EOF
#!/bin/sh
echo "\$*" >> "$TMP/calls"
case "\$*" in
    *" stop "*) [ -e "$TMP/stop-fails" ] && exit 5 ;;
    "show "*) cat "$TMP/active" ;;
    *" reset-failed "*)
        [ -e "$TMP/reset-fails" ] && exit 7
        [ "\$(cat "$TMP/active")" = failed ] && echo inactive > "$TMP/active"
        ;;
    *" clean "*)
        [ "\$(cat "$TMP/active")" = failed ] && exit 1
        [ -e "$TMP/clean-fails" ] && exit 6
        [ -e "$TMP/clean-keeps" ] || rm -rf "$TMP/var/lib/private/spinifex-migration-worker/$ID" "$TMP/var/lib/spinifex-migration-worker/$ID"
        ;;
esac
exit 0
EOF
chmod +x "$TMP/systemctl"

UNIT="spinifex-migration-worker@$ID.service"

reset() {
    rm -f "$TMP/calls" "$TMP/stop-fails" "$TMP/clean-fails" "$TMP/clean-keeps" "$TMP/reset-fails"
    touch "$TMP/calls"
    echo inactive > "$TMP/active"
    mkdir -p "$TMP/var/lib/private/spinifex-migration-worker/$ID/project"
    rm -rf "$TMP/var/lib/spinifex-migration-worker"
    mkdir -p "$TMP/var/lib"
    ln -s private/spinifex-migration-worker "$TMP/var/lib/spinifex-migration-worker"
}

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

show="-p ActiveState --value -- $UNIT"
clean="--no-ask-password clean --what=state -- $UNIT"
for active in inactive failed; do
    reset
    echo "$active" > "$TMP/active"
    want="show $show"
    [ "$active" = failed ] && want="$want
--no-ask-password reset-failed -- $UNIT"
    "$HELPER" clean "$ID" && rc=0 || rc=$?
    if [ "$rc" = 0 ] && [ "$(cat "$TMP/calls")" = "$want
$clean" ] && [ ! -e "$TMP/var/lib/private/spinifex-migration-worker/$ID" ]; then
        pass "clean of a unit that is $active removes its state directory and exits 0"
    else
        fail "clean of a unit that is $active (exit $rc, calls: $(cat "$TMP/calls"))"
    fi
done

reset
echo failed > "$TMP/active"
touch "$TMP/reset-fails"
"$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
if [ "$rc" != 0 ] && ! grep -q " clean " "$TMP/calls" && [ -d "$TMP/var/lib/private/spinifex-migration-worker/$ID" ]; then
    pass "a failed reset-failed fails the clean and keeps the state"
else
    fail "failed reset-failed (exit $rc, calls: $(cat "$TMP/calls"))"
fi

for active in active activating deactivating reloading ""; do
    reset
    echo "$active" > "$TMP/active"
    "$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
    if [ "$rc" = 3 ] && [ "$(cat "$TMP/calls")" = "show $show" ] && [ -d "$TMP/var/lib/private/spinifex-migration-worker/$ID" ]; then
        pass "clean refuses a unit that is '$active'"
    else
        fail "clean of a unit that is '$active' (exit $rc, calls: $(cat "$TMP/calls"))"
    fi
done

reset
touch "$TMP/clean-keeps"
"$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
if [ "$rc" = 4 ]; then
    pass "clean exits 4 when the state directory is still present"
else
    fail "clean with the directory left (exit $rc)"
fi

reset
touch "$TMP/clean-keeps"
rm -rf "$TMP/var/lib/private/spinifex-migration-worker/$ID"
"$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
if [ "$rc" = 0 ]; then
    pass "clean exits 0 when only the parent link of the state directories stays"
else
    fail "clean with only the parent link left (exit $rc)"
fi

reset
touch "$TMP/clean-keeps"
rm -rf "$TMP/var/lib/private/spinifex-migration-worker/$ID" "$TMP/var/lib/spinifex-migration-worker"
mkdir -p "$TMP/var/lib/spinifex-migration-worker/$ID"
"$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
if [ "$rc" = 4 ]; then
    pass "clean exits 4 when the public state directory is still present"
else
    fail "clean with the public directory left (exit $rc)"
fi

reset
touch "$TMP/clean-keeps"
rm -rf "$TMP/var/lib/private/spinifex-migration-worker/$ID" "$TMP/var/lib/spinifex-migration-worker"
ln -s "$TMP/gone" "$TMP/var/lib/private/spinifex-migration-worker/$ID"
"$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
rm -f "$TMP/var/lib/private/spinifex-migration-worker/$ID"
if [ "$rc" = 4 ]; then
    pass "clean exits 4 when a dangling link stays in place of the state directory"
else
    fail "clean with a dangling link left (exit $rc)"
fi

reset
touch "$TMP/clean-fails"
"$HELPER" clean "$ID" > /dev/null 2>&1 && rc=0 || rc=$?
if [ "$rc" != 0 ] && [ -d "$TMP/var/lib/private/spinifex-migration-worker/$ID" ]; then
    pass "a failed systemctl clean fails the helper"
else
    fail "failed systemctl clean (exit $rc)"
fi

refuses "no arguments"
refuses "one argument" start
refuses "a third argument" start "$ID" extra
for verb in restart kill edit set-property show reset-failed enable mask Start Clean ""; do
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
refuses "a path as the clean ID" clean ../x
refuses "a 15-character clean ID" clean 0123456789abcde
refuses "an option as the clean ID" clean --what=all
refuses "a clean with a third argument" clean "$ID" --what=all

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
