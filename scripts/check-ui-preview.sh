#!/bin/sh
# check-ui-preview.sh — fail when a console dist/ holds the Migrate from AWS
# preview, so a preview never reaches a binary that embeds the console. It
# reads the marker and the bundle, so an interrupted build is still caught.
#
# Usage: scripts/check-ui-preview.sh <dist dir>
# SPINIFEXUI_ALLOW_PREVIEW=true allows the preview (the Ansible opt-in build).
set -eu

if [ $# -ne 1 ]; then
    echo "usage: $0 <dist dir>" >&2
    exit 2
fi
dist=$1

# The mock client's storage key: present only in a flag-on bundle.
SENTINEL=spinifex-migration-mock

if [ "${SPINIFEXUI_ALLOW_PREVIEW:-}" = true ]; then
    exit 0
fi

if [ -f "$dist/PREVIEW-BUILD" ]; then
    echo "ERROR: $dist/PREVIEW-BUILD is present: dist/ holds a preview UI build." >&2
    found=1
elif [ -d "$dist" ] && grep -rlqF "$SENTINEL" "$dist"; then
    echo "ERROR: $dist holds the Migrate from AWS preview code ($SENTINEL)." >&2
    found=1
else
    found=0
fi

if [ "$found" = 1 ]; then
    echo "Run 'pnpm build' in the frontend directory without VITE_FEATURE_AWS_MIGRATION first." >&2
    exit 1
fi
