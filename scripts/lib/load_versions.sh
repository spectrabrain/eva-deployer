#!/usr/bin/env bash
set -euo pipefail

_eva_versions_strip_quotes() {
  local value="$1"

  if [[ ${#value} -ge 2 ]]; then
    if [[ ${value:0:1} == '"' && ${value: -1} == '"' ]]; then
      value="${value:1:${#value}-2}"
    elif [[ ${value:0:1} == "'" && ${value: -1} == "'" ]]; then
      value="${value:1:${#value}-2}"
    fi
  fi

  printf '%s' "$value"
}

_eva_versions_parse_catalog() {
  local file="$1"

  awk -v file="$file" '
    function trim(s) {
      sub(/^[ \t]+/, "", s)
      sub(/[ \t]+$/, "", s)
      return s
    }

    /^[ \t]*($|#)/ { next }

    /^[^ \t#][A-Za-z0-9_]*:[ \t]*/ {
      line = $0
      key = line
      sub(/:.*/, "", key)
      value = line
      sub(/^[^:]+:[ \t]*/, "", value)
      value = trim(value)
      sub(/[ \t]+#.*$/, "", value)
      value = trim(value)

      if (key == "schemaVersion" || key == "kind") {
        next
      }

      if (value == "" || value ~ /^[|>]/) {
        printf "[ERROR] unsupported non-scalar version catalog entry in %s: %s\n", file, line > "/dev/stderr"
        exit 1
      }

      printf "%s\t%s\n", key, value
      next
    }

    /^[ \t]+[^#]/ {
      printf "[ERROR] unsupported nested YAML content in %s: %s\n", file, $0 > "/dev/stderr"
      exit 1
    }

    {
      printf "[ERROR] unsupported YAML line in %s: %s\n", file, $0 > "/dev/stderr"
      exit 1
    }
  ' "$file"
}

_eva_versions_load_catalog_file() {
  local file="$1"
  local catalog_text line key value

  [[ -f "$file" ]] || return 0

  catalog_text="$(_eva_versions_parse_catalog "$file")" || return 1
  [[ -n "$catalog_text" ]] || return 0

  while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    key="${line%%$'\t'*}"
    value="${line#*$'\t'}"
    value="$(_eva_versions_strip_quotes "$value")"

    if [[ -n "${EVA_VERSION_SOURCES[$key]+x}" ]]; then
      echo "[ERROR] duplicate version key '$key' found in ${EVA_VERSION_SOURCES[$key]} and $file" >&2
      return 1
    fi

    EVA_VERSION_VALUES[$key]="$value"
    EVA_VERSION_SOURCES[$key]="$file"
  done <<< "$catalog_text"
}

_eva_versions_catalog_value() {
  local key="$1"
  printf '%s' "${EVA_VERSION_VALUES[$key]:-}"
}

_eva_versions_catalog_source() {
  local key="$1"
  printf '%s' "${EVA_VERSION_SOURCES[$key]:-}"
}

load_deploy_versions() {
  local script_dir repo_root infra_version_file solution_version_file
  local -a export_names=(
    EVA_APP_DEPLOY_VERSION
    EVA_APP_CHART_VERSION
    EVA_APP_ALEMBIC_VERSION
    EVA_VISION_DEPLOY_VERSION
    EVA_VISION_CHART_VERSION
    EVA_VISION_IMAGE_TAG
    EVA_AGENT_RELEASE
    EVA_AGENT_DEPLOY_VERSION
    EVA_AGENT_CHART_VERSION
    EVA_AGENT_IMAGE_TAG
    EVA_AGENT_VLLM_CHART_VERSION
    EVA_AGENT_VALUES_VERSION
    EVA_AGENT_INIT_CHART_VERSION
    EVA_IAM_CHART_VERSION
    EVA_DOCK_CHART_VERSION
    EVA_DOCK_IMAGE_TAG
    QDRANT_CHART_VERSION
    KUSTOMIZE_VERSION
    K3S_DEFAULT_VERSION
    N8N_IMAGE
  )
  local env_name key selected_value selected_source
  local -A env_candidates=(
    [EVA_APP_DEPLOY_VERSION]="eva_app_deploy_version"
    [EVA_APP_CHART_VERSION]="eva_app_chart_version"
    [EVA_APP_ALEMBIC_VERSION]="eva_app_alembic_version"
    [EVA_VISION_DEPLOY_VERSION]="eva_vision_deploy_version"
    [EVA_VISION_CHART_VERSION]="eva_vision_chart_version"
    [EVA_VISION_IMAGE_TAG]="eva_vision_image_tag"
    [EVA_AGENT_RELEASE]="eva_agent_release eva_agent_deploy_version"
    [EVA_AGENT_DEPLOY_VERSION]="eva_agent_deploy_version"
    [EVA_AGENT_CHART_VERSION]="eva_agent_chart_version"
    [EVA_AGENT_IMAGE_TAG]="eva_agent_image_tag"
    [EVA_AGENT_VLLM_CHART_VERSION]="eva_agent_vllm_chart_version"
    [EVA_AGENT_VALUES_VERSION]="eva_agent_values_version"
    [EVA_AGENT_INIT_CHART_VERSION]="eva_agent_init_chart_version"
    [EVA_IAM_CHART_VERSION]="eva_iam_chart_version"
    [EVA_DOCK_CHART_VERSION]="eva_dock_chart_version"
    [EVA_DOCK_IMAGE_TAG]="eva_dock_image_tag"
    [QDRANT_CHART_VERSION]="qdrant_chart_version"
    [KUSTOMIZE_VERSION]="kustomize_version"
    [K3S_DEFAULT_VERSION]="k3s_default_version"
    [N8N_IMAGE]="n8n_image"
  )

  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  repo_root="$(cd "$script_dir/../.." && pwd)"
  infra_version_file="${EVA_INFRA_VERSION_FILE:-$repo_root/src/infra/version.yaml}"
  solution_version_file="${EVA_SOLUTION_VERSION_FILE:-$repo_root/src/solution/version.yaml}"

  declare -gA EVA_VERSION_VALUES EVA_VERSION_SOURCES
  EVA_VERSION_VALUES=()
  EVA_VERSION_SOURCES=()

  _eva_versions_load_catalog_file "$infra_version_file"
  _eva_versions_load_catalog_file "$solution_version_file"

  for env_name in "${export_names[@]}"; do
    selected_value=""
    selected_source=""

    for key in ${env_candidates[$env_name]}; do
      if [[ -n "${EVA_VERSION_VALUES[$key]+x}" ]]; then
        selected_value="$(_eva_versions_catalog_value "$key")"
        selected_source="$(_eva_versions_catalog_source "$key")"
        break
      fi
    done

    if [[ -n "$selected_source" && ! ${!env_name+x} ]]; then
      printf -v "$env_name" '%s' "$selected_value"
    fi
    export "${env_name?}"
  done

  if [[ -z "${VERSIONS_QUIET:-}" ]]; then
    echo "[versions] infra catalog: $infra_version_file"
    echo "[versions] solution catalog: $solution_version_file"
    for env_name in "${export_names[@]}"; do
      selected_value=""
      selected_source=""
      for key in ${env_candidates[$env_name]}; do
        if [[ -n "${EVA_VERSION_VALUES[$key]+x}" ]]; then
          selected_value="$(_eva_versions_catalog_value "$key")"
          selected_source="$(_eva_versions_catalog_source "$key")"
          break
        fi
      done

      [[ -n "$selected_source" ]] || continue

      if [[ ${!env_name+x} && "${!env_name}" != "$selected_value" ]]; then
        printf '[versions]   %-26s %-16s <- env (catalog %s: %s)\n' \
          "$env_name" "${!env_name:-(없음)}" "$selected_source" "$selected_value"
      else
        printf '[versions]   %-26s %s\n' "$env_name" "${!env_name:-(없음)}"
      fi
    done
  fi
}

# Vision moved its published Chart and ECR repository at 3.3.0. Current
# upstream main has older defaults; preparation must use published archives.
eva_vision_source() {
  local kind="$1" version="$2" owner=mellerikat
  if [[ "$kind" != chart && "$kind" != image ]] ||
     [[ ! "$version" =~ ^v?([0-9]+)\.([0-9]+)\.[0-9]+([-+][A-Za-z0-9.]+)?$ ]]; then
    echo "[ERROR] invalid Vision source selection: $kind $version" >&2
    return 1
  fi
  if (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 3) )); then
    owner=spectrabrain
  fi
  if [[ "$kind" == chart ]]; then
    if [[ "$owner" == spectrabrain ]]; then
      printf 'https://raw.githubusercontent.com/spectrabrain/eva-vision-chart/chartmuseum\n'
    else
      printf 'https://raw.githubusercontent.com/mellerikat/eva-vision/chartmuseum\n'
    fi
  elif [[ "$owner" == spectrabrain ]]; then
    printf '211722900905.dkr.ecr.ap-northeast-2.amazonaws.com/spectrabrain/eva-vision\n'
  else
    printf '339713051385.dkr.ecr.ap-northeast-2.amazonaws.com/mellerikat/release/eva-vision\n'
  fi
}

# App/IAM 3.3+ charts moved to SpectraBrain. Keep older releases usable and
# share the same version boundary with the online roles. Pages remains primary;
# the matching Raw archive is a download fallback, bypassing absolute index URLs.
eva_product_chart_base() {
  local component="$1" version="$2"
  if [[ "$component" != app && "$component" != iam ]] ||
     [[ ! "$version" =~ ^([0-9]+)\.([0-9]+)\.[0-9]+([-+][A-Za-z0-9.]+)?$ ]]; then
    echo "[ERROR] invalid App/IAM chart selection: $component $version" >&2
    return 1
  fi
  if (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 3) )); then
    printf 'https://spectrabrain.github.io/eva-%s-chart\n' "$component"
  else
    printf 'https://mellerikat.github.io/eva-%s\n' "$component"
  fi
}

# No implicit mirror for legacy charts; retain their existing source contract.
eva_product_chart_fallback_base() {
  local base
  base="$(eva_product_chart_base "$1" "$2")" || return "$?"
  if [[ "$base" == https://spectrabrain.github.io/* ]]; then
    printf 'https://raw.githubusercontent.com/spectrabrain/eva-%s-chart/gh-pages\n' "$1"
  fi
}

# EVA Agent 3.2.0 split its chartmuseum release values by image source:
#   eva-agent/values-k3s.{ecr,harbor}.yaml
#   eva-agent-vllm/values-k3s.<profile>.{docker,harbor}.yaml
# Earlier releases publish one values-k3s[.<profile>].yaml per chart. The
# "source" variant names upstream registries and is used to discover images on
# the preparation host; the "harbor" variant names the Harbor placeholder and is
# deployed into Remote and Local Repository targets.
EVA_AGENT_VLLM_PROFILES=(A6000x1 L40sx1 PRO5000x3 PRO6000-MIGx4 L40sx2 PRO5000-72GBx2)

eva_agent_source() {
  local kind="$1" version="$2" owner=mellerikat repo=eva-agent values_branch=chartmuseum
  if [[ ! "$version" =~ ^v?([0-9]+)\.([0-9]+)\.[0-9]+([-+][A-Za-z0-9.]+)?$ ]]; then
    echo "[ERROR] invalid EVA Agent release version: ${version}" >&2
    return 1
  fi
  if (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 3) )); then
    owner=spectrabrain
    repo=eva-agent-chart
    # Published release profiles, including dual-GPU profiles, live on chartmuseum.
  fi
  case "$kind" in
    chart) printf 'https://raw.githubusercontent.com/%s/%s/chartmuseum\n' "$owner" "$repo" ;;
    release) printf 'https://raw.githubusercontent.com/%s/%s/%s/release/%s\n' "$owner" "$repo" "$values_branch" "$version" ;;
    scripts) printf 'https://raw.githubusercontent.com/%s/%s/chartmuseum\n' "$owner" "$repo" ;;
    image)
      if [[ "$owner" == spectrabrain ]]; then
        printf '211722900905.dkr.ecr.ap-northeast-2.amazonaws.com/spectrabrain/eva-agent\n'
      else
        printf '339713051385.dkr.ecr.ap-northeast-2.amazonaws.com/mellerikat/release/eva-agent\n'
      fi
      ;;
    snapshot-image)
      if [[ "$owner" == spectrabrain ]]; then
        printf '211722900905.dkr.ecr.ap-northeast-2.amazonaws.com/spectrabrain/eva-harbor-oras:0.1.0\n'
      else
        printf '339713051385.dkr.ecr.ap-northeast-2.amazonaws.com/mellerikat/release/eva-agent-qdrant-snapshot-sync:0.1.0\n'
      fi
      ;;
    bucket)
      if [[ "$owner" == spectrabrain ]]; then printf 'spectrabrain-eva-agent\n'; else printf 's3-an2-mellerikat-release-eva-agent\n'; fi
      ;;
    models-required)
      if [[ "$owner" == spectrabrain ]]; then printf 'false\n'; else printf 'true\n'; fi
      ;;
    qdrant-values)
      if [[ "$owner" == spectrabrain ]]; then printf 'values-k3s.s3.yaml\n'; else printf 'values-k3s.yaml\n'; fi
      ;;
    *) echo "[ERROR] invalid EVA Agent source kind: $kind" >&2; return 1 ;;
  esac
}

