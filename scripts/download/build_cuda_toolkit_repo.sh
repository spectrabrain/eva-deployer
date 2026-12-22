#!/usr/bin/env bash
# Download-only Ubuntu24.04 amd64 CUDA12.8 repository. No host APT changes.
set -euo pipefail
export LC_ALL=C
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ACTION="${1:-plan}"
CACHE="${EVA_CACHE_ROOT:-$ROOT/out/cache}"
WORK="${EVA_CUDA_WORK:-$ROOT/out/work/cuda-toolkit-12-8}"
VERSION=12.8.1-1
if (( $# > 1 )) || [[ "$ACTION" != plan && "$ACTION" != download ]]; then
  echo 'Usage: build_cuda_toolkit_repo.sh [plan|download]' >&2; exit 2
fi
for command in curl gpg apt-get dpkg-deb dpkg-scanpackages flock; do command -v "$command" >/dev/null; done
[[ -r /usr/share/keyrings/ubuntu-archive-keyring.gpg ]] || exit 2
mkdir -p "$WORK" "$WORK/empty" "$WORK/lists/partial" "$WORK/archives/partial" "$WORK/logs"
WORK="$(cd "$WORK" && pwd)"
[[ "$WORK" != *[[:space:]]* ]] || { echo '[STOP] Use a work path without spaces.' >&2; exit 2; }
exec 9>"$WORK/build.lock"
flock -n 9 || { echo '[STOP] CUDA repository build already running.' >&2; exit 1; }
curl --fail --location --retry 3 --connect-timeout 20 --max-time 120 \
  https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/x86_64/3bf863cc.pub -o "$WORK/nvidia.pub"
fingerprint="$(gpg --show-keys --with-colons "$WORK/nvidia.pub" 2>/dev/null | awk -F: '$1=="fpr" {print $10; exit}')"
[[ "$fingerprint" == EB693B3035CD5710E231E123A4B469963BF863CC ]] || {
  echo '[STOP] Unexpected NVIDIA signing key.' >&2; exit 1;
}
gpg --batch --yes --dearmor -o "$WORK/nvidia.gpg" "$WORK/nvidia.pub"
chmod 0644 "$WORK/nvidia.gpg"
cat >"$WORK/sources.list" <<EOF
deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://archive.ubuntu.com/ubuntu noble main restricted universe multiverse
deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://archive.ubuntu.com/ubuntu noble-updates main restricted universe multiverse
deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://security.ubuntu.com/ubuntu noble-security main restricted universe multiverse
deb [arch=amd64 signed-by=$WORK/nvidia.gpg] https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/x86_64/ /
EOF
if [[ -n "${EVA_CUDA_UBUNTU_SOURCES:-}" ]]; then
  [[ -r "$EVA_CUDA_UBUNTU_SOURCES" ]] || { echo '[STOP] Explicit Ubuntu sources missing.' >&2; exit 2; }
  cat "$EVA_CUDA_UBUNTU_SOURCES" >"$WORK/sources.list"
  printf 'deb [arch=amd64 signed-by=%s/nvidia.gpg] https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/x86_64/ /\n' \
    "$WORK" >>"$WORK/sources.list"
fi
roots=("cuda-toolkit-12-8=$VERSION")
: >"$WORK/preferences"
if [[ -n "${EVA_CUDA_TARGET_STATUS:-}" ]]; then
  [[ -r "$EVA_CUDA_TARGET_STATUS" ]] || { echo '[STOP] Target dpkg status missing.' >&2; exit 2; }
  cp "$EVA_CUDA_TARGET_STATUS" "$WORK/status"
  dpkg-query --admindir="$WORK" -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$WORK/target-packages.tsv"
  # shellcheck source=/dev/null
  source "$ROOT/src/infra/roles/gpu/files/install_cuda_offline.sh"
  cuda_write_pins <"$WORK/target-packages.tsv" >"$WORK/preferences"
  cuda_write_compiler_pins <"$WORK/target-packages.tsv" >>"$WORK/preferences"
  major="${EVA_CUDA_GCC_MAJOR:-13}"
  [[ "$major" =~ ^[0-9]+$ ]] || { echo '[STOP] Invalid GCC major.' >&2; exit 2; }
  revision="$(awk -F '\t' -v package="gcc-$major-base" '
    {p=$1; sub(/:.*/, "", p)} p==package && $3=="installed" {print $2}
  ' "$WORK/target-packages.tsv")"
  [[ -n "$revision" && "$revision" != *$'\n'* ]] || {
    echo "[STOP] Target must have one installed gcc-$major-base revision for compatibility planning." >&2; exit 1;
  }
  roots+=("gcc-$major=$revision" "g++-$major=$revision" "libgcc-$major-dev=$revision" "libstdc++-$major-dev=$revision")
else
  # Empty status makes dependency downloads independent of the preparation host.
  : >"$WORK/status"
fi
cat >"$WORK/apt.conf" <<EOF
Dir::Etc::main "/dev/null";
Dir::Etc::parts "$WORK/empty";
Dir::Etc::sourcelist "$WORK/sources.list";
Dir::Etc::sourceparts "$WORK/empty";
Dir::Etc::preferences "$WORK/preferences";
Dir::Etc::preferencesparts "$WORK/empty";
Dir::State::status "$WORK/status";
Dir::State::lists "$WORK/lists";
Dir::State::extended_states "$WORK/extended_states";
Dir::Cache::archives "$WORK/archives";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "$WORK/logs";
APT::Architecture "amd64";
APT::Architectures { "amd64"; };
APT::Install-Recommends "false";
APT::Install-Suggests "false";
Acquire::Languages "none";
Acquire::ForceHash "SHA256";
Acquire::Retries "3";
Acquire::https::Timeout "120";
EOF
export APT_CONFIG="$WORK/apt.conf"
apt-get -o APT::Update::Error-Mode=any update >"$WORK/logs/update.log" 2>&1 || {
  tail -n 20 "$WORK/logs/update.log"; exit 1;
}
apt-get --simulate --no-remove --no-install-recommends install "${roots[@]}" \
  >"$WORK/logs/plan.log" 2>&1 || {
    tail -n 30 "$WORK/logs/plan.log"
    echo '[STOP] Required candidate revisions unavailable or incompatible. Supply matching signed Ubuntu snapshot sources; never remove target pins.' >&2
    exit 1
  }
if [[ -n "${EVA_CUDA_TARGET_STATUS:-}" ]]; then
  cuda_validate_plan "$WORK/logs/plan.log" || { cat "$WORK/logs/plan.log"; exit 1; }
fi
if grep -Eq '^Inst (nvidia-|libnvidia-|cuda-drivers|linux-image|linux-modules)' "$WORK/logs/plan.log"; then
  echo '[STOP] Unexpected driver/kernel dependency.' >&2; exit 1
fi
apt-get --print-uris --yes --no-remove --no-install-recommends install "${roots[@]}" \
  >"$WORK/logs/uris.log" 2>&1
awk "/^'/ {count++; bytes+=\$3} END {printf \"[INFO] CUDA uncached downloads: %d DEBs, %.2f GiB.\\n\",count,bytes/1073741824}" \
  "$WORK/logs/uris.log"
echo "[INFO] Private plans: $WORK/logs; host packages and APT configuration unchanged."
[[ "$ACTION" == download ]] || exit 0
apt-get --download-only --yes --no-remove --no-install-recommends install "${roots[@]}" \
  >"$WORK/logs/download.log" 2>&1 || { tail -n 25 "$WORK/logs/download.log"; exit 1; }
STAGING="$(mktemp -d "$WORK/repo.XXXXXX")"
declare -A selected=() found=()
while read -r package revision; do
  selected["$package|$revision"]=1
done < <(awk '/^Inst / {p=$2; sub(/:.*/, "", p); v=$3; if (v ~ /^\[/) v=$4; sub(/^\(/, "", v); print p,v}' "$WORK/logs/plan.log")
(( ${#selected[@]} > 0 )) || { echo '[STOP] No new CUDA archives required for this target.' >&2; exit 1; }
# print-uris omits already-cached DEBs. Select the exact simulated closure by
# metadata so a replay includes cached candidates but excludes stale versions.
for deb in "$WORK/archives/"*.deb; do
  [[ -f "$deb" ]] || continue
  package="$(dpkg-deb -f "$deb" Package)"
  revision="$(dpkg-deb -f "$deb" Version)"
  [[ -n "${selected["$package|$revision"]:-}" ]] || continue
  found["$package|$revision"]=1
  cp -l "$deb" "$STAGING/" 2>/dev/null || cp "$deb" "$STAGING/"
done
for package in "${!selected[@]}"; do
  [[ -n "${found[$package]:-}" ]] || { echo "[STOP] Planned archive missing: $package" >&2; exit 1; }
done
(
  cd "$STAGING"
  dpkg-scanpackages --multiversion . /dev/null >Packages
  gzip -9nc Packages >Packages.gz
  sha256sum ./*.deb Packages Packages.gz >SHA256SUMS
)
mkdir -p "$CACHE/cuda"
archive="$(mktemp "$CACHE/cuda/.cuda-toolkit.XXXXXX")"
trap 'rm -f "$archive"' EXIT
tar -czf "$archive" -C "$STAGING" .
gzip -t "$archive"
mv "$archive" "$CACHE/cuda/cuda-toolkit-12-8-repo.tar.gz"
(
  cd "$CACHE/cuda"
  sha256sum cuda-toolkit-12-8-repo.tar.gz >cuda-toolkit-12-8-repo.tar.gz.sha256
)
printf 'Package: cuda-toolkit-12-8\nVersion: %s\nDistribution: Ubuntu24.04 amd64\nDebs: %s\n' \
  "$VERSION" "$(find "$STAGING" -maxdepth 1 -name '*.deb' | wc -l)" >"$CACHE/cuda/cuda-toolkit-12-8-repo.manifest.txt"
echo "[OK] CUDA download-only repository: $CACHE/cuda/cuda-toolkit-12-8-repo.tar.gz"