#!/usr/bin/env bash
# run_test.sh: drive run.sh against fake-incus and fake-probe through the
# success path, workload, attach, negative-control and cleanup failures.
# The expect expressions read rc and calls through eval.
# shellcheck disable=SC2034
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
runner=$here/../run.sh
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }
expect() { if eval "$2"; then pass "$1"; else fail "$1"; fi; }

mkdir -p "$TMP/bin"
cp "$here/fake-incus" "$TMP/bin/incus"
printf '#!/bin/sh\necho "fake nvidia-smi $*"\n' >"$TMP/bin/nvidia-smi"
printf '#!/bin/sh\necho "cli-version: 1.17-fake"\n' >"$TMP/bin/nvidia-container-cli"
chmod +x "$TMP/bin"/*

# scenario NAME [run.sh args...]: fresh state with a foreign instance, then
# run. Sets rc, out (evidence dir) and st (fake state).
scenario() {
  local name=$1
  shift
  st=$TMP/$name/state out=$TMP/$name/out
  mkdir -p "$st/inst/keepme/cfg" "$st/inst/keepme/dev"
  echo Running >"$st/inst/keepme/status"
  echo other-run >"$st/inst/keepme/cfg/user.gb10spike.run"
  echo "-- $name"
  PATH=$TMP/bin:$PATH FAKE_STATE=$st FAKE_IMAGE=noble-arm64 FAKE_POOL=lab FAKE_GPU=${FAKE_GPU:-1} \
    RUN_ID=${RUN_ID:-t1} "$runner" --image noble-arm64 --pool lab --gpu id=0 \
    --probe "$here/fake-probe" --out "$out" --ready-timeout 5 --probe-timeout 3 "$@" \
    >"$TMP/$name.log" 2>&1
  rc=$?
}
row() { awk -F'\t' -v c="$1" '$1 == c { print $2 }' "$out/summary.tsv"; }
left() { find "$st/inst" -mindepth 1 -maxdepth 1 -name 'gb10spike-*' | wc -l; }
keepme_ok() { [ -d "$st/inst/keepme" ] && ! grep -q ' keepme' "$st/calls.log"; }

scenario success --project spike
expect "exit 0" '[ "$rc" = 0 ]'
for c in host-probe launch:gb10spike-t1-a guest-gpu guest-no-gpu guest-gpu-fresh; do
  expect "$c passes" '[ "$(row "$c")" = pass ]'
done
expect "negative control names the CUDA error" 'grep -q "cudaErrorNoDevice" "$out/summary.tsv"'
expect "no owned guest left" '[ "$(left)" = 0 ]'
expect "foreign instance untouched" keepme_ok
expect "every call names the project" '! grep -v "^--project spike " "$st/calls.log" | grep -q .'
expect "no profile or project change" '! grep -Eq " (profile|project) " "$st/calls.log"'
expect "guests are unprivileged, profile-free, nvidia.runtime" \
  '[ "$(grep -c " init local:noble-arm64 local:gb10spike-t1-[anb] --no-profiles --storage lab -c security.privileged=false -c nvidia.runtime=true -c user.gb10spike.run=t1" "$st/calls.log")" = 3 ]'
expect "GPU attached to two guests only" '[ "$(grep -c " device add .* gputype=physical id=0$" "$st/calls.log")" = 2 ]'
expect "first guest deleted before fresh guest" \
  'awk "/delete local:gb10spike-t1-a/{d=NR} /init .* local:gb10spike-t1-b/{i=NR} END{exit !(d && i && d < i)}" "$st/calls.log"'
expect "host evidence recorded" 'grep -q "fake nvidia-smi" "$out/host-env.txt"'
expect "every resource names the local remote" '! grep -q unanchored "$TMP/success.log"'

# A second run into the same evidence directory is refused before any change.
cp "$out/summary.tsv" "$TMP/summary.before"
calls=$(wc -l <"$st/calls.log")
PATH=$TMP/bin:$PATH FAKE_STATE=$st FAKE_IMAGE=noble-arm64 FAKE_POOL=lab FAKE_GPU=1 RUN_ID=t2 \
  "$runner" --image noble-arm64 --pool lab --gpu id=0 --probe "$here/fake-probe" --out "$out" \
  >"$TMP/reuse.log" 2>&1
rc=$?
expect "reused --out refused" '[ "$rc" = 2 ] && grep -q "already exists" "$TMP/reuse.log"'
expect "earlier evidence intact, no Incus call" \
  'cmp -s "$out/summary.tsv" "$TMP/summary.before" && [ "$(wc -l <"$st/calls.log")" = "$calls" ]'

FAKE_GUEST_MODE=wrong scenario workload-fail
expect "workload failure exits 1" '[ "$rc" = 1 ]'
expect "guest-gpu fails on result" '[ "$(row guest-gpu)" = fail ] && grep -q result_mismatch "$out/summary.tsv"'
expect "workload failure cleans up" '[ "$(left)" = 0 ] && keepme_ok'

FAKE_FAIL=attach:-a scenario attach-fail
expect "attach failure exits 1" '[ "$rc" = 1 ]'
expect "attach failure recorded" 'grep -q "attach failed.*no matching GPU" "$out/summary.tsv"'
expect "unattached guest deleted" '[ "$(row cleanup:gb10spike-t1-a)" = pass ] && [ "$(left)" = 0 ] && keepme_ok'

FAKE_FAIL=init-partial:-n scenario partial-create
expect "partial create exits 1" '[ "$rc" = 1 ]'
expect "partially created guest deleted" '[ "$(row cleanup:gb10spike-t1-n)" = pass ] && [ "$(left)" = 0 ]'

FAKE_GUEST_MODE=nogpu-crash scenario negative-crash
expect "crash in negative control exits 1" '[ "$rc" = 1 ]'
expect "crash is named" 'grep -q "guest-no-gpu.*crash or timeout, exit 139" "$out/summary.tsv"'
expect "crash cleans up" '[ "$(left)" = 0 ]'

FAKE_GUEST_MODE=nogpu-hang scenario negative-hang
expect "hang is bounded" 'grep -q "guest-no-gpu.*crash or timeout, exit 124" "$out/summary.tsv"'
expect "hang cleans up" '[ "$(left)" = 0 ]'

FAKE_FAIL=stop:-a scenario stop-fail
expect "failed stop ends the run" '[ "$rc" = 1 ] && [ "$(row stop:gb10spike-t1-a)" = fail ]'
expect "no later guest after failed stop" '! grep -Eq "(^| )init .*gb10spike-t1-(n|b)" "$st/calls.log"'
expect "failed-stop guest removed by cleanup" '[ "$(row cleanup:gb10spike-t1-a)" = pass ] && [ "$(left)" = 0 ]'

# Ownership lookup fails after the first GPU probe: no later guest starts
# and the guest is not deleted on a guess.
FAKE_FAIL=config-get:-a scenario owner-lost
expect "lost ownership ends the run" '[ "$rc" = 3 ] && [ "$(row guest-gpu)" = pass ]'
expect "lost ownership reported" 'grep -q "stop:gb10spike-t1-a.*fail.*cannot read run key" "$out/summary.tsv"'
expect "no later guest after lost ownership" '! grep -Eq "(^| )init .*gb10spike-t1-(n|b)" "$st/calls.log"'
expect "unconfirmed guest neither stopped nor deleted" \
  '[ -d "$st/inst/gb10spike-t1-a" ] && ! grep -Eq "(stop|delete).*gb10spike-t1-a" "$st/calls.log"'

FAKE_HOST_MODE=empty FAKE_GUEST_MODE=empty scenario empty-output
expect "empty zero-exit output fails the host check" \
  '[ "$rc" = 1 ] && [ "$(row host-probe)" = fail ] && ! grep -Eq "(^| )init " "$st/calls.log"'

FAKE_GUEST_MODE=status-not-pass scenario guest-status
expect "zero exit without pass status fails the guest check" '[ "$rc" = 1 ] && [ "$(row guest-gpu)" = fail ]'

FAKE_FAIL=delete:-a scenario cleanup-fail
expect "cleanup failure exits 3" '[ "$rc" = 3 ]'
expect "cleanup failure surfaced" 'grep -q "cleanup:gb10spike-t1-a.*fail.*delete failed" "$out/summary.tsv"'
expect "failed guest left for the operator, no later guest" \
  '[ "$(left)" = 1 ] && [ -d "$st/inst/gb10spike-t1-a" ] && ! grep -Eq "(^| )init .*gb10spike-t1-(n|b)" "$st/calls.log"'

FAKE_FAIL=info-error:-b scenario cleanup-unknown
expect "uninspectable guest exits 3" '[ "$rc" = 3 ] && grep -q "cleanup:gb10spike-t1-b.*cannot inspect" "$out/summary.tsv"'

# A same-named instance from elsewhere is reported and left alone.
mkdir -p "$TMP/collide/state/inst/gb10spike-t1-a/cfg"
echo Running >"$TMP/collide/state/inst/gb10spike-t1-a/status"
echo other-run >"$TMP/collide/state/inst/gb10spike-t1-a/cfg/user.gb10spike.run"
scenario collide
expect "name collision fails" '[ "$rc" = 1 ] && grep -q "already exists; not touched" "$out/summary.tsv"'
expect "colliding instance untouched" \
  '[ -d "$st/inst/gb10spike-t1-a" ] && ! grep -Eq "(stop|delete|device add).*gb10spike-t1-a" "$st/calls.log"'

FAKE_GPU=0 scenario host-no-gpu
expect "host without GPU exits 1 before any guest" '[ "$rc" = 1 ] && ! grep -Eq "(^| )init " "$st/calls.log"'

scenario no-image --image missing
expect "missing image is a preflight failure" '[ "$rc" = 2 ] && ! grep -Eq "(^| )init " "$st/calls.log"'
scenario remote-image --image images:ubuntu/24.04
expect "remote image refused" '[ "$rc" = 2 ] && grep -q "must be a local image" "$TMP/remote-image.log"'
scenario bad-selector --gpu id=0,uid=0
expect "selector cannot set uid" '[ "$rc" = 2 ] && grep -q "not allowed: uid=0" "$TMP/bad-selector.log"'
scenario no-pool --pool other
expect "missing pool is a preflight failure" '[ "$rc" = 2 ]'

echo
[ "$fails" = 0 ] && echo "run_test: all passed" || echo "run_test: $fails failed"
[ "$fails" = 0 ]
