#!/bin/sh
# setup_optional_modules_test.sh: install_kernel_modules loads and lists an
# optional module only when the kernel has it, and never fails without it.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SETUP="$SCRIPT_DIR/setup.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- setup.sh optional kernel modules"

mkdir -p "$TMP/sbin"
# modinfo knows the modules listed in $TMP/modules.
cat > "$TMP/sbin/modinfo" <<'EOF'
#!/bin/sh
mod=$(eval echo "\${$#}")
grep -qx "$mod" "$STUBDIR/modules" && { echo "/lib/modules/x/$mod.ko"; exit 0; }
exit 1
EOF
# fakesudo writes the tee target under $STUBDIR and records modprobe calls.
cat > "$TMP/fakesudo" <<'EOF'
#!/bin/sh
case "$1" in
    tee) cat > "$STUBDIR/conf" ;;
    modprobe) echo "$2" >> "$STUBDIR/loaded"; grep -qx "$2" "$STUBDIR/modules" ;;
    *) : ;;
esac
EOF
chmod +x "$TMP/sbin/modinfo" "$TMP/fakesudo"

# run <modules> [iso]: runs install_kernel_modules; sets OUT and RC.
run() {
    # shellcheck disable=SC2086  # a whitespace-separated module list
    printf '%s\n' $1 > "$TMP/modules"
    rm -f "$TMP/conf" "$TMP/loaded"
    RC=0
    OUT=$(STUBDIR="$TMP" SPINIFEX_SBIN_PATH="$TMP/sbin" ISO_BUILD="${2:-0}" INSTALL_SPINIFEX_LIB_ONLY=1 bash -c '
        . "$1"
        SUDO="$STUBDIR/fakesudo"
        stage() { :; }
        info() { :; }
        is_gb10_host() { return 1; }
        install_kernel_modules
    ' _ "$SETUP" 2>&1) || RC=$?
}

CORE="openvswitch geneve vhost_net tun"

run "$CORE vrf"
if [ "$RC" = 0 ] && grep -qx vrf "$TMP/conf" && grep -qx vrf "$TMP/loaded"; then pass "vrf present: listed and loaded"; else fail "vrf present: rc=$RC out=$OUT"; fi

run "$CORE"
if [ "$RC" = 0 ]; then pass "vrf missing: install goes on"; else fail "vrf missing: rc=$RC out=$OUT"; fi
if ! grep -qx vrf "$TMP/conf" && ! grep -qx vrf "$TMP/loaded" 2>/dev/null; then pass "vrf missing: not listed, not loaded"; else fail "vrf missing: conf=$(cat "$TMP/conf")"; fi
case "$OUT" in
    *"no vrf module"*) pass "vrf missing: warns" ;;
    *) fail "vrf missing: no warning in $OUT" ;;
esac
for mod in $CORE; do
    grep -qx "$mod" "$TMP/conf" || fail "vrf missing: $mod not listed"
done

run "$CORE" 1
if [ "$RC" = 0 ] && grep -qx vrf "$TMP/conf" && [ ! -e "$TMP/loaded" ]; then pass "ISO build: vrf listed, nothing loaded"; else fail "ISO build: rc=$RC out=$OUT"; fi

[ "$fails" = 0 ] || exit 1
