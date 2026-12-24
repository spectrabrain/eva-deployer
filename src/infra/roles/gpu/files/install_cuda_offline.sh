#!/usr/bin/env bash
# Isolated local CUDA install. Never upgrades/downgrades installed packages.
set -euo pipefail

cuda_validate_plan() {
  awk '
    /^Remv / {bad=1}
    /^Inst / {
      name=$2; sub(/:.*/, "", name)
      if ($3 ~ /^\[/) bad=1
      if (name ~ /^(nvidia-|libnvidia-|cuda-drivers|linux-image|linux-modules|linux-headers|systemd|libsystemd|udev|libudev|libgcc-s1|gcc-[0-9]+-base)/ || name=="libc6" || name=="dpkg" || name=="libc-bin") bad=1
      added[$2]=1
    }
    /^Conf / {if (!added[$2]) bad=1}
    END {exit bad}
  ' "$1" || { echo '[STOP] Plan changes installed/protected packages; review instead of forcing.' >&2; return 1; }
}

cuda_write_pins() {
  # stdin: binary:Package<TAB>Version<TAB>db:Status-Status
  awk -F '\t' '$3=="installed" {
    printf "Package: %s\nPin: version %s\nPin-Priority: 1001\n\n", $1, $2
  }'
}

cuda_write_compiler_pins() {
  awk -F '\t' '$3=="installed" && $1 ~ /^gcc-[0-9]+-base(:amd64)?$/ {
    major=$1; sub(/^gcc-/, "", major); sub(/-base(:amd64)?$/, "", major)
    printf "Package: gcc-%s gcc-%s-* g++-%s g++-%s-* cpp-%s cpp-%s-* libgcc-%s-dev libstdc++-%s-dev\n", major,major,major,major,major,major,major,major
    printf "Pin: version %s\nPin-Priority: 1001\n\n", $2
  }'
}

