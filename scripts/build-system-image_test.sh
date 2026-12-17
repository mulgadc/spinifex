#!/bin/sh
# build-system-image_test.sh — the system image build follows the host
# architecture: the Alpine source image, the resize, the boot mode and the
# --arch of the import and of the printed import command; a manifest that does
# not list the host architecture stops before any work. The publish script
# names its object after the host architecture.
#
# The scripts run in a fixture repo with every libguestfs, qemu, download and
# spx tool replaced by a stub that logs its arguments. The KVM check reads
# $FAKE_KVM, so both resize paths run the same way on every host.
set -eu

SCRIPTS_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }
has() { grep -qF -- "$2" "$1" && pass "$3" || { fail "$3"; cat "$1"; }; }
lacks() { if grep -qF -- "$2" "$1"; then fail "$3"; cat "$1"; else pass "$3"; fi; }

echo "-- build-system-image.sh / publish-system-image.sh"

REPO="$TMP/repo"
mkdir -p "$REPO/scripts" "$TMP/bin"
cp "$SCRIPTS_DIR/build-system-image.sh" "$SCRIPTS_DIR/publish-system-image.sh" "$REPO/scripts/"
sed -i 's|\[\[ -w /dev/kvm \]\]|[[ -w "$FAKE_KVM" ]]|' "$REPO/scripts/build-system-image.sh"
grep -qF '[[ -w "$FAKE_KVM" ]]' "$REPO/scripts/build-system-image.sh" ||
    { echo "FAIL - build-system-image.sh has no [[ -w /dev/kvm ]] check to replace"; exit 1; }
KVM="$TMP/kvm" NOKVM="$TMP/no-kvm"
: > "$KVM"

# Stubs. uname reports FAKE_ARCH; the others log to CALLS and make any output
# file the real tool would.
cat > "$TMP/bin/uname" <<'EOF'
#!/bin/sh
echo "$FAKE_ARCH"
EOF
cat > "$TMP/bin/curl" <<'EOF'
#!/bin/sh
echo "curl $*" >> "$CALLS"
while [ $# -gt 0 ]; do [ "$1" = "-o" ] && : > "$2"; shift; done
EOF
cat > "$TMP/bin/qemu-img" <<'EOF'
#!/bin/sh
echo "qemu-img $*" >> "$CALLS"
# convert: the output is the last argument; create -f <fmt> <file> <size>.
case "$1" in
    convert) for last; do :; done; : > "$last" ;;
    create) : > "$4" ;;
esac
EOF
cat > "$TMP/bin/virt-resize" <<'EOF'
#!/bin/sh
echo "virt-resize $*" >> "$CALLS"
for last; do :; done
echo resized > "$last"
EOF
# inspect-os names partition 3 only after virt-resize, which can renumber them.
cat > "$TMP/bin/guestfish" <<'EOF'
#!/bin/sh
echo "guestfish $*" >> "$CALLS"
case "$*" in *inspect-os*) grep -qs resized "$3" && echo /dev/sda3 ;; esac
EOF
for tool in virt-customize virt-sparsify spx aws sha256sum; do
    printf '#!/bin/sh\necho "%s $*" >> "$CALLS"\n' "$tool" > "$TMP/bin/$tool"
done
chmod +x "$TMP/bin/"*

# A manifest with no binaries, packages or setup script, so only the steps
# under test run. $1 is the ARCHES line ("" leaves it out).
write_manifest() {
    {
        echo 'IMAGE_NAME="rds-test"'
        echo 'DISTRO="alpine"'
        echo 'ALPINE_VERSION="3.24.1"'
        echo 'IMAGE_SIZE="2G"'
        echo 'AMI_NAME="spinifex-rds-test"'
        echo 'SYSTEM_TAG="spinifex:managed-by=rds engine=postgres"'
        if [ -n "$1" ]; then echo "ARCHES=\"$1\""; fi
    } > "$REPO/manifest.conf"
}

# run <arch> <out> [flags...] runs the build in a fresh build dir, with KVM
# unless FAKE_KVM is set.
run() {
    arch=$1 out=$2
    shift 2
    rm -rf "$TMP/build"
    mkdir -p "$TMP/build"
    : > "$TMP/calls"
    set +e
    FAKE_KVM=${FAKE_KVM:-$KVM} FAKE_ARCH=$arch CALLS="$TMP/calls" SYSTEM_IMAGE_BUILD_DIR="$TMP/build" PATH="$TMP/bin:$PATH" \
        bash "$REPO/scripts/build-system-image.sh" "$REPO/manifest.conf" --no-cache "$@" > "$out" 2>&1
    rc=$?
    set -e
    cat "$TMP/calls" >> "$out"
    return $rc
}

write_manifest "x86_64 aarch64"

