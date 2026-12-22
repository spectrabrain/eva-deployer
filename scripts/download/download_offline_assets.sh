#!/usr/bin/env bash
set -euo pipefail

# 이 스크립트는 fetch 하나가 실패하면 set -e 로 즉시 죽습니다. 그때 "어디까지 받았는지"를
# 알려주지 않으면, 반쯤 만들어진 번들을 완성품으로 착각하고 두세 단계 뒤에서야 드러납니다.
# manifest.txt 는 맨 마지막에 쓰이므로 완주 여부의 유일한 신뢰 신호입니다.
on_error() {
  local rc=$? line="$1"
  echo >&2
  echo "[ERROR] download_offline_assets.sh 가 ${line}행에서 실패했습니다 (rc=${rc})." >&2
  echo "        번들은 미완성입니다. 위 로그의 마지막 [download] URL 을 확인하세요 —" >&2
  echo "        404 면 그 파일이 이 릴리스에 없다는 뜻입니다." >&2
  echo "        완주하면 ${EVA_CACHE_ROOT:-out/cache}/manifest.txt 가 생깁니다. 없으면 다시 실행하세요." >&2
  exit "$rc"
}
trap 'on_error $LINENO' ERR

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
EVA_CACHE_ROOT="${EVA_CACHE_ROOT:-$REPO_ROOT/out/cache}"
source "$REPO_ROOT/scripts/lib/load_versions.sh"
load_deploy_versions

if [[ "$EUID" -eq 0 ]]; then
  SUDO_CMD=()
else
  command -v sudo >/dev/null 2>&1 || {
    echo "[ERROR] Docker package download requires sudo when this script is not run as root." >&2
    exit 1
  }
  if ! sudo -n true 2>/dev/null; then
    echo "[ERROR] Docker package download requires non-interactive sudo access." >&2
    echo "        Run 'sudo -v' in a terminal, then rerun this script, or run it as root." >&2
    exit 1
  fi
  SUDO_CMD=(sudo)
fi

EVA_AGENT_RELEASE="${EVA_AGENT_RELEASE:?missing EVA_AGENT_RELEASE (set in src/solution/version.yaml)}"
EVA_AGENT_QDRANT_SNAPSHOT_SOURCE="${EVA_AGENT_QDRANT_SNAPSHOT_SOURCE:-local_pv}"
case "$EVA_AGENT_QDRANT_SNAPSHOT_SOURCE" in
  local_pv) qdrant_default_values_file="$(eva_agent_source qdrant-values "$EVA_AGENT_RELEASE")" ;;
  harbor)   qdrant_default_values_file="values-k3s.harbor.yaml" ;;
  *)
    echo "[ERROR] EVA_AGENT_QDRANT_SNAPSHOT_SOURCE must be local_pv or harbor" >&2
    exit 1
    ;;
esac
EVA_AGENT_QDRANT_VALUES_FILE="${EVA_AGENT_QDRANT_VALUES_FILE:-$qdrant_default_values_file}"
echo "[info] Qdrant snapshot source=${EVA_AGENT_QDRANT_SNAPSHOT_SOURCE}, values=${EVA_AGENT_QDRANT_VALUES_FILE}"
EVA_APP_CHART_VERSION="${EVA_APP_CHART_VERSION:?missing EVA_APP_CHART_VERSION (set in src/solution/version.yaml)}"
EVA_VISION_CHART_VERSION="${EVA_VISION_CHART_VERSION:?missing EVA_VISION_CHART_VERSION (set in src/solution/version.yaml)}"
EVA_AGENT_CHART_VERSION="${EVA_AGENT_CHART_VERSION:?missing EVA_AGENT_CHART_VERSION (set in src/solution/version.yaml)}"
EVA_AGENT_VLLM_CHART_VERSION="${EVA_AGENT_VLLM_CHART_VERSION:?missing EVA_AGENT_VLLM_CHART_VERSION (set in src/solution/version.yaml)}"
EVA_AGENT_INIT_CHART_VERSION="${EVA_AGENT_INIT_CHART_VERSION:?missing EVA_AGENT_INIT_CHART_VERSION (set in src/solution/version.yaml)}"
QDRANT_CHART_VERSION="${QDRANT_CHART_VERSION:?missing QDRANT_CHART_VERSION (set in src/solution/version.yaml)}"
EVA_IAM_CHART_VERSION="${EVA_IAM_CHART_VERSION:?missing EVA_IAM_CHART_VERSION (set in src/solution/version.yaml)}"
EVA_DOCK_CHART_VERSION="${EVA_DOCK_CHART_VERSION:?missing EVA_DOCK_CHART_VERSION (set in src/solution/version.yaml)}"
KUSTOMIZE_VERSION="${KUSTOMIZE_VERSION:?missing KUSTOMIZE_VERSION (set in src/infra/version.yaml)}"

