#!/bin/sh
set -eu

# setup.sh — guest customisation for the spinifex-ecs-node AMI.
#
# Runs inside the libguestfs appliance (via virt-customize --run) under
# build-system-image.sh, after packages, binaries, and INSTALL_FILES are placed.
# Sets exec bits on the OpenRC services, wires the CNI bin path containerd's CRI
# plugin expects, and applies the standard Alpine-cloud serial-console + fast
# boot-menu tweaks so orchestrator-captured ttyS0 logs work.

# INSTALL_FILES land 0644; OpenRC requires 0755 on init scripts.
chmod 0755 /etc/init.d/ecs-agent /etc/init.d/ecs-ca-install

# cni-plugins (alpine) installs to /usr/libexec/cni; containerd's CRI plugin
# defaults its bin dir to /opt/cni/bin. Symlink so the baked bridge conflist
# resolves its plugins when task networking is configured.
mkdir -p /opt/cni
ln -sf /usr/libexec/cni /opt/cni/bin

# Content-store + agent config dirs.
mkdir -p /var/lib/containerd /etc/spinifex-ecs

# Bind /dev/console to the serial port so userspace boot output (OpenRC service
# starts, cloud-init, ecs-agent registration) reaches the serial console the
# orchestrator captures host-side. Linux makes the last console= the controlling
# one, and stock Alpine lists tty0 last, so reorder.
# The aarch64 UEFI image boots with GRUB and its serial port is ttyAMA0; the
# x86_64 BIOS image boots with extlinux and its serial port is ttyS0.
if [ -f /etc/default/grub ]; then
    sed -i \
        -e 's|console=ttyS0,115200n8 console=ttyAMA0,115200n8 console=tty0|console=tty0 console=ttyS0,115200n8 console=ttyAMA0,115200n8|' \
        -e 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=1/' \
        /etc/default/grub
    grub-mkconfig -o /boot/grub/grub.cfg
else
    sed -i \
        's|console=ttyS0,115200n8 console=ttyAMA0,115200n8 console=tty0|console=tty0 console=ttyAMA0,115200n8 console=ttyS0,115200n8|' \
        /etc/update-extlinux.conf /boot/extlinux.conf

    # Cut the boot-menu countdown from 10s to ~1s, a fixed tax on every VM start.
    # Both the generator config (seconds) and the rendered output (1/10s) are
    # patched so a regenerate keeps it; a small nonzero keeps it interruptible.
    sed -i 's/^timeout=.*/timeout=1/' /etc/update-extlinux.conf
    sed -i 's/^TIMEOUT[[:space:]].*/TIMEOUT 10/' /boot/extlinux.conf
fi

echo "[ecs-node-setup] done"
