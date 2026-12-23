#!/bin/bash
# Proves the packaged migration worker boundary on a throwaway KVM VM.
#
# Usage: scripts/test-migration-worker-vm.sh [ubuntu-24.04|debian-13|all]
#
# Runs as a normal user in the kvm group, never as root, and needs no sudo on
# this host. Root is used only inside the VM. For each distribution it:
#   1. builds spx and the probe (tests/e2e/migrationworker/probe) from this tree,
#   2. downloads the distribution's cloud image once into
#      ~/.cache/spinifex-vm-images and checks it against the published sums,
#   3. boots a qcow2 overlay of it with user-mode networking (no bridge, no tap),
#   4. installs Spinifex with the real setup.sh stages and runs
#      scripts/test-migration-worker-vm-guest.sh as root inside the VM,
#   5. destroys the VM, the overlay and every temporary file on exit.
#
# Resources per VM: 2 vCPU, 3 GiB RAM, a 10 GiB qcow2 overlay (about 2-3 GiB
# written) under a temporary directory in ${MW_VM_TMP:-/var/tmp}.
# Downloads: the cloud image (Ubuntu about 600 MB, Debian about 350 MB) and its
# sums file, kept in the cache; inside the VM, apt packages qemu-system-x86, jq,
# sudo and util-linux (about 100 MB) from the distribution mirrors.
#
# Environment:
#   MW_VM_TMP       Parent of the temporary directory (default /var/tmp).
#   MW_VM_CACHE     Image cache (default ~/.cache/spinifex-vm-images).
#   MW_VM_RESULTS   If set, the guest log of each run is copied to this directory.
#
# Results (fill in after a run):
#   ubuntu-24.04: not run yet
#   debian-13:    not run yet
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
CACHE="${MW_VM_CACHE:-${HOME}/.cache/spinifex-vm-images}"
TMP_PARENT="${MW_VM_TMP:-/var/tmp}"
MEM_MB=3072
CPUS=2
DISK_SIZE=10G

die() { echo "error: $*" >&2; exit 1; }

image_url() {
    case "$1" in
        ubuntu-24.04) echo "https://cloud-images.ubuntu.com/releases/24.04/release/ubuntu-24.04-server-cloudimg-amd64.img" ;;
        debian-13) echo "https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2" ;;
        *) die "unknown distribution: $1" ;;
    esac
}
sums_url() {
    case "$1" in
        ubuntu-24.04) echo "https://cloud-images.ubuntu.com/releases/24.04/release/SHA256SUMS" ;;
        debian-13) echo "https://cloud.debian.org/images/cloud/trixie/latest/SHA512SUMS" ;;
    esac
}
sums_tool() {
    case "$1" in
        ubuntu-24.04) echo sha256sum ;;
        debian-13) echo sha512sum ;;
    esac
}

preflight() {
    [ "$(id -u)" -ne 0 ] || die "run as a normal user, not root"
    [ -r /dev/kvm ] && [ -w /dev/kvm ] || die "/dev/kvm is not usable: add this user to the kvm group"
    local t
    for t in qemu-system-x86_64 qemu-img cloud-localds ssh scp ssh-keygen curl go tar; do
        command -v "${t}" > /dev/null || die "${t} is not installed"
    done
}

# fetch_image <distro>: the verified cloud image path in the cache.
fetch_image() {
    local distro=$1 url sums name file
    url=$(image_url "${distro}")
    name=$(basename "${url}")
    file="${CACHE}/${name}"
    mkdir -p "${CACHE}"
    curl -fsSL -o "${CACHE}/${distro}.sums" "$(sums_url "${distro}")" >&2
    sums=$(awk -v n="${name}" '$2 == n || $2 == "*" n { print $1 }' "${CACHE}/${distro}.sums")
    [ -n "${sums}" ] || die "no checksum for ${name}"
    if [ ! -f "${file}" ] || ! echo "${sums}  ${file}" | "$(sums_tool "${distro}")" -c --status; then
        echo "downloading ${url}" >&2
        curl -fL -o "${file}.part" "${url}" >&2
        echo "${sums}  ${file}.part" | "$(sums_tool "${distro}")" -c --status || die "checksum mismatch for ${name}"
        mv "${file}.part" "${file}"
    fi
    echo "${file}"
}

# build <out-dir>: spx, the probe and the install tarball, in the layout setup.sh reads.
build() {
    local out=$1 stage="$1/tar"
    mkdir -p "${stage}/systemd" "${stage}/scripts" "${stage}/lib"
    (cd "${ROOT}" && CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o "${stage}/spx" ./cmd/spinifex)
    (cd "${ROOT}" && CGO_ENABLED=0 go build -trimpath -tags migrationworkerprobe -o "${out}/probe" ./tests/e2e/migrationworker/probe)
    cp "${ROOT}/build/systemd/"* "${stage}/systemd/"
    cp "${ROOT}/build/scripts/"* "${stage}/scripts/"
    cp "${ROOT}/scripts/lib/distro.sh" "${ROOT}/scripts/lib/wan-bridge.sh" "${stage}/lib/"
    tar -czf "${out}/spinifex.tar.gz" -C "${stage}" .
    cp -r "${stage}/systemd" "${out}/systemd"
    cp "${ROOT}/scripts/setup.sh" "${ROOT}/scripts/test-migration-worker-vm-guest.sh" "${out}/"
}

