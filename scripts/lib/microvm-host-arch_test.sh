#!/bin/bash
# microvm-host-arch_test.sh: the microVM build maps the host architecture to
# the Alpine arch and container platform, and refuses any other host.
set -eu

LIB="$(cd "$(dirname "$0")" && pwd)/microvm-image.sh"
fail=0

# Run the mapper alone, without sourcing the library and its host check.
run() {
    bash -c "$(sed -n '/^microvm_host_arch() {/,/^}/p' "$LIB")"'
        microvm_host_arch "$1" && echo "$MICROVM_APK_ARCH $MICROVM_PLATFORM"' _ "$1"
}

check() {
    if [ "$2" = "$3" ]; then
        echo "  ok   - $1"
    else
        echo "  FAIL - $1: got '$2', want '$3'"
        fail=1
    fi
}

check "x86_64 builds x86_64 for linux/amd64" "$(run x86_64)" "x86_64 linux/amd64"
check "aarch64 builds aarch64 for linux/arm64" "$(run aarch64)" "aarch64 linux/arm64"
if out=$(run riscv64 2>&1); then
    check "riscv64 is refused" "accepted: $out" "refused"
else
    check "riscv64 is refused" "refused" "refused"
fi

exit "$fail"
