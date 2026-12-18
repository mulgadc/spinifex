#!/bin/sh
set -eu

# setup.sh — guest customisation for the spinifex-rds-postgres AMI. Runs inside
# the libguestfs appliance under build-system-image.sh, after packages and
# INSTALL_FILES are placed.

# INSTALL_FILES land 0644; OpenRC requires 0755 on init scripts, and rds-init
# and rds-datadir are executed directly by their services.
chmod 0755 /etc/init.d/rds-datadir /etc/init.d/rds-init /etc/init.d/rds-agent \
    /usr/local/sbin/rds-datadir /usr/local/sbin/rds-init
chmod 0755 /etc/init.d/mulga-mgmt-net /etc/init.d/mulga-mgmt-net-routes \
    /usr/local/sbin/mulga-mgmt-net

# mulga-mgmt-net goes in the boot runlevel, not default (where ENABLE_SERVICES
# lands services). It applies mgmt0's static address, which rds-agent needs to
# reach the gateway at all, and DHCPs the data NIC so the init-local Ec2 crawl
# reaches IMDS; a default entry runs after cloud-init-local and is too late.
rc-update add mulga-mgmt-net boot

# Where cloud-init drops the agent's env file and the gateway CA. Created here
# so the delivery lands in a root-only directory.
install -d -m 0700 /etc/spinifex-rds

# The engine this image bakes. rds-agent builds its engine implementation from
# this file, so running the wrong implementation is structurally impossible
# rather than merely validated against; a VM launched as another engine is
# refused before anything touches the datadir.
printf 'postgres\n' > /etc/spinifex-rds/engine
chmod 0444 /etc/spinifex-rds/engine

# Empty in the image: rds-datadir mounts over it at boot. Postgres-owned so the
# engine can traverse it if the volume's own root is stricter.
install -d -m 0750 -o postgres -g postgres /var/lib/postgresql

# Kept on the boot volume: per-boot diagnostics, so a snapshot stays data-only.
install -d -m 0755 -o postgres -g postgres /var/log/postgresql

# INSTALL_FILES replaces the stock conf.d wholesale; assert auto-setup is really
# off, since an image that can silently initdb over a missing data volume is the
# one failure this image must not have.
grep -q '^auto_setup="no"' /etc/conf.d/postgresql || {
    echo "[rds-postgres-setup] /etc/conf.d/postgresql does not disable auto_setup"
    exit 1
}

# Mark the allow-listed extensions trusted, so a role with CREATE on a database,
# such as the master on its own database, can create them as on RDS. pgvector
# ships untrusted; a missing control file fails the build instead of the create.
# BEGIN trusted-extensions
PG_EXTENSION_DIR="${PG_EXTENSION_DIR:-/usr/share/postgresql18/extension}"
TRUSTED_EXTENSIONS="vector"
for ext in ${TRUSTED_EXTENSIONS}; do
    control="${PG_EXTENSION_DIR}/${ext}.control"
    [ -f "${control}" ] || {
        echo "[rds-postgres-setup] ${control} is missing"
        exit 1
    }
    sed -i '/^[[:space:]]*trusted[[:space:]]*=/d' "${control}"
    printf 'trusted = true\n' >> "${control}"
done
# END trusted-extensions

# Bind /dev/console to the serial port so userspace boot output reaches the
# serial console the orchestrator captures host-side. Linux makes the last
# console= the controlling one, and stock Alpine lists tty0 last, so reorder.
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

echo "[rds-postgres-setup] done"
