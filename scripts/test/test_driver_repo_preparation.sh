#!/usr/bin/env bash
# Real tiny DEBs/index/hash archive; APT network/download commands are mocked.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin" "$WORK/fixtures" "$WORK/build/DEBIAN"
export TEST_DRIVER_FIXTURES="$WORK/fixtures" TEST_DRIVER_CALLS="$WORK/calls"
for name in nvidia-driver-580-open linux-headers-6.17.0-1025-oem build-essential dkms; do
  printf 'Package: %s\nVersion: 580.196.07-1\nArchitecture: amd64\nMaintainer: Test <test@example.invalid>\nDescription: fixture\n' "$name" >"$WORK/build/DEBIAN/control"
  dpkg-deb --build "$WORK/build" "$WORK/fixtures/${name}_fixture_amd64.deb" >/dev/null
done
cat >"$WORK/bin/apt-cache" <<'SH'
#!/usr/bin/env bash
[[ "$*" == 'policy nvidia-driver-580-open' ]] || exit 99
printf '  Candidate: 580.196.07-1\n'
SH
cat >"$WORK/bin/apt-get" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
grep -q 'Dir::Etc::parts .*empty' "$APT_CONFIG"
status="$(sed -n 's/^Dir::State::status "\(.*\)";/\1/p' "$APT_CONFIG")"
[[ -f "$status" && ! -s "$status" ]]
sources="$(sed -n 's/^Dir::Etc::sourcelist "\(.*\)";/\1/p' "$APT_CONFIG")"
if grep -q 'nvidia.com\|wsl\|ppa' "$sources"; then exit 99; fi
printf '%s\n' "$*" >>"$TEST_DRIVER_CALLS"
if [[ "$*" == *'update' ]]; then exit 0; fi
[[ "$*" == *'linux-headers-6.17.0-1025-oem build-essential dkms' ]]
if [[ "$*" == *'--simulate'* ]]; then
  [[ "${TEST_DRIVER_FAIL:-0}" != 1 ]] || exit 100
  echo 'Inst nvidia-driver-580-open (580.196.07-1 local [amd64])'
elif [[ "$*" == *'--download-only'* ]]; then
  cache="$(sed -n 's/^Dir::Cache::archives "\(.*\)";/\1/p' "$APT_CONFIG")"
  cp "$TEST_DRIVER_FIXTURES/"*.deb "$cache/"
else
  echo 'Forbidden non-download APT execution' >&2; exit 99
fi
SH
chmod +x "$WORK/bin/"*
export PATH="$WORK/bin:$PATH" EVA_CACHE_ROOT="$WORK/cache" NVIDIA_TARGET_KERNEL=6.17.0-1025-oem
bash "$ROOT/scripts/download/build_nvidia_driver_repo.sh" nvidia-driver-580-open
(cd "$EVA_CACHE_ROOT/nvidia" && sha256sum --quiet -c nvidia-driver-repo.tar.gz.sha256)
mkdir "$WORK/extracted"
tar -xzf "$EVA_CACHE_ROOT/nvidia/nvidia-driver-repo.tar.gz" -C "$WORK/extracted"
(cd "$WORK/extracted" && sha256sum --quiet -c SHA256SUMS)
grep -q '^target_kernel=6.17.0-1025-oem$' "$WORK/extracted/driver.env"
before="$(sha256sum "$EVA_CACHE_ROOT/nvidia/nvidia-driver-repo.tar.gz")"
export TEST_DRIVER_FAIL=1
if bash "$ROOT/scripts/download/build_nvidia_driver_repo.sh" nvidia-driver-580-open; then exit 1; fi
[[ "$before" == "$(sha256sum "$EVA_CACHE_ROOT/nvidia/nvidia-driver-repo.tar.gz")" ]]
unset NVIDIA_TARGET_KERNEL
if bash "$ROOT/scripts/download/build_nvidia_driver_repo.sh" nvidia-driver-580-open; then exit 1; fi
echo '[OK] DRIVER-REPO-PREPARATION: explicit target kernel, empty-state solver, download-only, checksums and failure preservation.'