#!/usr/bin/env bash
# New installations only. Existing broken stacks require a reviewed recovery,
# not an implicit driver/core OS upgrade or a silent state:present success.
set -euo pipefail
# Shared absolute APT archive binding and exact installed-version pins.
# shellcheck source=src/infra/roles/gpu/files/install_cuda_offline.sh
. "$(dirname "${BASH_SOURCE[0]}")/install_cuda_offline.sh"

driver_validate_plan() {
  local plan="$1" version="${2:-}" branch="${3:-}" name old new
  awk -v version="$version" -v branch="$branch" '
    /^Remv / {bad=1}
    /^Inst / {
      name=$2; sub(/:.*/, "", name)
      driver=(name ~ /^(nvidia-(driver|dkms|kernel-(source|common)|utils|compute-utils|firmware)-|libnvidia-(cfg1|common|compute|decode|encode|extra|fbc1|gl)-|xserver-xorg-video-nvidia-)/)
      if ($3 ~ /^\[/ && (!driver || version=="" || $4!="(" version || name !~ ("-" branch "(-|$)"))) bad=1
      if (name ~ /^(linux-image|linux-modules|linux-generic|linux-oem|systemd|libsystemd|udev|libudev)/ || name=="libc6" || name=="libc-bin" || name=="dpkg") bad=1
      added[$2]=1
    }
    /^Conf / {if (!added[$2]) bad=1}
    END {exit bad}
  ' "$plan" || { echo '[STOP] Driver plan changes unrelated installed packages or kernel/core OS; review target state first.' >&2; return 1; }
  while read -r name old new; do
    dpkg --compare-versions "$new" ge "$old" || { echo "[STOP] Driver downgrade: $name" >&2; return 1; }
  done < <(awk '/^Inst / && $3 ~ /^\[/ {old=$3; gsub(/[\[\]]/,"",old); new=$4; sub(/^\(/,"",new); print $2,old,new}' "$plan")
}

driver_write_pins() {
  # Only the selected NVIDIA stack may advance as one dependency-resolved set.
  # All unrelated installed packages remain at their exact revision.
  awk -F '\t' '$1 !~ /^(nvidia-(driver|dkms|kernel-(source|common)|utils|compute-utils|firmware)-|libnvidia-(cfg1|common|compute|decode|encode|extra|fbc1|gl)-|xserver-xorg-video-nvidia-)/' | cuda_write_pins
}

driver_offline_main() {
  export LC_ALL=C
  local repo="${1:?repository required}" requested="${2:-}" package version kernel run audit expected
  [[ $EUID == 0 ]] || return 2
  # shellcheck source=/dev/null
  . /etc/os-release
  [[ "$ID" == ubuntu && "$VERSION_ID" == 24.04 && "$(dpkg --print-architecture)" == amd64 ]] || {
    echo '[STOP] Driver bundle supports Ubuntu24.04 amd64 only.' >&2; return 2;
  }
  repo="$(cd "$repo" && pwd -P)"
  [[ "$repo" != *[[:space:]]* && -f "$repo/driver.env" ]] || {
    echo '[STOP] Rebuild driver Bundle with --target-kernel; driver.env is required.' >&2; return 2;
  }
  (cd "$repo" && sha256sum --quiet -c SHA256SUMS)
  # Do not source archive-supplied shell code.
  package="$(sed -n 's/^driver_package=//p' "$repo/driver.env")"
  version="$(sed -n 's/^driver_version=//p' "$repo/driver.env")"
  kernel="$(sed -n 's/^target_kernel=//p' "$repo/driver.env")"
  [[ "$package" =~ ^nvidia-driver-[0-9]+(-open)?$ && "$version" =~ ^[0-9][a-zA-Z0-9.+:~_-]*$ && "$kernel" == "$(uname -r)" ]] || {
    echo '[STOP] Invalid driver metadata or target kernel differs from Bundle. Rebuild for the actual uname -r.' >&2; return 1;
  }
  [[ -z "$requested" || "$requested" == "$package" || "$requested" == "$package=$version" ]] || {
    echo "[STOP] Requested driver $requested does not match Bundle $package=$version." >&2; return 1;
  }
  if [[ -d /sys/firmware/efi ]]; then
    if ! command -v mokutil >/dev/null || ! mokutil --sb-state | grep -q 'SecureBoot disabled'; then
      echo '[STOP] Secure Boot enabled/unknown: arrange approved signed modules/MOK enrollment first.' >&2; return 1;
    fi
  fi
  unset APT_CONFIG
  apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  audit="$(dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] Unfinished dpkg transactions:\n%s\n' "$audit" >&2; return 1; }
  run="$(mktemp -d /var/tmp/eva-driver-plan.XXXXXX)"
  chmod 0755 "$run"
  mkdir -p "$run/empty" "$run/lists/partial" "$run/archives/partial"
  cp /var/lib/dpkg/status "$run/status.before"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' | driver_write_pins >"$run/preferences"
  printf 'deb [trusted=yes arch=amd64] file:%s ./\n' "$repo" >"$run/sources.list"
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
APT::Architecture "amd64";
APT::Install-Recommends "false";
Acquire::Languages "none";
EOF
  export APT_CONFIG="$run/apt.conf"
  echo "[INFO] Driver plan/logs: $run"
  local -a roots=("$package=$version" "linux-headers-$kernel" build-essential dkms)
  apt-get -o APT::Update::Error-Mode=any update >"$run/update.log" 2>&1 || { tail -n 16 "$run/update.log"; return 1; }
  apt-get --simulate --no-remove --no-install-recommends install "${roots[@]}" >"$run/plan.log" 2>&1 || {
    tail -n 25 "$run/plan.log"; return 1;
  }
  local branch="${package#nvidia-driver-}"
  branch="${branch%-open}"
  driver_validate_plan "$run/plan.log" "$version" "$branch"
  if ! grep -q '^Inst ' "$run/plan.log"; then
    echo '[STOP] Driver packages already installed but nvidia-smi failed. Verify loaded/disk module versions and reboot or use reviewed recovery; no automatic reinstall.' >&2
    return 1
  fi
  cuda_bind_archives "$repo" "$run/archives"
  apt-get --download-only --no-download --yes --no-remove --no-install-recommends install "${roots[@]}"
  cmp -s /var/lib/dpkg/status "$run/status.before" || { echo '[STOP] Concurrent package change.' >&2; return 1; }
  apt-get -o Dir::State::status=/var/lib/dpkg/status -o APT::Get::allow-downgrades=false \
    -o APT::Get::allow-change-held-packages=false --yes --no-download --no-remove --no-install-recommends install "${roots[@]}"
  env -u APT_CONFIG apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  [[ -z "$(dpkg --audit)" ]]
  expected="${version#*:}"; expected="${expected%%-*}"
  [[ "$(modinfo -k "$kernel" -F version nvidia)" == "$expected" ]] || {
    echo '[STOP] On-disk NVIDIA module and userspace version differ; do not continue to workloads.' >&2; return 1;
  }
  if [[ "$package" == *-open ]]; then
    modinfo -k "$kernel" -F license nvidia | grep -qi 'MIT' || {
      echo '[STOP] Expected an Open NVIDIA kernel module.' >&2; return 1;
    }
  fi
  echo '[CHANGED] NVIDIA driver installed and disk module verified. Reboot target before continuing.'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then driver_offline_main "$@"; fi