EVA_AGENT_CHART_BASE="${EVA_AGENT_CHART_BASE:-$(eva_agent_source chart "$EVA_AGENT_RELEASE")}"
EVA_AGENT_VALUES_VERSION="${EVA_AGENT_VALUES_VERSION:-$EVA_AGENT_RELEASE}"
EVA_AGENT_RELEASE_BASE="${EVA_AGENT_RELEASE_BASE:-$(eva_agent_source release "$EVA_AGENT_VALUES_VERSION")}"
EVA_AGENT_REPOSITORY_RAW_BASE="${EVA_AGENT_REPOSITORY_RAW_BASE:-$(eva_agent_source scripts "$EVA_AGENT_RELEASE")}"
EVA_AGENT_SOURCE_NAME="$(eva_agent_source image "$EVA_AGENT_RELEASE")"

EVA_AGENT_QDRANT_VALUES_URL="${EVA_AGENT_QDRANT_VALUES_URL:-${EVA_AGENT_RELEASE_BASE}/eva-agent-qdrant/${EVA_AGENT_QDRANT_VALUES_FILE}}"
EVA_AGENT_VALUES_LAYOUT="$(eva_agent_values_layout "$EVA_AGENT_RELEASE")"
agent_release_values_listing="$(eva_agent_release_values_paths "$EVA_AGENT_VALUES_LAYOUT" "$EVA_AGENT_VALUES_VERSION")"
mapfile -t agent_release_values_paths <<< "$agent_release_values_listing"

echo "[info] EVA Agent source=${EVA_AGENT_SOURCE_NAME}"
echo "[info] EVA Agent chart base=${EVA_AGENT_CHART_BASE}"
echo "[info] EVA Agent release base=${EVA_AGENT_RELEASE_BASE}"
echo "[info] EVA Agent values layout=${EVA_AGENT_VALUES_LAYOUT}"
K3S_DEFAULT_VERSION="${K3S_DEFAULT_VERSION:?missing K3S_DEFAULT_VERSION (set in src/infra/version.yaml)}"
ORAS_VERSION="${ORAS_VERSION:-1.3.3}"

mkdir -p "$EVA_CACHE_ROOT"/{aws,apt,docker,nvidia,cuda,helm,k3s,k8s,nfs,eva-app,eva-vision,eva-agent,eva-iam,eva-dock,qdrant,tools,images}
mkdir -p "$EVA_CACHE_ROOT/docker/debs"
mkdir -p "$EVA_CACHE_ROOT/apt/debs"
mkdir -p "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs"
mkdir -p "$EVA_CACHE_ROOT/eva-agent/release/$EVA_AGENT_RELEASE"/{eva-agent,eva-agent-init,eva-agent-qdrant,eva-agent-vllm,plugins/eva-agent-qdrant}
mkdir -p "$EVA_CACHE_ROOT/display_mode_selector"

source "$REPO_ROOT/scripts/lib/download.sh"

download_deb_packages() {
  local output_dir="$1"
  shift

  (
    cd "$output_dir"
    "${SUDO_CMD[@]}" apt-get download "$@"
  )
}

