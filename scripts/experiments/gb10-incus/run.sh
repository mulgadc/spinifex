#!/usr/bin/env bash
# run.sh: run gb10-probe on the host, in an unprivileged Incus container with
# the selected GPU, in one without it, and in a fresh container. It creates
# and deletes only its own containers, and changes no profile or project.
set -uo pipefail

usage() {
  cat >&2 <<'EOF'
usage: run.sh --image IMAGE --pool POOL --gpu SELECTOR --probe PATH [options]

required:
  --image IMAGE     local Incus image alias or fingerprint (no remote: prefix)
  --pool POOL       existing storage pool for the container root disks
  --gpu SELECTOR    physical GPU match, for example id=0, pci=000f:01:00.0,
                    or vendorid=10de,productid=2e12
  --probe PATH      gb10-probe binary built for this host architecture

options:
  --project NAME    existing Incus project (default: the client's current one)
  --expect-cc X.Y   compute capability the probe requires (default: 12.1)
  --nvidia-runtime true|false
                    pass host NVIDIA libraries into the guests (default: true)
  --guest-memory SIZE
                    limits.memory for each guest (default: unset)
  --out DIR         evidence directory (default: ./runs/<run-id>)
  --op-timeout S    limit for one Incus operation (default: 120)
  --ready-timeout S limit for a guest to accept exec (default: 180)
  --probe-timeout S limit for one probe run (default: 120)

exit status: 0 all checks passed, 1 a check failed, 2 usage or preflight
failure, 3 cleanup failed (checks may also have failed; see summary.tsv).
EOF
  exit 2
}

INCUS=${INCUS:-incus}
image='' pool='' gpu='' probe='' project='' out=''
expect_cc=12.1 nv_runtime=true guest_mem=''
op_timeout=120 ready_timeout=180 probe_timeout=120
while [ $# -gt 0 ]; do
  case "$1" in
  --image) image=${2-}; shift 2 || usage ;;
  --pool) pool=${2-}; shift 2 || usage ;;
  --gpu) gpu=${2-}; shift 2 || usage ;;
  --probe) probe=${2-}; shift 2 || usage ;;
  --project) project=${2-}; shift 2 || usage ;;
  --expect-cc) expect_cc=${2-}; shift 2 || usage ;;
  --nvidia-runtime) nv_runtime=${2-}; shift 2 || usage ;;
  --guest-memory) guest_mem=${2-}; shift 2 || usage ;;
  --out) out=${2-}; shift 2 || usage ;;
  --op-timeout) op_timeout=${2-}; shift 2 || usage ;;
  --ready-timeout) ready_timeout=${2-}; shift 2 || usage ;;
  --probe-timeout) probe_timeout=${2-}; shift 2 || usage ;;
  -h | --help) usage ;;
  *) echo "run: unknown argument: $1" >&2; usage ;;
  esac
done

die() { echo "run: $*" >&2; exit 2; }
[ -n "$image" ] && [ -n "$pool" ] && [ -n "$gpu" ] && [ -n "$probe" ] || usage
case "$image" in *:*) die "--image must be a local image, not $image" ;; esac
[[ "$expect_cc" =~ ^[0-9]+\.[0-9]+$ ]] || die "--expect-cc must be MAJOR.MINOR"
[[ "$nv_runtime" =~ ^(true|false)$ ]] || die "--nvidia-runtime must be true or false"
for t in "$op_timeout" "$ready_timeout" "$probe_timeout"; do
  [[ "$t" =~ ^[1-9][0-9]*$ ]] || die "timeouts must be positive integers"
done
[ -f "$probe" ] && [ -x "$probe" ] || die "--probe is not an executable file: $probe"

# Only the physical GPU match keys are accepted, so the selector cannot set
# uid, gid, mode or another device option.
gpu_args=()
IFS=, read -r -a sel <<<"$gpu"
for kv in "${sel[@]}"; do
  [[ "$kv" =~ ^(id|pci|vendorid|productid)=[0-9A-Za-z.:]+$ ]] ||
    die "--gpu entry not allowed: $kv (use id, pci, vendorid, productid)"
  gpu_args+=("$kv")
done

run_id=${RUN_ID:-$(date -u +%Y%m%dT%H%M%SZ)-$$}
[[ "$run_id" =~ ^[0-9A-Za-z-]+$ ]] || die "RUN_ID may hold only letters, digits and -"
prefix=gb10spike-$(printf '%s' "$run_id" | tr -cd '0-9a-z' | tail -c 12)
out=${out:-./runs/$run_id}
# A fresh directory keeps the evidence of an earlier run intact.
[ -e "$out" ] && die "--out already exists: $out"
mkdir -p "$(dirname -- "$out")" && mkdir "$out" || die "cannot create $out"
summary=$out/summary.tsv
printf 'check\tresult\tdetail\n' >"$summary"
failed=0
created=()

log() { printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$out/run.log" >&2; }
record() {
  printf '%s\t%s\t%s\n' "$1" "$2" "$3" >>"$summary"
  log "check $1: $2 ($3)"
  [ "$2" = pass ] || failed=1
}

# Every Incus call is bounded; a timed-out call exits 124 or 137. Every
# resource is named as local:, so the default remote of the client is never used.
inc_t() {
  local limit=$1 args=()
  shift
  [ -n "$project" ] && args=(--project "$project")
  timeout --kill-after=10 "$limit" "$INCUS" "${args[@]}" "$@"
}
inc() { inc_t "$op_timeout" "$@"; }

# Ownership is the run key on the instance. Cleanup deletes a name only when
# this run created it and the key still matches.
owned_key=user.gb10spike.run

# check_owner NAME: 0 if this run owns NAME, 1 if NAME is confirmed absent,
# 2 if the lookup failed or another run owns it. Sets owner_detail.
check_owner() {
  local name=$1 err owner
  if ! err=$(inc info "local:$name" 2>&1 >/dev/null); then
    if grep -qi 'not found' <<<"$err"; then owner_detail=absent; return 1; fi
    owner_detail="cannot inspect: ${err//$'\n'/ }"
    return 2
  fi
  if ! owner=$(inc config get "local:$name" "$owned_key" 2>&1); then
    owner_detail="cannot read run key: ${owner//$'\n'/ }"
    return 2
  fi
  [ "$owner" = "$run_id" ] && return 0
  owner_detail="run key is '$owner', not this run; left in place"
  return 2
}

cleanup() {
  local entry=$? rc=0 name err
  trap - EXIT INT TERM
  for name in "${created[@]}"; do
    check_owner "$name"
    case $? in
    1) record "cleanup:$name" pass "absent"; continue ;;
    2) record "cleanup:$name" fail "$owner_detail"; rc=3; continue ;;
    esac
    if ! err=$(inc delete --force "local:$name" 2>&1); then
      record "cleanup:$name" fail "delete failed (rc=$?): ${err//$'\n'/ }"
      rc=3
      continue
    fi
    if inc info "local:$name" >/dev/null 2>&1; then
      record "cleanup:$name" fail "still present after delete"
      rc=3
      continue
    fi
    record "cleanup:$name" pass "deleted"
  done
  local status=$entry
  [ "$status" = 0 ] && [ "$failed" = 1 ] && status=1
  [ "$rc" = 3 ] && status=3
  log "done: status $status, evidence in $out"
  exit "$status"
}
trap cleanup EXIT
trap 'log "interrupted"; failed=1; exit 1' INT TERM

capture() {
  local file=$1; shift
  { printf '$ %s\n' "$*"; "$@" 2>&1; printf '[rc=%s]\n\n' "$?"; } >>"$out/$file"
}

# Preflight reads the host and Incus state only.
log "run $run_id, prefix $prefix"
capture host-env.txt uname -a
capture host-env.txt cat /etc/os-release
capture host-env.txt inc version local:
capture host-env.txt nvidia-smi
capture host-env.txt nvidia-smi --query-gpu=name,uuid,pci.bus_id,driver_version,compute_cap --format=csv
capture host-env.txt nvidia-container-cli --version
capture host-env.txt sha256sum "$probe"
inc version local: >/dev/null 2>&1 || die "incus is not reachable"
inc image info "local:$image" >"$out/image-info.txt" 2>&1 || die "local image not found: $image"
inc storage show "local:$pool" >"$out/pool.txt" 2>&1 || die "storage pool not found: $pool"
if [ "$nv_runtime" = true ] && ! command -v nvidia-container-cli >/dev/null; then
  die "nvidia.runtime=true needs nvidia-container-cli on the host"
fi

# Each probe prints one JSON line; the exit code is its verdict.
probe_field() { sed -n "s/.*\"$2\":\"\{0,1\}\([^\",]*\).*/\1/p" "$1" | head -n1; }

# probe_ok FILE: the output says pass and holds a numeric checksum and a
# 32-digit hex GPU UUID, so empty fields can never compare equal.
probe_ok() {
  [ "$(probe_field "$1" status)" = pass ] &&
    [[ "$(probe_field "$1" checksum)" =~ ^-?[0-9]+$ ]] &&
    [[ "$(probe_field "$1" uuid)" =~ ^[0-9a-f]{32}$ ]]
}

log "host probe"
timeout --kill-after=10 "$probe_timeout" "$probe" --expect-cc "$expect_cc" >"$out/host-probe.json" 2>"$out/host-probe.err"
host_rc=$?
host_sum=$(probe_field "$out/host-probe.json" checksum)
host_uuid=$(probe_field "$out/host-probe.json" uuid)
if [ "$host_rc" = 0 ] && probe_ok "$out/host-probe.json"; then
  record host-probe pass "checksum $host_sum uuid $host_uuid"
else
  record host-probe fail "exit $host_rc: $(head -c 300 "$out/host-probe.json")"
  exit 1
fi

