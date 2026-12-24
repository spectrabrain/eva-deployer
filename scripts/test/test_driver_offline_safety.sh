#!/usr/bin/env bash
# Pure production planning guards; package database is never changed.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
. "$ROOT/src/infra/roles/gpu/files/install_driver_offline.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
version=580.196.07-0ubuntu0.24.04.1
printf 'Inst nvidia-driver-580-open (%s local [amd64])\nConf nvidia-driver-580-open (%s local [amd64])\n' "$version" "$version" >"$WORK/plan"
driver_validate_plan "$WORK/plan" "$version" 580
printf 'Inst libnvidia-compute-580 [580.159.03-0ubuntu0.24.04.1] (%s local [amd64])\n' "$version" >"$WORK/plan"
driver_validate_plan "$WORK/plan" "$version" 580
for line in \
  "Inst libnvidia-compute-580 [580.999.00-1] ($version local [amd64])" \
  "Inst nvidia-driver-535 [535.1-1] ($version local [amd64])" \
  'Inst gcc-14-base [14.2.0-1] (14.2.0-2 local [amd64])' \
  'Inst libsystemd0 (255.4-1 local [amd64])' \
  'Inst linux-image-generic (1 local [amd64])' \
  'Remv nvidia-driver-580 [580.1-1]' \
  'Conf unrelated (1 local [amd64])'; do
  printf '%s\n' "$line" >"$WORK/plan"
  if driver_validate_plan "$WORK/plan" "$version" 580 2>/dev/null; then
    echo "Unsafe driver action accepted: $line" >&2; exit 1
  fi
done
printf 'gcc-14-base:amd64\t14.2\tinstalled\nlibnvidia-compute-580:amd64\t580.1\tinstalled\nlibnvidia-container1:amd64\t1.18\tinstalled\n' | driver_write_pins >"$WORK/pins"
grep -q '^Package: gcc-14-base:amd64$' "$WORK/pins"
grep -q '^Package: libnvidia-container1:amd64$' "$WORK/pins"
if grep -q '^Package: libnvidia-compute' "$WORK/pins"; then exit 1; fi
echo '[OK] DRIVER-OFFLINE-SAFETY: selected driver upgrades only; core/kernel/removal/downgrade rejected.'