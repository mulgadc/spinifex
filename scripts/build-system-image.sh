#!/bin/bash
set -euo pipefail

# build-system-image.sh — Build a minimal system AMI from a manifest
#
# Supports Alpine Linux and Ubuntu 24.04+ as base distros. Creates a pre-baked
# image with custom packages, binaries, and setup scripts installed, ready for
# import as a Spinifex AMI.
#
# Customization runs entirely inside the libguestfs appliance (its own kernel +
# userspace), so the build touches NO host block device, NO host mount, and
# needs NO sudo. This deliberately replaces the previous qemu-nbd + `sudo mount`
# + chroot + /dev bind-mount flow, whose leaked binds could be traversed by a
# later `rm -rf` and wipe the host's /dev (it wedged CI runners). libguestfs
# isolates all of that in a throwaway VM.
#
# Requirements: virt-customize, guestfish, virt-resize (libguestfs-tools),
#               qemu-img, curl
# Usage: ./scripts/build-system-image.sh <manifest.conf> [--import]
#   --import  Also import the image as an AMI via spx admin images import

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

# No libvirt on CI runners — drive qemu directly. Harmless when libvirt exists.
export LIBGUESTFS_BACKEND="${LIBGUESTFS_BACKEND:-direct}"

usage() {
    echo "Usage: $0 <manifest.conf> [--import] [--no-cache]"
    echo ""
    echo "  manifest.conf  Path to image manifest (see scripts/images/ for examples)"
    echo "  --import       Import the built image as an AMI"
    echo "  --no-cache     Always rebuild; ignore a recently-built cached raw"
    exit 1
}

if [[ $# -lt 1 || "$1" == "-h" || "$1" == "--help" ]]; then
    usage
fi

MANIFEST="$1"
shift

if [[ ! -f "$MANIFEST" ]]; then
    echo "ERROR: Manifest not found: $MANIFEST"
    exit 1
fi

DO_IMPORT=false
QUIET=false
NO_CACHE=false
for arg in "$@"; do
    case "$arg" in
        --import)   DO_IMPORT=true ;;
        --quiet)    QUIET=true ;;
        --no-cache) NO_CACHE=true ;;
    esac
done

# Source the manifest
# shellcheck source=/dev/null
source "$MANIFEST"

# Default distro is alpine for backward compatibility
DISTRO="${DISTRO:-alpine}"

# The image is built for the host architecture: the guest's own package and
# boot tools run in the libguestfs appliance, which has the host architecture.
# A manifest lists the architectures it supports in ARCHES (default x86_64).
HOST_ARCH="$(uname -m)"
if [[ " ${ARCHES:-x86_64} " != *" ${HOST_ARCH} "* ]]; then
    echo "ERROR: ${MANIFEST} does not build on ${HOST_ARCH} (manifest ARCHES: ${ARCHES:-x86_64})"
    exit 1
fi
case "$HOST_ARCH" in
    x86_64)  IMAGE_ARCH="x86_64" ;;
    aarch64) IMAGE_ARCH="arm64" ;;
    *) echo "ERROR: unsupported host architecture: ${HOST_ARCH}"; exit 1 ;;
esac

# Validate required manifest fields
for field in IMAGE_NAME IMAGE_SIZE; do
    if [[ -z "${!field:-}" ]]; then
        echo "ERROR: Manifest missing required field: $field"
        exit 1
    fi
done

# Derived paths. BUILD_DIR defaults to /tmp, but Ubuntu GPU images are 16G and a
# typical /tmp is a RAM-backed tmpfs too small to hold the qcow2 + expanded raw,
# so allow an override onto a real disk (SYSTEM_IMAGE_BUILD_DIR).
BUILD_DIR="${SYSTEM_IMAGE_BUILD_DIR:-/tmp}/${IMAGE_NAME}-image-build"