# launch NAME WITH_GPU: create, attach, start and wait. Returns non-zero on
# the first failed phase, after recording it.
launch() {
  local name=$1 with_gpu=$2 cfg err phase
  cfg=(-c security.privileged=false -c "nvidia.runtime=$nv_runtime" -c "$owned_key=$run_id")
  [ -n "$guest_mem" ] && cfg+=(-c "limits.memory=$guest_mem")
  if inc info "local:$name" >/dev/null 2>&1; then
    record "launch:$name" fail "name already exists; not touched"
    return 1
  fi
  created+=("$name")
  phase=create
  err=$(inc init "local:$image" "local:$name" --no-profiles --storage "$pool" "${cfg[@]}" 2>&1) || {
    record "launch:$name" fail "$phase failed (rc=$?): ${err//$'\n'/ }"; return 1; }
  if [ "$with_gpu" = yes ]; then
    phase=attach
    err=$(inc config device add "local:$name" gpu0 gpu gputype=physical "${gpu_args[@]}" 2>&1) || {
      record "launch:$name" fail "$phase failed (rc=$?): ${err//$'\n'/ }"; return 1; }
  fi
  phase=start
  err=$(inc start "local:$name" 2>&1) || {
    record "launch:$name" fail "$phase failed (rc=$?): ${err//$'\n'/ }"; return 1; }
  local deadline=$((SECONDS + ready_timeout))
  until inc exec "local:$name" -- true >/dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      record "launch:$name" fail "not ready after ${ready_timeout}s"
      return 1
    fi
    sleep 2
  done
  inc config show "local:$name" --expanded >"$out/$name.config.yaml" 2>&1
  capture "$name.env.txt" inc exec "local:$name" -- cat /etc/os-release
  capture "$name.env.txt" inc exec "local:$name" -- sh -c 'ls -l /dev/nvidia* /dev/dri 2>&1'
  capture "$name.env.txt" inc exec "local:$name" -- sh -c 'command -v nvidia-smi && nvidia-smi -L'
  record "launch:$name" pass "gpu=$with_gpu"
}

# guest_probe NAME: push the probe and run it. Sets g_rc and g_json.
guest_probe() {
  local name=$1 err
  g_json=$out/$name.probe.json
  err=$(inc file push "$probe" "local:$name/root/gb10-probe" --mode 0755 2>&1) || {
    g_rc=push; echo "push failed: $err" >"$g_json"; return; }
  inc_t "$probe_timeout" exec "local:$name" -- /root/gb10-probe --expect-cc "$expect_cc" >"$g_json" 2>"$out/$name.probe.err"
  g_rc=$?
}

check_gpu_guest() {
  local check=$1 name=$2 sum uuid
  launch "$name" yes || return
  guest_probe "$name"
  sum=$(probe_field "$g_json" checksum)
  uuid=$(probe_field "$g_json" uuid)
  if [ "$g_rc" = 0 ] && probe_ok "$g_json" && [ "$sum" = "$host_sum" ] && [ "$uuid" = "$host_uuid" ]; then
    record "$check" pass "checksum $sum uuid $uuid matches host"
  else
    record "$check" fail "exit $g_rc: $(head -c 300 "$g_json")"
  fi
}

# retire NAME: stop an owned guest, record host GPU processes, delete it.
# The run continues only if the guest is gone. Any doubt about ownership or
# a failed stop ends the run, and a foreign guest is never touched.
retire() {
  local name=$1 err n attempted=no
  for n in "${created[@]}"; do [ "$n" = "$name" ] && attempted=yes; done
  [ "$attempted" = yes ] || return 0
  check_owner "$name"
  case $? in
  1) record "stop:$name" pass "absent"; return 0 ;;
  2) record "stop:$name" fail "$owner_detail"; exit 1 ;;
  esac
  err=$(inc stop --force "local:$name" 2>&1) || { record "stop:$name" fail "${err//$'\n'/ }"; exit 1; }
  capture "$name.after-stop.txt" nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv
  err=$(inc delete "local:$name" 2>&1) || { record "stop:$name" fail "delete: ${err//$'\n'/ }"; exit 1; }
  record "stop:$name" pass "stopped and deleted"
}

log "guest with GPU"
check_gpu_guest guest-gpu "$prefix-a"
retire "$prefix-a"

log "guest without GPU (negative control)"
if launch "$prefix-n" no; then
  guest_probe "$prefix-n"
  if [ "$g_rc" = 10 ] && [ "$(probe_field "$g_json" status)" = no_gpu ]; then
    record guest-no-gpu pass "no_gpu: $(probe_field "$g_json" cuda_error)"
  elif [[ "$g_rc" =~ ^[0-9]+$ ]] && [ "$g_rc" -ge 124 ]; then
    record guest-no-gpu fail "crash or timeout, exit $g_rc"
  else
    record guest-no-gpu fail "expected exit 10 no_gpu, got exit $g_rc: $(head -c 300 "$g_json")"
  fi
fi
retire "$prefix-n"

log "fresh guest with GPU"
check_gpu_guest guest-gpu-fresh "$prefix-b"
retire "$prefix-b"
