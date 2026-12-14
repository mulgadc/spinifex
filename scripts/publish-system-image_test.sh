#!/bin/bash
# publish-system-image_test.sh — a publish copies the live image pair to a new
# archive key before it overwrites it, and any archive failure stops the
# publish before the upload.
#
# A stub aws keeps the bucket as files; stub qemu-img and date replace the
# convert and the clock. No image is built and nothing reaches R2.
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PUBLISH="${SCRIPT_DIR}/publish-system-image.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- publish-system-image.sh"

BIN="$TMP/bin"
mkdir -p "$BIN"

# The bucket is $BUCKET_DIR/<key>. Each call is logged; STUB_FAIL_SHA_COPY
# makes the checksum copy fail, STUB_FAIL_SHA_PUT the checksum upload, and
# STUB_FAIL_HEAD every HEAD, with a 403.
cat > "$BIN/aws" <<'EOF'
#!/bin/bash
set -euo pipefail
echo "$*" >> "$STUB_LOG"
not_found() { echo "An error occurred (404) when calling the HeadObject operation: Not Found" >&2; exit 254; }
key_of() { sed 's|^s3://[^/]*/||' <<<"$1"; }
args=()
while [[ $# -gt 0 ]]; do
    case "$1" in
        --endpoint-url) shift 2 ;;
        --bucket) shift 2 ;;
        --key) key="$2"; shift 2 ;;
        --copy-source) src="$(cut -d/ -f2- <<<"$2")"; shift 2 ;;
        *) args+=("$1"); shift ;;
    esac
done
case "${args[0]} ${args[1]}" in
    "s3api head-object")
        if [[ -n "${STUB_FAIL_HEAD:-}" ]]; then
            echo "An error occurred (403) when calling the HeadObject operation: Forbidden" >&2; exit 254
        fi
        [[ -f "$BUCKET_DIR/$key" ]] || not_found ;;
    "s3api copy-object")
        if [[ -n "${STUB_FAIL_SHA_COPY:-}" && "$key" == *.sha256 ]]; then
            echo "copy failed" >&2; exit 1
        fi
        mkdir -p "$(dirname "$BUCKET_DIR/$key")"
        cp "$BUCKET_DIR/$src" "$BUCKET_DIR/$key"
        echo "COPY $key" >> "$STUB_LOG" ;;
    "s3 cp")
        from="${args[2]}" to="${args[3]}"
        if [[ "$to" == "-" ]]; then
            [[ -f "$BUCKET_DIR/$(key_of "$from")" ]] || { echo "fatal error: (404)" >&2; exit 1; }
            cat "$BUCKET_DIR/$(key_of "$from")"
        else
            mkdir -p "$(dirname "$BUCKET_DIR/$(key_of "$to")")"
            if [[ -n "${STUB_FAIL_SHA_PUT:-}" && "$to" == *.sha256 ]]; then
                echo "upload failed" >&2; exit 1
            fi
            cp "$from" "$BUCKET_DIR/$(key_of "$to")"
            echo "PUT $(key_of "$to")" >> "$STUB_LOG"
        fi ;;
    *) echo "stub aws: unexpected call: ${args[*]}" >&2; exit 2 ;;
esac
EOF

cat > "$BIN/qemu-img" <<'EOF'
#!/bin/bash
# qemu-img convert -c -f raw -O qcow2 <in> <out>
cp "${@: -2:1}" "${@: -1}"
EOF

