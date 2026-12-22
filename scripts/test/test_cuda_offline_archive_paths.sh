#!/usr/bin/env bash
# Exercise real APT pathname handling; Debug::pkgDPkgPM skips ALL dpkg calls.
# No host package installation, maintainer scripts, or system APT config changes.
set -euo pipefail
export LC_ALL=C
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
. "$ROOT/src/infra/roles/gpu/files/install_cuda_offline.sh"
WORK="$(mktemp -d)"
trap 'rc=$?; if ((rc!=0)); then cat "$WORK/"*.log >&2; fi; rm -rf "$WORK"' EXIT
mkdir -p "$WORK/repo" "$WORK/build/DEBIAN" "$WORK/empty" "$WORK/lists/partial" "$WORK/archives/partial"
printf 'Package: eva-cuda-path-fixture\nVersion: 1.0-1\nArchitecture: all\nMaintainer: Test <test@example.invalid>\nDescription: APT pathname fixture\n' \
  >"$WORK/build/DEBIAN/control"
dpkg-deb --build "$WORK/build" "$WORK/repo/eva-cuda-path-fixture_1.0-1_all.deb" >/dev/null
(cd "$WORK/repo" && dpkg-scanpackages . /dev/null >Packages 2>/dev/null && gzip -9nc Packages >Packages.gz)
: >"$WORK/status"
sha256sum /var/lib/dpkg/status >"$WORK/host-status.before"
printf 'deb [trusted=yes] file:%s/repo ./\n' "$WORK" >"$WORK/sources.list"
cat >"$WORK/apt.conf" <<EOF
Dir::Etc::main "/dev/null";
Dir::Etc::parts "$WORK/empty";
Dir::Etc::sourcelist "$WORK/sources.list";
Dir::Etc::sourceparts "$WORK/empty";
Dir::Etc::preferences "/dev/null";
Dir::Etc::preferencesparts "$WORK/empty";
Dir::State::status "$WORK/status";
Dir::State::lists "$WORK/lists";
Dir::State::extended_states "$WORK/extended_states";
Dir::Cache::archives "$WORK/archives";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "$WORK";
APT::Architecture "amd64";
APT::Architectures { "amd64"; };
Debug::NoLocking "true";
Debug::pkgDPkgPM "true";
DPkg::Options { "--admindir=$WORK/unused-dpkg-admin"; };
EOF
export APT_CONFIG="$WORK/apt.conf"
# Fail closed if the actual APT configuration no longer contains the no-op
# dpkg mode. No hooks or host config fragments are loaded by this fixture.
[[ "$(apt-config shell MODE Debug::pkgDPkgPM)" == "MODE='true'" ]]
apt-get -o APT::Update::Error-Mode=any update >"$WORK/update.log" 2>&1
apt-get --simulate install eva-cuda-path-fixture >"$WORK/plan.log" 2>&1
apt-get --download-only --yes install eva-cuda-path-fixture >"$WORK/stage.log" 2>&1
[[ ! -e "$WORK/archives/eva-cuda-path-fixture_1.0-1_all.deb" ]]
if apt-get --no-download --yes install eva-cuda-path-fixture >"$WORK/before.log" 2>&1; then
  echo 'Expected local-file/no-download pathname failure was not reproduced.' >&2
  exit 1
fi
grep -Fq "Pathname to install is not absolute 'eva-cuda-path-fixture_1.0-1_all.deb'" "$WORK/before.log"
echo '[OK] Old download-only + no-download flow reproduces the absolute-path error.'

# Temporary cache links bind each archive to an absolute pathname without
# duplicating large packages or enabling a network download.
cuda_bind_archives "$WORK/repo" "$WORK/archives"
cuda_bind_archives "$WORK/repo" "$WORK/archives"
apt-get --download-only --no-download --yes install eva-cuda-path-fixture >"$WORK/bound-stage.log" 2>&1
apt-get --no-download --yes install eva-cuda-path-fixture >"$WORK/after.log" 2>&1
grep -Fq "$WORK/archives/eva-cuda-path-fixture_1.0-1_all.deb" "$WORK/after.log"
[[ ! -s "$WORK/status" && ! -d "$WORK/unused-dpkg-admin" ]]
sha256sum --quiet -c "$WORK/host-status.before"
echo '[OK] Absolute cache binding passes real APT dispatch with dpkg invocation disabled.'
# Test actual epoch encoding, then the conflict and relative path gates.
printf 'Package: eva-cuda-epoch-fixture\nVersion: 1:1.0-1\nArchitecture: all\nMaintainer: Test <test@example.invalid>\nDescription: epoch fixture\n' \
  >"$WORK/build/DEBIAN/control"
dpkg-deb --build "$WORK/build" "$WORK/repo/epoch-input.deb" >/dev/null
cuda_bind_archives "$WORK/repo" "$WORK/archives"
[[ "$(readlink -f "$WORK/archives/eva-cuda-epoch-fixture_1%3a1.0-1_all.deb")" == "$WORK/repo/epoch-input.deb" ]]
if cuda_bind_archives relative "$WORK/archives"; then echo 'Relative repository accepted.' >&2; exit 1; fi
mkdir "$WORK/conflicting-cache"
printf bad >"$WORK/conflicting-cache/eva-cuda-path-fixture_1.0-1_all.deb"
if cuda_bind_archives "$WORK/repo" "$WORK/conflicting-cache" 2>/dev/null; then
  echo 'Conflicting cache accepted.' >&2; exit 1
fi
echo '[OK] Epoch encoding, replay, relative-path rejection and cache conflict checks pass.'
echo '[OK] CUDA-ABSOLUTE-ARCHIVE-PATH-TEST-PASSED (no real package install).'