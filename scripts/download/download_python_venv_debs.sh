#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT_DIR="${OUT_DIR:-${EVA_CACHE_ROOT:-$ROOT/out/cache}/python-debs}"
ROOT_PKGS=("${ROOT_PKG1:-python3-venv}" "${ROOT_PKG2:-python3.12-venv}"
  "${ROOT_PKG3:-python3-pip-whl}" "${ROOT_PKG4:-python3-setuptools-whl}")
for command in apt-get dpkg dpkg-deb sha256sum; do
  command -v "$command" >/dev/null || { echo "[ERROR] Required command missing: $command" >&2; exit 1; }
done
mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd -P)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
chmod 0755 "$WORK"
mkdir -p "$WORK/empty" "$WORK/lists/partial" "$WORK/archives/partial" "$WORK/bundle"
: >"$WORK/status"
sources="${EVA_PYTHON_APT_SOURCES:-/etc/apt/sources.list}"
parts=/etc/apt/sources.list.d
if [[ -n "${EVA_PYTHON_APT_SOURCES:-}" ]]; then
  sources="$(readlink -f "$sources")"
  [[ -f "$sources" ]] || { echo '[STOP] Explicit Python APT sources file missing.' >&2; exit 1; }
  parts="$WORK/empty"
fi
native="$(dpkg --print-architecture)"
cat >"$WORK/apt.conf" <<EOF
Dir::Etc::main "/dev/null";
Dir::Etc::parts "$WORK/empty";
Dir::Etc::sourcelist "$sources";
Dir::Etc::sourceparts "$parts";
Dir::Etc::preferences "/dev/null";
Dir::Etc::preferencesparts "$WORK/empty";
Dir::State::status "$WORK/status";
Dir::State::lists "$WORK/lists";
Dir::State::extended_states "$WORK/extended_states";
Dir::Cache::archives "$WORK/archives";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "$WORK";
APT::Architecture "$native";
APT::Architectures { "$native"; };
APT::Install-Recommends "false";
Acquire::Languages "none";
Acquire::ForceHash "SHA256";
EOF
export APT_CONFIG="$WORK/apt.conf"
apt-get -o APT::Update::Error-Mode=any update >"$WORK/update.log" 2>&1 || { tail -n 20 "$WORK/update.log"; exit 1; }
apt-get --simulate --no-remove --no-install-recommends install "${ROOT_PKGS[@]}" >"$WORK/plan.log" 2>&1 || {
  tail -n 24 "$WORK/plan.log"; exit 1;
}
apt-get --print-uris --yes --no-remove --no-install-recommends install "${ROOT_PKGS[@]}" >"$WORK/uris.log" 2>&1
apt-get --download-only --yes --no-remove --no-install-recommends install "${ROOT_PKGS[@]}" \
  >"$WORK/download.log" 2>&1 || { tail -n 20 "$WORK/download.log"; exit 1; }
: >"$WORK/bundle/SHA256SUMS"
count=0
while read -r uri filename size hash; do
  [[ "$uri" == \'* ]] || continue
  [[ "$filename" =~ ^[a-zA-Z0-9._+:%~-]+\.deb$ && "$size" =~ ^[0-9]+$ &&
     "$hash" =~ ^SHA256:[0-9a-fA-F]{64}$ ]] || { echo '[STOP] Invalid or missing SHA256 in APT package metadata.' >&2; exit 1; }
  file="$WORK/archives/$filename"
  if [[ ! -f "$file" && "$uri" == \'file:*\' ]]; then
    file="${uri#\'file:}"
    file="${file%\'}"
  fi
  [[ -f "$file" && "$(stat -Lc '%s' "$file")" == "$size" ]] || {
    echo "[STOP] Planned package missing or wrong size: $filename" >&2; exit 1;
  }
  cp "$file" "$WORK/bundle/$filename"
  printf '%s  %s\n' "${hash#SHA256:}" "$filename" >>"$WORK/bundle/SHA256SUMS"
  count=$((count + 1))
done <"$WORK/uris.log"
(( count > 0 )) || { echo '[STOP] Empty Python dependency closure.' >&2; exit 1; }
(cd "$WORK/bundle" && sha256sum --quiet -c SHA256SUMS)
declare -A present=()
for file in "$WORK/bundle/"*.deb; do
  present["$(dpkg-deb -f "$file" Package)"]=1
done
for package in "${ROOT_PKGS[@]}"; do
  [[ -n "${present[${package%%=*}]:-}" ]] || { echo "[STOP] Required root DEB missing: $package" >&2; exit 1; }
done
for file in "$OUT_DIR/"*.deb; do
  [[ ! -f "$file" || -f "$WORK/bundle/$(basename "$file")" ]] || {
    echo "[STOP] Stale DEB in output: $file. Use a fresh OUT_DIR; old bundles are not deleted." >&2; exit 1;
  }
done
cp "$WORK/bundle/"* "$OUT_DIR/"
cp "$WORK/plan.log" "$OUT_DIR/plan.log"
printf 'Generated: %s\nRoot packages: %s\nVerified DEBs: %s\n' \
  "$(date -Iseconds)" "${ROOT_PKGS[*]}" "$count" >"$OUT_DIR/manifest.txt"
echo "[OK] Python closure prepared with isolated empty status and verified SHA256: $OUT_DIR"
