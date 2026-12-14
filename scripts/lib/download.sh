#!/usr/bin/env bash

# Publish only complete downloads. Non-chart callers retain the existing retry
# budget; mirrored charts use a shorter attempt so an unreachable primary does
# not postpone the alternate endpoint for repeated long retries.
download_file() (
  local url="$1" out="$2" retries="${3:-3}" max_time="${4:-1800}" connect_timeout="${5:-20}"
  local partial rc
  partial="$(mktemp "${out}.part.XXXXXX")" || return "$?"
  trap 'rm -f "$partial"' EXIT
  if curl -fL --http1.1 --retry "$retries" --retry-all-errors --retry-delay 2 \
    --connect-timeout "$connect_timeout" --max-time "$max_time" "$url" -o "$partial"; then
    chmod 0644 "$partial" && mv -f "$partial" "$out"
  else
    rc=$?
    return "$rc"
  fi
)

fetch() {
  echo "[download] $1 -> $2"
  download_file "$1" "$2"
}

fetch_optional() {
  echo "[download-optional] $1 -> $2"
  if ! download_file "$1" "$2"; then
    echo "[warn] optional download failed: $1"
    return 1
  fi
}

fetch_chart() {
  local primary="$1" fallback="$2" out="$3" rc
  echo "[download] $primary -> $out"
  if download_file "$primary" "$out" 0 30 5; then
    return 0
  else
    rc=$?
  fi
  if [[ -z "$fallback" ]]; then
    return "$rc"
  fi
  echo "[download-fallback] $fallback -> $out"
  download_file "$fallback" "$out" 0 30 5
}
