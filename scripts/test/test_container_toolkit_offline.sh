#!/usr/bin/env bash
# Real DEB metadata/version comparisons; all package mutations are mocked.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SCRIPT="$ROOT/src/infra/roles/gpu/files/install_container_toolkit_offline.sh"
WORK="$(mktemp -d)"
trap 'rc=$?; if (( rc != 0 )); then cat "$WORK/run.log" >&2; fi; rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin" "$WORK/bundle" "$WORK/state"
export TEST_STATE="$WORK/state" REAL_DPKG
REAL_DPKG="$(command -v dpkg)"
export TEST_CALLS="$WORK/calls" TEST_APT_COUNT="$WORK/apt-count"
cat >"$WORK/bin/dpkg-query" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
query="${*: -1}"
file="$TEST_STATE/${query%:amd64}"
[[ -f "$file" ]] || exit 1
if [[ "$*" == *'${Version}'* ]]; then
  printf 'install ok installed|%s' "$(cat "$file")"
else
  printf 'install ok installed'
fi
SH
cat >"$WORK/bin/dpkg" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  --audit) [[ ! -f "$TEST_STATE/audit" ]] || cat "$TEST_STATE/audit" ;;
  --compare-versions) exec "$REAL_DPKG" "$@" ;;
  --refuse-downgrade)
    [[ "$2" == --unpack ]]
    printf 'unpack' >>"$TEST_CALLS"
    shift 2
    for deb in "$@"; do
      name="$(dpkg-deb -f "$deb" Package)"
      printf '\t%s' "$name" >>"$TEST_CALLS"
      dpkg-deb -f "$deb" Version >"$TEST_STATE/.pending-$name"
    done
    printf '\n' >>"$TEST_CALLS"
    ;;
  --configure)
    shift
    for name in "$@"; do
      name="${name%:amd64}"
      mv "$TEST_STATE/.pending-$name" "$TEST_STATE/$name"
    done
    ;;
  *) echo "Unexpected mutation: $*" >&2; exit 99 ;;
esac
SH
cat >"$WORK/bin/apt-get" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == '-o Dir::State::status=/var/lib/dpkg/status --simulate check' ]] || exit 99
count="$(cat "$TEST_APT_COUNT" 2>/dev/null || echo 0)"
count=$((count + 1))
echo "$count" >"$TEST_APT_COUNT"
if [[ "${TEST_APT_FAIL:-0}" == "$count" ]]; then
  echo 'Simulated broken dependencies' >&2
  exit 100
fi
SH
chmod +x "$WORK/bin/"*
export PATH="$WORK/bin:$PATH"
make_deb() {
  local name="$1" version="$2" target="$WORK/build/$1-$2"
  mkdir -p "$target/DEBIAN"
  printf 'Package: %s\nVersion: %s\nArchitecture: amd64\nMaintainer: Test <test@example.invalid>\nDescription: fixture\n' \
    "$name" "$version" >"$target/DEBIAN/control"
  dpkg-deb --build "$target" "$WORK/bundle/${name}_${version}_amd64.deb" >/dev/null
}
reset_state() {
  rm -f "$TEST_STATE/"* "$TEST_STATE/".pending-* "$TEST_CALLS" "$TEST_APT_COUNT"
  for name in libnvidia-container1 libnvidia-container-tools nvidia-container-toolkit-base nvidia-container-toolkit; do
    echo 1.18.0-1 >"$TEST_STATE/$name"
  done
  unset TEST_APT_FAIL
}
run() { bash "$SCRIPT" "$WORK/bundle" >"$WORK/run.log" 2>&1; }
make_deb gcc-14-base 14.2.0-4ubuntu2~24.04.1
make_deb libgcc-s1 14.2.0-4ubuntu2~24.04.1
for name in libnvidia-container1 libnvidia-container-tools nvidia-container-toolkit-base nvidia-container-toolkit; do
  make_deb "$name" 1.18.0-1
done

reset_state
echo 14.2.0-4ubuntu2~24.04.2 >"$TEST_STATE/gcc-14-base"
echo 14.2.0-4ubuntu2~24.04.2 >"$TEST_STATE/libgcc-s1"
run
[[ ! -e "$TEST_CALLS" && "$(cat "$TEST_APT_COUNT")" == 2 ]]
grep -q '\[SKIP\] gcc-14-base:amd64 installed=.*\.2 bundle=.*\.1' "$WORK/run.log"
echo '[OK] No GCC downgrade or same-version reinstall on repaired target.'

reset_state
echo 14.2.0-4ubuntu2~24.04.1 >"$TEST_STATE/gcc-14-base"
echo 14.2.0-4ubuntu2~24.04.1 >"$TEST_STATE/libgcc-s1"
run
[[ ! -e "$TEST_CALLS" ]]
echo '[OK] Identical versions are not reinstalled.'

reset_state
run
grep -q $'^unpack\tgcc-14-base\tlibgcc-s1$' "$TEST_CALLS"
run
[[ "$(wc -l <"$TEST_CALLS")" == 1 ]]
echo '[OK] Missing packages install once and a replay does nothing.'

reset_state
echo 14.2.0-4ubuntu2~24.04.0 >"$TEST_STATE/gcc-14-base"
echo 14.2.0-4ubuntu2~24.04.0 >"$TEST_STATE/libgcc-s1"
run
[[ "$(cat "$TEST_STATE/gcc-14-base")" == 14.2.0-4ubuntu2~24.04.1 ]]
[[ "$(cat "$TEST_STATE/libgcc-s1")" == 14.2.0-4ubuntu2~24.04.1 ]]
echo '[OK] An older installed version can still upgrade.'

reset_state
export TEST_APT_FAIL=1
if run; then echo 'Expected pre-check failure' >&2; exit 1; fi
[[ ! -e "$TEST_CALLS" ]]
echo '[OK] Existing dependency failure stops BEFORE any mutation.'

reset_state
export TEST_APT_FAIL=2
if run; then echo 'Expected post-check failure' >&2; exit 1; fi
echo '[OK] Post-install dependency failure is not hidden.'

reset_state
echo 'Unfinished package' >"$TEST_STATE/audit"
if run; then echo 'Expected audit failure' >&2; exit 1; fi
[[ ! -e "$TEST_CALLS" ]]
echo '[OK] Unfinished dpkg transactions stop before mutation.'

reset_state
make_deb gcc-14-base 14.2.0-4ubuntu2~24.04.2
if run; then echo 'Expected duplicate bundle failure' >&2; exit 1; fi
[[ ! -e "$TEST_CALLS" ]]
echo '[OK] Ambiguous bundle revisions stop before mutation.'
echo '[OK] TOOLKIT-OFFLINE-REGRESSION-TESTS-PASSED (no real package installation).'