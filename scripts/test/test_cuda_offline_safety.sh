#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# Sourcing exposes pure checks only, never runs target installation.
# shellcheck source=/dev/null
. "$ROOT/src/infra/roles/gpu/files/install_cuda_offline.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
printf 'Inst cuda-nvcc-12-8 (12.8.93-1 local [amd64])\nConf cuda-nvcc-12-8 (12.8.93-1 local [amd64])\n' >"$WORK/safe"
cuda_validate_plan "$WORK/safe"
printf 'Inst cuda-driver-dev-12-8 (12.8.90-1 local [amd64])\nConf cuda-driver-dev-12-8 (12.8.90-1 local [amd64])\n' >"$WORK/stubs"
cuda_validate_plan "$WORK/stubs"
echo '[OK] New CUDA tools and driver-dev link stubs are allowed (not a kernel driver).'
printf 'Inst libc6-dev (1 local [amd64])\nConf libc6-dev (1 local [amd64])\nInst libc-dev-bin (1 local [amd64])\nConf libc-dev-bin (1 local [amd64])\n' >"$WORK/development"
cuda_validate_plan "$WORK/development"
printf 'Inst libc6-dev [older] (newer local [amd64])\n' >"$WORK/unsafe"
if cuda_validate_plan "$WORK/unsafe" 2>/dev/null; then echo 'Installed libc6-dev upgrade accepted.' >&2; exit 1; fi
echo '[OK] New libc development packages are allowed; existing revisions remain protected.'
for name in nvidia-driver-580-open libnvidia-compute-580 cuda-drivers linux-image-generic \
  linux-modules-nvidia-580-open-generic linux-headers-generic systemd libsystemd0 udev libudev1 \
  libc6 libc-bin dpkg gcc-14-base libgcc-s1; do
  printf 'Inst %s (1 local [amd64])\n' "$name" >"$WORK/unsafe"
  if cuda_validate_plan "$WORK/unsafe" 2>/dev/null; then
    echo "Protected package accepted: $name" >&2; exit 1
  fi
done
echo '[OK] Driver, kernel and core OS package additions are rejected.'
for line in 'Remv something [1]' 'Inst libstdc++6 [newer] (older local [amd64])' \
  'Inst some-existing-package [older] (newer local [amd64])' 'Conf unrelated (1 local [amd64])'; do
  printf '%s\n' "$line" >"$WORK/unsafe"
  if cuda_validate_plan "$WORK/unsafe" 2>/dev/null; then
    echo "Unsafe action accepted: $line" >&2; exit 1
  fi
done
echo '[OK] Removal, downgrade, upgrade and unrelated configure are rejected.'
printf 'gcc-14-base:amd64\t14.2.0-4ubuntu2~24.04.2\tinstalled\nlibsystemd0:amd64\t255.4-1ubuntu8.18\tinstalled\nunfinished\t1\tunpacked\n' \
  | cuda_write_pins >"$WORK/pins"
grep -q '^Package: gcc-14-base:amd64$' "$WORK/pins"
grep -q '^Pin: version 255.4-1ubuntu8.18$' "$WORK/pins"
[[ "$(grep -c '^Pin-Priority: 1001$' "$WORK/pins")" == 2 ]]
if grep -q unfinished "$WORK/pins"; then exit 1; fi
echo '[OK] Existing installed revisions and architectures are pinned exactly.'
printf 'gcc-13-base:amd64\t13.3.0-6ubuntu2~24.04.1\tinstalled\ngcc-14-base:amd64\t14.2.0-4ubuntu2~24.04.2\tinstalled\n' \
  | cuda_write_compiler_pins >"$WORK/compiler-pins"
grep -q '^Package: gcc-13 gcc-13-\* g++-13 g++-13-\* cpp-13 cpp-13-\* libgcc-13-dev libstdc++-13-dev$' "$WORK/compiler-pins"
grep -q '^Pin: version 13.3.0-6ubuntu2~24.04.1$' "$WORK/compiler-pins"
grep -q '^Pin: version 14.2.0-4ubuntu2~24.04.2$' "$WORK/compiler-pins"
echo '[OK] Compiler family candidates follow target GCC base revisions, not fixed customer versions.'

# Mock only filesystem queries; no mounts or package commands are needed.
# Called indirectly by the sourced cuda_require_space helper.
# shellcheck disable=SC2317
df() {
  printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\nfixture 99999999 0 %s 1%% /\n' \
    "$([[ "${*: -1}" == /var/tmp ]] && echo "${TEST_TEMP_FREE_KIB:-$TEST_FREE_KIB}" || echo "$TEST_FREE_KIB")"
}
# shellcheck disable=SC2317
stat() {
  if [[ "${*: -1}" == /usr/local || "${TEST_SHARED_FS:-true}" == true ]]; then
    echo 1
  else
    echo 2
  fi
}
export TEST_FREE_KIB=26214400 TEST_SHARED_FS=true
if cuda_require_space; then echo '25GiB shared filesystem accepted.' >&2; exit 1; fi
export TEST_FREE_KIB=27262976
cuda_require_space
export TEST_FREE_KIB=20971520 TEST_TEMP_FREE_KIB=6291456 TEST_SHARED_FS=false
cuda_require_space
export TEST_FREE_KIB=19922944
if cuda_require_space; then echo 'Insufficient install filesystem accepted.' >&2; exit 1; fi
export TEST_FREE_KIB=20971520 TEST_TEMP_FREE_KIB=5242880
if cuda_require_space; then echo 'Insufficient temporary filesystem accepted.' >&2; exit 1; fi
export TEST_TEMP_FREE_KIB=unknown
if cuda_require_space; then echo 'Unknown filesystem space accepted.' >&2; exit 1; fi
unset -f df stat
echo '[OK] Shared filesystem requires combined 26GiB; separate filesystems checked independently.'
echo '[OK] CUDA-OFFLINE-SAFETY-TESTS-PASSED (no real package installation).'