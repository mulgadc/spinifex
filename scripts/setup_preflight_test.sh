#!/bin/sh
# setup_preflight_test.sh: main runs the kernel preflight before any package
# install, with modinfo and uname stubbed and install_deps as a sentinel.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SETUP="$SCRIPT_DIR/setup.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- setup.sh kernel preflight"

mkdir -p "$TMP/bin" "$TMP/extract"
# modinfo knows the modules listed in $TMP/modules.
cat > "$TMP/bin/modinfo" <<'EOF'
#!/bin/sh
mod=$(eval echo "\${$#}")
grep -qx "$mod" "$STUBDIR/modules" && { echo "/lib/modules/x/$mod.ko"; exit 0; }
exit 1
EOF
cat > "$TMP/bin/uname" <<'EOF'
#!/bin/sh
cat "$STUBDIR/release"
EOF
chmod +x "$TMP/bin/modinfo" "$TMP/bin/uname"
touch "$TMP/kvm"

# run <modules> <release> <kvm path>: runs main; sets OUT and RC.
run() {
    printf '%s\n' $1 > "$TMP/modules"
    echo "$2" > "$TMP/release"
    RC=0
    OUT=$(STUBDIR="$TMP" PATH="$TMP/bin:$PATH" SPINIFEX_KVM_DEV="$3" INSTALL_SPINIFEX_LIB_ONLY=1 TMPROOT="$TMP" bash -c '
        . "$1"; shift
        info() { :; }
        setup_sudo() { :; }
        resolve_firewall_mode() { :; }
        detect_os() { ID=ubuntu; }
        detect_arch() { :; }
        download_spinifex() { EXTRACT_DIR="$TMPROOT/extract"; }
        handle_upgrade() { :; }
        install_deps() { echo INSTALL_DEPS; exit 0; }
        main "$@"
    ' _ "$SETUP" 2>&1) || RC=$?
    OUT=$(printf '%s\n' "$OUT" | sed '/^$/d')
}

ALL="openvswitch geneve vhost_net tun"

run "$ALL" "6.8.0-generic" "$TMP/kvm"
[ "$RC" = 0 ] && [ "$OUT" = INSTALL_DEPS ] && pass "with every module and /dev/kvm, the install goes on to the deps stage" || fail "all present: rc=$RC [$OUT]"

run "geneve vhost_net tun" "6.8.0-generic" "$TMP/kvm"
case "$OUT" in
    *INSTALL_DEPS*) fail "a missing module still reached the deps stage" ;;
    *"has no: openvswitch"*"linux-modules-extra-6.8.0-generic"*) [ "$RC" != 0 ] && pass "a missing module stops the install before any package, and names the fix" || fail "missing module: rc=0" ;;
    *) fail "missing module: rc=$RC [$OUT]" ;;
esac

run "$ALL" "6.8.0-generic" "$TMP/no-kvm"
case "$OUT" in
    *INSTALL_DEPS*) fail "a missing /dev/kvm still reached the deps stage" ;;
    *"has no: /dev/kvm"*"virtualisation"*) pass "a missing /dev/kvm stops the install, and names the fix" ;;
    *) fail "missing kvm: rc=$RC [$OUT]" ;;
esac

run "tun" "6.8.12-1021-tegra" "$TMP/kvm"
case "$OUT" in
    *INSTALL_DEPS*) fail "an L4T kernel still reached the deps stage" ;;
    *"NVIDIA L4T kernel"*"openvswitch geneve vhost_net"*) pass "an L4T kernel without the modules stops with the Jetson message" ;;
    *) fail "tegra: rc=$RC [$OUT]" ;;
esac

echo "-- setup.sh WAN bridge stage opt-out"
mkdir -p "$TMP/extract/lib"
echo 'wan_bridge_run() { echo WAN_RUN; }' > "$TMP/extract/lib/wan-bridge.sh"
# wan <INSTALL_SPINIFEX_BRIDGE>: runs the real setup_wan_bridge; sets OUT.
wan() {
    OUT=$(INSTALL_SPINIFEX_BRIDGE="$1" INSTALL_SPINIFEX_LIB_ONLY=1 TMPROOT="$TMP" bash -c '
        . "$1"
        stage() { :; }; info() { :; }; warn() { :; }
        SUDO="" EXTRACT_DIR="$TMPROOT/extract" setup_wan_bridge
    ' _ "$SETUP" 2>&1)
}
wan 0
case "$OUT" in *WAN_RUN*) fail "INSTALL_SPINIFEX_BRIDGE=0 still ran the bridge stage" ;; *) pass "INSTALL_SPINIFEX_BRIDGE=0 never runs the bridge helper" ;; esac
if [ ! -f /etc/spinifex/spinifex.toml ]; then
    wan 1
    case "$OUT" in *WAN_RUN*) pass "by default the stage runs the bridge helper" ;; *) fail "default did not run the helper: [$OUT]" ;; esac
fi

if [ "$fails" -gt 0 ]; then
    echo "setup_preflight_test.sh: $fails failure(s)"
    exit 1
fi
echo "setup_preflight_test.sh: ok"
