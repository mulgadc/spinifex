#!/usr/bin/env bash
# build.sh: compile gb10-probe for compute capability 12.1 and confirm the
# binary holds sm_121 code. It changes nothing outside the output path.
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage: build.sh [--nvcc PATH] [--out PATH] [--arch SM]
  --nvcc PATH  nvcc to use (default: $NVCC, else nvcc on PATH)
  --out PATH   output binary (default: ./gb10-probe)
  --arch SM    GPU architecture number (default: 121 for GB10)
EOF
  exit 2
}

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
nvcc=${NVCC:-nvcc}
out=./gb10-probe
arch=121
while [ $# -gt 0 ]; do
  case "$1" in
  --nvcc) nvcc=${2:?}; shift 2 ;;
  --out) out=${2:?}; shift 2 ;;
  --arch) arch=${2:?}; shift 2 ;;
  *) usage ;;
  esac
done
[[ "$arch" =~ ^[0-9]+$ ]] || usage

command -v "$nvcc" >/dev/null || { echo "build: nvcc not found: $nvcc" >&2; exit 2; }
cudabin=$(dirname -- "$(command -v "$nvcc")")

# sm_121 SASS for GB10 plus compute_121 PTX. The CUDA runtime is linked
# statically so the guest needs only the driver library from the host.
"$nvcc" -O2 -std=c++17 -cudart static \
  -gencode "arch=compute_${arch},code=sm_${arch}" \
  -gencode "arch=compute_${arch},code=compute_${arch}" \
  -o "$out" "$here/gb10-probe.cu"

echo "build: ok $out"
echo "build: nvcc $("$nvcc" --version | sed -n 's/.*release \([0-9.]*\).*/\1/p')"
echo "build: host $(uname -m), file: $(file -b "$out" | cut -d, -f1-2)"
# cuobjdump lists the embedded code exactly. Without it, the ptxas options
# embedded in the fat binary are a weaker sign of the target.
if [ -x "$cudabin/cuobjdump" ]; then
  elf=$("$cudabin/cuobjdump" --list-elf "$out")
  ptx=$("$cudabin/cuobjdump" --list-ptx "$out")
  grep -q "sm_${arch}" <<<"$elf" || { echo "build: no sm_${arch} code in $out" >&2; exit 1; }
  grep -q "sm_${arch}" <<<"$ptx" || { echo "build: no compute_${arch} PTX in $out" >&2; exit 1; }
  echo "$elf" | sed 's/^/build: elf /'
  echo "$ptx" | sed 's/^/build: ptx /'
else
  grep -q -- "-arch sm_${arch} " <<<"$(strings "$out")" || { echo "build: no sm_${arch} marker in $out" >&2; exit 1; }
  echo "build: cuobjdump absent; sm_${arch} found only as an embedded ptxas option"
fi
if [ "$(uname -m)" != aarch64 ]; then
  echo "build: warning: host is $(uname -m); this binary cannot run on GB10 (aarch64)" >&2
fi
