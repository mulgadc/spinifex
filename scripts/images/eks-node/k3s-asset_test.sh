#!/bin/sh
# k3s-asset_test.sh — setup.sh picks the k3s binary and the checksum line of the
# guest architecture. The selection block runs with uname replaced, and the
# checksum parse runs against the line layout of the k3s release files.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SETUP="${SETUP:-${SCRIPT_DIR}/setup.sh}"
WORK=$(mktemp -d)
trap 'rm -rf "${WORK}"' EXIT

fails=0
fail() { echo "FAIL: $1" >&2; fails=$((fails + 1)); }

mkdir -p "${WORK}/bin"
cat > "${WORK}/bin/uname" <<'EOF2'
#!/bin/sh
echo "${FAKE_ARCH}"
EOF2
chmod +x "${WORK}/bin/uname"

awk '/^case "\$\(uname -m\)" in/{f=1} f{print} /^esac/{f=0}' "${SETUP}" > "${WORK}/select.sh"
sed -n "s/^K3S_SHA256=\$(awk \(.*\) \/tmp\/k3s-checksums.txt)$/awk \1 \"\$1\"/p" "${SETUP}" > "${WORK}/parse.sh"
[ -s "${WORK}/select.sh" ] || fail "no architecture case block in setup.sh"
[ -s "${WORK}/parse.sh" ] || fail "no checksum parse line in setup.sh"

cat > "${WORK}/sums.txt" <<'EOF2'
1111111111111111111111111111111111111111111111111111111111111111  k3s
2222222222222222222222222222222222222222222222222222222222222222  k3s-airgap-images-arm64.tar
3333333333333333333333333333333333333333333333333333333333333333  k3s-arm64
EOF2

{ cat "${WORK}/select.sh"; echo 'echo "${K3S_CHECKSUMS} ${K3S_ASSET}"'; cat "${WORK}/parse.sh"; } > "${WORK}/run.sh"

check() {
    arch=$1 want_sums=$2 want_asset=$3 want_sha=$4
    out=$(FAKE_ARCH="${arch}" PATH="${WORK}/bin:${PATH}" sh -eu "${WORK}/run.sh" "${WORK}/sums.txt") ||
        { fail "${arch}: selection failed"; return; }
    [ "${out}" = "${want_sums} ${want_asset}
${want_sha}" ] || fail "${arch}: got '${out}'"
}

check x86_64 sha256sum-amd64.txt k3s 1111111111111111111111111111111111111111111111111111111111111111
check aarch64 sha256sum-arm64.txt k3s-arm64 3333333333333333333333333333333333333333333333333333333333333333

if FAKE_ARCH=riscv64 PATH="${WORK}/bin:${PATH}" sh -eu "${WORK}/select.sh" >/dev/null 2>&1; then
    fail "riscv64: an unknown architecture did not stop the build"
fi

if [ "${fails}" -ne 0 ]; then
    exit 1
fi
echo "PASS: k3s-asset_test.sh"
