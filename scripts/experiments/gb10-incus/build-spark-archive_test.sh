#!/bin/bash
# build-spark-archive_test.sh — EXPERIMENT tests for build-spark-archive.sh.
#
# Always: the helper's refusals, against FIXTURE git repos and FIXTURE files
# made under a temp dir. With SPARK_ARCHIVE=<tarball> and SPARK_SPX_REV=<full
# spinifex revision>: the real archive's ELF checks and file set, and an
# install of it by setup.sh's own download_spinifex and install_files into a
# FIXTURE root, with stub sudo and nbdkit. Nothing is written outside the temp dir.
set -uo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
HELPER="$SCRIPT_DIR/build-spark-archive.sh"
SETUP=$(cd "$SCRIPT_DIR/../../" && pwd)/setup.sh
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() {
    echo "  FAIL - $1"
    fails=$((fails + 1))
}

# refuses <desc> <expected message part> <command...> — the command must exit
# non-zero and say why.
refuses() {
    local desc=$1 want=$2 out rc=0
    shift 2
    out=$("$@" 2>&1) || rc=$?
    if [ "$rc" = 0 ]; then
        fail "$desc: accepted"
    elif [[ "$out" != *"$want"* ]]; then
        fail "$desc: refused without '$want': $out"
    else
        pass "$desc"
    fi
}

lib() { SPARK_ARCHIVE_LIB_ONLY=1 bash -c '. "$1"; shift; "$@"' _ "$HELPER" "$@"; }

# FIXTURE: a git repo with one commit, and the same repo with a stray file.
fixture_repo() {
    git init -q "$1"
    git -C "$1" -c user.name=fixture -c user.email=fixture@invalid commit -q --allow-empty -m fixture
}

echo "-- build-spark-archive.sh refusals (fixtures)"
refuses "no arguments" "usage:" bash "$HELPER"
refuses "missing viperblock checkout" "does not exist" bash "$HELPER" "$TMP/no-such-viperblock" "$TMP/out-a"
mkdir "$TMP/out-exists"
refuses "existing output path" "exists; give a new output path" bash "$HELPER" "$TMP" "$TMP/out-exists"

fixture_repo "$TMP/fixture-viperblock"
refuses "viperblock not at the pin" "not the pinned 6ac0cd50f30eb2a6052bdad859920a65981e8bd3" \
    lib require_viperblock_pin "$TMP/fixture-viperblock"
refuses "viperblock path not a git checkout" "not a git checkout" lib require_viperblock_pin "$TMP/out-exists"
if lib require_clean "$TMP/fixture-viperblock" > /dev/null 2>&1; then pass "clean tree accepted"; else fail "clean tree refused"; fi
echo stray > "$TMP/fixture-viperblock/stray.go"
refuses "untracked file in tree" "uncommitted or untracked" lib require_clean "$TMP/fixture-viperblock"

refuses "missing ELF" "missing or empty" lib verify_elf "$TMP/no-such-file" deadbeef
echo "FIXTURE not an ELF" > "$TMP/fixture-text"
refuses "non-ELF file" "not a 64-bit ELF" lib verify_elf "$TMP/fixture-text" deadbeef
host_go=$(go env GOROOT)/bin/go
refuses "host $(uname -m) Go binary" "not an AArch64 ELF" lib verify_elf "$host_go" deadbeef

