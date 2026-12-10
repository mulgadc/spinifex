#!/bin/sh
# build-microvm-image_test.sh — the LB builder keeps only its module keep-list,
# publishes a pair that passes the nginx asserts and size gates, and leaves the
# previous pair in place when an assert or gate fails.
#
# The script runs in a fixture repo against the real library, with only the
# rootfs, kernel and packing steps replaced so no image is downloaded.
set -eu

SCRIPTS_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- build-microvm-image.sh"

REPO="$TMP/repo"
OUT="$REPO/build/microvm"
mkdir -p "$REPO/scripts/lib" "$OUT" "$REPO/bin" "$TMP/bin"
cp "$SCRIPTS_DIR/build-microvm-image.sh" "$REPO/scripts/"
for f in init.sh inittab; do printf '%s\n' "$f" > "$OUT/$f"; done
printf '#!/bin/sh\n' > "$REPO/bin/lb-agent"
# A stand-in depmod, so the result does not depend on the host kmod.
printf '#!/bin/sh\necho "kernel/x.ko:" > "$2/lib/modules/$3/modules.dep"\n' > "$TMP/bin/depmod"
chmod +x "$TMP/bin/depmod"

# The real library, with the steps that need a rootfs or kernel replaced.
# The rootfs holds nginx, its stream module, and kept and dropped modules.
cat > "$REPO/scripts/lib/microvm-image.sh" <<EOF
. "$SCRIPTS_DIR/lib/microvm-image.sh"
microvm_check_tools() { :; }
microvm_make_rootfs() {
    for d in etc bin sbin usr/bin usr/sbin usr/lib/nginx/modules; do mkdir -p "\$CHROOT_DIR/\$d"; done
    if [ -z "\${NO_NGINX:-}" ]; then
        printf '#!/bin/sh\n' > "\$CHROOT_DIR/usr/sbin/nginx"
        chmod +x "\$CHROOT_DIR/usr/sbin/nginx"
    fi
    : > "\$CHROOT_DIR/usr/lib/nginx/modules/ngx_stream_module.so"
    k="\$CHROOT_DIR/lib/modules/6.0-virt/kernel"
    mkdir -p "\$k/drivers/net" "\$k/net/packet" "\$k/fs/ext4"
    for m in drivers/net/virtio_net drivers/net/net_failover net/packet/af_packet fs/ext4/ext4; do
        printf '%s\n' "\$m" | gzip > "\$k/\$m.ko.gz"
    done
}
microvm_locate_kernel() { KERNEL_CONFIG="\$CHROOT_DIR/boot/config"; }
microvm_stage_kernel() { printf 'kernel\n' > "\$STAGE_DIR/vmlinuz"; VMLINUZ_OUT="\$STAGE_DIR/vmlinuz"; }
microvm_pack_initramfs() {
    INITRAMFS_OUT="\$STAGE_DIR/initramfs.cpio.gz"
    (cd "\$CHROOT_DIR" && find lib/modules -name '*.ko*' | LC_ALL=C sort) > "$TMP/modules"
    printf 'initramfs\n' | gzip > "\$INITRAMFS_OUT"
}
EOF

# build [env...]: runs the builder in the fixture repo.
build() {
    (cd "$REPO" && env PATH="$TMP/bin:$PATH" "$@" bash scripts/build-microvm-image.sh) > "$TMP/log" 2>&1
}

# previous_kept: the earlier pair is still in place and no stage is left.
previous_kept() {
    grep -qx old "$OUT/vmlinuz" && grep -qx old "$OUT/initramfs.cpio.gz" \
        && ! ls -A "$OUT" | grep -q '^\.stage\.'
}

if ! build; then
    fail "build: $(tr '\n' ' ' < "$TMP/log")"
else
    want='lib/modules/6.0-virt/kernel/drivers/net/net_failover.ko
lib/modules/6.0-virt/kernel/drivers/net/virtio_net.ko
lib/modules/6.0-virt/kernel/net/packet/af_packet.ko'
    if [ "$(cat "$TMP/modules")" = "$want" ]; then
        pass "keep-list strip keeps virtio, failover and af_packet as plain .ko"
    else
        fail "kept modules: $(tr '\n' ' ' < "$TMP/modules")"
    fi
    if grep -qx kernel "$OUT/vmlinuz" && gzip -t "$OUT/initramfs.cpio.gz" \
        && [ "$(ls -A "$OUT" | LC_ALL=C sort | tr '\n' ' ')" = "init.sh initramfs.cpio.gz inittab vmlinuz " ]; then
        pass "gated pair published, no stage left"
    else
        fail "output directory: $(ls -A "$OUT" | tr '\n' ' ')"
    fi
fi

# Each case is "env|error the builder must print".
for case in "MICROVM_ARTIFACT_MAX_MiB=0|MiB gate" \
    "MICROVM_INITRAMFS_UNCOMPRESSED_MAX_MiB=0|guest-RAM gate" \
    "NO_NGINX=1|nginx binary missing"; do
    name=${case#*|}
    printf 'old\n' > "$OUT/vmlinuz"
    printf 'old\n' > "$OUT/initramfs.cpio.gz"
    if build "${case%%|*}"; then
        fail "$name: build succeeded, want failure"
    elif ! grep -q "ERROR: .*$name" "$TMP/log"; then
        fail "$name: wrong failure: $(tr '\n' ' ' < "$TMP/log")"
    elif previous_kept; then
        pass "$name: failure keeps the previous pair"
    else
        fail "$name: output directory changed: $(ls -A "$OUT" | tr '\n' ' ')"
    fi
done

if [ "$fails" -ne 0 ]; then
    echo "$fails failure(s)"
    exit 1
fi