cat > "$BIN/date" <<'EOF'
#!/bin/bash
cat "$STUB_NOW"
EOF
chmod +x "$BIN"/*

export SYSTEM_IMAGE_BUILD_DIR="$TMP/build"
export R2_ENDPOINT="https://r2.invalid" AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test
export R2_BUCKET=bucket
export STUB_NOW="$TMP/now"
MANIFEST="$TMP/test.conf"
echo 'IMAGE_NAME=testimg' > "$MANIFEST"
mkdir -p "$SYSTEM_IMAGE_BUILD_DIR/testimg-image-build"
RAW="$SYSTEM_IMAGE_BUILD_DIR/testimg-image-build/testimg-alpine.raw"
# The publish names the object for the host architecture.
case "$(uname -m)" in
    aarch64) ARCH=arm64 ;;
    *) ARCH=x86_64 ;;
esac
LIVE="system-ami/testimg-${ARCH}.qcow2"

# reset <case> — an empty bucket and log for one case.
reset() {
    export BUCKET_DIR="$TMP/$1/bucket" STUB_LOG="$TMP/$1/log"
    mkdir -p "$BUCKET_DIR"
    : > "$STUB_LOG"
}

# publish <image bytes> <stamp> — publish an image with that content at that time.
publish() {
    echo "$1" > "$RAW"
    echo "$2" > "$STUB_NOW"
    PATH="$BIN:$PATH" bash "$PUBLISH" "$MANIFEST" > "$TMP/out" 2>&1
}

hash_of() { sha256sum <<<"$1" | cut -d' ' -f1; }
puts() { grep -c '^PUT ' "$STUB_LOG" || true; }
# writes_after <line> — archive copies and uploads logged after that line.
writes_after() { tail -n +"$(($1 + 1))" "$STUB_LOG" | grep -c -E '^(COPY|PUT) ' || true; }
archives() { find "$BUCKET_DIR/system-ami/archive" -name '*.qcow2' 2>/dev/null | wc -l; }

# --- No live object: publish with no archive ---
reset first
if publish image-a 20261211T000000Z && [[ "$(archives)" -eq 0 ]] \
    && [[ "$(cat "$BUCKET_DIR/$LIVE")" == image-a ]]; then
    pass "a first publish uploads with no archive"
else
    fail "a first publish uploads with no archive"; cat "$TMP/out"
fi

# --- Live object: archive under the stamp and live hash, then upload in order ---
publish image-b 20261211T000100Z || true
key="$BUCKET_DIR/system-ami/archive/testimg-${ARCH}-20261211T000100Z-$(hash_of image-a | cut -c1-12).qcow2"
if [[ -f "$key" && "$(cat "$key")" == image-a ]] \
    && (cd "$(dirname "$key")" && sha256sum -c --quiet <(sed "s|testimg-${ARCH}.qcow2|$(basename "$key")|" "$key.sha256"))
then
    pass "the live pair is archived under its stamp and hash, and the archive verifies"
else
    fail "the live pair is archived under its stamp and hash, and the archive verifies"; cat "$TMP/out"
fi
order="$(grep -E '^(COPY|PUT) ' "$STUB_LOG" | tail -4 | sed 's|archive/.*\.qcow2|archive|' | tr '\n' '|')"
if [[ "$order" == "COPY system-ami/archive|COPY system-ami/archive.sha256|PUT system-ami/testimg-${ARCH}.qcow2|PUT system-ami/testimg-${ARCH}.qcow2.sha256|" ]]; then
    pass "the archive runs before the image upload, and the image before its checksum"
else
    fail "the archive runs before the image upload, and the image before its checksum: $order"
fi

# --- A later run gets a second key ---
publish image-c 20261211T000200Z || true
if [[ "$(archives)" -eq 2 && "$(cat "$BUCKET_DIR/$LIVE")" == image-c ]]; then
    pass "two runs in sequence use two archive keys"
else
    fail "two runs in sequence use two archive keys"
fi

# --- A retry after a failed checksum upload keeps the good archive ---
# The image upload lands and its checksum upload fails, so the live pair is
# the new image with the old checksum. A retry in the same second derives the
# same archive key and must stop rather than copy the new image over it.
reset retry
publish image-a 20261211T000000Z
STUB_FAIL_SHA_PUT=1 publish image-b 20261211T000100Z || true
key="$BUCKET_DIR/system-ami/archive/testimg-${ARCH}-20261211T000100Z-$(hash_of image-a | cut -c1-12).qcow2"
mark="$(wc -l < "$STUB_LOG")"
if publish image-b 20261211T000100Z; then
    fail "a retry in the same second stops the publish"
elif [[ "$(writes_after "$mark")" -eq 0 && "$(cat "$key")" == image-a ]]; then
    pass "a retry in the same second stops and keeps the good archive"
else
    fail "a retry in the same second stops and keeps the good archive"
fi

# --- A failed checksum copy stops the publish ---
reset shacopy
publish image-a 20261211T000000Z
before="$(puts)"
if STUB_FAIL_SHA_COPY=1 publish image-b 20261211T000100Z; then
    fail "a failed checksum copy stops the publish"
elif [[ "$(puts)" -eq "$before" && "$(cat "$BUCKET_DIR/$LIVE")" == image-a ]]; then
    pass "a failed checksum copy stops the publish before the upload"
else
    fail "a failed checksum copy stops the publish before the upload"
fi

# --- A HEAD error other than 404 stops the publish ---
reset head403
publish image-a 20261211T000000Z
before="$(puts)"
if STUB_FAIL_HEAD=1 publish image-b 20261211T000100Z; then
    fail "a HEAD error stops the publish"
elif [[ "$(puts)" -eq "$before" && "$(cat "$BUCKET_DIR/$LIVE")" == image-a ]]; then
    pass "a HEAD error other than 404 stops the publish before the upload"
else
    fail "a HEAD error other than 404 stops the publish before the upload"
fi

# --- A live image with no checksum stops the publish ---
reset orphan
publish image-a 20261211T000000Z
rm "$BUCKET_DIR/$LIVE.sha256"
before="$(puts)"
if publish image-b 20261211T000100Z; then
    fail "a live image with no checksum stops the publish"
elif [[ "$(puts)" -eq "$before" && "$(archives)" -eq 0 ]]; then
    pass "a live image with no checksum stops the publish before any copy"
else
    fail "a live image with no checksum stops the publish before any copy"
fi

[[ "$fails" -eq 0 ]] || { echo "  $fails failure(s)"; exit 1; }
