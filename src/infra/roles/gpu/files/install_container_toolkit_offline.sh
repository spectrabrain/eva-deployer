#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
exec bash "$ROOT/base/files/install_offline_packages.sh" install \
  "${1:?usage: install_container_toolkit_offline.sh PACKAGE_DIR}" \
  libnvidia-container1 libnvidia-container-tools nvidia-container-toolkit-base nvidia-container-toolkit
