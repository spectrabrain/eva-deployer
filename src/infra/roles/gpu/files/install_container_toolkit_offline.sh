#!/usr/bin/env bash
# Preserve installed versions when replaying an offline Container Toolkit bundle.
set -euo pipefail
export LC_ALL=C
package_dir="${1:?usage: install_container_toolkit_offline.sh PACKAGE_DIR}"
[[ -d "$package_dir" ]] || { echo '[ERROR] Toolkit bundle directory missing.' >&2; exit 1; }

# Do not hide an earlier installation failure behind another package operation.
apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
audit="$(dpkg --audit)"
[[ -z "$audit" ]] || { printf '[ERROR] Unfinished dpkg transactions:\n%s\n' "$audit" >&2; exit 1; }

mapfile -d '' packages < <(find "$package_dir" -maxdepth 1 -type f -name '*.deb' -print0 | sort -z)
(( ${#packages[@]} > 0 )) || { echo '[ERROR] No Toolkit DEBs found.' >&2; exit 1; }
declare -A seen=()
pending=()
names=()
for deb in "${packages[@]}"; do
  name="$(dpkg-deb -f "$deb" Package)"
  version="$(dpkg-deb -f "$deb" Version)"
  arch="$(dpkg-deb -f "$deb" Architecture)"
  query="$name"
  [[ "$arch" == all ]] || query="$name:$arch"
  # Validate the entire input before making any changes. Conflicting bundle
  # revisions need a new plan, not a filename-order-dependent dpkg transaction.
  if [[ -n "${seen[$query]:-}" ]]; then
    echo "[ERROR] Duplicate bundle package: $query" >&2
    exit 1
  fi
  seen[$query]="$version"
  installed="$(dpkg-query -W -f='${Status}|${Version}' "$query" 2>/dev/null || true)"
  if [[ "${installed%%|*}" == 'install ok installed' ]] &&
      dpkg --compare-versions "${installed#*|}" ge "$version"; then
    printf '[SKIP] %s installed=%s bundle=%s\n' "$query" "${installed#*|}" "$version"
    continue
  fi
  pending+=("$deb")
  names+=("$query")
done

if (( ${#pending[@]} > 0 )); then
  # never is a second defence against concurrent/newer package state. Unlike
  # --skip-same-version, --refuse-downgrade also protects a newer installed DEB.
  dpkg --refuse-downgrade --unpack "${pending[@]}"
  dpkg --configure "${names[@]}"
  echo "[CHANGED] Toolkit offline packages: ${#pending[@]}"
fi

for name in libnvidia-container1 libnvidia-container-tools nvidia-container-toolkit-base nvidia-container-toolkit; do
  [[ "$(dpkg-query -W -f='${Status}' "$name")" == 'install ok installed' ]] || {
    echo "[ERROR] Toolkit root not installed: $name" >&2
    exit 1
  }
done
apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
audit="$(dpkg --audit)"
[[ -z "$audit" ]] || { printf '[ERROR] Unfinished dpkg transactions:\n%s\n' "$audit" >&2; exit 1; }
echo '[OK] Toolkit offline packages and system dependencies verified.'