cuda_bind_archives() {
  # APT's file: acquire method may use the original DEB without copying it to
  # archives. A later --no-download then leaves StoreFilename relative. Bind
  # verified files into the absolute private cache so pkgAcqArchive's cached
  # file check sets StoreFilename to that absolute path before dpkg dispatch.
  local repo="$1" cache="$2" deb name version arch destination
  [[ "$repo" == /* && "$cache" == /* && -d "$repo" && -d "$cache" ]] || return 1
  for deb in "$repo/"*.deb; do
    [[ -f "$deb" ]] || { echo '[STOP] No repository DEBs.' >&2; return 1; }
    name="$(dpkg-deb -f "$deb" Package)"
    version="$(dpkg-deb -f "$deb" Version)"
    arch="$(dpkg-deb -f "$deb" Architecture)"
    # APT QuoteString encodes a Debian version's epoch colon as lowercase %3a.
    destination="$cache/${name}_${version//:/%3a}_${arch}.deb"
    if [[ -e "$destination" || -L "$destination" ]]; then
      cmp -s "$deb" "$destination" || {
        echo "[STOP] Conflicting archive cache file: $destination" >&2; return 1;
      }
    else
      ln -s "$deb" "$destination"
    fi
    [[ "$(readlink -f "$destination")" == "$deb" ]] || {
      echo '[STOP] Unexpected cached archive target.' >&2; return 1;
    }
  done
}

cuda_require_space() {
  local install_free temporary_free install_device temporary_device
  install_free="$(df -Pk -- /usr/local | awk 'END {print $4}')" || return 1
  temporary_free="$(df -Pk -- /var/tmp | awk 'END {print $4}')" || return 1
  install_device="$(stat -Lc '%d' -- /usr/local)" || return 1
  temporary_device="$(stat -Lc '%d' -- /var/tmp)" || return 1
  [[ "$install_free" =~ ^[0-9]+$ && "$temporary_free" =~ ^[0-9]+$ &&
     "$install_device" =~ ^[0-9]+$ && "$temporary_device" =~ ^[0-9]+$ ]] || {
    echo '[STOP] Cannot determine CUDA filesystem space.' >&2; return 1;
  }
  if [[ "$install_device" == "$temporary_device" ]]; then
    if (( install_free < 27262976 || temporary_free < 27262976 )); then
      echo '[STOP] Keep at least 26GiB free when /usr/local and /var/tmp share a filesystem.' >&2
      return 1
    fi
  elif (( install_free < 20971520 || temporary_free < 6291456 )); then
    echo '[STOP] Keep at least 20GiB free on /usr/local and 6GiB on /var/tmp.' >&2
    return 1
  fi
}

cuda_offline_main() {
  export LC_ALL=C
  local action="${1:-plan}" repo="${2:-}" run approval audit kernel
  if (( $# != 2 || EUID != 0 )) || [[ "$action" != plan && "$action" != install && "$action" != install-unattended ]]; then
    echo 'Usage: sudo bash install-cuda.sh [plan|install] EXTRACTED_REPOSITORY' >&2; return 2
  fi
  # shellcheck source=/dev/null
  . /etc/os-release
  [[ "$ID" == ubuntu && "$VERSION_ID" == 24.04 && "$(dpkg --print-architecture)" == amd64 ]] || {
    echo '[STOP] This supplement supports Ubuntu24.04 amd64 only.' >&2; return 2;
  }
  repo="$(cd "$repo" && pwd -P)"
  [[ "$repo" != *[[:space:]]* && -f "$repo/Packages" && -f "$repo/SHA256SUMS" ]] || return 2
  (cd "$repo" && sha256sum --quiet -c SHA256SUMS)
  # Inherited simulation configs must not hide the real target package state.
  unset APT_CONFIG
  apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  audit="$(dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] Unfinished dpkg transactions:\n%s\n' "$audit" >&2; return 1; }
  run="$(mktemp -d /var/tmp/eva-cuda-plan.XXXXXX)"
  chmod 0755 "$run"
  mkdir -p "$run/empty" "$run/lists/partial" "$run/archives/partial"
  cp /var/lib/dpkg/status "$run/status.before"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$run/packages.before.tsv"
  cuda_write_pins <"$run/packages.before.tsv" >"$run/preferences"
  cuda_write_compiler_pins <"$run/packages.before.tsv" >>"$run/preferences"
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
  {
    echo 'APT::Architectures { "amd64";'
    while IFS= read -r arch; do [[ -z "$arch" ]] || printf '"%s";\n' "$arch"; done < <(dpkg --print-foreign-architectures)
    echo '};'
  } >>"$run/apt.conf"
  export APT_CONFIG="$run/apt.conf"
  echo "[INFO] CUDA logs: $run"
  apt-get -o APT::Update::Error-Mode=any update >"$run/update.log" 2>&1 || {
    tail -n 16 "$run/update.log"; return 1;
  }
  apt-get --simulate --no-remove --no-install-recommends install cuda-toolkit-12-8=12.8.1-1 \
    >"$run/plan.log" 2>&1 || {
      tail -n 24 "$run/plan.log"
      echo '[STOP] Prepare matching GCC candidates using EVA_CUDA_TARGET_STATUS and signed snapshot sources; never unpin installed packages.' >&2
      return 1
    }
  cuda_validate_plan "$run/plan.log" || { grep -E '^(Inst |Remv |Conf )' "$run/plan.log"; return 1; }
  # Plan mode also proves no-download cache readiness; simulation alone never
  # reaches APT's real archive-path dispatch and could miss this failure.
  cuda_bind_archives "$repo" "$run/archives"
  apt-get --download-only --no-download --yes --no-remove --no-install-recommends install cuda-toolkit-12-8=12.8.1-1 \
    >"$run/stage.log" 2>&1 || { tail -n 16 "$run/stage.log"; return 1; }
  cmp -s /var/lib/dpkg/status "$run/status.before" || { echo '[STOP] Concurrent package change.' >&2; return 1; }
  grep -E '^[0-9]+ upgraded' "$run/plan.log" || true
  cuda_require_space
  echo '[OK] CUDA-ABSOLUTE-ARCHIVES-READY: verified DEBs bound to the private cache.'
  echo '[OK] CUDA-OFFLINE-PLAN-PASSED: new packages only; installed packages and driver unchanged.'
  [[ "$action" != plan ]] || return 0
  echo 'Stop EVA/other package installers. Keep console access and approved backups ready.'
  echo 'CUDA full Toolkit uses several GiB for packages and more for installed files; review free space.'
  local -a apt_confirmation=()
  if [[ "$action" == install-unattended ]]; then
    # Explicit Ansible-only action; all simulation/allowlist safeguards remain.
    apt_confirmation=(--yes)
  else
    read -r -p 'Type CUDA to approve this new-package-only CUDA12.8 plan: ' approval
    [[ "$approval" == CUDA ]] || { echo 'Cancelled before package changes.'; return 2; }
  fi
  cmp -s /var/lib/dpkg/status "$run/status.before" || { echo '[STOP] Concurrent package change.' >&2; return 1; }
  cuda_require_space
  kernel="$(uname -r)"
  modinfo -k "$kernel" -F version nvidia >"$run/driver.before" 2>/dev/null || true
  # Explicitly override the private planning snapshot for the REAL installation.
  apt-get -o Dir::State::status=/var/lib/dpkg/status \
    -o APT::Get::allow-downgrades=false -o APT::Get::allow-change-held-packages=false \
    "${apt_confirmation[@]}" --no-download --no-remove --no-install-recommends install cuda-toolkit-12-8=12.8.1-1 \
    2>&1 | tee "$run/install.log"
  [[ "$(dpkg-query -W -f='${Status}|${Version}' cuda-toolkit-12-8)" == 'install ok installed|12.8.1-1' ]]
  /usr/local/cuda-12.8/bin/nvcc --version | tee "$run/nvcc.log"
  audit="$(dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] dpkg audit:\n%s\n' "$audit" >&2; return 1; }
  env -u APT_CONFIG apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check \
    2>&1 | tee "$run/final-check.log"
  modinfo -k "$kernel" -F version nvidia >"$run/driver.after" 2>/dev/null || true
  cmp "$run/driver.before" "$run/driver.after"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$run/packages.after.tsv"
  awk -F '\t' 'NR==FNR {if ($3=="installed") before[$1]=$2; next}
    $1 in before {if ($2!=before[$1] || $3!="installed") bad=1; delete before[$1]}
    END {for (p in before) bad=1; exit bad}' "$run/packages.before.tsv" "$run/packages.after.tsv"
  echo '[OK] CUDA-OFFLINE-INSTALL-VERIFIED. No automatic reboot or system APT source change.'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  cuda_offline_main "$@"
fi