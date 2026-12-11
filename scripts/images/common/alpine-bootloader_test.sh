#!/bin/sh
# alpine-bootloader_test.sh — the boot loader block of every Alpine setup.sh puts
# the serial console last and shortens the menu, for the aarch64 GRUB image and
# the x86_64 extlinux image. The block runs against a fixture root, with its
# absolute paths moved under it and grub-mkconfig replaced.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "${WORK}"' EXIT

fails=0
fail() { echo "FAIL: $1" >&2; fails=$((fails + 1)); }

mkdir -p "${WORK}/bin"
cat > "${WORK}/bin/grub-mkconfig" <<'EOF'
#!/bin/sh
echo "grub-mkconfig $*" >> "${GRUB_LOG}"
EOF
chmod +x "${WORK}/bin/grub-mkconfig"

# Prints the block between the console comment and the done line, with every
# /etc/ and /boot/ path moved under $1.
extract_block() {
    awk '/^# Bind \/dev\/console/{f=1} /^echo "\[.*-setup\] done"/{f=0} f' "$2" |
        sed -e "s|/etc/|$1/etc/|g" -e "s|/boot/|$1/boot/|g"
}

for engine in rds-postgres rds-mariadb ecs-agent eks-node; do
    setup="${SCRIPT_DIR}/../${engine}/setup.sh"

    # aarch64 UEFI: the /etc/default/grub of the Alpine aarch64 cloud image.
    root="${WORK}/${engine}-grub"
    mkdir -p "${root}/etc/default" "${root}/boot/grub"
    cat > "${root}/etc/default/grub" <<'EOF'
GRUB_CMDLINE_LINUX_DEFAULT="modules=sd-mod,usb-storage,ext4,gpio_pl061,ena,gve,mana console=ttyS0,115200n8 console=ttyAMA0,115200n8 console=tty0"
GRUB_DISABLE_RECOVERY=true
GRUB_TIMEOUT=10
EOF
    extract_block "${root}" "${setup}" > "${WORK}/block.sh"
    GRUB_LOG="${root}/grub.log" PATH="${WORK}/bin:${PATH}" sh -eu "${WORK}/block.sh"
    grep -q 'console=tty0 console=ttyS0,115200n8 console=ttyAMA0,115200n8"$' "${root}/etc/default/grub" ||
        fail "${engine}: GRUB does not list ttyAMA0 last"
    grep -qx 'GRUB_TIMEOUT=1' "${root}/etc/default/grub" || fail "${engine}: GRUB_TIMEOUT is not 1"
    grep -qx "grub-mkconfig -o ${root}/boot/grub/grub.cfg" "${root}/grub.log" 2>/dev/null ||
        fail "${engine}: grub.cfg is not regenerated"

    # x86_64 BIOS: extlinux, no /etc/default/grub.
    root="${WORK}/${engine}-extlinux"
    mkdir -p "${root}/etc" "${root}/boot"
    cat > "${root}/etc/update-extlinux.conf" <<'EOF'
default_kernel_opts="quiet console=ttyS0,115200n8 console=ttyAMA0,115200n8 console=tty0"
timeout=10
EOF
    cat > "${root}/boot/extlinux.conf" <<'EOF'
TIMEOUT 100
  APPEND root=UUID=x modules=sd-mod quiet console=ttyS0,115200n8 console=ttyAMA0,115200n8 console=tty0
EOF
    extract_block "${root}" "${setup}" > "${WORK}/block.sh"
    GRUB_LOG="${root}/grub.log" PATH="${WORK}/bin:${PATH}" sh -eu "${WORK}/block.sh"
    for f in "${root}/etc/update-extlinux.conf" "${root}/boot/extlinux.conf"; do
        grep -q 'console=tty0 console=ttyAMA0,115200n8 console=ttyS0,115200n8' "$f" ||
            fail "${engine}: $(basename "$f") does not list ttyS0 last"
    done
    grep -qx 'timeout=1' "${root}/etc/update-extlinux.conf" || fail "${engine}: extlinux generator timeout is not 1"
    grep -qx 'TIMEOUT 10' "${root}/boot/extlinux.conf" || fail "${engine}: extlinux.conf TIMEOUT is not 10"
    [ ! -e "${root}/grub.log" ] || fail "${engine}: grub-mkconfig ran on an extlinux image"
done

if [ "${fails}" -ne 0 ]; then
    exit 1
fi
echo "PASS: alpine-bootloader_test.sh"