eva_agent_values_layout() {
  local version="$1"
  if [[ ! "$version" =~ ^v?([0-9]+)\.([0-9]+)\.[0-9]+([-+][A-Za-z0-9.]+)?$ ]]; then
    echo "[ERROR] invalid EVA Agent release version: ${version}" >&2
    return 1
  fi
  if (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 2) )); then
    echo source-split
  else
    echo legacy
  fi
}

# eva_agent_values_file LAYOUT CHART VARIANT [PROFILE]
#   CHART is eva-agent or eva-agent-vllm; VARIANT is source or harbor.
eva_agent_values_file() {
  local layout="$1" chart="$2" variant="$3" profile="${4:-}" base suffix
  if [[ "$variant" != source && "$variant" != harbor ]]; then
    echo "[ERROR] invalid EVA Agent values variant: ${variant}" >&2
    return 1
  fi
  case "$chart" in
    eva-agent)
      [[ -z "$profile" ]] || { echo "[ERROR] eva-agent values take no vLLM profile" >&2; return 1; }
      base="values-k3s"
      suffix=ecr
      ;;
    eva-agent-vllm)
      # PRO6000x1 reuses the published single whole-GPU Values; it does not
      # add another required upstream release asset.
      [[ "$profile" == PRO6000x1 ]] && profile=L40sx1
      if [[ " ${EVA_AGENT_VLLM_PROFILES[*]} " != *" ${profile} "* ]]; then
        echo "[ERROR] unsupported EVA Agent vLLM profile: ${profile}" >&2
        return 1
      fi
      base="values-k3s.${profile}"
      suffix=docker
      ;;
    *)
      echo "[ERROR] unsupported EVA Agent values chart: ${chart}" >&2
      return 1
      ;;
  esac
  [[ "$variant" == harbor ]] && suffix=harbor
  case "$layout" in
    legacy) printf '%s.yaml\n' "$base" ;;
    source-split) printf '%s.%s.yaml\n' "$base" "$suffix" ;;
    *)
      echo "[ERROR] invalid EVA Agent values layout: ${layout}" >&2
      return 1
      ;;
  esac
}

