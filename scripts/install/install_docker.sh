#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
EVA_CACHE_ROOT="${EVA_CACHE_ROOT:-$REPO_ROOT/out/cache}"
PACKAGE_DIR="${DOCKER_PACKAGE_DIR:-$EVA_CACHE_ROOT/docker/debs}"
GPG_URL="${DOCKER_GPG_URL:-https://download.docker.com/linux/ubuntu/gpg}"
GPG_PATH="${DOCKER_GPG_PATH:-$EVA_CACHE_ROOT/docker/docker.gpg}"
REPO_URL="${DOCKER_REPO_URL:-https://download.docker.com/linux/ubuntu}"
AIRGAP="${AIRGAP_MODE:-false}"

docker_validate_plan() {
  awk '
    /^Remv / {bad=1}
    /^Inst / {
      p=$2; sub(/:.*/, "", p)
      if ($3 ~ /^\[/ || p ~ /^(systemd|libsystemd|udev|libudev|libc6|linux-|nvidia-|libnvidia-|gcc-[0-9]+-base)/ || p=="libc-bin" || p=="dpkg" || p=="libgcc-s1") bad=1
      added[$2]=1
    }
    /^Conf / {if (!added[$2]) bad=1}
    END {exit bad}
  ' "$1" || { echo '[STOP] Offline Docker requires changes to installed/protected packages.' >&2; return 1; }
}

install_docker_offline() {
  local run audit package version arch native deb cached record previous
  local -a packages roots=(docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin)
  local -A versions=()
  require_cmd dpkg-deb
  require_cmd dpkg-query
  # Never inherit a preparer's simulated status or conceal a pre-existing fault.
  "${SUDO[@]}" env -u APT_CONFIG apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  audit="$("${SUDO[@]}" dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] Unfinished dpkg transactions:\n%s\n' "$audit" >&2; return 1; }
  [[ -d "$PACKAGE_DIR" ]] || { echo "[ERROR] Missing Docker package directory: $PACKAGE_DIR" >&2; return 1; }
  mapfile -d '' -t packages < <(find "$PACKAGE_DIR" -maxdepth 1 -type f -name '*.deb' -print0 | sort -z)
  (( ${#packages[@]} > 0 )) || { echo "[ERROR] No Docker DEBs in $PACKAGE_DIR" >&2; return 1; }
  native="$(dpkg --print-architecture)"
  run="$(mktemp -d /var/tmp/eva-docker-offline.XXXXXX)"
  chmod 0755 "$run"
  mkdir -p "$run/repo" "$run/empty" "$run/lists/partial" "$run/archives/partial"
  cp /var/lib/dpkg/status "$run/status.before"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$run/packages.before.tsv"
  awk -F '\t' '$3=="installed" {
    printf "Package: %s\nPin: version %s\nPin-Priority: 1001\n\n", $1,$2
  }' "$run/packages.before.tsv" >"$run/preferences"
  : >"$run/repo/Packages"
  for deb in "${packages[@]}"; do
    package="$(dpkg-deb -f "$deb" Package)"
    version="$(dpkg-deb -f "$deb" Version)"
    arch="$(dpkg-deb -f "$deb" Architecture)"
    [[ "$arch" == "$native" || "$arch" == all ]] || continue
    # Host OS/driver migrations never belong to Docker bootstrap.
    case "$package" in
      systemd*|libsystemd*|udev|libudev*|libc6*|libc-bin|dpkg|libgcc-s1|gcc-[0-9]*-base|linux-*|nvidia-*|libnvidia-*) continue ;;
    esac
    previous="${versions[$package:$arch]:-}"
    [[ -z "$previous" || "$previous" == "$version" ]] || {
      echo "[STOP] Multiple bundled versions of $package:$arch" >&2; return 1;
    }
    [[ -z "$previous" ]] || continue
    versions[$package:$arch]="$version"
    cached="${package}_${version//:/%3a}_${arch}.deb"
    record="$package-$arch.deb"
    ln -s "$(readlink -f "$deb")" "$run/repo/$record"
    ln -s "$run/repo/$record" "$run/archives/$cached"
    {
      dpkg-deb -f "$deb"
      printf 'Filename: ./%s\nSize: %s\nSHA256: %s\n\n' "$record" \
        "$(stat -Lc '%s' "$deb")" "$(sha256sum "$deb" | cut -d ' ' -f1)"
    } >>"$run/repo/Packages"
  done
  printf 'deb [trusted=yes arch=%s] file:%s/repo ./\n' "$native" "$run" >"$run/sources.list"
  cat >"$run/apt.conf" <<EOF
Dir::Etc::main "/dev/null";
Dir::Etc::parts "$run/empty";
Dir::Etc::sourcelist "$run/sources.list";
Dir::Etc::sourceparts "$run/empty";
Dir::Etc::preferences "$run/preferences";
Dir::Etc::preferencesparts "$run/empty";
Dir::State::status "$run/status.before";
Dir::State::lists "$run/lists";
Dir::State::extended_states "$run/extended_states";
Dir::Cache::archives "$run/archives";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "$run";
APT::Architecture "$native";
APT::Install-Recommends "false";
Acquire::Languages "none";
EOF
  {
    printf 'APT::Architectures { "%s";\n' "$native"
    while IFS= read -r arch; do [[ -z "$arch" ]] || printf '"%s";\n' "$arch"; done < <(dpkg --print-foreign-architectures)
    echo '};'
  } >>"$run/apt.conf"
  local -a apt=("${SUDO[@]}" env LC_ALL=C "APT_CONFIG=$run/apt.conf" apt-get)
  echo "[INFO] Offline Docker logs: $run"
  "${apt[@]}" -o APT::Update::Error-Mode=any update >"$run/update.log" 2>&1 || { tail -n 20 "$run/update.log"; return 1; }
  "${apt[@]}" --simulate --no-remove --no-install-recommends install "${roots[@]}" >"$run/plan.log" 2>&1 || {
    tail -n 24 "$run/plan.log"; return 1;
  }
  docker_validate_plan "$run/plan.log" || { cat "$run/plan.log"; return 1; }
  "${apt[@]}" --download-only --no-download --yes --no-remove --no-install-recommends install "${roots[@]}" \
    >"$run/stage.log" 2>&1 || { tail -n 20 "$run/stage.log"; return 1; }
  cmp -s /var/lib/dpkg/status "$run/status.before" || { echo '[STOP] Concurrent package change.' >&2; return 1; }
  # Only new packages from the private local repository can reach this apply.
  "${apt[@]}" -o Dir::State::status=/var/lib/dpkg/status -o APT::Get::allow-downgrades=false \
    -o APT::Get::allow-change-held-packages=false --yes --no-download --no-remove --no-install-recommends \
    install "${roots[@]}" 2>&1 | tee "$run/install.log"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$run/packages.after.tsv"
  awk -F '\t' 'NR==FNR {if ($3=="installed") before[$1]=$2; next}
    $1 in before {if ($2!=before[$1] || $3!="installed") bad=1; delete before[$1]}
    END {for (p in before) bad=1; exit bad}' "$run/packages.before.tsv" "$run/packages.after.tsv"
  for package in "${roots[@]}"; do
    [[ "$(dpkg-query -W -f='${Status}' "$package")" == 'install ok installed' ]] || return 1
  done
  audit="$("${SUDO[@]}" dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] dpkg audit:\n%s\n' "$audit" >&2; return 1; }
  "${SUDO[@]}" env -u APT_CONFIG apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  echo '[OK] Offline Docker installed; existing package versions preserved.'
}

usage() {
  cat <<USAGE
Usage: ./scripts/install/install_docker.sh [options]

Options:
  --airgap              Install Docker from out/cache/docker/debs/*.deb
  --package-dir <dir>   Override offline package directory
  --help                Show this help

Environment:
  AIRGAP_MODE=true      Same as --airgap
  DOCKER_PACKAGE_DIR    Offline package directory
USAGE
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --airgap) AIRGAP=true; shift ;;
    --package-dir) PACKAGE_DIR="${2:?--package-dir requires a value}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "[ERROR] unknown argument: $1" >&2; usage; exit 1 ;;
  esac
done

if [[ "$EUID" -eq 0 ]]; then
  SUDO=()
else
  SUDO=(sudo)
fi

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || { echo "[ERROR] required command not found: $1" >&2; exit 1; }
}

require_cmd apt-get
require_cmd dpkg
require_cmd systemctl
mkdir -p "$(dirname "$GPG_PATH")"

if command -v docker >/dev/null 2>&1; then
  echo "[skip] Docker already installed: $(docker --version)"
else
  if [[ "$AIRGAP" == "true" ]]; then
    install_docker_offline
  else
    require_cmd curl
    require_cmd lsb_release
    echo "[install] Docker from official repository"
    "${SUDO[@]}" apt-get update
    "${SUDO[@]}" apt-get install -y apt-transport-https ca-certificates curl gnupg lsb-release
    "${SUDO[@]}" install -m 0755 -d /etc/apt/keyrings
    if [[ ! -f "$GPG_PATH" ]]; then
      curl -fsSL "$GPG_URL" -o "$GPG_PATH"
    fi
    "${SUDO[@]}" install -m 0644 "$GPG_PATH" /etc/apt/keyrings/docker.asc
    ARCH="$(dpkg --print-architecture)"
    # shellcheck source=/dev/null
    CODENAME="$(. /etc/os-release && echo "${VERSION_CODENAME:-}")"
    [[ -n "$CODENAME" ]] || { echo "[ERROR] Ubuntu VERSION_CODENAME is unavailable" >&2; exit 1; }
    printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] %s %s stable\n' "$ARCH" "$REPO_URL" "$CODENAME" \
      | "${SUDO[@]}" tee /etc/apt/sources.list.d/docker.list >/dev/null
    "${SUDO[@]}" apt-get update
    "${SUDO[@]}" apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
  fi
fi

if ! docker info >/dev/null 2>&1; then
  "${SUDO[@]}" systemctl enable --now docker
fi

TARGET_USER="${SUDO_USER:-${USER}}"
if ! id -nG "$TARGET_USER" 2>/dev/null | tr ' ' '\n' | grep -qx docker; then
  "${SUDO[@]}" usermod -aG docker "$TARGET_USER"
fi

echo "[ok] Docker installed and running: $(docker --version 2>/dev/null || sudo docker --version)"
if docker compose version >/dev/null 2>&1 || sudo docker compose version >/dev/null 2>&1; then
  echo "[ok] Docker Compose plugin is available"
else
  echo "[ERROR] Docker Compose plugin is not available" >&2
  exit 1
fi
echo "[info] Log out and back in for docker group membership to take effect."