case "$DISTRO" in
    alpine)
        if [[ -z "${ALPINE_VERSION:-}" ]]; then
            echo "ERROR: Manifest missing required field: ALPINE_VERSION"
            exit 1
        fi
        # Alpine publishes no BIOS image for aarch64; the arm64 guest boots UEFI.
        if [[ "$HOST_ARCH" == "aarch64" ]]; then
            SOURCE_IMAGE="generic_alpine-${ALPINE_VERSION}-aarch64-uefi-cloudinit-r0.qcow2"
            BOOT_MODE="uefi"
        else
            SOURCE_IMAGE="generic_alpine-${ALPINE_VERSION}-x86_64-bios-cloudinit-r0.qcow2"
            BOOT_MODE="bios"
        fi
        SOURCE_URL="https://dl-cdn.alpinelinux.org/alpine/v${ALPINE_VERSION%.*}/releases/cloud/${SOURCE_IMAGE}"
        OUTPUT_IMAGE="${BUILD_DIR}/${IMAGE_NAME}-alpine.qcow2"
        OUTPUT_RAW="${BUILD_DIR}/${IMAGE_NAME}-alpine.raw"
        DISTRO_VERSION="${ALPINE_VERSION}"
        ;;
    ubuntu)
        if [[ -z "${UBUNTU_VERSION:-}" ]]; then
            echo "ERROR: Manifest missing required field: UBUNTU_VERSION"
            exit 1
        fi
        UBUNTU_ARCH="amd64"
        [[ "$HOST_ARCH" == "aarch64" ]] && UBUNTU_ARCH="arm64"
        SOURCE_IMAGE="ubuntu-${UBUNTU_VERSION}-minimal-cloudimg-${UBUNTU_ARCH}.img"
        SOURCE_URL="https://cloud-images.ubuntu.com/minimal/releases/${UBUNTU_CODENAME:-noble}/release/${SOURCE_IMAGE}"
        OUTPUT_IMAGE="${BUILD_DIR}/${IMAGE_NAME}-ubuntu.qcow2"
        OUTPUT_RAW="${BUILD_DIR}/${IMAGE_NAME}-ubuntu.raw"
        DISTRO_VERSION="${UBUNTU_VERSION}"
        BOOT_MODE="uefi"
        ;;
    *)
        echo "ERROR: Unknown DISTRO: $DISTRO (supported: alpine, ubuntu)"
        exit 1
        ;;
esac

# import_ami registers the built raw image as a Spinifex AMI. Shared by the
# fresh-build and cached-build paths.
import_ami() {
    echo "Importing as AMI..."
    rm -f "$OUTPUT_IMAGE"
    local args=(--file "$OUTPUT_RAW" --distro "${DISTRO}" --version "${DISTRO_VERSION}" --arch "${IMAGE_ARCH}" --boot-mode "${BOOT_MODE}")
    if [[ -n "${AMI_NAME:-}" ]]; then
        args+=(--ami-name "$AMI_NAME")
    fi
    if [[ -n "${SYSTEM_TAG:-}" ]]; then
        for _tag in ${SYSTEM_TAG}; do args+=(--tag "$_tag"); done
    fi
    spx admin images import "${args[@]}"
}

# In quiet mode, redirect build output to /dev/null (import output still shown)
if [[ "$QUIET" == true ]]; then
    exec 3>&1         # save original stdout
    exec 1>/dev/null  # suppress build output
fi

echo "=== System Image Builder (libguestfs) ==="
echo "Image:   ${IMAGE_NAME} — ${IMAGE_DESCRIPTION:-}"
echo "Distro:  ${DISTRO} ${DISTRO_VERSION}"
echo "Size:    ${IMAGE_SIZE}"
echo "Build:   ${BUILD_DIR}"
echo ""

# Step 0: Check prerequisites
for tool in virt-customize qemu-img; do
    if ! command -v "$tool" &>/dev/null; then
        echo "ERROR: $tool not found. Install libguestfs-tools + qemu-utils."
        exit 1
    fi
done
if [[ "$DISTRO" == "alpine" ]] && ! command -v guestfish &>/dev/null; then
    echo "ERROR: guestfish not found. Install libguestfs-tools."
    exit 1
