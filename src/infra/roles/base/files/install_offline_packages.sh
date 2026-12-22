#!/usr/bin/env bash
# Docker-style private APT planning shared by offline package stages.
set -euo pipefail

offline_validate_plan() {
  awk -v approved="${1:-}" -v native="${3:-$(dpkg --print-architecture)}" '
    BEGIN {split(approved, specs, " "); for (i in specs) {split(specs[i], s, "="); allowed[s[1] ":" native]=s[2]}}
    /^Remv / {bad=1}
    /^Inst / {
      p=$2; sub(/:.*/, "", p)
      q=$2; if (q !~ /:/) q=q ":" native
      v=$3; if (v ~ /^\[/) v=$4; sub(/^\(/, "", v)
      if ($3 ~ /^\[/ && (!(q in allowed) || allowed[q]!=v)) bad=1
      toolkit=(p ~ /^(libnvidia-container1|libnvidia-container-tools|nvidia-container-toolkit|nvidia-container-toolkit-base)$/)
      if (!toolkit && (p ~ /^(systemd|libsystemd|udev|libudev|linux-|nvidia-|libnvidia-|gcc-[0-9]+-base)/ ||
          p=="libc6" || p=="libc-bin" || p=="dpkg" || p=="libgcc-s1")) bad=1
      added[$2]=1
    }
    /^Conf / {if (!added[$2]) bad=1}
    END {exit bad}
  ' "$2" || { echo '[STOP] Plan changes installed/protected packages outside the approved scope.' >&2; return 1; }
}

offline_main() {
  export LC_ALL=C
  local action="${1:-}" directory="${2:-}" run audit native deb package version arch previous record approval installed
  local approved="" changes
  if (( $# < 3 )) || [[ "$action" != plan && "$action" != install && "$action" != repair-plan && "$action" != repair-install ]]; then
    echo 'Usage: bash install_offline_packages.sh [plan|install|repair-plan|repair-install] DEB_DIR PACKAGE...' >&2
    return 2
  fi
  shift 2
  local -a roots=("$@") packages
  local -A versions=()
  native="$(dpkg --print-architecture)"
  for package in "${roots[@]}"; do
    [[ "$package" =~ ^[a-z0-9][a-z0-9.+-]*(:[a-z0-9]+)?(=[^[:space:]/]+)?$ ]] || {
      echo "[STOP] Invalid package specification: $package" >&2; return 2;
    }
    if [[ "$action" == repair-* ]]; then
      [[ "$package" == *=* && "${package%%=*}" != *:* ]] || {
        echo '[STOP] Repair requires explicit unqualified PACKAGE=VERSION targets.' >&2; return 2;
      }
      installed="$(dpkg-query -W -f='${Architecture}|${Version}' "${package%%=*}" 2>/dev/null)" || {
        echo "[STOP] Repair target must already exist: ${package%%=*}" >&2; return 2;
      }
      [[ "${installed%%|*}" == "$native" || "${installed%%|*}" == all ]] || {
        echo "[STOP] Repair target must use the native architecture: $package" >&2; return 2;
      }
      installed="${installed#*|}"
      dpkg --compare-versions "$installed" le "${package#*=}" || {
        echo "[STOP] Repair does not allow downgrades: $package" >&2; return 2;
      }
      approved+="$package "
    fi
  done
  directory="$(cd "$directory" && pwd -P)"
  [[ "$directory" != *[[:space:]]* ]] || { echo '[STOP] DEB path must not contain whitespace.' >&2; return 2; }
  unset APT_CONFIG
  if [[ "$action" != repair-* ]]; then
    apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  fi
  audit="$(dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] Unfinished dpkg transactions require separate recovery:\n%s\n' "$audit" >&2; return 1; }
  if [[ -f "$directory/SHA256SUMS" ]]; then
    (cd "$directory" && sha256sum --quiet -c SHA256SUMS)
  fi
  mapfile -d '' -t packages < <(find "$directory" -maxdepth 1 -type f -name '*.deb' -print0 | sort -z)
  (( ${#packages[@]} > 0 )) || { echo '[STOP] No offline DEBs found.' >&2; return 1; }
  run="$(mktemp -d /var/tmp/eva-offline-packages.XXXXXX)"
  chmod 0755 "$run"
  mkdir -p "$run/repo" "$run/empty" "$run/lists/partial" "$run/archives/partial"
  cp /var/lib/dpkg/status "$run/status.before"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$run/packages.before.tsv"
  awk -F '\t' -v approved="$approved" -v native="$native" '
    BEGIN {split(approved, specs, " "); for (i in specs) {split(specs[i], s, "="); allowed[s[1] ":" native]=1}}
    $3=="installed" {
      p=$1; if (p !~ /:/) p=p ":" native
      if (!(p in allowed)) printf "Package: %s\nPin: version %s\nPin-Priority: 1001\n\n", $1,$2
    }
  ' "$run/packages.before.tsv" >"$run/preferences"
  : >"$run/repo/Packages"
  for deb in "${packages[@]}"; do
    package="$(dpkg-deb -f "$deb" Package)"
    version="$(dpkg-deb -f "$deb" Version)"
    arch="$(dpkg-deb -f "$deb" Architecture)"
    [[ "$arch" == "$native" || "$arch" == all ]] || continue
    previous="${versions[$package:$arch]:-}"
    [[ -z "$previous" || "$previous" == "$version" ]] || {
      echo "[STOP] Multiple bundled versions of $package:$arch; prepare a coherent candidate set." >&2; return 1;
    }
    [[ -z "$previous" ]] || continue
    versions[$package:$arch]="$version"
    record="$package-$arch.deb"
    ln -s "$(readlink -f "$deb")" "$run/repo/$record"
    ln -s "$run/repo/$record" "$run/archives/${package}_${version//:/%3a}_${arch}.deb"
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
  local -a apt=(env LC_ALL=C "APT_CONFIG=$run/apt.conf" apt-get)
  echo "[INFO] Offline package logs: $run"
  "${apt[@]}" -o APT::Update::Error-Mode=any update >"$run/update.log" 2>&1 || { tail -n 20 "$run/update.log"; return 1; }
  "${apt[@]}" --simulate --no-remove --no-install-recommends install "${roots[@]}" >"$run/plan.log" 2>&1 || {
    tail -n 24 "$run/plan.log"; return 1;
  }
  offline_validate_plan "$approved" "$run/plan.log" "$native" || { cat "$run/plan.log"; return 1; }
  "${apt[@]}" --download-only --no-download --yes --no-remove --no-install-recommends install "${roots[@]}" \
    >"$run/stage.log" 2>&1 || { tail -n 20 "$run/stage.log"; return 1; }
  cmp -s /var/lib/dpkg/status "$run/status.before" || { echo '[STOP] Concurrent package change.' >&2; return 1; }
  changes="$(awk '/^Inst / {n++} END {print n+0}' "$run/plan.log")"
  echo "[OK] OFFLINE-PACKAGE-PLAN-PASSED: $changes required package(s)."
  [[ "$action" == install || "$action" == repair-install ]] || return 0
  if [[ "$action" == repair-install ]]; then
    cat "$run/plan.log"
    echo "Explicit repair targets: $approved"
    read -r -p 'Type REPAIR to approve these package changes: ' approval || {
      echo '[STOP] Interactive REPAIR approval is required.' >&2; return 2;
    }
    [[ "$approval" == REPAIR ]] || { echo '[STOP] Repair not approved.' >&2; return 2; }
  fi
  cmp -s /var/lib/dpkg/status "$run/status.before" || { echo '[STOP] Concurrent package change.' >&2; return 1; }
  "${apt[@]}" -o Dir::State::status=/var/lib/dpkg/status -o APT::Get::allow-downgrades=false \
    -o APT::Get::allow-change-held-packages=false --yes --no-download --no-remove --no-install-recommends \
    install "${roots[@]}" 2>&1 | tee "$run/install.log"
  dpkg-query -W -f='${binary:Package}\t${Version}\t${db:Status-Status}\n' >"$run/packages.after.tsv"
  awk -F '\t' -v approved="$approved" -v native="$native" '
    BEGIN {split(approved, specs, " "); for (i in specs) {split(specs[i], s, "="); allowed[s[1] ":" native]=1}}
    NR==FNR {p=$1; if (p !~ /:/) p=p ":" native; if ($3=="installed" && !(p in allowed)) before[$1]=$2; next}
    $1 in before {if ($2!=before[$1] || $3!="installed") bad=1; delete before[$1]}
    END {for (p in before) bad=1; exit bad}
  ' "$run/packages.before.tsv" "$run/packages.after.tsv" || {
    echo '[STOP] Existing package state changed outside the approved scope.' >&2; return 1;
  }
  for package in "${roots[@]}"; do
    [[ "$(dpkg-query -W -f='${Status}' "${package%%=*}")" == 'install ok installed' ]] || {
      echo "[STOP] Required package not installed: $package" >&2; return 1;
    }
    if [[ "$package" == *=* ]]; then
      [[ "$(dpkg-query -W -f='${Version}' "${package%%=*}")" == "${package#*=}" ]] || {
        echo "[STOP] Required revision not installed: $package" >&2; return 1;
      }
    fi
  done
  audit="$(dpkg --audit)"
  [[ -z "$audit" ]] || { printf '[STOP] dpkg audit:\n%s\n' "$audit" >&2; return 1; }
  apt-get -o Dir::State::status=/var/lib/dpkg/status --simulate check
  (( changes == 0 )) || echo "[CHANGED] Offline packages: $changes"
  echo '[OK] Offline packages verified; unapproved installed versions preserved.'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  offline_main "$@"
fi
