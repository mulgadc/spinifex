#!/bin/bash
# build-spark-archive.sh — EXPERIMENT. Build the linux/arm64 install archive
# for a DGX Spark from this clean Spinifex tree and the pinned Viperblock
# release. The archive has the layout of build/Dockerfile.distro, which is
# what setup.sh installs from INSTALL_SPINIFEX_TARBALL.
#
# The two ELF files are cross-compiled in the release builder image (amd64)
# with Debian's aarch64 cross compiler, so the host needs only docker: no
# arm64 emulation, no host packages.
#
# Usage: build-spark-archive.sh <viperblock checkout> <new output dir>
set -euo pipefail

VIPERBLOCK_PIN=6ac0cd50f30eb2a6052bdad859920a65981e8bd3 # v1.25.0
BUILDER_IMAGE=golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea
GLIBC_CEILING=2.34

fail() {
    echo "ERROR: $*" >&2
    exit 1
}

# require_clean <repo> — refuse a tree with any change, tracked or not,
# because an untracked source file would be compiled into the archive.
require_clean() {
    [ -z "$(git -C "$1" status --porcelain)" ] || fail "$1 has uncommitted or untracked files"
}

# require_viperblock_pin <checkout>
require_viperblock_pin() {
    local head
    head=$(git -C "$1" rev-parse HEAD) || fail "$1 is not a git checkout"
    [ "$head" = "$VIPERBLOCK_PIN" ] || fail "viperblock checkout $1 is at $head, not the pinned $VIPERBLOCK_PIN"
}

# verify_elf <file> <expected vcs.revision> — the file must be a 64-bit
# AArch64 ELF built for linux/arm64 from an unmodified tree at that revision.
verify_elf() {
    local f=$1 rev=$2 info
    [ -s "$f" ] || fail "$f is missing or empty"
    readelf -h "$f" 2> /dev/null | grep -Eq 'Class:[[:space:]]+ELF64' || fail "$f is not a 64-bit ELF file"
    readelf -h "$f" | grep -Eq 'Machine:[[:space:]]+AArch64' || fail "$f is not an AArch64 ELF file"
    info=$(go version -m "$f") || fail "$f has no Go build information"
    grep -Eq '^[[:space:]]+build[[:space:]]+GOARCH=arm64$' <<< "$info" || fail "$f was not built with GOARCH=arm64"
    grep -Eq '^[[:space:]]+build[[:space:]]+GOOS=linux$' <<< "$info" || fail "$f was not built with GOOS=linux"
    grep -Eq "^[[:space:]]+build[[:space:]]+vcs.revision=$rev\$" <<< "$info" || fail "$f was not built from revision $rev"
    grep -Eq '^[[:space:]]+build[[:space:]]+vcs.modified=false$' <<< "$info" || fail "$f was built from a modified tree"
}

# stage_layout <spinifex tree> <bin dir> <staging dir> — the file set of
# build/Dockerfile.distro, with no microvm images (the arm64 release has none).
stage_layout() {
    local src=$1 bin=$2 st=$3
    install -m 0755 "$bin/spx" "$st/spx"
    install -m 0755 "$bin/nbdkit-viperblock-plugin.so" "$st/nbdkit-viperblock-plugin.so"
    cp "$src/scripts/setup.sh" "$src/scripts/setup-ovn.sh" "$st/"
    (cd "$src/scripts" && cp install-node.sh smoke-test.sh node-reset.sh uninstall-spx.sh "$st/")
    mkdir -p "$st/udev" "$st/lib" "$st/systemd" "$st/scripts"
    cp "$src/build/udev/"* "$st/udev/"
    cp -r "$src/build/ocibsd" "$st/ocibsd"
    cp "$src/scripts/lib/distro.sh" "$st/lib/distro.sh"
    cp "$src/build/systemd/"* "$st/systemd/"
    cp "$src/build/scripts/"* "$st/scripts/"
    cp "$src/build/logrotate/spinifex" "$st/logrotate-spinifex"
}