fi
if [[ "$DISTRO" == "alpine" ]] && ! command -v virt-sparsify &>/dev/null; then
    echo "ERROR: virt-sparsify not found. Install libguestfs-tools."
    exit 1
fi
if [[ "$DISTRO" == "ubuntu" || "$BOOT_MODE" == "uefi" ]] && ! command -v virt-resize &>/dev/null; then
    echo "ERROR: virt-resize not found. Install libguestfs-tools."
    exit 1
fi

# Build binaries if BUILD_COMMANDS is set
if [[ -n "${BUILD_COMMANDS:-}" ]]; then
    echo "Building binaries: ${BUILD_COMMANDS}"
    if ! (cd "$PROJECT_DIR" && eval "$BUILD_COMMANDS"); then
        echo "ERROR: BUILD_COMMANDS failed: ${BUILD_COMMANDS}"
        exit 1
    fi
fi

# Verify binaries exist; Alpine also requires static linking (uses musl)
if [[ -n "${INSTALL_BINARIES:-}" ]]; then
    IFS=' ' read -ra BINARY_PAIRS <<< "$INSTALL_BINARIES"
    for pair in "${BINARY_PAIRS[@]}"; do
        src="${pair%%:*}"
        src_path="${PROJECT_DIR}/${src}"
        if [[ ! -f "$src_path" ]]; then
            echo "ERROR: Binary not found: $src_path"
            exit 1
        fi
        if [[ "$DISTRO" == "alpine" ]] && ! file "$src_path" | grep -q "statically linked"; then
            echo "ERROR: $src_path is not statically linked (Alpine uses musl — dynamic glibc binaries will fail)"
            echo "  Rebuild with: CGO_ENABLED=0 go build ..."
            exit 1
        fi
    done
fi

# Serialize the build with flock — concurrent builds on the same host (e.g. CI
# single-node + multi-node jobs) share BUILD_DIR + the cached raw image.
BUILD_LOCK="/tmp/build-system-image.lock"
echo "Acquiring build lock..."
exec 9>"$BUILD_LOCK"
flock 9
echo "Lock acquired"

# If the raw image was built recently (< 10 min), skip the entire build.
# This avoids duplicate work when concurrent CI jobs build the same image.
# --no-cache (e.g. the publish path) forces a fresh build so a stale raw from
# a prior/concurrent run on a persistent runner is never republished.
if [[ "$NO_CACHE" == false ]] && [[ -f "$OUTPUT_RAW" ]] && [[ $(( $(date +%s) - $(stat -c %Y "$OUTPUT_RAW") )) -lt 600 ]]; then
    echo "=== Skipping build — $OUTPUT_RAW is fresh (< 10 min old) ==="

    # Restore stdout if suppressed, then jump to import
    if [[ "$QUIET" == true ]]; then
        exec 1>&3 3>&-
    fi

    echo ""
    echo "=== Build complete (cached) ==="
    echo "  raw: $OUTPUT_RAW ($(du -h "$OUTPUT_RAW" | cut -f1))"

    if [[ "$DO_IMPORT" == true ]]; then
        import_ami
    fi
    exit 0
fi

mkdir -p "$BUILD_DIR"

# Step 1: Download base cloud image
if [[ -f "${BUILD_DIR}/${SOURCE_IMAGE}" ]]; then
    echo "Base image already downloaded."
else
    echo "Downloading ${DISTRO} ${DISTRO_VERSION} cloud image..."
    if ! curl --fail -L -o "${BUILD_DIR}/${SOURCE_IMAGE}" "$SOURCE_URL"; then
        rm -f "${BUILD_DIR}/${SOURCE_IMAGE}"
        echo "ERROR: Failed to download image from $SOURCE_URL"
        exit 1
    fi
    # Verify the download is a valid qcow2/img
    if ! qemu-img info "${BUILD_DIR}/${SOURCE_IMAGE}" &>/dev/null; then
        rm -f "${BUILD_DIR}/${SOURCE_IMAGE}"
        echo "ERROR: Downloaded file is not a valid disk image"
        exit 1
    fi
fi