# Prints, once each, every eva-agent and eva-agent-vllm values path relative to
# the Agent release root that LAYOUT and VALUES_VERSION require.
eva_agent_release_values_paths() {
  local layout="$1" values_version="${2:-3.3.0}" profile variant file dual_gpu=false
  if [[ ! "$values_version" =~ ^v?([0-9]+)\.([0-9]+)\.[0-9]+([-+][A-Za-z0-9.]+)?$ ]]; then
    echo "[ERROR] invalid EVA Agent values version: ${values_version}" >&2
    return 1
  fi
  if (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 3) )); then
    dual_gpu=true
  fi
  local -A seen=()
  for variant in source harbor; do
    file="$(eva_agent_values_file "$layout" eva-agent "$variant")" || return 1
    [[ -n "${seen[eva-agent/$file]+x}" ]] || { seen[eva-agent/$file]=1; printf 'eva-agent/%s\n' "$file"; }
  done
  for profile in "${EVA_AGENT_VLLM_PROFILES[@]}"; do
    if [[ "$dual_gpu" == false && ( "$profile" == L40sx2 || "$profile" == PRO5000-72GBx2 ) ]]; then
      continue
    fi
    for variant in source harbor; do
      file="$(eva_agent_values_file "$layout" eva-agent-vllm "$variant" "$profile")" || return 1
      [[ -n "${seen[eva-agent-vllm/$file]+x}" ]] || { seen[eva-agent-vllm/$file]=1; printf 'eva-agent-vllm/%s\n' "$file"; }
    done
  done
}