resolve_deb_packages() {
  local -a pending=("$@")
  local -A resolved=()
  local package candidate_version dependency

  while [[ ${#pending[@]} -gt 0 ]]; do
    package="${pending[0]}"
    pending=("${pending[@]:1}")
    package="${package%%:*}"

    [[ -n "$package" && -z "${resolved[$package]:-}" ]] || continue
    candidate_version="$(apt-cache "${APT_CACHE_OPTIONS[@]}" policy "$package" | awk '/Candidate:/ { print $2; exit }')"
    [[ -n "$candidate_version" && "$candidate_version" != "(none)" ]] || continue

    resolved["$package"]=1
    while IFS= read -r dependency; do
      dependency="${dependency%%:*}"
      [[ "$dependency" != \<* && -n "$dependency" ]] && pending+=("$dependency")
    done < <(
      apt-cache "${APT_CACHE_OPTIONS[@]}" depends "$package" \
        | sed -nE 's/^[[:space:]]+\|?(PreDepends|Depends):[[:space:]]+([^[:space:]]+).*/\2/p'
    )
  done

  printf '%s\n' "${!resolved[@]}" | sort
}

prepare_display_mode_selector() {
  local dms_dir="$EVA_CACHE_ROOT/display_mode_selector"
  local dms_zip="${DISPLAY_MODE_SELECTOR_ZIP_PATH:-$dms_dir/NVIDIA-Display-Mode-Selector-Tool-1.72.0-July25.zip}"
  local dms_url="${DISPLAY_MODE_SELECTOR_URL:-}"
  local dms_target_dir="$dms_dir/mode_selector_1.72.0"
  local dms_binary="$dms_target_dir/linux/x64/displaymodeselector"

  if [[ ! -f "$dms_zip" && -n "$dms_url" ]]; then
    fetch "$dms_url" "$dms_zip"
  fi

  if [[ -f "$dms_zip" && ! -f "$dms_binary" ]]; then
    if command -v unzip >/dev/null 2>&1; then
      local tmp_dir
      tmp_dir="$(mktemp -d)"
      unzip -q -o "$dms_zip" -d "$tmp_dir"

      local extracted_root
      extracted_root="$(find "$tmp_dir" -type f -path '*/linux/x64/displaymodeselector' | head -n1 | sed 's#/linux/x64/displaymodeselector$##')"
      if [[ -n "$extracted_root" && -d "$extracted_root" ]]; then
        rm -rf "$dms_target_dir"
        mkdir -p "$dms_target_dir"
        cp -a "$extracted_root/"* "$dms_target_dir/"
      fi
      rm -rf "$tmp_dir"
    else
      echo "[warn] unzip not found, skip extracting display mode selector archive."
    fi
  fi

  if [[ -f "$dms_binary" ]]; then
    chmod +x "$dms_binary" || true
    echo "[ok] display mode selector prepared: $dms_binary"
  else
    echo "[warn] display mode selector not prepared."
    echo "       - expected zip: $dms_zip"
    echo "       - expected binary: $dms_binary"
    echo "       If needed, set DISPLAY_MODE_SELECTOR_URL and rerun this script."
  fi
}

check_required_url() {
  local url="$1"
  local status

  status="$(
    curl       --location       --silent       --output /dev/null       --write-out '%{http_code}'       --range 0-0       --connect-timeout 20       --max-time 60       "$url"
  )"

  if [[ "$status" == "200" ||
        "$status" == "206" ]]; then
    echo "[ok] required asset: $url"
    return 0
  fi

  echo "[missing] status=${status} url=${url}" >&2
  return 1
}

required_agent_urls=(
  "${EVA_AGENT_CHART_BASE}/eva-agent-${EVA_AGENT_CHART_VERSION}.tgz"
  "${EVA_AGENT_CHART_BASE}/eva-agent-vllm-${EVA_AGENT_VLLM_CHART_VERSION}.tgz"
  "${EVA_AGENT_CHART_BASE}/eva-agent-init-${EVA_AGENT_INIT_CHART_VERSION}.tgz"
  "${EVA_AGENT_RELEASE_BASE}/eva-agent/values-secret.yaml"
  "${EVA_AGENT_RELEASE_BASE}/eva-agent-init/values-k3s.yaml"
  "${EVA_AGENT_QDRANT_VALUES_URL}"
  "${agent_release_values_paths[@]/#/${EVA_AGENT_RELEASE_BASE}/}"
  "${EVA_AGENT_RELEASE_BASE}/plugins/eva-agent-qdrant/post-renderer.sh"
  "${EVA_AGENT_RELEASE_BASE}/plugins/eva-agent-qdrant/plugin.yaml"
  "${EVA_AGENT_REPOSITORY_RAW_BASE}/install_eva_agent.sh"
  "${EVA_AGENT_REPOSITORY_RAW_BASE}/install_eva_agent_dependencies.sh"
)

echo "[info] validating required EVA Agent release assets"

agent_assets_valid=true

for required_url in "${required_agent_urls[@]}"
do
  if ! check_required_url "$required_url"; then
    agent_assets_valid=false
  fi
done

if [[ "$agent_assets_valid" != "true" ]]; then
  echo "[ERROR] required EVA Agent release assets are incomplete." >&2
  echo "        source: ${EVA_AGENT_SOURCE_NAME}" >&2
  echo "        release: ${EVA_AGENT_RELEASE}" >&2
  echo "        no preparation downloads were started." >&2
  exit 1
fi

echo "[ok] required EVA Agent release assets are available"

# Direct URLs used by current Ansible infra roles
fetch "https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip" "$EVA_CACHE_ROOT/aws/awscli-exe-linux-x86_64.zip"
fetch "https://download.docker.com/linux/ubuntu/gpg" "$EVA_CACHE_ROOT/docker/docker.gpg"
fetch "https://nvidia.github.io/libnvidia-container/gpgkey" "$EVA_CACHE_ROOT/nvidia/libnvidia-container.gpgkey"
fetch "https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list" "$EVA_CACHE_ROOT/nvidia/nvidia-container-toolkit.list"
fetch "https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/x86_64/cuda-keyring_1.1-1_all.deb" "$EVA_CACHE_ROOT/cuda/cuda-keyring_1.1-1_all.deb"
fetch "https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-4" "$EVA_CACHE_ROOT/helm/get-helm-4"
chmod +x "$EVA_CACHE_ROOT/helm/get-helm-4"

# Download Docker Engine and all packages apt resolves for an airgap install.
# The prepared host must be Ubuntu with apt package indexes available.
if command -v apt-get >/dev/null 2>&1 && command -v dpkg >/dev/null 2>&1; then
  APT_CACHE_OPTIONS=()
  DOCKER_ARCH="$(dpkg --print-architecture)"
  DOCKER_CODENAME="$(. /etc/os-release && echo "${VERSION_CODENAME:-}")"
  if [[ -n "$DOCKER_CODENAME" ]]; then
    DOCKER_KEYRING="$(mktemp)"
    DOCKER_LIST="$(mktemp)"
    DOCKER_SOURCEPARTS="$(mktemp -d)"
    trap 'rm -rf "$DOCKER_KEYRING" "$DOCKER_LIST" "$DOCKER_SOURCEPARTS"' EXIT
    gpg --dearmor < "$EVA_CACHE_ROOT/docker/docker.gpg" > "$DOCKER_KEYRING"
    chmod 0644 "$DOCKER_KEYRING"
    printf 'deb [arch=%s signed-by=%s] https://download.docker.com/linux/ubuntu %s stable\n' \
      "$DOCKER_ARCH" "$DOCKER_KEYRING" "$DOCKER_CODENAME" > "$DOCKER_SOURCEPARTS/docker.list"
    if [[ -d /etc/apt/sources.list.d ]]; then
      find /etc/apt/sources.list.d -maxdepth 1 -type f \
        ! -name 'docker.list' -exec cp -a {} "$DOCKER_SOURCEPARTS/" \;
    fi
    "${SUDO_CMD[@]}" apt-get \
      -o Dir::Etc::sourceparts="$DOCKER_SOURCEPARTS" \
      -o APT::Get::List-Cleanup="0" update
    DOCKER_PACKAGES=(
      docker-ce
      docker-ce-cli
      containerd.io
      docker-buildx-plugin
      docker-compose-plugin
    )
    find "$EVA_CACHE_ROOT/docker/debs" -maxdepth 1 -type f -name '*.deb' -delete
    APT_CACHE_OPTIONS=(
      -o Dir::Etc::sourcelist=-
      -o "Dir::Etc::sourceparts=$DOCKER_SOURCEPARTS"
    )
    DOCKER_DEPENDENCIES="$(resolve_deb_packages "${DOCKER_PACKAGES[@]}")"
    mapfile -t DOCKER_DOWNLOAD_PACKAGES < <(
      printf '%s\n' "${DOCKER_PACKAGES[@]}" "$DOCKER_DEPENDENCIES" | sort -u
    )
    if [[ ${#DOCKER_DOWNLOAD_PACKAGES[@]} -eq 0 ]]; then
      echo "[ERROR] could not resolve Docker package dependencies from apt." >&2
      exit 1
    fi
    echo "[info] downloading Docker packages and dependencies: ${#DOCKER_DOWNLOAD_PACKAGES[@]} packages"
    download_deb_packages "$EVA_CACHE_ROOT/docker/debs" \
      -o Dir::Etc::sourcelist='-' \
      -o Dir::Etc::sourceparts="$DOCKER_SOURCEPARTS" \
      "${DOCKER_DOWNLOAD_PACKAGES[@]}"
    "${SUDO_CMD[@]}" rm -rf \
      "$EVA_CACHE_ROOT/docker/debs/partial" \
      "$EVA_CACHE_ROOT/docker/debs/lock"
    find "$EVA_CACHE_ROOT/docker/debs" -maxdepth 1 -type f -name '*.deb' -print \
      | sort > "$EVA_CACHE_ROOT/docker/debs/manifest.txt"
    rm -rf "$DOCKER_KEYRING" "$DOCKER_LIST" "$DOCKER_SOURCEPARTS"
    APT_CACHE_OPTIONS=()
    echo "[ok] Docker packages prepared under $EVA_CACHE_ROOT/docker/debs"
  else
    echo "[warn] Ubuntu VERSION_CODENAME not found; Docker package download skipped."
  fi
else
  echo "[warn] apt-get/dpkg not found; Docker package download skipped."
fi

# Download Ubuntu packages required by the base and NFS Ansible roles.
# These packages are installed from out/cache/apt/debs on an airgap host.
if command -v apt-get >/dev/null 2>&1 && command -v dpkg >/dev/null 2>&1; then
  APT_CACHE_OPTIONS=()
  BASE_PACKAGES=(
    unzip
    curl
    gnupg
    nfs-kernel-server
    nfs-common
    keyutils
  )
  BASE_EXCLUDED_PACKAGES=(
    systemd
    systemd-dev
    systemd-sysv
    systemd-resolved
    systemd-timesyncd
    systemd-oomd
    udev
    libsystemd-shared
    libsystemd0
    libudev1
    libnss-systemd
    libpam-systemd
    dpkg
    libc6
  )
  find "$EVA_CACHE_ROOT/apt/debs" -maxdepth 1 -type f -name '*.deb' -delete
  BASE_DEPENDENCIES="$(resolve_deb_packages "${BASE_PACKAGES[@]}")"
  mapfile -t BASE_DOWNLOAD_PACKAGES < <(
    printf '%s\n' "$BASE_DEPENDENCIES" \
      | grep -F -x -v -f <(printf '%s\n' "${BASE_EXCLUDED_PACKAGES[@]}")
  )
  if [[ ${#BASE_DOWNLOAD_PACKAGES[@]} -eq 0 ]]; then
    echo "[ERROR] could not resolve base/NFS package dependencies from apt." >&2
    exit 1
  fi
  echo "[info] downloading base/NFS packages and dependencies: ${#BASE_DOWNLOAD_PACKAGES[@]} packages"
  download_deb_packages "$EVA_CACHE_ROOT/apt/debs" "${BASE_DOWNLOAD_PACKAGES[@]}"
  rm -rf "$EVA_CACHE_ROOT/apt/debs/partial" "$EVA_CACHE_ROOT/apt/debs/lock"
  find "$EVA_CACHE_ROOT/apt/debs" -maxdepth 1 -type f -name '*.deb' -print \
    | sort > "$EVA_CACHE_ROOT/apt/debs/manifest.txt"
  echo "[ok] base/NFS packages prepared under $EVA_CACHE_ROOT/apt/debs"
fi

# Download NVIDIA Container Toolkit packages for airgap installation.
if command -v apt-get >/dev/null 2>&1 && command -v dpkg >/dev/null 2>&1; then
  APT_CACHE_OPTIONS=()
  NVIDIA_TOOLKIT_PACKAGES=(
    libnvidia-container1
    libnvidia-container-tools
    nvidia-container-toolkit-base
    nvidia-container-toolkit
  )
  NVIDIA_TOOLKIT_DEPENDENCIES="$(resolve_deb_packages "${NVIDIA_TOOLKIT_PACKAGES[@]}")"
  find "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs" -maxdepth 1 -type f -name '*.deb' -delete
  echo "[info] downloading NVIDIA Container Toolkit packages and dependencies"
  mapfile -t NVIDIA_TOOLKIT_DOWNLOAD_PACKAGES < <(
    printf '%s\n' "${NVIDIA_TOOLKIT_PACKAGES[@]}" "$NVIDIA_TOOLKIT_DEPENDENCIES" | sort -u
  )
  download_deb_packages "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs" \
    "${NVIDIA_TOOLKIT_DOWNLOAD_PACKAGES[@]}"
  "${SUDO_CMD[@]}" rm -rf "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs/partial" "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs/lock"
  find "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs" -maxdepth 1 -type f -name '*.deb' -print \
    | sort > "$EVA_CACHE_ROOT/nvidia/container-toolkit-debs/manifest.txt"
fi
fetch "https://get.k3s.io" "$EVA_CACHE_ROOT/k3s/install_k3s.sh"
chmod +x "$EVA_CACHE_ROOT/k3s/install_k3s.sh"
fetch "https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/v0.18.0/deployments/static/nvidia-device-plugin.yml" "$EVA_CACHE_ROOT/k8s/nvidia-device-plugin-v0.18.0.yml"
fetch "https://dl.k8s.io/release/stable.txt" "$EVA_CACHE_ROOT/k8s/stable.txt"

# Resolve and download stable kubectl binaries
KUBECTL_STABLE="$(tr -d '\n\r' < "$EVA_CACHE_ROOT/k8s/stable.txt")"
fetch "https://dl.k8s.io/release/${KUBECTL_STABLE}/bin/linux/amd64/kubectl" "$EVA_CACHE_ROOT/k8s/kubectl-${KUBECTL_STABLE}-linux-amd64"
fetch "https://dl.k8s.io/release/${KUBECTL_STABLE}/bin/linux/arm64/kubectl" "$EVA_CACHE_ROOT/k8s/kubectl-${KUBECTL_STABLE}-linux-arm64"
chmod +x "$EVA_CACHE_ROOT/k8s/kubectl-${KUBECTL_STABLE}-linux-amd64" "$EVA_CACHE_ROOT/k8s/kubectl-${KUBECTL_STABLE}-linux-arm64"

# NFS CSI chart sources used by helm role
fetch "https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/master/charts/index.yaml" "$EVA_CACHE_ROOT/nfs/index.yaml"
NFS_VER="4.11.0"
fetch "https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/master/charts/v${NFS_VER}/csi-driver-nfs-${NFS_VER}.tgz" "$EVA_CACHE_ROOT/nfs/csi-driver-nfs-${NFS_VER}.tgz"

# Helpful extras for offline k3s binary install
# GitHub API can return 403 when rate-limited; do not fail whole script.
K3S_VER="${K3S_VERSION:-$K3S_DEFAULT_VERSION}"
if [[ -z "${K3S_VER}" ]]; then
  # Prefer stable channel API (no GitHub API rate-limit issue)
  if fetch_optional "https://update.k3s.io/v1-release/channels/stable" "$EVA_CACHE_ROOT/k3s/stable-channel.json"; then
    K3S_VER="$(
      python3 - <<'PY' "$EVA_CACHE_ROOT/k3s/stable-channel.json"
import json
import sys

path = sys.argv[1]
try:
    with open(path, "r", encoding="utf-8") as f:
        data = json.load(f)
    print(data.get("data") or data.get("latest") or "")
except Exception:
    print("")
PY
    )"
    if [[ -z "${K3S_VER}" ]]; then
      K3S_VER="$(grep -m1 -oE '"(data|latest)"\s*:\s*"[^"]*"' "$EVA_CACHE_ROOT/k3s/stable-channel.json" | sed -E 's/.*:\s*"//;s/"$//')"
    fi
  fi
fi
if [[ -z "${K3S_VER}" ]]; then
  # Fallback: GitHub API
  if fetch_optional "https://api.github.com/repos/k3s-io/k3s/releases/latest" "$EVA_CACHE_ROOT/k3s/latest-release.json"; then
    K3S_VER="$(grep -m1 -o '"tag_name": *"[^"]*"' "$EVA_CACHE_ROOT/k3s/latest-release.json" | sed 's/.*"tag_name": *"//;s/"$//')"
  fi
fi

if [[ -z "${K3S_VER}" ]]; then
  echo "[warn] could not resolve k3s version automatically."
  echo "       rerun with explicit version, for example:"
  echo "       K3S_VERSION=v1.36.2+k3s1 ./scripts/download/download_offline_assets.sh"
  exit 1
fi
K3S_AIRGAP_IMAGES_ARCHIVE="k3s-airgap-images-${DOCKER_ARCH:-amd64}.tar.zst"
fetch "https://github.com/k3s-io/k3s/releases/download/${K3S_VER//+/%2B}/${K3S_AIRGAP_IMAGES_ARCHIVE}" "$EVA_CACHE_ROOT/k3s/$K3S_AIRGAP_IMAGES_ARCHIVE"

cat > "$EVA_CACHE_ROOT/k3s/latest-release.json" <<JSON
{"tag_name":"${K3S_VER}"}
JSON

fetch "https://github.com/k3s-io/k3s/releases/download/${K3S_VER}/k3s" "$EVA_CACHE_ROOT/k3s/k3s-${K3S_VER}-linux-amd64"
fetch "https://github.com/k3s-io/k3s/releases/download/${K3S_VER}/k3s-arm64" "$EVA_CACHE_ROOT/k3s/k3s-${K3S_VER}-linux-arm64"
chmod +x "$EVA_CACHE_ROOT/k3s/k3s-${K3S_VER}-linux-amd64" "$EVA_CACHE_ROOT/k3s/k3s-${K3S_VER}-linux-arm64"

fetch "https://get.helm.sh/helm4-latest-version" "$EVA_CACHE_ROOT/helm/helm4-latest-version.txt"
HELM_VER="$(tr -d '\n\r' < "$EVA_CACHE_ROOT/helm/helm4-latest-version.txt")"
if [[ -n "${HELM_VER}" ]]; then
  fetch "https://get.helm.sh/helm-${HELM_VER}-linux-amd64.tar.gz" "$EVA_CACHE_ROOT/helm/helm-${HELM_VER}-linux-amd64.tar.gz"
  fetch "https://get.helm.sh/helm-${HELM_VER}-linux-amd64.tar.gz.sha256" "$EVA_CACHE_ROOT/helm/helm-${HELM_VER}-linux-amd64.tar.gz.sha256"
  fetch "https://get.helm.sh/helm-${HELM_VER}-linux-arm64.tar.gz" "$EVA_CACHE_ROOT/helm/helm-${HELM_VER}-linux-arm64.tar.gz"
  fetch "https://get.helm.sh/helm-${HELM_VER}-linux-arm64.tar.gz.sha256" "$EVA_CACHE_ROOT/helm/helm-${HELM_VER}-linux-arm64.tar.gz.sha256"
fi

# EVA App / Vision / Agent / IAM / Dock charts
EVA_APP_CHART_BASE="${EVA_APP_CHART_BASE:-$(eva_product_chart_base app "$EVA_APP_CHART_VERSION")}"
EVA_IAM_CHART_BASE="${EVA_IAM_CHART_BASE:-$(eva_product_chart_base iam "$EVA_IAM_CHART_VERSION")}"
EVA_APP_CHART_FALLBACK_BASE="${EVA_APP_CHART_FALLBACK_BASE-$(eva_product_chart_fallback_base app "$EVA_APP_CHART_VERSION")}"
EVA_IAM_CHART_FALLBACK_BASE="${EVA_IAM_CHART_FALLBACK_BASE-$(eva_product_chart_fallback_base iam "$EVA_IAM_CHART_VERSION")}"
# Custom primary endpoints do not silently fall back to a public product chart.
app_fallback_url="${EVA_APP_CHART_FALLBACK_URL-}"
iam_fallback_url="${EVA_IAM_CHART_FALLBACK_URL-}"
if [[ -z "${EVA_APP_CHART_FALLBACK_URL+x}" && -n "$EVA_APP_CHART_FALLBACK_BASE" &&
      "$EVA_APP_CHART_BASE" == "$(eva_product_chart_base app "$EVA_APP_CHART_VERSION")" ]]; then
  app_fallback_url="${EVA_APP_CHART_FALLBACK_BASE%/}/eva-app-${EVA_APP_CHART_VERSION}.tgz"
fi
if [[ -z "${EVA_IAM_CHART_FALLBACK_URL+x}" && -n "$EVA_IAM_CHART_FALLBACK_BASE" &&
      "$EVA_IAM_CHART_BASE" == "$(eva_product_chart_base iam "$EVA_IAM_CHART_VERSION")" ]]; then
  iam_fallback_url="${EVA_IAM_CHART_FALLBACK_BASE%/}/eva-iam-${EVA_IAM_CHART_VERSION}.tgz"
fi
# EVA-Dock 은 GitHub Pages 가 아니라 저장소 main 브랜치의 raw 경로에 tgz 를 게시합니다.
EVA_DOCK_CHART_BASE="${EVA_DOCK_CHART_BASE:-https://raw.githubusercontent.com/spectrabrain/eva-dock-chart/main}"
fetch_chart "$EVA_APP_CHART_BASE/eva-app-${EVA_APP_CHART_VERSION}.tgz" "$app_fallback_url" "$EVA_CACHE_ROOT/eva-app/eva-app-${EVA_APP_CHART_VERSION}.tgz"
fetch_chart "$EVA_IAM_CHART_BASE/eva-iam-${EVA_IAM_CHART_VERSION}.tgz" "$iam_fallback_url" "$EVA_CACHE_ROOT/eva-iam/eva-iam-${EVA_IAM_CHART_VERSION}.tgz"
fetch "${EVA_DOCK_CHART_BASE%/}/eva-dock-${EVA_DOCK_CHART_VERSION}.tgz" "$EVA_CACHE_ROOT/eva-dock/eva-dock-${EVA_DOCK_CHART_VERSION}.tgz"
fetch "$(eva_vision_source chart "$EVA_VISION_CHART_VERSION")/eva-vision-${EVA_VISION_CHART_VERSION}.tgz" "$EVA_CACHE_ROOT/eva-vision/eva-vision-${EVA_VISION_CHART_VERSION}.tgz"
fetch "${EVA_AGENT_CHART_BASE}/eva-agent-${EVA_AGENT_CHART_VERSION}.tgz" "$EVA_CACHE_ROOT/eva-agent/eva-agent-${EVA_AGENT_CHART_VERSION}.tgz"
fetch "${EVA_AGENT_CHART_BASE}/eva-agent-vllm-${EVA_AGENT_VLLM_CHART_VERSION}.tgz" "$EVA_CACHE_ROOT/eva-agent/eva-agent-vllm-${EVA_AGENT_VLLM_CHART_VERSION}.tgz"
fetch "${EVA_AGENT_CHART_BASE}/eva-agent-init-${EVA_AGENT_INIT_CHART_VERSION}.tgz" "$EVA_CACHE_ROOT/eva-agent/eva-agent-init-${EVA_AGENT_INIT_CHART_VERSION}.tgz"
fetch_chart "https://github.com/qdrant/qdrant-helm/releases/download/qdrant-${QDRANT_CHART_VERSION}/qdrant-${QDRANT_CHART_VERSION}.tgz" \
  "${EVA_QDRANT_CHART_FALLBACK_URL-https://raw.githubusercontent.com/spectrabrain/eva-agent-chart/chartmuseum/qdrant-${QDRANT_CHART_VERSION}.tgz}" \
  "$EVA_CACHE_ROOT/qdrant/qdrant-${QDRANT_CHART_VERSION}.tgz"

# EVA Agent release values/templates/scripts
AGENT_RELEASE_BASE="${EVA_AGENT_RELEASE_BASE}"
fetch "${AGENT_RELEASE_BASE}/eva-agent/values-secret.yaml" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/eva-agent/values-secret.yaml"
fetch "${AGENT_RELEASE_BASE}/eva-agent-init/values-k3s.yaml" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/eva-agent-init/values-k3s.yaml"
# 릴리스마다 이 파일이 빠지는 일이 있습니다 (agent 3.1.0 에 없었고, plugins/eva-agent-qdrant/*
# 는 있었습니다). 여기서 죽으면 vllm values·kustomize·oras·manifest 까지 전부 안 받아지므로,
# 원인과 우회 방법을 그 자리에서 알려줍니다.
if ! fetch_optional "${EVA_AGENT_QDRANT_VALUES_URL}" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/eva-agent-qdrant/${EVA_AGENT_QDRANT_VALUES_FILE}"; then
  echo "[ERROR] qdrant values 를 받지 못했습니다:" >&2
  echo "        ${EVA_AGENT_QDRANT_VALUES_URL}" >&2
  echo "        404 면 agent 릴리스 ${EVA_AGENT_RELEASE} 에 이 파일이 배포되지 않은 것입니다." >&2
  echo "        다른 릴리스의 파일로 우회할 수 있습니다 (내용이 버전 비의존적입니다):" >&2
  echo "        EVA_AGENT_QDRANT_VALUES_URL=<다른 릴리스의 url> $0" >&2
  exit 1
fi

# eva-agent and every supported vLLM GPU profile, in each image-source variant
# the release layout publishes. Cache names mirror the upstream names.
for path in "${agent_release_values_paths[@]}"; do
  fetch "${AGENT_RELEASE_BASE}/${path}" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/${path}"
done
fetch "${AGENT_RELEASE_BASE}/plugins/eva-agent-qdrant/post-renderer.sh" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/plugins/eva-agent-qdrant/post-renderer.sh"
fetch "${AGENT_RELEASE_BASE}/plugins/eva-agent-qdrant/plugin.yaml" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/plugins/eva-agent-qdrant/plugin.yaml"
fetch "${EVA_AGENT_REPOSITORY_RAW_BASE}/install_eva_agent.sh" "$EVA_CACHE_ROOT/eva-agent/install_eva_agent.sh"
fetch "${EVA_AGENT_REPOSITORY_RAW_BASE}/install_eva_agent_dependencies.sh" "$EVA_CACHE_ROOT/eva-agent/install_eva_agent_dependencies.sh"
chmod +x "$EVA_CACHE_ROOT/eva-agent/install_eva_agent.sh" "$EVA_CACHE_ROOT/eva-agent/install_eva_agent_dependencies.sh" "$EVA_CACHE_ROOT/eva-agent/release/${EVA_AGENT_RELEASE}/plugins/eva-agent-qdrant/post-renderer.sh"

# kustomize offline binary
KUSTOMIZE_ARCHIVE="kustomize_v${KUSTOMIZE_VERSION}_linux_amd64.tar.gz"
fetch "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize%2Fv${KUSTOMIZE_VERSION}/${KUSTOMIZE_ARCHIVE}" "$EVA_CACHE_ROOT/tools/${KUSTOMIZE_ARCHIVE}"
tar -xzf "$EVA_CACHE_ROOT/tools/${KUSTOMIZE_ARCHIVE}" -C "$EVA_CACHE_ROOT/tools"
chmod +x "$EVA_CACHE_ROOT/tools/kustomize"

# ORAS is used on the Airgap server to seed Qdrant snapshot OCI artifacts into
# Local Harbor.  The snapshot-sync container carries the same client for pod-side pulls.
case "$(uname -m)" in
  x86_64|amd64) ORAS_ARCH=amd64 ;;
  aarch64|arm64) ORAS_ARCH=arm64 ;;
  *) echo "[ERROR] unsupported architecture for ORAS: $(uname -m)" >&2; exit 1 ;;
esac
ORAS_ARCHIVE="oras_${ORAS_VERSION}_linux_${ORAS_ARCH}.tar.gz"
fetch "https://github.com/oras-project/oras/releases/download/v${ORAS_VERSION}/${ORAS_ARCHIVE}" "$EVA_CACHE_ROOT/tools/${ORAS_ARCHIVE}"
tar -xzf "$EVA_CACHE_ROOT/tools/${ORAS_ARCHIVE}" -C "$EVA_CACHE_ROOT/tools" oras
chmod +x "$EVA_CACHE_ROOT/tools/oras"

# Optional: build NVIDIA driver offline apt repo
if [[ "${DOWNLOAD_NVIDIA_DRIVER_REPO:-true}" == "true" ]]; then
  chmod +x "$REPO_ROOT/scripts/download/build_nvidia_driver_repo.sh"
  "$REPO_ROOT/scripts/download/build_nvidia_driver_repo.sh" "${NVIDIA_DRIVER_PACKAGE:-nvidia-driver-580-open}"
fi

# Optional: NVIDIA display mode selector archive download/extract
prepare_display_mode_selector

# A signing key alone cannot satisfy cuda-toolkit-12-8 on an airgap host.
# This builder uses private APT state and download-only resolution, never install.
bash "$REPO_ROOT/scripts/download/build_cuda_toolkit_repo.sh" download

cat > "$EVA_CACHE_ROOT/manifest.txt" <<MANIFEST
Generated: $(date -Iseconds)
kubectl_stable: ${KUBECTL_STABLE}
k3s_stable: ${K3S_VER:-unknown}
helm4_stable: ${HELM_VER:-unknown}
eva_app_chart: ${EVA_APP_CHART_VERSION}
eva_vision_chart: ${EVA_VISION_CHART_VERSION}
eva_agent_chart: ${EVA_AGENT_CHART_VERSION}
eva_agent_vllm_chart: ${EVA_AGENT_VLLM_CHART_VERSION}
eva_agent_init_chart: ${EVA_AGENT_INIT_CHART_VERSION}
eva_iam_chart: ${EVA_IAM_CHART_VERSION}
eva_dock_chart: ${EVA_DOCK_CHART_VERSION}
qdrant_chart: ${QDRANT_CHART_VERSION}
eva_agent_release: ${EVA_AGENT_RELEASE}
eva_agent_release_values: ${EVA_AGENT_VALUES_VERSION}
kustomize: ${KUSTOMIZE_VERSION}

Files:
$(find "$EVA_CACHE_ROOT" -maxdepth 5 -type f | sort)
MANIFEST

echo "[done] Offline assets downloaded under $EVA_CACHE_ROOT"
echo "[hint] EVA 이미지는 ./scripts/download/download_eva_images.sh 실행 후 Harbor로 push하세요"
echo "[hint] EVA model cache는 ./scripts/download/download_eva_models.sh 로 다운로드하세요"