free_port() {
    local p
    for p in $(seq 20000 20999 | shuf); do
        if ! (exec 3<> "/dev/tcp/127.0.0.1/${p}") 2> /dev/null; then
            echo "${p}"
            return
        fi
    done
    die "no free local port"
}

run_one() {
    local distro=$1 image work port qpid rc
    image=$(fetch_image "${distro}")
    work=$(mktemp -d "${TMP_PARENT}/spx-mw-vm.XXXXXX")
    # Everything this run creates is under ${work}, and the trap removes it.
    # shellcheck disable=SC2064
    trap "cleanup '${work}'" EXIT INT TERM

    build "${work}/stage"
    qemu-img create -q -f qcow2 -F qcow2 -b "${image}" "${work}/disk.qcow2" "${DISK_SIZE}"
    ssh-keygen -q -t ed25519 -N '' -f "${work}/id" -C "spx-mw-vm"
    cat > "${work}/user-data" << EOF
#cloud-config
users:
  - name: probe
    sudo: "ALL=(ALL) NOPASSWD:ALL"
    shell: /bin/bash
    ssh_authorized_keys:
      - $(cat "${work}/id.pub")
ssh_pwauth: false
EOF
    printf 'instance-id: spx-mw-%s\nlocal-hostname: spx-mw-vm\n' "${distro}" > "${work}/meta-data"
    cloud-localds "${work}/seed.img" "${work}/user-data" "${work}/meta-data"

    port=$(free_port)
    qemu-system-x86_64 -enable-kvm -cpu host -m "${MEM_MB}" -smp "${CPUS}" \
        -drive "file=${work}/disk.qcow2,if=virtio,format=qcow2" \
        -drive "file=${work}/seed.img,if=virtio,format=raw,readonly=on" \
        -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:${port}-:22" -device virtio-net-pci,netdev=n0 \
        -display none -serial "file:${work}/console.log" \
        -pidfile "${work}/qemu.pid" -daemonize
    qpid=$(cat "${work}/qemu.pid")
    echo "${distro}: VM pid ${qpid}, ssh on 127.0.0.1:${port}, files in ${work}"

    local -a SSH=(ssh -q -i "${work}/id" -p "${port}" -o StrictHostKeyChecking=no
        -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes -o ConnectTimeout=5 -o BatchMode=yes)
    local end=$((SECONDS + 300))
    until "${SSH[@]}" probe@127.0.0.1 true 2> /dev/null; do
        [ "${SECONDS}" -lt "${end}" ] || die "${distro}: the VM did not come up (see ${work}/console.log)"
        kill -0 "${qpid}" 2> /dev/null || die "${distro}: QEMU exited"
        sleep 3
    done
    "${SSH[@]}" probe@127.0.0.1 'cloud-init status --wait > /dev/null 2>&1 || true; mkdir -p /tmp/stage'
    scp -q -r -i "${work}/id" -P "${port}" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
        -o IdentitiesOnly=yes "${work}/stage/." probe@127.0.0.1:/tmp/stage/

    rc=0
    "${SSH[@]}" probe@127.0.0.1 'sudo bash /tmp/stage/test-migration-worker-vm-guest.sh /tmp/stage' \
        2>&1 | tee "${work}/guest.log" || rc=$?
    if [ -n "${MW_VM_RESULTS:-}" ]; then
        mkdir -p "${MW_VM_RESULTS}"
        cp "${work}/guest.log" "${MW_VM_RESULTS}/${distro}-guest.log"
    fi
    local result
    result=$(grep '^RESULT' "${work}/guest.log" || echo "RESULT none")
    "${SSH[@]}" probe@127.0.0.1 'sudo systemctl poweroff' 2> /dev/null || true
    cleanup "${work}"
    trap - EXIT INT TERM
    echo "${distro}: ${result}, exit ${rc}"
    return "${rc}"
}

# cleanup <work>: stop the VM and delete the overlay, seed, key and build.
cleanup() {
    local work=$1 pid
    [ -d "${work}" ] || return 0
    if [ -f "${work}/qemu.pid" ]; then
        pid=$(cat "${work}/qemu.pid")
        if kill -0 "${pid}" 2> /dev/null; then
            kill "${pid}" 2> /dev/null || true
            for _ in 1 2 3 4 5 6 7 8 9 10; do
                kill -0 "${pid}" 2> /dev/null || break
                sleep 1
            done
            kill -9 "${pid}" 2> /dev/null || true
        fi
    fi
    rm -rf "${work}"
}

main() {
    local target=${1:-all} d rc=0
    preflight
    case "${target}" in
        all) set -- ubuntu-24.04 debian-13 ;;
        ubuntu-24.04|debian-13) set -- "${target}" ;;
        *) die "usage: $0 [ubuntu-24.04|debian-13|all]" ;;
    esac
    for d in "$@"; do
        run_one "${d}" || rc=1
    done
    exit "${rc}"
}

main "$@"
