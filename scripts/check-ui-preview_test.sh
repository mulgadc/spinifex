#!/bin/sh
# check-ui-preview_test.sh — tests for the console preview guard.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
CHECK="$SCRIPT_DIR/check-ui-preview.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- check-ui-preview.sh"

mkdir -p "$TMP/clean/assets" "$TMP/marked" "$TMP/unmarked/assets"
echo 'console.log("default")' >"$TMP/clean/assets/index.js"
touch "$TMP/marked/PREVIEW-BUILD"
echo 'el.setAttribute("data-area", "spinifex-migration-area")' >"$TMP/unmarked/assets/register.js"

if "$CHECK" "$TMP/clean" 2>/dev/null; then pass "a default dist passes"; else fail "a default dist fails"; fi
if "$CHECK" "$TMP/missing" 2>/dev/null; then pass "a missing dist passes"; else fail "a missing dist fails"; fi
if "$CHECK" "$TMP/marked" 2>/dev/null; then fail "a marked preview passes"; else pass "a marked preview fails"; fi
if "$CHECK" "$TMP/unmarked" 2>/dev/null; then fail "a preview without its marker passes"; else pass "a preview without its marker fails"; fi
if SPINIFEXUI_ALLOW_PREVIEW=true "$CHECK" "$TMP/unmarked" 2>/dev/null; then pass "the opt-in allows a preview"; else fail "the opt-in refuses a preview"; fi

[ "$fails" = 0 ]