if [ -n "${SPARK_ARCHIVE:-}" ]; then
    echo "-- archive $SPARK_ARCHIVE"
    : "${SPARK_SPX_REV:?SPARK_SPX_REV must name the spinifex revision of the archive}"
    x="$TMP/extract"
    mkdir "$x"
    tar -xzf "$SPARK_ARCHIVE" -C "$x"

    if lib verify_elf "$x/spx" "$SPARK_SPX_REV" > /dev/null 2>&1; then pass "spx is linux/arm64 AArch64 at $SPARK_SPX_REV"; else fail "spx: $(lib verify_elf "$x/spx" "$SPARK_SPX_REV" 2>&1)"; fi
    if lib verify_elf "$x/nbdkit-viperblock-plugin.so" 6ac0cd50f30eb2a6052bdad859920a65981e8bd3 > /dev/null 2>&1; then
        pass "plugin is linux/arm64 AArch64 at the viperblock pin"
    else
        fail "plugin: $(lib verify_elf "$x/nbdkit-viperblock-plugin.so" 6ac0cd50f30eb2a6052bdad859920a65981e8bd3 2>&1)"
    fi
    refuses "spx at another revision" "not built from revision" lib verify_elf "$x/spx" 0000000000000000000000000000000000000000
    if readelf -h "$x/nbdkit-viperblock-plugin.so" | grep -Eq 'Type:[[:space:]]+DYN'; then
        pass "plugin is a shared object"
    else
        fail "plugin is not a shared object"
    fi

    # The top-level file set of build/Dockerfile.distro's export stage.
    want="lib logrotate-spinifex nbdkit-viperblock-plugin.so node-reset.sh ocibsd scripts setup-ovn.sh setup.sh smoke-test.sh spx systemd udev uninstall-spx.sh install-node.sh"
    got=$(cd "$x" && find . -mindepth 1 -maxdepth 1 -printf '%f\n' | sort | tr '\n' ' ')
    want=$(tr ' ' '\n' <<< "$want" | sort | tr '\n' ' ')
    if [ "$got" = "$want" ]; then
        pass "top-level file set matches Dockerfile.distro"
    else
        fail "file set: got '$got', want '$want'"
    fi

    echo "-- setup.sh installs the archive into a FIXTURE root"
    root="$TMP/fixture-root"
    mkdir -p "$root/usr/local/bin" "$root/usr/bin" "$TMP/bin"
    cat > "$TMP/bin/reroot" << EOF
#!/bin/bash
args=()
for a in "\$@"; do
    case "\$a" in /usr/* | /etc/* | /var/*) args+=("$root\$a") ;; *) args+=("\$a") ;; esac
done
exec "\${args[@]}"
EOF
    printf '#!/bin/sh\necho PATH=/usr/local/bin:/usr/bin\n' > "$TMP/bin/sudo"
    printf '#!/bin/sh\necho plugindir=/usr/lib/aarch64-linux-gnu/nbdkit/plugins\n' > "$TMP/bin/nbdkit"
    chmod +x "$TMP/bin/reroot" "$TMP/bin/sudo" "$TMP/bin/nbdkit"
    rc=0
    out=$(PATH="$TMP/bin:$PATH" INSTALL_SPINIFEX_LIB_ONLY=1 INSTALL_SPINIFEX_TARBALL="$SPARK_ARCHIVE" \
        SPINIFEX_MICROVM_DIR="$root/usr/share/spinifex/microvm" \
        bash -c '. "$1"; SUDO="$2"; download_spinifex && install_files; rc=$?; rm -rf "$SPINIFEX_TMPDIR"; exit $rc' \
        _ "$SETUP" "$TMP/bin/reroot" 2>&1) || rc=$?
    if [ "$rc" = 0 ]; then pass "download_spinifex and install_files succeed"; else fail "setup.sh install: $out"; fi
    for pair in "spx:usr/local/bin/spx" \
        "nbdkit-viperblock-plugin.so:usr/lib/aarch64-linux-gnu/nbdkit/plugins/nbdkit-viperblock-plugin.so" \
        "setup-ovn.sh:usr/local/share/spinifex/setup-ovn.sh" "lib/distro.sh:usr/local/share/spinifex/lib/distro.sh" \
        "setup.sh:usr/local/share/spinifex/setup.sh" "install-node.sh:usr/local/share/spinifex/install-node.sh" \
        "smoke-test.sh:usr/local/share/spinifex/smoke-test.sh" "node-reset.sh:usr/local/share/spinifex/node-reset.sh" \
        "uninstall-spx.sh:usr/local/share/spinifex/uninstall-spx.sh"; do
        src=${pair%%:*}
        dst=${pair#*:}
        if cmp -s "$x/$src" "$root/$dst"; then pass "setup.sh installed $src at /$dst"; else fail "$src not installed at /$dst"; fi
    done
fi

echo
if [ "$fails" -gt 0 ]; then
    echo "$fails test(s) failed"
    exit 1
fi
echo "all tests passed"
