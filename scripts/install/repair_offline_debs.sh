#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
action="${1:-}"
if (( $# < 3 )) || [[ "$action" != plan && "$action" != install ]]; then
  echo 'Usage: sudo bash repair_offline_debs.sh [plan|install] DEB_DIR PACKAGE=VERSION...' >&2
  echo 'Only explicitly selected revisions may change. Install requires interactive REPAIR approval.' >&2
  exit 2
fi
shift
if (( EUID == 0 )); then
  exec bash "$ROOT/src/infra/roles/base/files/install_offline_packages.sh" "repair-$action" "$@"
else
  exec sudo bash "$ROOT/src/infra/roles/base/files/install_offline_packages.sh" "repair-$action" "$@"
fi
