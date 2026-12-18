#!/bin/sh
set -eu

# setup.sh marks the allow-listed extensions trusted in the image. Runs that
# block against a scratch extension directory: the flag is set once, other
# control files are left alone, and a missing allow-listed file fails the build.

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "${WORK}"' EXIT
BLOCK="${WORK}/block.sh"
sed -n '/^# BEGIN trusted-extensions$/,/^# END trusted-extensions$/p' "${SCRIPT_DIR}/setup.sh" > "${BLOCK}"
[ -s "${BLOCK}" ] || { echo "FAIL: setup.sh has no trusted-extensions block" >&2; exit 1; }

failed=0
fail() { echo "FAIL: $1" >&2; failed=1; }

EXT="${WORK}/ext"
mkdir -p "${EXT}"
printf "comment = 'vector'\nrelocatable = true\ntrusted = false\n" > "${EXT}/vector.control"
printf "comment = 'adminpack'\n" > "${EXT}/adminpack.control"
PG_EXTENSION_DIR="${EXT}" sh "${BLOCK}" || fail "the block failed with the control file present"
PG_EXTENSION_DIR="${EXT}" sh "${BLOCK}" || fail "a second run failed"
[ "$(grep -c '^trusted' "${EXT}/vector.control")" = 1 ] || fail "vector.control does not have exactly one trusted line"
grep -qx 'trusted = true' "${EXT}/vector.control" || fail "vector is not trusted"
grep -q 'trusted' "${EXT}/adminpack.control" && fail "an extension outside the allow-list was changed"

rm "${EXT}/vector.control"
if PG_EXTENSION_DIR="${EXT}" sh "${BLOCK}" > /dev/null 2>&1; then
    fail "a missing vector.control did not fail the build"
fi

[ "${failed}" = 0 ] || exit 1
echo "rds-trusted-extensions: all tests passed"