# Step 2: Copy image for customization
rm -f "$OUTPUT_IMAGE"
echo "Copying image for customization..."
cp "${BUILD_DIR}/${SOURCE_IMAGE}" "$OUTPUT_IMAGE"

# Step 3: Resize to provide room for packages. Both paths grow the root
# filesystem entirely inside the libguestfs appliance — no host loop/nbd device.
# Without KVM the libguestfs appliance runs under TCG with its clock at 1970:
# e2fsck then skips the check time that resize2fs needs, and TLS fails.
# The clock is set 2 minutes ahead so that the appliance boot keeps it current.
NO_KVM=""
[[ -w /dev/kvm ]] || NO_KVM=1
appliance_clock_cmd() { echo "date -u -s '$(date -u -d '+2 minutes' '+%Y-%m-%d %H:%M:%S')'"; }

echo "Resizing image to ${IMAGE_SIZE}..."
if [[ "$DISTRO" == "alpine" && "$BOOT_MODE" == "bios" ]]; then
    # Alpine cloud images have ext4 directly on the whole disk (no partition
    # table); grow the disk file then expand the fs from inside the appliance.
    qemu-img resize "$OUTPUT_IMAGE" "$IMAGE_SIZE"
    guestfish --rw -a "$OUTPUT_IMAGE" run \
        : e2fsck /dev/sda forceall:true \
        : resize2fs /dev/sda