run aarch64 "$TMP/arm" --import || { fail "aarch64 build exits 0"; cat "$TMP/arm"; }
has "$TMP/arm" "generic_alpine-3.24.1-aarch64-uefi-cloudinit-r0.qcow2" "aarch64: downloads the aarch64 UEFI image"
has "$TMP/arm" "virt-resize --expand /dev/sda2" "aarch64: grows root partition 2 of the GPT image"
lacks "$TMP/arm" "guestfish" "aarch64: no whole-disk resize2fs"
has "$TMP/arm" "spx admin images import --file $TMP/build/rds-test-image-build/rds-test-alpine.raw --distro alpine --version 3.24.1 --arch arm64 --boot-mode uefi" "aarch64: imports as arm64 uefi"

FAKE_KVM=$NOKVM run aarch64 "$TMP/arm-nokvm" --import || { fail "aarch64 build without KVM exits 0"; cat "$TMP/arm-nokvm"; }
has "$TMP/arm-nokvm" "virt-resize --expand /dev/sda2 --no-expand-content" "aarch64 without KVM: grows partition 2 but not its file system"
has "$TMP/arm-nokvm" "guestfish --ro -a $TMP/build/rds-test-image-build/rds-test-alpine.qcow2 run : inspect-os" "aarch64 without KVM: finds the root again after the resize"
has "$TMP/arm-nokvm" "run : mount /dev/sda3 / : sh date -u -s '" "aarch64 without KVM: sets the clock on the root that inspect-os found"
has "$TMP/arm-nokvm" ": umount-all : e2fsck /dev/sda3 forceall:true : resize2fs /dev/sda3" "aarch64 without KVM: resizes the root that inspect-os found"
has "$TMP/arm-nokvm" "virt-customize -a $TMP/build/rds-test-image-build/rds-test-alpine.qcow2 --network --run-command date -u -s" "aarch64 without KVM: sets the appliance clock"

run aarch64 "$TMP/arm-hint" || { fail "aarch64 build without import exits 0"; cat "$TMP/arm-hint"; }
has "$TMP/arm-hint" "--arch arm64 --boot-mode uefi" "aarch64: the printed import command says arm64 uefi"

run x86_64 "$TMP/x86" --import || { fail "x86_64 build exits 0"; cat "$TMP/x86"; }
has "$TMP/x86" "generic_alpine-3.24.1-x86_64-bios-cloudinit-r0.qcow2" "x86_64: downloads the x86_64 BIOS image"
has "$TMP/x86" "qemu-img resize" "x86_64: grows the whole disk"
has "$TMP/x86" "guestfish" "x86_64: resize2fs in the appliance"
lacks "$TMP/x86" "virt-resize" "x86_64: no partition resize"
has "$TMP/x86" "--arch x86_64 --boot-mode bios" "x86_64: imports as x86_64 bios"

run x86_64 "$TMP/x86-hint" || { fail "x86_64 build without import exits 0"; cat "$TMP/x86-hint"; }
has "$TMP/x86-hint" "--arch x86_64 --boot-mode bios" "x86_64: the printed import command says x86_64 bios"

write_manifest ""
if run aarch64 "$TMP/arm-noarches"; then
    fail "aarch64 stops for a manifest with no ARCHES"
else
    pass "aarch64 stops for a manifest with no ARCHES"
fi
has "$TMP/arm-noarches" "does not build on aarch64" "aarch64: names the reason"
lacks "$TMP/arm-noarches" "curl" "aarch64: stops before the download"
run x86_64 "$TMP/x86-noarches" || { fail "x86_64 builds a manifest with no ARCHES"; cat "$TMP/x86-noarches"; }

# publish: the object carries the host architecture.
for pair in aarch64:arm64 x86_64:x86_64; do
    arch=${pair%%:*} want=${pair#*:}
    mkdir -p "$TMP/build/rds-test-image-build"
    : > "$TMP/build/rds-test-image-build/rds-test-alpine.raw"
    : > "$TMP/calls"
    FAKE_ARCH=$arch CALLS="$TMP/calls" SYSTEM_IMAGE_BUILD_DIR="$TMP/build" PATH="$TMP/bin:$PATH" \
        bash "$REPO/scripts/publish-system-image.sh" "$REPO/manifest.conf" --dry-run > "$TMP/pub-$arch" 2>&1 ||
        { fail "publish dry run on $arch exits 0"; cat "$TMP/pub-$arch"; }
    has "$TMP/pub-$arch" "s3://spinifex-iso/system-ami/spinifex-rds-test-${want}.qcow2" "publish on $arch: object spinifex-rds-test-${want}.qcow2"
done

if [ "$fails" -ne 0 ]; then
    echo "$fails failure(s)"
    exit 1
fi
