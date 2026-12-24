#!/bin/sh
# setup_admin_email_test.sh — tests that setup.sh --admin-email checks the
# address, writes SPINIFEX_EMAIL to install.env before the hand-off, keeps the
# other lines of that file, and does not pass the option to the packaged setup.sh.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SETUP="$SCRIPT_DIR/setup.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- setup.sh --admin-email"

mkdir -p "$TMP/extract"
cat > "$TMP/extract/setup.sh" <<'EOF'
echo "PACKAGED args=[$*]"
EOF

# run [main args...] — runs main with the host steps stubbed and install.env
# under TMP, and sets OUT and RC. With PRIVATE=1 the file can be read only
# through $SUDO, as /etc/spinifex (0750) is for a user outside its group.
run() {
    RC=0
    OUT=$(INSTALL_SPINIFEX_LIB_ONLY=1 SPINIFEX_INSTALL_ENV="$TMP/etc/install.env" TMPROOT="$TMP" PRIVATE="${PRIVATE:-0}" bash -c '
        . "$1"; shift
        info() { :; }
        fatal() { echo "FATAL: $*"; exit 1; }
        fakesudo() {
            local rc=0
            [ -f "$SPINIFEX_INSTALL_ENV" ] && chmod 0644 "$SPINIFEX_INSTALL_ENV"
            "$@" || rc=$?
            [ -f "$SPINIFEX_INSTALL_ENV" ] && chmod 0000 "$SPINIFEX_INSTALL_ENV"
            return $rc
        }
        if [ "$PRIVATE" = 1 ]; then
            setup_sudo() { SUDO=fakesudo; }
            chmod 0000 "$SPINIFEX_INSTALL_ENV"
        else
            setup_sudo() { SUDO=""; }
        fi
        resolve_firewall_mode() { :; }
        detect_os() { :; }
        detect_arch() { :; }
        download_spinifex() {
            SPINIFEX_TMPDIR="$TMPROOT/extract"
            TARBALL="$SPINIFEX_TMPDIR/spinifex.tar.gz"
            EXTRACT_DIR="$SPINIFEX_TMPDIR"
        }
        main "$@"
    ' _ "$SETUP" "$@" 2>&1) || RC=$?
    OUT=$(printf '%s\n' "$OUT" | sed '/^$/d')
}

run --channel dev --admin-email ops@example.com
if [ "$OUT" = "PACKAGED args=[--channel dev]" ] && [ "$(cat "$TMP/etc/install.env")" = "SPINIFEX_EMAIL=ops@example.com" ]; then
    pass "the address is written before the hand-off and the option is not passed on"
else
    fail "valid address: rc=$RC out=[$OUT] file=[$(cat "$TMP/etc/install.env" 2>/dev/null)]"
fi

printf 'OTHER=1\nSPINIFEX_EMAIL=old@example.com\n' > "$TMP/etc/install.env"
run --admin-email=new@example.com --firewall off
want=$(printf 'OTHER=1\nSPINIFEX_EMAIL=new@example.com')
if [ "$(cat "$TMP/etc/install.env")" = "$want" ] && [ "$OUT" = "PACKAGED args=[--firewall off]" ]; then
    pass "a second address replaces the first and keeps the other lines"
else
    fail "replace: out=[$OUT] file=[$(cat "$TMP/etc/install.env")]"
fi

if [ "$(id -u)" -ne 0 ]; then
    printf 'OTHER=2\nSPINIFEX_EMAIL=old@example.com\n' > "$TMP/etc/install.env"
    PRIVATE=1 run --admin-email ops@example.com
    chmod 0644 "$TMP/etc/install.env"
    want=$(printf 'OTHER=2\nSPINIFEX_EMAIL=ops@example.com')
    if [ "$(cat "$TMP/etc/install.env")" = "$want" ]; then
        pass "a file only sudo can read keeps its other lines"
    else
        fail "private file: out=[$OUT] file=[$(cat "$TMP/etc/install.env")]"
    fi
fi

rm -f "$TMP/etc/install.env"
mkdir "$TMP/etc/install.env"
run --admin-email ops@example.com
case "$OUT" in
    *"FATAL: cannot read"*) pass "a file that cannot be read stops the replacement" ;;
    *) fail "unreadable file: rc=$RC out=[$OUT]" ;;
esac
rmdir "$TMP/etc/install.env"

for bad in "not-an-email" "a@b" "a b@c.d" ""; do
    run --admin-email "$bad"
    case "$OUT" in
        "FATAL: --admin-email:"*)
            if [ -e "$TMP/etc/install.env" ]; then
                fail "invalid address [$bad] still wrote install.env"
            else
                pass "invalid address [$bad] is refused before anything is written"
            fi
            ;;
        *) fail "invalid address [$bad]: rc=$RC out=[$OUT]" ;;
    esac
done

if [ "$fails" -gt 0 ]; then
    echo "setup_admin_email_test.sh: $fails failure(s)"
    exit 1
fi
echo "setup_admin_email_test.sh: ok"