else
    # GPT images: Ubuntu has root on /dev/sda1, the Alpine UEFI image has the
    # EFI partition first and root on /dev/sda2. virt-resize expands the root
    # partition + fs into a fresh IMAGE_SIZE disk.
    ROOT_PART="/dev/sda1"
    if [[ "$DISTRO" == "alpine" ]]; then
        ROOT_PART="/dev/sda2"
    fi
    RESIZED="${OUTPUT_IMAGE}.resized"
    rm -f "$RESIZED"
    qemu-img create -f qcow2 "$RESIZED" "$IMAGE_SIZE"
    if [[ -n "$NO_KVM" ]]; then
        # virt-resize cannot set its appliance clock: grow the partition, then
        # set the clock and resize the file system in one guestfish appliance.
        virt-resize --expand "$ROOT_PART" --no-expand-content "$OUTPUT_IMAGE" "$RESIZED"
        mv -f "$RESIZED" "$OUTPUT_IMAGE"
        # virt-resize can renumber the partitions, so find the root again.
        NEW_ROOT=$(guestfish --ro -a "$OUTPUT_IMAGE" run : inspect-os)
        [[ "$NEW_ROOT" == /dev/* && "$NEW_ROOT" != *$'\n'* ]] || { echo "ERROR: no single root file system after the resize: '${NEW_ROOT}'"; exit 1; }
        guestfish --rw -a "$OUTPUT_IMAGE" run \
            : mount "$NEW_ROOT" / : sh "$(appliance_clock_cmd)" : umount-all \
            : e2fsck "$NEW_ROOT" forceall:true : resize2fs "$NEW_ROOT"
    else
        virt-resize --expand "$ROOT_PART" "$OUTPUT_IMAGE" "$RESIZED"
        mv -f "$RESIZED" "$OUTPUT_IMAGE"
    fi
fi

# Step 4: Assemble the virt-customize operation list. virt-customize runs the
# operations in the order they appear on the command line, so this mirrors the
# old chroot sequence: packages → binaries → files → setup → services → clean.
CUST=(virt-customize -a "$OUTPUT_IMAGE" --network)
[[ -z "$NO_KVM" ]] || CUST+=(--run-command "$(appliance_clock_cmd)")
if [[ "$DISTRO" == "ubuntu" ]]; then
    # DKMS driver bakes (GPU images) need real resources in the appliance.
    CUST+=(--memsize 6144 --smp 4)
else
    CUST+=(--memsize 2048)
fi

# The guest's /etc/resolv.conf symlinks to systemd-resolved's stub
# (127.0.0.53), which isn't running inside the appliance chroot, so DNS is
# dead until package installs need it. Point it at a real resolver first, then
# restore the stub symlink after package installs so the shipped AMI still
# gets its DNS from systemd-resolved at boot like a stock cloud image.
if [[ -n "${APK_PACKAGES:-}${APT_PACKAGES:-}" ]]; then
    CUST+=(--run-command 'rm -f /etc/resolv.conf; printf "nameserver 1.1.1.1\nnameserver 8.8.8.8\n" > /etc/resolv.conf')
fi

# Packages
if [[ "$DISTRO" == "alpine" ]] && [[ -n "${APK_PACKAGES:-}" ]]; then
    echo "Will install packages: ${APK_PACKAGES}"
    CUST+=(--run-command 'sed -i "s|^#\(.*community\)|\1|" /etc/apk/repositories 2>/dev/null || true')
    CUST+=(--run-command 'grep -q community /etc/apk/repositories || grep main /etc/apk/repositories | head -1 | sed "s|/main|/community|" >> /etc/apk/repositories')
    CUST+=(--run-command 'apk update')
    # The base cloud image's kernel is only as fresh as its release; upgrade so
    # the AMI ships the branch's current linux-virt and security fixes.
    CUST+=(--run-command 'apk upgrade')
    # apk's mkinitfs trigger does not always fire in the appliance; a new kernel
    # with the old initramfs cannot load virtio_blk and never mounts root.
    CUST+=(--run-command 'k=$(ls /lib/modules | sort -V | tail -1) && mkinitfs "$k" && zcat /boot/initramfs-virt | cpio -t | grep -qE "^(usr/)?lib/modules/$k/.*/virtio_blk\.ko"')
    CUST+=(--run-command "apk add ${APK_PACKAGES}")
elif [[ "$DISTRO" == "ubuntu" ]] && [[ -n "${APT_PACKAGES:-}" ]]; then
    echo "Will install packages: ${APT_PACKAGES}"
    CUST+=(--run-command 'export DEBIAN_FRONTEND=noninteractive; apt-get update')
    CUST+=(--run-command "export DEBIAN_FRONTEND=noninteractive; apt-get install -y --no-install-recommends ${APT_PACKAGES}")
fi

# Binaries (mode 0755). --mkdir is idempotent (mkdir -p semantics).
if [[ -n "${INSTALL_BINARIES:-}" ]]; then
    IFS=' ' read -ra BINARY_PAIRS <<< "$INSTALL_BINARIES"
    for pair in "${BINARY_PAIRS[@]}"; do
        src="${pair%%:*}"
        dst="${pair#*:}"
        src_path="${PROJECT_DIR}/${src}"
        CUST+=(--mkdir "$(dirname "$dst")")
        CUST+=(--upload "${src_path}:${dst}")
        CUST+=(--chmod "0755:${dst}")
    done
fi

# Auxiliary files (systemd units, OpenRC initd scripts, cron entries, configs).
# Mode 0644; setup scripts may chmod role-specific files to 0755 afterwards.
if [[ -n "${INSTALL_FILES:-}" ]]; then
    IFS=' ' read -ra FILE_PAIRS <<< "$INSTALL_FILES"
    for pair in "${FILE_PAIRS[@]}"; do
        src="${pair%%:*}"
        dst="${pair#*:}"
        src_path="${PROJECT_DIR}/${src}"
        if [[ ! -f "$src_path" ]]; then
            echo "ERROR: INSTALL_FILES source not found: $src_path"
            exit 1
        fi
        CUST+=(--mkdir "$(dirname "$dst")")
        CUST+=(--upload "${src_path}:${dst}")
        CUST+=(--chmod "0644:${dst}")
    done
fi

# Custom setup script (uploaded + executed + removed by --run, inside the guest).
if [[ -n "${SETUP_SCRIPT:-}" ]]; then
    setup_path="${PROJECT_DIR}/${SETUP_SCRIPT}"
    if [[ ! -f "$setup_path" ]]; then
        echo "ERROR: Setup script not found: $setup_path"
        exit 1
    fi
    CUST+=(--run "$setup_path")
fi

# Enable services (after files + setup so referenced init scripts exist).
if [[ -n "${ENABLE_SERVICES:-}" ]]; then
    IFS=' ' read -ra SERVICES <<< "$ENABLE_SERVICES"
    for svc in "${SERVICES[@]}"; do
        if [[ "$DISTRO" == "alpine" ]]; then
            CUST+=(--run-command "rc-update add ${svc} default")
        else
            CUST+=(--run-command "systemctl enable ${svc}")
        fi
    done
fi

# Final cleanup of package caches + tmp.
if [[ "$DISTRO" == "alpine" ]]; then
    CUST+=(--run-command 'apk cache clean 2>/dev/null || true; rm -rf /var/cache/apk/* /tmp/* 2>/dev/null || true')
else
    CUST+=(--run-command 'export DEBIAN_FRONTEND=noninteractive; apt-get clean; rm -rf /var/lib/apt/lists/* /tmp/* 2>/dev/null || true')
fi

# Restore the stock systemd-resolved stub symlink so the shipped AMI gets its
# DNS from the instance's own resolver at boot, not the static appliance one.
if [[ "$DISTRO" == "ubuntu" ]] && [[ -n "${APK_PACKAGES:-}${APT_PACKAGES:-}${SETUP_SCRIPT:-}" ]]; then
    CUST+=(--run-command 'rm -f /etc/resolv.conf; ln -sf /run/systemd/resolve/stub-resolv.conf /etc/resolv.conf')
fi

echo "Customizing image (libguestfs appliance)..."
"${CUST[@]}"

# Step 4b: Sparsify (Alpine only). qemu-img resize + guestfish resize2fs grow
# the disk file in place, and resize2fs scatters inode-table/journal metadata
# across the whole newly-grown region — those clusters are non-zero even
# though the filesystem never allocates most of them, so the plain raw
# conversion below cannot detect them as holes. virt-sparsify explicitly zeros
# a guest's unused blocks so the conversion turns them into real holes.
# Ubuntu's virt-resize path never has this problem: it builds a fresh
# destination qcow2 and copies only live data, so it stays sparse without
# this step.
if [[ "$DISTRO" == "alpine" ]]; then
    echo "Sparsifying image (virt-sparsify)..."
    virt-sparsify --in-place "$OUTPUT_IMAGE"
fi

# Step 5: Convert to raw for import
echo "Converting to raw format..."
qemu-img convert -f qcow2 -O raw "$OUTPUT_IMAGE" "$OUTPUT_RAW"

# Restore stdout if suppressed
if [[ "$QUIET" == true ]]; then
    exec 1>&3 3>&-
fi

echo ""
echo "=== Build complete ==="
echo "  Image: ${IMAGE_NAME}"
echo "  qcow2: $OUTPUT_IMAGE ($(du -h "$OUTPUT_IMAGE" | cut -f1))"
echo "  raw:   $OUTPUT_RAW ($(du -h "$OUTPUT_RAW" | cut -f1))"
echo ""

if [[ "$DO_IMPORT" == true ]]; then
    import_ami
else
    echo "To import as AMI, run:"
    echo "  spx admin images import \\"
    echo "    --file $OUTPUT_RAW \\"
    NAME_HINT=""
    if [[ -n "${AMI_NAME:-}" ]]; then
        NAME_HINT=" \\\\\n    --ami-name ${AMI_NAME}"
    fi
    if [[ -n "${SYSTEM_TAG:-}" ]]; then
        echo -e "    --distro ${DISTRO} --version ${DISTRO_VERSION} --arch ${IMAGE_ARCH} --boot-mode ${BOOT_MODE}${NAME_HINT} \\"
        _tag_line=""
        for _tag in ${SYSTEM_TAG}; do _tag_line="${_tag_line} --tag ${_tag}"; done
        echo "   ${_tag_line}"
    else
        echo -e "    --distro ${DISTRO} --version ${DISTRO_VERSION} --arch ${IMAGE_ARCH} --boot-mode ${BOOT_MODE}${NAME_HINT}"
    fi
fi