# The container builds the two ELF files into /out and checks their glibc
# ceiling with the cross objdump. Go modules come from the host cache first.
container_build() {
    cat << 'EOF'
set -euo pipefail
dpkg --add-architecture arm64
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
    gcc-aarch64-linux-gnu libc6-dev-arm64-cross nbdkit-plugin-dev:arm64 pkg-config > /dev/null
export GOOS=linux GOARCH=arm64 CGO_ENABLED=1 CC=aarch64-linux-gnu-gcc GOFIPS140=v1.0.0 GOWORK=off
export PKG_CONFIG_LIBDIR=/usr/lib/aarch64-linux-gnu/pkgconfig:/usr/share/pkgconfig
export GOPROXY=file:///hostmod/cache/download,https://proxy.golang.org GOFLAGS=-modcacherw
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'
cd "$SPINIFEX_SRC"
go build -ldflags "-s -w \
    -X github.com/mulgadc/spinifex/spinifex/operator/cli.Version=${VERSION} \
    -X github.com/mulgadc/spinifex/spinifex/operator/cli.Commit=${COMMIT}" \
    -o /out/spx ./cmd/spinifex
cd "$VIPERBLOCK_SRC/nbd"
go build -buildmode=c-shared -o /out/nbdkit-viperblock-plugin.so .
rm -f /out/nbdkit-viperblock-plugin.h
mkdir -p /tmp/xbin && ln -s "$(command -v aarch64-linux-gnu-objdump)" /tmp/xbin/objdump
PATH=/tmp/xbin:$PATH "$SPINIFEX_SRC/scripts/check-glibc-ceiling.sh" "$GLIBC_CEILING" /out/spx /out/nbdkit-viperblock-plugin.so
go version > /out/go-version.txt
chown -R "$HOST_UID:$HOST_GID" /out
EOF
}

main() {
    [ $# -eq 2 ] || fail "usage: $0 <viperblock checkout> <new output dir>"
    command -v docker > /dev/null || fail "docker is required"
    command -v readelf > /dev/null || fail "readelf is required"
    command -v go > /dev/null || fail "go is required to read Go build information"
    [ -d "$1" ] || fail "viperblock checkout $1 does not exist"
    [ ! -e "$2" ] || fail "$2 exists; give a new output path"

    local spinifex_src viperblock_src out version commit spinifex_rev
    spinifex_src=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
    viperblock_src=$(cd "$1" && pwd)
    require_viperblock_pin "$viperblock_src"
    require_clean "$spinifex_src"
    require_clean "$viperblock_src"

    version=$(git -C "$spinifex_src" describe --tags --always --dirty --exclude '*-dev')
    commit=$(git -C "$spinifex_src" rev-parse --short HEAD)
    spinifex_rev=$(git -C "$spinifex_src" rev-parse HEAD)

    mkdir -p "$2"
    out=$(cd "$2" && pwd)
    mkdir "$out/bin" "$out/staging"

    local -a mounts=()
    local repo common
    for repo in "$spinifex_src" "$viperblock_src"; do
        common=$(cd "$repo" && cd "$(git rev-parse --git-common-dir)" && pwd)
        mounts+=(-v "$repo:$repo:ro" -v "$common:$common:ro")
    done

    echo "=== Cross-building spx $version and the nbdkit plugin for linux/arm64 ==="
    container_build | docker run --rm -i --platform linux/amd64 \
        "${mounts[@]}" \
        -v "$(go env GOMODCACHE):/hostmod:ro" \
        -v "$out/bin:/out" \
        -e SPINIFEX_SRC="$spinifex_src" -e VIPERBLOCK_SRC="$viperblock_src" \
        -e VERSION="$version" -e COMMIT="$commit" -e GLIBC_CEILING="$GLIBC_CEILING" \
        -e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" \
        "$BUILDER_IMAGE" bash -s

    verify_elf "$out/bin/spx" "$spinifex_rev"
    verify_elf "$out/bin/nbdkit-viperblock-plugin.so" "$VIPERBLOCK_PIN"

    echo "=== Assembling archive ==="
    stage_layout "$spinifex_src" "$out/bin" "$out/staging"
    local name="spinifex-$version-linux-arm64.tar.gz"
    tar -czf "$out/$name" -C "$out/staging" .
    (cd "$out" && sha256sum "$name" > "$name.sha256")

    {
        echo "spinifex: $spinifex_rev ($version)"
        echo "viperblock: $VIPERBLOCK_PIN"
        echo "builder image: $BUILDER_IMAGE"
        echo "toolchain: $(cat "$out/bin/go-version.txt")"
        echo "glibc ceiling: GLIBC_$GLIBC_CEILING"
        for f in spx nbdkit-viperblock-plugin.so; do
            echo
            echo "## $f"
            (cd "$out/bin" && sha256sum "$f")
            echo "go build ID: $(go tool buildid "$out/bin/$f")"
            readelf -n "$out/bin/$f" | sed -n 's/^[[:space:]]*Build ID: /GNU build ID: /p'
            readelf -h "$out/bin/$f" | grep -E 'Class|Machine|Type:'
            go version -m "$out/bin/$f"
        done
        echo
        echo "## archive"
        cat "$out/$name.sha256"
        tar -tzvf "$out/$name"
    } > "$out/BUILDINFO.txt"
    rm -rf "$out/staging"
    echo "Archive: $out/$name"
    cat "$out/$name.sha256"
}

if [ "${SPARK_ARCHIVE_LIB_ONLY:-0}" != 1 ]; then
    main "$@"
fi
