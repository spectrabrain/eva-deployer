#!/usr/bin/env bash
# Download-only Ubuntu24.04 amd64 repository, independent of host packages,
# PPA/CUDA sources and kernel. The requested TARGET headers are mandatory.
set -euo pipefail
export LC_ALL=C
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CACHE="${EVA_CACHE_ROOT:-$ROOT/out/cache}"
DRIVER="${1:-nvidia-driver-580-open}"
KERNEL="${NVIDIA_TARGET_KERNEL:-}"
[[ $# -le 1 && "$DRIVER" =~ ^nvidia-driver-[0-9]+(-open)?$ ]] || {
  echo '[ERROR] Expected nvidia-driver-NNN[-open].' >&2; exit 2;
}
[[ "$KERNEL" =~ ^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+[a-zA-Z0-9.-]*$ ]] || {
  echo '[ERROR] Set NVIDIA_TARGET_KERNEL to the target uname -r, not the preparation host kernel.' >&2; exit 2;
}
for tool in apt-get apt-cache dpkg-deb dpkg-scanpackages flock; do command -v "$tool" >/dev/null; done
[[ -r /usr/share/keyrings/ubuntu-archive-keyring.gpg ]] || exit 2
mkdir -p "$CACHE/nvidia"
CACHE="$(cd "$CACHE" && pwd -P)"
exec 9>"$CACHE/nvidia/.build.lock"
flock -n 9 || { echo '[ERROR] Driver repository build already running.' >&2; exit 1; }
WORK="$(mktemp -d "${TMPDIR:-/var/tmp}/eva-driver-build.XXXXXX")"
OUTPUT_TMP=""
trap 'rm -rf "$WORK"; if [[ -n "$OUTPUT_TMP" ]]; then rm -f "$OUTPUT_TMP"; fi' EXIT
[[ "$WORK" != *[[:space:]]* ]] || exit 2
mkdir -p "$WORK/empty" "$WORK/lists/partial" "$WORK/archives/partial" "$WORK/repo"
: >"$WORK/status"
cat >"$WORK/sources.list" <<EOF
deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://archive.ubuntu.com/ubuntu noble main restricted universe multiverse
deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://archive.ubuntu.com/ubuntu noble-updates main restricted universe multiverse
deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://security.ubuntu.com/ubuntu noble-security main restricted universe multiverse
EOF
cat >"$WORK/apt.conf" <<EOF
Dir::Etc::main "/dev/null";
Dir::Etc::parts "$WORK/empty";
Dir::Etc::sourcelist "$WORK/sources.list";
Dir::Etc::sourceparts "$WORK/empty";
Dir::Etc::preferences "/dev/null";
Dir::Etc::preferencesparts "$WORK/empty";
Dir::State::status "$WORK/status";
Dir::State::lists "$WORK/lists";
Dir::State::extended_states "$WORK/extended_states";
Dir::Cache::archives "$WORK/archives";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "$WORK";
APT::Architecture "amd64";
APT::Architectures { "amd64"; };
APT::Install-Recommends "false";
APT::Install-Suggests "false";
Acquire::Languages "none";
Acquire::Retries "3";
EOF
export APT_CONFIG="$WORK/apt.conf"
apt-get -o APT::Update::Error-Mode=any update
VERSION="$(apt-cache policy "$DRIVER" | awk '/Candidate:/ {print $2}')"
[[ -n "$VERSION" && "$VERSION" != '(none)' ]] || { echo '[ERROR] Driver unavailable from official Ubuntu repositories.' >&2; exit 1; }
roots=("$DRIVER=$VERSION" "linux-headers-$KERNEL" build-essential dkms)
apt-get --simulate --no-install-recommends install "${roots[@]}" >"$WORK/plan.log" 2>&1 || {
  tail -n 25 "$WORK/plan.log"; exit 1;
}
if grep -Eq '^Inst (linux-image|linux-modules|linux-generic|linux-oem)' "$WORK/plan.log"; then
  echo '[ERROR] Unexpected kernel installation; only target headers are allowed.' >&2; exit 1
fi
apt-get --download-only --yes --no-install-recommends install "${roots[@]}"
for deb in "$WORK/archives/"*.deb; do
  cp -l "$deb" "$WORK/repo/" 2>/dev/null || cp "$deb" "$WORK/repo/"
done
(
  cd "$WORK/repo"
  dpkg-scanpackages . /dev/null >Packages
  gzip -9nc Packages >Packages.gz
  printf 'driver_package=%s\ndriver_version=%s\ntarget_kernel=%s\nos=ubuntu\nversion_id=24.04\narchitecture=amd64\n' \
    "$DRIVER" "$VERSION" "$KERNEL" >driver.env
  sha256sum ./*.deb Packages Packages.gz driver.env >SHA256SUMS
  sha256sum --quiet -c SHA256SUMS
)
cat >"$WORK/manifest" <<EOF
Generated: $(date -Iseconds)
Driver package: $DRIVER
Driver version: $VERSION
Target kernel: $KERNEL
Distribution: Ubuntu 24.04 amd64
Resolution: empty installed state; official Ubuntu repositories; no recommendations
Roots: ${roots[*]}
Deb count: $(find "$WORK/repo" -maxdepth 1 -name '*.deb' | wc -l)
EOF
OUTPUT_TMP="$(mktemp "$CACHE/nvidia/.nvidia-driver-repo.XXXXXX.tar.gz")"
tar -czf "$OUTPUT_TMP" -C "$WORK/repo" .
gzip -t "$OUTPUT_TMP"
# Publish complete output only; do not destroy a previous repository on failure.
mv "$OUTPUT_TMP" "$CACHE/nvidia/nvidia-driver-repo.tar.gz"
OUTPUT_TMP=""
mv "$WORK/manifest" "$CACHE/nvidia/nvidia-driver-repo.manifest.txt"
(cd "$CACHE/nvidia" && sha256sum nvidia-driver-repo.tar.gz >nvidia-driver-repo.tar.gz.sha256)
echo "[OK] Download-only driver repository: $DRIVER=$VERSION target=$KERNEL (no host package changes)."
