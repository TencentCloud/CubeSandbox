#!/usr/bin/env bash
#
# This file is a sourced library. Do not set shell options here: entrypoint
# scripts/tests that source it are responsible for their own strict mode
# (`set -euo pipefail`) policy.

ONE_CLICK_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${ONE_CLICK_LIB_DIR}/.." && pwd)"
if [[ "${CUBE_SANDBOX_INSTALL_ROOT:-}" != "/usr/local/services/cubetoolbox" ]]; then
  CUBE_SANDBOX_INSTALL_ROOT="/usr/local/services/cubetoolbox"
fi
readonly CUBE_SANDBOX_INSTALL_ROOT

log() {
  echo "[one-click] $*" >&2
}

die() {
  echo "[one-click] ERROR: $*" >&2
  exit 1
}

# warn: print a prominent warning to stderr. Bold-yellow when stderr is a
# terminal and color is not disabled (NO_COLOR unset/empty, TERM != dumb);
# plain text otherwise, so log captures and CI/test `grep` stay clean. The
# first line carries the [one-click] WARNING: prefix; continuation lines are
# indented so commands (e.g. the S3 grep hint) stay copyable.
warn() {
  local color=0
  if [[ -t 2 ]] && [[ -z "${NO_COLOR:-}" ]] && [[ "${TERM:-}" != "dumb" ]]; then
    color=1
  fi
  local line first=1
  while IFS= read -r line; do
    # Blank separator lines stay blank (no continuation indent).
    if [[ -z "${line}" ]]; then
      printf '\n' >&2
      continue
    fi
    if [[ "${first}" -eq 1 ]]; then
      if [[ "${color}" -eq 1 ]]; then
        printf '\033[1;33m[one-click] WARNING: %s\033[0m\n' "${line}" >&2
      else
        printf '%s\n' "[one-click] WARNING: ${line}" >&2
      fi
      first=0
    elif [[ "${color}" -eq 1 ]]; then
      printf '\033[1;33m  %s\033[0m\n' "${line}" >&2
    else
      printf '  %s\n' "${line}" >&2
    fi
  done <<<"$*"
}

# shellcheck source=../scripts/common/validation.sh
source "${ONE_CLICK_DIR}/scripts/common/validation.sh"

ONE_CLICK_S3_ADDRESSING_KEYS=(CUBE_S3_ADDRESSING_STYLE CUBE_OPS_S3_ADDRESSING_STYLE)

# These two settings use one assignment per line, with an optional export.
normalize_s3_addressing_env() {
  sed -E 's/^[[:blank:]]*(export[[:blank:]]+)?(CUBE_(OPS_)?S3_ADDRESSING_STYLE=)/\2/' "$1"
}

validate_s3_addressing_styles() {
  local key style
  for key in "${ONE_CLICK_S3_ADDRESSING_KEYS[@]}"; do
    style="$(normalize_s3_addressing_style "${!key-}")"
    case "${style}" in
      ""|auto|path|virtual) ;;
      *) die "invalid ${key}. Use auto, path, virtual, or an empty value." ;;
    esac
  done
}

# Avoid `ldd --version | head -1` under strict mode: `head` may exit early and
# SIGPIPE `ldd`, which turns a valid glibc probe into a false failure.
detect_glibc_version() {
  local ldd_output glibc_ver
  if ! ldd_output="$(ldd --version 2>&1)"; then
    return 1
  fi
  glibc_ver="$(awk 'NR == 1 { print $NF; exit }' <<<"${ldd_output}")"
  [[ -n "${glibc_ver}" ]] || return 1
  printf '%s\n' "${glibc_ver}"
}

require_cmd() {
  local cmd="$1"
  command -v "${cmd}" >/dev/null 2>&1 || die "required command not found: ${cmd}"
}

require_web_build_prerequisites() {
  local web_dist_override="${1:-}"
  [[ -n "${web_dist_override}" ]] && return 0
  require_cmd npm
}

_version_trim_leading_zeroes() {
  local value="$1"
  value="${value#${value%%[!0]*}}"
  printf '%s\n' "${value:-0}"
}

_version_compare_numbers() {
  local LC_ALL=C
  local left right
  left="$(_version_trim_leading_zeroes "$1")"
  right="$(_version_trim_leading_zeroes "$2")"

  if [[ "${#left}" -lt "${#right}" ]]; then
    printf '%s\n' "-1"
  elif [[ "${#left}" -gt "${#right}" ]]; then
    printf '%s\n' "1"
  elif [[ "${left}" < "${right}" ]]; then
    printf '%s\n' "-1"
  elif [[ "${left}" > "${right}" ]]; then
    printf '%s\n' "1"
  else
    printf '%s\n' "0"
  fi
}

# Parse [v]X.Y.Z[-PRERELEASE][+BUILD] into unit-separator-delimited fields:
# major\037minor\037patch\037prerelease. A trailing packaging arch suffix
# (-amd64 or -arm64) is stripped before prerelease parsing. Return 1 when the
# core has extra fields, non-ASCII digits, or invalid prerelease identifiers.
_version_split_semver() {
  local LC_ALL=C
  local version="$1"
  version="${version#v}"
  version="${version%%+*}"
  if [[ "${version}" =~ ^(.+)-(amd64|arm64)$ ]]; then
    version="${BASH_REMATCH[1]}"
  fi

  local core="${version%%-*}"
  local pre=""
  if [[ "${version}" == *-* ]]; then
    pre="${version#*-}"
    [[ "${pre}" =~ ^[0123456789A-Za-z-]+(\.[0123456789A-Za-z-]+)*$ ]] || return 1
  fi

  local major minor patch extra
  IFS='.' read -r major minor patch extra <<<"${core}"
  [[ -z "${extra:-}" ]] || return 1
  [[ "${major}" =~ ^[0123456789]+$ ]] || return 1
  [[ "${minor}" =~ ^[0123456789]+$ ]] || return 1
  [[ "${patch}" =~ ^[0123456789]+$ ]] || return 1

  printf '%s\037%s\037%s\037%s\n' "${major}" "${minor}" "${patch}" "${pre}"
}

# C-locale lexical fallback for versions that do not match the semver subset.
_version_compare_lexical() {
  local LC_ALL=C
  local left="$1"
  local right="$2"

  if [[ "${left}" < "${right}" ]]; then
    printf '%s\n' "-1"
  elif [[ "${left}" > "${right}" ]]; then
    printf '%s\n' "1"
  else
    printf '%s\n' "0"
  fi
}

_version_compare_prerelease_identifier() {
  local LC_ALL=C
  local left="$1"
  local right="$2"

  if [[ "${left}" == "${right}" ]]; then
    printf '%s\n' "0"
    return 0
  fi

  local left_numeric=0
  local right_numeric=0
  [[ "${left}" =~ ^[0123456789]+$ ]] && left_numeric=1
  [[ "${right}" =~ ^[0123456789]+$ ]] && right_numeric=1

  if [[ "${left_numeric}" == "1" && "${right_numeric}" == "1" ]]; then
    _version_compare_numbers "${left}" "${right}"
  elif [[ "${left_numeric}" == "1" ]]; then
    printf '%s\n' "-1"
  elif [[ "${right_numeric}" == "1" ]]; then
    printf '%s\n' "1"
  else
    local left_prefix="" left_suffix="" right_prefix="" right_suffix=""
    if [[ "${left}" =~ ^([A-Za-z-]+)([0123456789]+)$ ]]; then
      left_prefix="${BASH_REMATCH[1]}"
      left_suffix="${BASH_REMATCH[2]}"
    fi
    if [[ "${right}" =~ ^([A-Za-z-]+)([0123456789]+)$ ]]; then
      right_prefix="${BASH_REMATCH[1]}"
      right_suffix="${BASH_REMATCH[2]}"
    fi

    if [[ -n "${left_prefix}" && "${left_prefix}" == "${right_prefix}" ]]; then
      # Deployment tags often use rc1/rc2; compare matching suffixes numerically
      # so rc10 sorts after rc2, even though strict semver compares them lexically.
      _version_compare_numbers "${left_suffix}" "${right_suffix}"
    else
      _version_compare_lexical "${left}" "${right}"
    fi
  fi
}

_version_compare_prerelease() {
  local left="$1"
  local right="$2"

  if [[ -z "${left}" && -z "${right}" ]]; then
    printf '%s\n' "0"
    return 0
  elif [[ -z "${left}" ]]; then
    printf '%s\n' "1"
    return 0
  elif [[ -z "${right}" ]]; then
    printf '%s\n' "-1"
    return 0
  fi

  local left_ids right_ids
  IFS='.' read -r -a left_ids <<<"${left}"
  IFS='.' read -r -a right_ids <<<"${right}"

  local max_count="${#left_ids[@]}"
  if [[ "${#right_ids[@]}" -gt "${max_count}" ]]; then
    max_count="${#right_ids[@]}"
  fi

  local i cmp
  for ((i = 0; i < max_count; i++)); do
    if [[ "${i}" -ge "${#left_ids[@]}" ]]; then
      printf '%s\n' "-1"
      return 0
    elif [[ "${i}" -ge "${#right_ids[@]}" ]]; then
      printf '%s\n' "1"
      return 0
    fi

    cmp="$(_version_compare_prerelease_identifier "${left_ids[i]}" "${right_ids[i]}")"
    [[ "${cmp}" == "0" ]] || {
      printf '%s\n' "${cmp}"
      return 0
    }
  done

  printf '%s\n' "0"
}

# semver_compare: Compare two semantic versions and print -1, 0, or 1 to stdout.
# The comparison accepts an optional leading "v", ignores build metadata after
# "+", and strips a trailing packaging arch suffix (-amd64, -arm64), which is
# not part of the version. If either input cannot be parsed as semver, both
# original inputs are compared with a C-locale lexical fallback instead.
# Set ONE_CLICK_VERSION_COMPARE_DEBUG=1 to log fallback diagnostics to stderr.
# Matching prerelease identifiers such as rc1/rc10 sort by numeric suffix to
# match deployment tag conventions.
semver_compare() {
  local left_parts right_parts
  if ! left_parts="$(_version_split_semver "$1")" || ! right_parts="$(_version_split_semver "$2")"; then
    # Preserve deterministic ordering for legacy/non-semver release strings.
    if [[ "${ONE_CLICK_VERSION_COMPARE_DEBUG:-}" == "1" ]]; then
      log "DEBUG: falling back to lexical version comparison for '$1' and '$2'"
    fi
    _version_compare_lexical "$1" "$2"
    return 0
  fi

  local left_major left_minor left_patch left_pre
  local right_major right_minor right_patch right_pre
  local parts_sep=$'\037'
  IFS="${parts_sep}" read -r left_major left_minor left_patch left_pre <<<"${left_parts}"
  IFS="${parts_sep}" read -r right_major right_minor right_patch right_pre <<<"${right_parts}"

  local cmp
  cmp="$(_version_compare_numbers "${left_major}" "${right_major}")"
  [[ "${cmp}" == "0" ]] || {
    printf '%s\n' "${cmp}"
    return 0
  }

  cmp="$(_version_compare_numbers "${left_minor}" "${right_minor}")"
  [[ "${cmp}" == "0" ]] || {
    printf '%s\n' "${cmp}"
    return 0
  }

  cmp="$(_version_compare_numbers "${left_patch}" "${right_patch}")"
  [[ "${cmp}" == "0" ]] || {
    printf '%s\n' "${cmp}"
    return 0
  }

  _version_compare_prerelease "${left_pre}" "${right_pre}"
}

# version_lt: Return success when the first version is lower than the second
# ONLY when both inputs are comparable semantic versions. Inputs are normalized
# like semver_compare. This is used by the upgrade downgrade guard, so
# legacy/SHA-like versions must not block upgrades. Use semver_compare directly
# when lexical fallback for non-semver labels is desired.
version_lt() {
  _version_split_semver "$1" >/dev/null || return 1
  _version_split_semver "$2" >/dev/null || return 1
  [[ "$(semver_compare "$1" "$2")" == "-1" ]]
}

one_click_cow_required_commands() {
  printf '%s\n' \
    mkfs.ext4 \
    mount \
    umount \
    losetup
}

cubelet_storage_backend_from_config() {
  local config_path="$1"
  ensure_file "${config_path}"
  sed -nE 's/^[[:space:]]*storage_backend[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' "${config_path}" | head -n 1
}

validate_cubelet_cow_startup_deps() {
  local config_path="$1"
  ensure_file "${config_path}"
  require_cmd sed

  local storage_backend
  storage_backend="$(cubelet_storage_backend_from_config "${config_path}")"
  [[ "${storage_backend}" == "cubecow" ]] || return 0

  local cmds=()
  while IFS= read -r cmd; do
    [[ -n "${cmd}" ]] && cmds+=("${cmd}")
  done < <(one_click_cow_required_commands)

  local missing=()
  local cmd
  for cmd in "${cmds[@]}"; do
    if ! command -v "${cmd}" >/dev/null 2>&1; then
      missing+=("${cmd}")
    fi
  done

  if [[ "${#missing[@]}" -gt 0 ]]; then
    die "cubelet cubecow startup dependency check failed for ${config_path}; missing commands in PATH: ${missing[*]} (required commands: ${cmds[*]})"
  fi

  log "cubelet cubecow startup dependencies OK: ${cmds[*]}"
}

check_virtual_endpoint() {
  local endpoint="$1" setting="$2"
  [[ -n "${endpoint}" ]] || return 0
  if is_ip_endpoint "${endpoint}"; then
    die "${setting}=virtual requires a DNS hostname (got IP endpoint '${endpoint}')"
  fi
}

# Virtual addressing requires DNS endpoints; bundled MinIO is path-only.
validate_s3_addressing_endpoints() {
  [[ "${DEPLOY_ROLE}" != compute ]] || return 0

  local shared_style ops_style artifact_backend ops_backend
  local endpoint minio_authority candidate
  shared_style="$(normalize_s3_addressing_style "${CUBE_S3_ADDRESSING_STYLE:-}")"
  ops_style="$(normalize_s3_addressing_style "${CUBE_OPS_S3_ADDRESSING_STYLE:-}")"
  artifact_backend="$(normalize_s3_addressing_style "${CUBE_ARTIFACT_STORE_BACKEND:-}")"
  ops_backend="$(normalize_s3_addressing_style "${CUBE_OPS_STORE_BACKEND:-}")"

  if [[ "${CUBE_SANDBOX_MINIO_ENABLED:-0}" == 1 ]]; then
    if [[ "${shared_style}" == virtual && "${artifact_backend:-s3}" != fs ]]; then
      die "CUBE_S3_ADDRESSING_STYLE=virtual requires an external S3 endpoint; bundled MinIO uses path style"
    fi
    if [[ "${ops_style:-${shared_style}}" == virtual && "${ops_backend:-s3}" == s3 ]]; then
      minio_authority="${CUBE_S3_ENDPOINT#*://}"
      endpoint="${CUBE_OPS_S3_ENDPOINT:-${CUBE_S3_ENDPOINT:-}}"
      for candidate in "${endpoint}" "${CUBE_OPS_S3_NODE_ENDPOINT:-${endpoint}}"; do
        [[ -n "${candidate}" ]] || continue
        candidate="$(normalize_s3_addressing_style "${candidate}")"
        candidate="${candidate#*://}"
        candidate="${candidate%%[/?#]*}"
        if [[ "${candidate##*@}" == "${minio_authority,,}" ]]; then
          die "CubeOps virtual addressing requires external S3 data and download endpoints; bundled MinIO uses path style"
        fi
      done
    fi
  fi

  if [[ "${shared_style}" == virtual && "${artifact_backend:-s3}" != fs ]]; then
    check_virtual_endpoint "${CUBE_S3_ENDPOINT:-}" "CUBE_S3_ADDRESSING_STYLE"
  fi
  if [[ "${ops_style:-${shared_style}}" == virtual && "${ops_backend:-s3}" == s3 ]]; then
    endpoint="${CUBE_OPS_S3_ENDPOINT:-${CUBE_S3_ENDPOINT:-}}"
    check_virtual_endpoint "${endpoint}" "CUBE_OPS_S3_ADDRESSING_STYLE"
    check_virtual_endpoint "${CUBE_OPS_S3_NODE_ENDPOINT:-${endpoint}}" "CUBE_OPS_S3_ADDRESSING_STYLE"
  fi
}

# Preserve .env expressions on install. On upgrade, only rewrite settings
# explicitly supplied for this run. The merger carries forward omitted keys.
persist_s3_addressing_styles() {
  local env_file="$1" mode="$2" key
  for key in "${ONE_CLICK_S3_ADDRESSING_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[${key}]+x}" ]]; then
      [[ "${mode}" == upgrade ]] || continue
    elif [[ -z "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[${key}]+x}" ]]; then
      continue
    fi
    upsert_env_kv "${env_file}" "${key}" "${!key}"
  done
}

require_root() {
  if [[ "${EUID}" -ne 0 ]]; then
    die "this script must run as root"
  fi
}

load_env_file() {
  local env_file="$1"
  local had_nounset=0
  [[ -n "${env_file}" ]] || return 0
  [[ -f "${env_file}" ]] || die "env file not found: ${env_file}"
  log "loading env file: ${env_file}"
  [[ $- == *u* ]] && had_nounset=1
  set +u
  set -a
  # shellcheck disable=SC1090
  source "${env_file}"
  set +a
  if [[ "${had_nounset}" == "1" ]]; then
    set -u
  fi
}

# Installer desired-state keys: on/off switches and selectors whose this-run
# value must survive the upgrade env merge. The merge treats a bundle-.env
# value as an explicit operator override only when it differs from the new
# env.example default
# (the `cp env.example .env` safeguard), so flipping one of these keys BACK to
# the template default via .env would otherwise be inexpressible on upgrade.
# For the keys listed here, presence in the bundle .env or in install.sh's
# process environment counts as explicit operator intent and is re-applied
# after the merge (snapshot_one_click_toggles / apply_one_click_toggles).
#
# MinIO, the logs backend, observability, and Cubestor retain the merge's
# template-default safeguard. Their defaults copied from env.example are not
# intent; use the process environment to explicitly switch back to them.
ONE_CLICK_TOGGLE_KEYS=(
  CUBE_SANDBOX_CUBE_PROXY_IMAGE
  ONE_CLICK_ENABLE_JFS
  ONE_CLICK_ENABLE_CUBESTOR
  ONE_CLICK_ENABLE_OBSERVABILITY
  CUBE_LOGS_BACKEND
  CUBE_SANDBOX_MINIO_ENABLED
  CUBE_PVM_ENABLE
  OTEL_EXPORTER_OTLP_ENDPOINT
  OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
  OTEL_TRACES_SAMPLER
  OTEL_TRACES_SAMPLER_ARG
  CUBE_GUEST_TRACE
  CUBE_API_ALLOW_GET_HOST_PORT
  CUBE_PROXY_OTEL_ENDPOINT
  CUBE_PROXY_OTEL_SERVICE_NAME
  CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS
  CUBE_PROXY_OTEL_TIMEOUT_MS
  "${ONE_CLICK_S3_ADDRESSING_KEYS[@]}"
)

# snapshot_one_click_toggles: capture this-run operator intent for
# ONE_CLICK_TOGGLE_KEYS from the process environment and the bundle .env.
# Must run BEFORE any env file is sourced: the upgrade merge later sources the
# merged old-runtime env, which would otherwise clobber both channels.
#   ONE_CLICK_TOGGLE_ENV_SNAPSHOT     key -> value from the process environment
#   ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT  key -> value from the bundle .env
# Most toggles accept presence as intent, including their default value.
# MinIO, the logs backend, observability, and Cubestor only accept non-default dotenv values as intent.
snapshot_one_click_toggles() {
  local env_file="$1"
  local key value default_value
  local template="$(dirname "${BASH_SOURCE[0]}")/../env.example"
  # -g: these are process-wide state read later by apply_one_click_toggles;
  # -A: keys are env-var names, not numeric indexes. NOTE: the declaration and
  # the empty-assignment must be separate statements — bash 4.2 (CentOS 7)
  # mishandles `declare -gA VAR=()` by creating a function-local array.
  declare -gA ONE_CLICK_TOGGLE_ENV_SNAPSHOT
  declare -gA ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT
  ONE_CLICK_TOGGLE_ENV_SNAPSHOT=()
  ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT=()
  for key in "${ONE_CLICK_TOGGLE_KEYS[@]}"; do
    if [[ -n "${!key+x}" ]]; then
      ONE_CLICK_TOGGLE_ENV_SNAPSHOT["${key}"]="${!key}"
    fi
    # S3 styles use the presence of a standalone assignment as intent.
    case "${key}" in
      CUBE_S3_ADDRESSING_STYLE|CUBE_OPS_S3_ADDRESSING_STYLE)
        if [[ -f "${env_file}" ]] && grep -Eq "^[[:blank:]]*(export[[:blank:]]+)?${key}=" "${env_file}"; then
          ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT["${key}"]=""
        fi
        continue
        ;;
    esac
    if [[ -f "${env_file}" ]] && grep -q "^${key}=" "${env_file}"; then
      value="$(read_env_key "${env_file}" "${key}")"
      case "${key}" in
        CUBE_SANDBOX_MINIO_ENABLED|CUBE_LOGS_BACKEND|ONE_CLICK_ENABLE_OBSERVABILITY|ONE_CLICK_ENABLE_CUBESTOR)
          default_value="$(read_env_key "${template}" "${key}")"
          [[ "${value}" == "${default_value}" ]] && continue
          ;;
      esac
      ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT["${key}"]="${value}"
    fi
  done
  return 0
}

# Replace raw dotenv values with shell-interpreted values after load_env_file.
# Only keys accepted by snapshot_one_click_toggles are captured, so copied
# template defaults for MinIO, logs, and observability stay non-explicit.
capture_one_click_toggle_dotenv_values() {
  local key
  for key in "${ONE_CLICK_TOGGLE_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[${key}]+x}" ]]; then
      ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT["${key}"]="${!key-}"
    fi
  done
  return 0
}

# apply_one_click_toggles: re-apply the snapshotted operator intent after the
# env files (including the upgrade merge output) have been sourced. Same
# snapshot/replay shape as apply_one_click_database_intent (change both together).
# Toggle precedence is .env key > process environment > merged/loaded value.
# The final value is persisted by install.sh's upsert_env_kv, so this is the
# single place toggle intent is resolved.
apply_one_click_toggles() {
  local key
  for key in "${ONE_CLICK_TOGGLE_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[${key}]+x}" ]]; then
      printf -v "${key}" '%s' "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[${key}]}"
      log "toggle ${key}=${!key} (explicit in .env)"
    elif [[ -n "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[${key}]+x}" ]]; then
      printf -v "${key}" '%s' "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[${key}]}"
      log "toggle ${key}=${!key} (explicit in process environment)"
    fi
  done
  return 0
}

# Resolve the log backend after the upgrade env merge. New templates contribute
# the default "loki" value even when an older runtime never had a selector, so
# a legacy ES endpoint/service must win unless this run explicitly selected a
# backend.
resolve_one_click_logs_backend_selection() {
  local selected="${1:-}"
  local legacy_es_endpoint="${2:-}"
  local legacy_es_service="${3:-0}"
  local explicit_selection="${4:-0}"

  if [[ "${explicit_selection}" == "0" &&
        ( -n "${legacy_es_endpoint}" || "${legacy_es_service}" == "1" ) ]]; then
    selected="elasticsearch"
  fi

  case "${selected:-loki}" in
    loki) printf 'loki\n' ;;
    elasticsearch|es) printf 'elasticsearch\n' ;;
    *) die "CUBE_LOGS_BACKEND must be loki or elasticsearch (got: '${selected}')" ;;
  esac
}

# Component trace export addresses when tracing is on. Ownership is tracked via
# CUBE_TRACES_MANAGED_* so operator-owned endpoints (including loopback) and
# CUBE_GUEST_TRACE are never overwritten or erased on install/upgrade.
ONE_CLICK_TRACES_COLLECTOR_ENDPOINT="http://127.0.0.1:4317"
ONE_CLICK_TRACES_PROXY_COLLECTOR_ENDPOINT="http://127.0.0.1:4318/v1/traces"

one_click_toggle_explicit() {
  local key="$1"
  if [[ "$(declare -p ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT 2>/dev/null || true)" == "declare -A"* ]] &&
     [[ -n "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[${key}]+x}" ]]; then
    return 0
  fi
  if [[ "$(declare -p ONE_CLICK_TOGGLE_ENV_SNAPSHOT 2>/dev/null || true)" == "declare -A"* ]] &&
     [[ -n "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[${key}]+x}" ]]; then
    return 0
  fi
  return 1
}

# Map CUBE_TRACES_ENABLED / CUBE_TRACES_GUEST_ENABLED onto the variables the
# components read: OTEL_EXPORTER_OTLP_TRACES_ENDPOINT and CUBE_GUEST_TRACE.
resolve_one_click_trace_env() {
  local enabled=0 guest=0 proxy=1
  local explicit_endpoint=0 explicit_proxy=0 explicit_guest=0
  case "${CUBE_TRACES_ENABLED:-0}" in
    1|true) enabled=1 ;;
    0|false) ;;
    *) die "CUBE_TRACES_ENABLED must be 0 or 1 (got: '${CUBE_TRACES_ENABLED}')" ;;
  esac
  case "${CUBE_TRACES_GUEST_ENABLED:-0}" in
    1|true) guest=1 ;;
    0|false) ;;
    *) die "CUBE_TRACES_GUEST_ENABLED must be 0 or 1 (got: '${CUBE_TRACES_GUEST_ENABLED}')" ;;
  esac
  case "${CUBE_TRACES_PROXY_ENABLED:-1}" in
    1|true|"") proxy=1 ;;
    0|false) proxy=0 ;;
    *) die "CUBE_TRACES_PROXY_ENABLED must be 0 or 1 (got: '${CUBE_TRACES_PROXY_ENABLED}')" ;;
  esac
  if [[ "${enabled}" == "1" && "${ONE_CLICK_ENABLE_OBSERVABILITY:-0}" != "1" ]]; then
    if one_click_observability_intent_declared CUBE_TRACES_ENABLED; then
      die "CUBE_TRACES_ENABLED=1 requires ONE_CLICK_ENABLE_OBSERVABILITY=1"
    fi
    warn "ONE_CLICK_ENABLE_OBSERVABILITY=0 disables previously persisted CUBE_TRACES_ENABLED=1"
    enabled=0
    guest=0
    CUBE_TRACES_ENABLED=0
    CUBE_TRACES_GUEST_ENABLED=0
  fi
  if [[ "${guest}" == "1" && "${enabled}" != "1" ]]; then
    if one_click_observability_intent_declared CUBE_TRACES_GUEST_ENABLED; then
      die "CUBE_TRACES_GUEST_ENABLED=1 requires CUBE_TRACES_ENABLED=1"
    fi
    warn "CUBE_TRACES_ENABLED=0 disables previously persisted CUBE_TRACES_GUEST_ENABLED=1"
    guest=0
    CUBE_TRACES_GUEST_ENABLED=0
  fi
  if [[ "${ONE_CLICK_OBSERVABILITY_ROLE:-auto}" == "backend" ]]; then
    enabled=0
    guest=0
  fi

  if one_click_toggle_explicit OTEL_EXPORTER_OTLP_TRACES_ENDPOINT; then
    explicit_endpoint=1
    CUBE_TRACES_MANAGED_ENDPOINT=""
  fi
  if one_click_toggle_explicit CUBE_PROXY_OTEL_ENDPOINT; then
    explicit_proxy=1
    CUBE_TRACES_MANAGED_PROXY_ENDPOINT=""
  fi
  if one_click_toggle_explicit CUBE_GUEST_TRACE; then
    explicit_guest=1
    CUBE_TRACES_MANAGED_GUEST=""
  fi

  if [[ "${CUBE_TRACES_MANAGED_ENDPOINT:-0}" == "1" && "${explicit_endpoint}" != "1" ]]; then
    if [[ "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}" == "${ONE_CLICK_TRACES_COLLECTOR_ENDPOINT}" ]]; then
      OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=""
    fi
    CUBE_TRACES_MANAGED_ENDPOINT=""
  fi
  if [[ "${CUBE_TRACES_MANAGED_PROXY_ENDPOINT:-0}" == "1" && "${explicit_proxy}" != "1" ]]; then
    if [[ "${CUBE_PROXY_OTEL_ENDPOINT:-}" == "${ONE_CLICK_TRACES_PROXY_COLLECTOR_ENDPOINT}" ]]; then
      CUBE_PROXY_OTEL_ENDPOINT=""
    fi
    CUBE_TRACES_MANAGED_PROXY_ENDPOINT=""
  fi
  if [[ "${CUBE_TRACES_MANAGED_GUEST:-0}" == "1" && "${explicit_guest}" != "1" ]]; then
    CUBE_GUEST_TRACE=""
    CUBE_TRACES_MANAGED_GUEST=""
  fi

  if [[ "${enabled}" == "1" ]]; then
    if [[ -z "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}${OTEL_EXPORTER_OTLP_ENDPOINT:-}" ]]; then
      OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${ONE_CLICK_TRACES_COLLECTOR_ENDPOINT}"
      CUBE_TRACES_MANAGED_ENDPOINT=1
    fi
    if [[ "${proxy}" == "1" && -z "${CUBE_PROXY_OTEL_ENDPOINT:-}" ]]; then
      CUBE_PROXY_OTEL_ENDPOINT="${ONE_CLICK_TRACES_PROXY_COLLECTOR_ENDPOINT}"
      CUBE_TRACES_MANAGED_PROXY_ENDPOINT=1
    fi
    if [[ "${guest}" == "1" && -z "${CUBE_GUEST_TRACE:-}" ]]; then
      CUBE_GUEST_TRACE=1
      CUBE_TRACES_MANAGED_GUEST=1
    fi
  fi
  return 0
}

# Observability settings may be commented out in env.example and therefore look
# like custom runtime keys to the three-way upgrade merge. Snapshot values named
# by this run so endpoint/password rotation and explicit KEY= clearing win over
# the previous .one-click.env without logging secret values.
ONE_CLICK_OBSERVABILITY_INTENT_KEYS=(
  ONE_CLICK_OBSERVABILITY_ROLE
  CUBE_OBSERVABILITY_CLUSTER_ID
  CUBE_METRICS_OTLP_HTTP_ENDPOINT
  CUBE_METRICS_REMOTE_WRITE_URL
  CUBE_METRICS_AUTHORIZATION
  CUBE_METRICS_REMOTE_WRITE_TOKEN
  CUBE_METRICS_TENANT_ID
  CUBE_LOGS_ENABLED
  CUBE_LOGS_ES_ENDPOINT
  CUBE_LOGS_ELASTICSEARCH_ENDPOINT
  CUBE_LOGS_ES_INDEX
  CUBE_LOGS_ES_USER
  CUBE_LOGS_ES_PASSWORD
  CUBE_LOGS_ES_API_KEY
  CUBE_LOGS_ES_TLS_INSECURE_SKIP_VERIFY
  CUBE_LOGS_OTLP_HTTP_ENDPOINT
  CUBE_LOGS_AUTHORIZATION
  CUBE_LOGS_TOKEN
  CUBE_LOGS_TENANT_ID
  CUBE_LOGS_SANDBOX_ID
  CUBE_LOGS_FILE_START_AT
  CUBE_LOGS_COMPONENTS_ENABLED
  CUBE_METRICS_COMPONENTS_ENABLED
  CUBE_ALERTS_ENABLED
  CUBE_ALERTMANAGER_ENABLED
  CUBE_ALERTMANAGER_URL
  CUBE_ALERTMANAGER_LISTEN_ADDRESS
  CUBE_ALERTMANAGER_CONFIG_FILE
  CUBE_ALERT_WEBHOOK_URL
  CUBE_TRACES_ENABLED
  CUBE_TRACES_GUEST_ENABLED
  CUBE_TRACES_PROXY_ENABLED
  CUBE_TRACES_OTLP_ENDPOINT
  CUBE_TRACES_AUTHORIZATION
  CUBE_TRACES_TOKEN
  CUBE_TRACES_TENANT_ID
  CUBE_TEMPO_OTLP_LISTEN_ADDRESS
  CUBE_TEMPO_RETENTION_PERIOD
  CUBE_TEMPO_DATA_DIR
  CUBE_GRAFANA_TEMPO_URL
  CUBE_PROMETHEUS_LISTEN_ADDRESS
  CUBE_PROMETHEUS_RETENTION_TIME
  CUBE_PROMETHEUS_RETENTION_SIZE
  CUBE_LOKI_LISTEN_ADDRESS
  CUBE_LOKI_RETENTION_PERIOD
  CUBE_LOKI_DATA_DIR
  CUBE_ES_LISTEN_ADDRESS
  CUBE_ES_HEAP_SIZE
  CUBE_ES_DATA_DIR
  CUBE_ES_LOG_DIR
  CUBE_GRAFANA_LISTEN_ADDRESS
  CUBE_GRAFANA_ADMIN_USER
  CUBE_GRAFANA_ADMIN_PASSWORD
  CUBE_GRAFANA_PROMETHEUS_URL
  CUBE_GRAFANA_LOKI_URL
  CUBE_GRAFANA_ES_URL
  CUBE_GRAFANA_ES_INDEX
)

snapshot_one_click_observability_intent() {
  local env_file="$1"
  local key
  declare -gA ONE_CLICK_OBS_ENV_SNAPSHOT
  declare -gA ONE_CLICK_OBS_DOTENV_SNAPSHOT
  declare -gA ONE_CLICK_OBS_DOTENV_PRESENT
  ONE_CLICK_OBS_ENV_SNAPSHOT=()
  ONE_CLICK_OBS_DOTENV_SNAPSHOT=()
  ONE_CLICK_OBS_DOTENV_PRESENT=()
  for key in "${ONE_CLICK_OBSERVABILITY_INTENT_KEYS[@]}"; do
    if [[ -n "${!key+x}" ]]; then
      ONE_CLICK_OBS_ENV_SNAPSHOT["${key}"]="${!key}"
    fi
    if [[ -f "${env_file}" ]] && grep -q "^${key}=" "${env_file}"; then
      ONE_CLICK_OBS_DOTENV_PRESENT["${key}"]=1
    fi
  done
  return 0
}

capture_one_click_observability_dotenv_values() {
  local key
  for key in "${ONE_CLICK_OBSERVABILITY_INTENT_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_OBS_DOTENV_PRESENT[${key}]+x}" ]]; then
      ONE_CLICK_OBS_DOTENV_SNAPSHOT["${key}"]="${!key-}"
    fi
  done
  return 0
}

one_click_observability_intent_declared() {
  local key="$1"
  [[ -n "${ONE_CLICK_OBS_DOTENV_PRESENT[${key}]+x}" ||
     -n "${ONE_CLICK_OBS_ENV_SNAPSHOT[${key}]+x}" ]]
}

apply_one_click_observability_intent() {
  local key
  for key in "${ONE_CLICK_OBSERVABILITY_INTENT_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_OBS_DOTENV_SNAPSHOT[${key}]+x}" ]]; then
      printf -v "${key}" '%s' "${ONE_CLICK_OBS_DOTENV_SNAPSHOT[${key}]}"
    elif [[ -n "${ONE_CLICK_OBS_ENV_SNAPSHOT[${key}]+x}" ]]; then
      printf -v "${key}" '%s' "${ONE_CLICK_OBS_ENV_SNAPSHOT[${key}]}"
    fi
  done
  return 0
}

# Must run before any env file is sourced so upgrade merge's UPGRADE_KEEP_OFF_UNLESS_SET
# (which pins missing keys to 0) does not swallow `CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=... ./install.sh`.
snapshot_one_click_ops_ratio_intent() {
  local env_file="$1"
  ONE_CLICK_OPS_RATIO_ENV_SNAPSHOT=""
  ONE_CLICK_OPS_RATIO_DOTENV_SNAPSHOT=""
  ONE_CLICK_OPS_RATIO_DOTENV_PRESENT=0
  if [[ -n "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO:-}" ]]; then
    ONE_CLICK_OPS_RATIO_ENV_SNAPSHOT="${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}"
  fi
  if [[ -f "${env_file}" ]] && grep -q "^CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=" "${env_file}"; then
    ONE_CLICK_OPS_RATIO_DOTENV_PRESENT=1
  fi
  return 0
}

# Run right after load_env_file of the bundle .env so quoted values are
# shell-interpreted; empty matches the env.example auto default (not intent).
capture_one_click_ops_ratio_dotenv_value() {
  if [[ "${ONE_CLICK_OPS_RATIO_DOTENV_PRESENT:-0}" == "1" && -n "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO:-}" ]]; then
    ONE_CLICK_OPS_RATIO_DOTENV_SNAPSHOT="${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}"
  fi
  return 0
}

# Re-apply explicit .env or process-env intent after upgrade merge.
apply_one_click_ops_ratio_intent() {
  if [[ -n "${ONE_CLICK_OPS_RATIO_DOTENV_SNAPSHOT:-}" ]]; then
    CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO="${ONE_CLICK_OPS_RATIO_DOTENV_SNAPSHOT}"
  elif [[ -n "${ONE_CLICK_OPS_RATIO_ENV_SNAPSHOT:-}" ]]; then
    CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO="${ONE_CLICK_OPS_RATIO_ENV_SNAPSHOT}"
  fi
  return 0
}

# Stage Cubelet/dynamicconf/conf.yaml. Upgrades preserve node-local network
# settings (global_egress_policy, default_dns_servers, operator_allow_out,
# dns_learn_server_ip_check_enabled) and node-local host settings
# (scheduler_label, quota, gc); a missing DNS-learn key is written as false.
# Installs reset to the packaged defaults.
stage_cubelet_config() {
  local mode="$1" prefix="$2" package="$3" config="Cubelet/dynamicconf/conf.yaml"
  local args=("--staged=${package}/${config}")
  if [[ "${mode}" == "upgrade" && -f "${prefix}/${config}" ]]; then
    args+=("--installed=${prefix}/${config}")
  fi
  chmod +x "${package}/Cubelet/bin/cubecli" 2>/dev/null || true
  "${package}/Cubelet/bin/cubecli" config stage "${args[@]}"
}

# Database engine keys (and CUBE_EXTERNAL_REDIS_DB) are commented out of
# env.example, so merge_env_three_way always re-appends the previous
# .one-click.env markers as "preserved custom settings". Without a this-run
# snapshot, MySQL↔Postgres (or external→bundled) switches expressed only in
# the new .env die as "mutually exclusive" or keep the old engine; the same
# trap pins CUBE_EXTERNAL_REDIS_DB to the prior runtime value on upgrade.
# Mirror the toggle snapshot: capture .env / process intent before merge,
# then scrub the opposite engine after merge (Redis DB is re-applied only).
#
# Engine keys alone drive the MySQL↔Postgres scrub; Redis DB is in the full
# intent list so it survives upgrade merge, but must not trigger scrubbing.
ONE_CLICK_DB_ENGINE_INTENT_KEYS=(
  CUBE_DATABASE_DRIVER
  CUBE_EXTERNAL_MYSQL_HOST
  CUBE_EXTERNAL_MYSQL_PORT
  CUBE_EXTERNAL_MYSQL_USER
  CUBE_EXTERNAL_MYSQL_PASSWORD
  CUBE_EXTERNAL_MYSQL_DB
  CUBE_EXTERNAL_POSTGRES_HOST
  CUBE_EXTERNAL_POSTGRES_PORT
  CUBE_EXTERNAL_POSTGRES_USER
  CUBE_EXTERNAL_POSTGRES_PASSWORD
  CUBE_EXTERNAL_POSTGRES_DB
)
ONE_CLICK_DB_INTENT_KEYS=(
  "${ONE_CLICK_DB_ENGINE_INTENT_KEYS[@]}"
  CUBE_EXTERNAL_REDIS_DB
)

# snapshot_one_click_database_intent records process-env values and which DB
# keys are present as active KEY= lines in .env. It must NOT store raw RHS text
# from read_env_key: quoted passwords would round-trip with the quote chars.
# Call capture_one_click_database_dotenv_values after load_env_file so dotenv
# values are the shell-interpreted ones.
snapshot_one_click_database_intent() {
  local env_file="$1"
  local key
  declare -gA ONE_CLICK_DB_ENV_SNAPSHOT
  declare -gA ONE_CLICK_DB_DOTENV_SNAPSHOT
  declare -gA ONE_CLICK_DB_DOTENV_PRESENT
  ONE_CLICK_DB_ENV_SNAPSHOT=()
  ONE_CLICK_DB_DOTENV_SNAPSHOT=()
  ONE_CLICK_DB_DOTENV_PRESENT=()
  for key in "${ONE_CLICK_DB_INTENT_KEYS[@]}"; do
    if [[ -n "${!key+x}" ]]; then
      ONE_CLICK_DB_ENV_SNAPSHOT["${key}"]="${!key}"
    fi
    if [[ -f "${env_file}" ]] && grep -q "^${key}=" "${env_file}"; then
      ONE_CLICK_DB_DOTENV_PRESENT["${key}"]=1
    fi
  done
  return 0
}

# capture_one_click_database_dotenv_values fills DOTENV_SNAPSHOT from the live
# shell environment for keys marked present in .env. Must run after
# load_env_file (+ CLI re-apply) and before the upgrade merge re-sources
# .one-click.env.
capture_one_click_database_dotenv_values() {
  local key
  for key in "${ONE_CLICK_DB_INTENT_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_DB_DOTENV_PRESENT[${key}]+x}" ]]; then
      ONE_CLICK_DB_DOTENV_SNAPSHOT["${key}"]="${!key-}"
    fi
  done
  return 0
}

_clear_one_click_external_mysql_env() {
  CUBE_EXTERNAL_MYSQL_HOST=""
  CUBE_EXTERNAL_MYSQL_PORT=""
  CUBE_EXTERNAL_MYSQL_USER=""
  CUBE_EXTERNAL_MYSQL_PASSWORD=""
  CUBE_EXTERNAL_MYSQL_DB=""
}

_clear_one_click_external_postgres_env() {
  CUBE_EXTERNAL_POSTGRES_HOST=""
  CUBE_EXTERNAL_POSTGRES_PORT=""
  CUBE_EXTERNAL_POSTGRES_USER=""
  CUBE_EXTERNAL_POSTGRES_PASSWORD=""
  CUBE_EXTERNAL_POSTGRES_DB=""
}

_one_click_db_intent_declared() {
  local key="$1"
  [[ -n "${ONE_CLICK_DB_DOTENV_PRESENT[${key}]+x}" || -n "${ONE_CLICK_DB_ENV_SNAPSHOT[${key}]+x}" ]]
}

# apply_one_click_database_intent re-applies this-run DB engine intent after the
# upgrade merge. Same snapshot/replay shape as apply_one_click_toggles (change both
# together); DB-specific pieces are the no-intent no-op, host→driver inference, and
# opposite-engine scrub. No-op when neither .env nor the process environment named any
# DB intent key (preserve prior runtime markers).
#
# Per-key resolution matches apply_one_click_toggles: dotenv wins, process env
# fills gaps, otherwise the merge-preserved value is kept. Only the *opposite*
# engine's CUBE_EXTERNAL_* markers are scrubbed so same-engine credentials that
# lived only in .one-click.env are not wiped back to cube_pass defaults.
# When DRIVER is only merge-preserved but this run declares a host for the other
# engine, the host implies the driver (stale DRIVER must not scrub the host).
apply_one_click_database_intent() {
  local key
  local has_intent=0

  if [[ ${#ONE_CLICK_DB_DOTENV_PRESENT[@]} -gt 0 || ${#ONE_CLICK_DB_DOTENV_SNAPSHOT[@]} -gt 0 || ${#ONE_CLICK_DB_ENV_SNAPSHOT[@]} -gt 0 ]]; then
    has_intent=1
  fi
  [[ "${has_intent}" -eq 1 ]] || return 0

  for key in "${ONE_CLICK_DB_INTENT_KEYS[@]}"; do
    if [[ -n "${ONE_CLICK_DB_DOTENV_SNAPSHOT[${key}]+x}" ]]; then
      printf -v "${key}" '%s' "${ONE_CLICK_DB_DOTENV_SNAPSHOT[${key}]}"
    elif [[ -n "${ONE_CLICK_DB_ENV_SNAPSHOT[${key}]+x}" ]]; then
      printf -v "${key}" '%s' "${ONE_CLICK_DB_ENV_SNAPSHOT[${key}]}"
    fi
  done

  if ! _one_click_db_intent_declared CUBE_DATABASE_DRIVER; then
    if _one_click_db_intent_declared CUBE_EXTERNAL_POSTGRES_HOST; then
      CUBE_DATABASE_DRIVER="postgres"
      log "database intent: inferred driver=postgres from this-run CUBE_EXTERNAL_POSTGRES_HOST"
    elif _one_click_db_intent_declared CUBE_EXTERNAL_MYSQL_HOST; then
      CUBE_DATABASE_DRIVER="mysql"
      log "database intent: inferred driver=mysql from this-run CUBE_EXTERNAL_MYSQL_HOST"
    elif [[ -z "${CUBE_DATABASE_DRIVER:-}" ]]; then
      if [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
        CUBE_DATABASE_DRIVER="postgres"
      else
        CUBE_DATABASE_DRIVER="mysql"
      fi
    fi
  elif [[ -z "${CUBE_DATABASE_DRIVER:-}" ]]; then
    if [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
      CUBE_DATABASE_DRIVER="postgres"
    else
      CUBE_DATABASE_DRIVER="mysql"
    fi
  fi

  # Fail fast on this-run contradictions before scrubbing so validate_*'s
  # mutually-exclusive / wrong-driver die paths remain reachable for .env input.
  if _one_click_db_intent_declared CUBE_EXTERNAL_MYSQL_HOST       && _one_click_db_intent_declared CUBE_EXTERNAL_POSTGRES_HOST       && [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" && -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
    die "CUBE_EXTERNAL_MYSQL_HOST and CUBE_EXTERNAL_POSTGRES_HOST are mutually exclusive; set CUBE_DATABASE_DRIVER to select one engine"
  fi
  if _one_click_db_intent_declared CUBE_DATABASE_DRIVER; then
    if [[ "${CUBE_DATABASE_DRIVER}" == "postgres" ]]; then
      if _one_click_db_intent_declared CUBE_EXTERNAL_MYSQL_HOST           && [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" ]]; then
        die "CUBE_DATABASE_DRIVER=postgres cannot be combined with CUBE_EXTERNAL_MYSQL_HOST"
      fi
    else
      if _one_click_db_intent_declared CUBE_EXTERNAL_POSTGRES_HOST           && [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
        die "CUBE_EXTERNAL_POSTGRES_HOST requires CUBE_DATABASE_DRIVER=postgres"
      fi
    fi
  fi

  # Only scrub opposite-engine markers when this run declared an engine key.
  # CUBE_EXTERNAL_REDIS_DB alone must not enter the MySQL↔Postgres scrub path
  # (otherwise a redis-DB-only .env upgrade would clear preserved engine hosts).
  # Drive the predicate from ONE_CLICK_DB_ENGINE_INTENT_KEYS so new engine keys
  # cannot silently fall out of this guard.
  local has_engine_intent=0
  local engine_key
  for engine_key in "${ONE_CLICK_DB_ENGINE_INTENT_KEYS[@]}"; do
    if _one_click_db_intent_declared "${engine_key}"; then
      has_engine_intent=1
      break
    fi
  done
  if [[ "${has_engine_intent}" -eq 1 ]]; then
    if [[ "${CUBE_DATABASE_DRIVER}" == "postgres" ]]; then
      _clear_one_click_external_mysql_env
      log "database intent: driver=postgres host=${CUBE_EXTERNAL_POSTGRES_HOST:-}; cleared opposite CUBE_EXTERNAL_MYSQL_*"
    else
      _clear_one_click_external_postgres_env
      if [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" ]]; then
        log "database intent: external MySQL host=${CUBE_EXTERNAL_MYSQL_HOST}; cleared opposite CUBE_EXTERNAL_POSTGRES_*"
      else
        log "database intent: driver=mysql (no external host); cleared opposite CUBE_EXTERNAL_POSTGRES_*"
      fi
    fi
  fi
  return 0
}

# Load build-machine overrides for release-bundle scripts.
# Precedence: ONE_CLICK_BUILD_ENV_FILE > ${ONE_CLICK_DIR}/build.env >
# legacy ONE_CLICK_ENV_FILE / .env (with a migration hint).
load_build_env() {
  local build_env_file legacy_env_file
  if [[ -n "${ONE_CLICK_BUILD_ENV_FILE:-}" ]]; then
    load_env_file "${ONE_CLICK_BUILD_ENV_FILE}"
    return
  fi
  build_env_file="${ONE_CLICK_DIR}/build.env"
  if [[ -f "${build_env_file}" ]]; then
    load_env_file "${build_env_file}"
    return
  fi
  legacy_env_file="${ONE_CLICK_ENV_FILE:-${ONE_CLICK_DIR}/.env}"
  if [[ -f "${legacy_env_file}" ]]; then
    log "build.env not found; falling back to ${legacy_env_file} (copy build.env.example to build.env for build-only overrides)"
    load_env_file "${legacy_env_file}"
  fi
}

ensure_file() {
  local path="$1"
  [[ -f "${path}" ]] || die "required file not found: ${path}"
}

# assert_component_capabilities FILE [COMPONENT]
#
# Rejects a declaration Cubelet could not read. An unreadable one degrades silently
# at runtime, so the build has to be the thing that catches it. The check lives next
# to CubeShim so every build path validates identically.
assert_component_capabilities() {
  local path="$1"
  local component="${2:-}"
  local validator="${ONE_CLICK_DIR}/../../CubeShim/scripts/check-component-capabilities.py"
  ensure_file "${path}"
  ensure_file "${validator}"
  python3 "${validator}" "${path}" ${component:+"${component}"} \
    || die "invalid ${component:-component} capability declaration: ${path}"
}

# sha256 hex of a file (no "sha256:" prefix).
file_sha256_hex() {
  local path="$1"
  local digest=""
  [[ -f "${path}" ]] || return 1
  if command -v sha256sum >/dev/null 2>&1; then
    digest="$(sha256sum -- "${path}" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    digest="$(shasum -a 256 -- "${path}" | awk '{print $1}')"
  elif command -v openssl >/dev/null 2>&1; then
    digest="$(openssl dgst -sha256 -- "${path}" | awk '{print $NF}')"
  else
    return 1
  fi
  [[ -n "${digest}" ]] || return 1
  printf '%s\n' "${digest}"
}

# "sha256-<12>" from file content.
file_content_version() {
  local path="$1"
  local digest=""
  digest="$(file_sha256_hex "${path}")" || return 1
  printf 'sha256-%s\n' "${digest:0:12}"
}

# Use tag when set; otherwise derive from file content.
resolve_tagged_or_content_version() {
  local tag="${1:-}"
  local path="${2:-}"
  tag="$(printf '%s' "${tag}" | tr -d '[:space:]')"
  case "${tag}" in
    ""|unknown|UNKNOWN) ;;
    *)
      printf '%s\n' "${tag}"
      return 0
      ;;
  esac
  [[ -n "${path}" && -f "${path}" ]] || return 1
  file_content_version "${path}"
}

# Escape VALUE so it can be used safely as the replacement text in a sed
# `s<delim>...<delim>...<delim>` expression. Escapes backslashes, '&' (the
# whole-match reference), '"' (install.sh embeds results in double-quoted YAML
# snippets), and the substitution delimiter (default '|'). Pass the delimiter
# actually used at the call site (e.g. '#') so values containing it do not
# terminate the command.
#
# SECURITY: embedded newlines / carriage returns are stripped first as
# defense-in-depth. An unescaped newline in the replacement text would
# terminate the sed `s` command and let a crafted value (e.g. a password read
# from .env) inject arbitrary sed commands into the rendered config.
escape_sed() {
  local value="$1"
  local delim="${2:-|}"
  printf '%s' "${value}" | tr -d '\n\r' | sed "s/[\\\\${delim}&\"]/\\\\&/g"
}

# Percent-encode a string for safe use as a URL component (e.g. the userinfo
# section of a connection string). Encodes every byte that is not an RFC 3986
# unreserved character, so values containing '@', ':', '/', '%', etc. do not
# corrupt the resulting URL. Operates byte-wise under the C locale so multibyte
# input is encoded correctly.
urlencode() {
  local LC_ALL=C
  local string="$1"
  local len="${#string}"
  local i char hex out=""
  for (( i = 0; i < len; i++ )); do
    char="${string:i:1}"
    case "${char}" in
      [a-zA-Z0-9._~-])
        out+="${char}"
        ;;
      *)
        printf -v hex '%02X' "'${char}"
        out+="%${hex}"
        ;;
    esac
  done
  printf '%s' "${out}"
}

declared_release_manifest_relpath() {
  local version_file="$1"
  [[ -f "${version_file}" ]] || return 0
  sed -nE 's/^manifest=(.+)$/\1/p' "${version_file}" | head -n 1
}

validate_declared_release_manifest() {
  local bundle_dir="$1"
  local version_file="${bundle_dir}/VERSION.txt"
  local manifest_rel manifest_path

  manifest_rel="$(declared_release_manifest_relpath "${version_file}")"
  [[ -n "${manifest_rel}" ]] || return 0

  case "${manifest_rel}" in
    /* | *..* | */* )
      die "unsupported manifest path declared in ${version_file}: ${manifest_rel}"
      ;;
  esac

  manifest_path="${bundle_dir}/${manifest_rel}"
  ensure_file "${manifest_path}"
  require_cmd python3
  python3 - "${manifest_path}" <<'PY' || die "invalid release manifest: ${manifest_path}"
import json, sys
path = sys.argv[1]
with open(path, "r", encoding="utf-8") as f:
    data = json.load(f)
if not isinstance(data, dict):
    raise ValueError("release manifest root must be a JSON object")
for key in ("components", "guest_image", "kernel"):
    if key not in data:
        raise ValueError(f"release manifest missing required key: {key}")
PY
  log "release manifest contract OK: ${manifest_path}"
}

ensure_dir() {
  local path="$1"
  [[ -d "${path}" ]] || die "required directory not found: ${path}"
}

copy_file() {
  local src="$1"
  local dst="$2"
  ensure_file "${src}"
  mkdir -p "$(dirname "${dst}")"
  cp -f "${src}" "${dst}"
}

copy_dir_contents() {
  local src="$1"
  local dst="$2"
  ensure_dir "${src}"
  rm -rf "${dst}"
  mkdir -p "${dst}"
  cp -a "${src}/." "${dst}/"
}

latest_git_revision() {
  local repo_root="$1"
  if command -v git >/dev/null 2>&1 && git -C "${repo_root}" rev-parse --short HEAD >/dev/null 2>&1; then
    git -C "${repo_root}" rev-parse --short HEAD
    return 0
  fi
  date +%Y%m%d-%H%M%S
}

command_output_has_exact_line() {
  local needle="$1"
  shift

  require_cmd grep

  local output
  output="$("$@" 2>/dev/null || true)"
  [[ -n "${output}" ]] || return 1
  grep -Fxq -- "${needle}" <<<"${output}"
}

container_exists() {
  local name="$1"
  command_output_has_exact_line "${name}" docker ps -a --format '{{.Names}}'
}

wait_for_http() {
  local url="$1"
  local retries="${2:-30}"
  local delay="${3:-2}"
  local i
  for ((i = 1; i <= retries; i++)); do
    if curl -fsS "${url}" >/dev/null 2>&1; then
      return 0
    fi
    sleep "${delay}"
  done
  return 1
}

wait_for_pidfile() {
  local pid_file="$1"
  local retries="${2:-20}"
  local delay="${3:-1}"
  local i
  for ((i = 1; i <= retries; i++)); do
    if [[ -f "${pid_file}" ]]; then
      local pid
      pid="$(<"${pid_file}")"
      if [[ -n "${pid}" ]] && kill -0 "${pid}" >/dev/null 2>&1; then
        return 0
      fi
    fi
    sleep "${delay}"
  done
  return 1
}

# one_click_parse_args: parse install.sh CLI flags into CLI_* globals.
#
# Supports BOTH `--flag=value` and space-separated `--flag value` forms so
# that documented invocations like `--mode upgrade` work as expected. Value
# flags reported missing a value fail fast (no silent empty assignment).
# Unknown tokens are warned about but ignored to preserve backward
# compatibility with existing callers that pass extra positional arguments.
#
# Resets and populates the following globals (caller declares/uses them):
#   CLI_MODE CLI_NODE_IP CLI_ASSUME_YES CLI_ALLOW_DOWNGRADE CLI_ALLOW_ROLE_CHANGE
one_click_parse_args() {
  CLI_MODE=""
  CLI_NODE_IP=""
  CLI_ASSUME_YES=""
  CLI_ALLOW_DOWNGRADE=""
  CLI_ALLOW_ROLE_CHANGE=""

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --node-ip=*)
        CLI_NODE_IP="${1#--node-ip=}"
        ;;
      --node-ip)
        [[ $# -ge 2 ]] || die "--node-ip requires a value"
        shift
        CLI_NODE_IP="$1"
        ;;
      --mode=*)
        CLI_MODE="${1#--mode=}"
        ;;
      --mode)
        [[ $# -ge 2 ]] || die "--mode requires a value (install|upgrade|auto)"
        shift
        CLI_MODE="$1"
        ;;
      -y|--yes)
        CLI_ASSUME_YES=1
        ;;
      --allow-downgrade)
        CLI_ALLOW_DOWNGRADE=1
        ;;
      --allow-role-change)
        CLI_ALLOW_ROLE_CHANGE=1
        ;;
      *)
        log "WARNING: ignoring unknown argument: $1"
        ;;
    esac
    shift
  done
}

one_click_deploy_role() {
  local role="${ONE_CLICK_DEPLOY_ROLE:-control}"
  case "${role}" in
    control|compute)
      printf '%s\n' "${role}"
      ;;
    *)
      die "unsupported ONE_CLICK_DEPLOY_ROLE: ${role}"
      ;;
  esac
}

is_compute_role() {
  [[ "$(one_click_deploy_role)" == "compute" ]]
}

env_value_is_plain_scalar() {
  local value="${1-}"
  [[ -z "${value}" ]] && return 0
  [[ "${value}" =~ ^[A-Za-z0-9_./:@%+=,-]*$ ]]
}

render_env_assignment_value() {
  local key="$1"
  local value="$2"

  if [[ "${value}" == *$'\n'* || "${value}" == *$'\r'* ]]; then
    die "env value for ${key} must not contain newlines"
  fi

  # Keep shell-safe scalars unquoted so preflight readers that deliberately do
  # not source the file (for example, ONE_CLICK_DEPLOY_ROLE checks during
  # upgrade preflight) continue to see plain values.
  if env_value_is_plain_scalar "${value}"; then
    printf '%s' "${value}"
    return 0
  fi

  # Runtime helpers load .one-click.env via `set -a; source`, so persist any
  # shell-sensitive value in a quoted form that preserves bytes literally.
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  value="${value//\$/\\$}"
  value="${value//\`/\\\`}"
  printf '"%s"' "${value}"
}

upsert_env_kv() {
  local env_file="$1"
  local key="$2"
  local value="$3"
  local rendered_value
  local tmp_file
  # SECURITY: tighten umask before mktemp so the temp file is created 0600 from
  # the start, closing the race window between creation and the chmod below.
  # The atomic `mv` later replaces the target's inode with this temp file, so a
  # permissive umask (e.g. 0022 -> 0644, or 0000 -> 0666) would otherwise leak
  # every persisted secret (DATABASE_URL, CUBE_EXTERNAL_*_PASSWORD, ...) to other
  # local users -- briefly here and permanently in env_file. Mirrors the pattern
  # in install.sh's check_external_deps_preflight and up-with-deps.sh.
  local old_umask
  old_umask="$(umask)"
  umask 077
  # Create temp file in the same directory as target to guarantee
  # atomic rename across filesystem boundaries (e.g., /tmp on tmpfs
  # and /usr/local on ext4/xfs).
  tmp_file="$(mktemp "${env_file}.XXXXXX")"
  umask "${old_umask}"
  # Defense-in-depth: enforce 0600 explicitly in case the temp file pre-existed
  # with looser permissions or mktemp honored a non-default mode.
  chmod 600 "${tmp_file}"
  local replaced=false
  rendered_value="$(render_env_assignment_value "${key}" "${value}")"

  if [[ -f "${env_file}" ]]; then
    while IFS= read -r line || [[ -n "${line}" ]]; do
      if [[ "${line}" == "${key}="* ]]; then
        printf '%s=%s\n' "${key}" "${rendered_value}" >> "${tmp_file}"
        replaced=true
      else
        printf '%s\n' "${line}" >> "${tmp_file}"
      fi
    done < "${env_file}"
  fi

  if [[ "${replaced}" != "true" ]]; then
    printf '%s=%s\n' "${key}" "${rendered_value}" >> "${tmp_file}"
  fi

  mv -f "${tmp_file}" "${env_file}"
}

# remove_env_kv deletes KEY=... lines from env_file. Used when switching Redis
# modes (Sentinel <-> standalone) so stale sentinel/host keys cannot keep the
# previous mode alive via ":-" fallbacks in downstream scripts.
remove_env_kv() {
  local env_file="$1"
  local key="$2"
  local tmp_file
  local old_umask
  [[ -f "${env_file}" ]] || return 0

  old_umask="$(umask)"
  umask 077
  tmp_file="$(mktemp "${env_file}.XXXXXX")"
  umask "${old_umask}"
  chmod 600 "${tmp_file}"

  while IFS= read -r line || [[ -n "${line}" ]]; do
    if [[ "${line}" == "${key}="* ]]; then
      continue
    fi
    if ! printf '%s\n' "${line}" >> "${tmp_file}"; then
      rm -f "${tmp_file}"
      die "failed to rewrite ${env_file} while removing ${key}"
    fi
  done < "${env_file}"

  mv -f "${tmp_file}" "${env_file}"
}

# _remove_env_keys deletes several KEY=... lines in one rewrite so a long
# legacy-key list does not rewrite the file once per key.
_remove_env_keys() {
  local env_file="$1"
  shift
  [[ -f "${env_file}" && "$#" -gt 0 ]] || return 0
  local tmp_file
  local old_umask
  old_umask="$(umask)"
  umask 077
  tmp_file="$(mktemp "${env_file}.XXXXXX")"
  umask "${old_umask}"
  chmod 600 "${tmp_file}"

  if ! awk -v keys="$*" '
      BEGIN { n = split(keys, k, " "); for (i = 1; i <= n; i++) drop[k[i]] = 1 }
      {
        line = $0
        sub(/^[[:space:]]*(export[[:space:]]+)?/, "", line)
        if (match(line, /^[A-Za-z_][A-Za-z0-9_]*=/)) {
          key = substr(line, 1, RLENGTH - 1)
          if (key in drop) next
        }
        print
      }
    ' "${env_file}" > "${tmp_file}"; then
    rm -f "${tmp_file}"
    die "failed to rewrite ${env_file} while removing keys"
  fi
  mv -f "${tmp_file}" "${env_file}"
}

# patch_cubemaster_instance_db_config rewrites instance_db_config.{driver,addr,user,pwd,db_name}
# in one component conf.yaml (CubeMaster or CubeTemplateCenter). The rewrite is
# confined to the instance_db_config: block, so an unrelated driver:/addr: key
# elsewhere in the file (e.g. a plugin entry) is never touched.
patch_cubemaster_instance_db_config() {
  local cfg="$1"
  local driver="$2"
  local addr="$3"
  local user="$4"
  local pwd="$5"
  local db_name="$6"
  local addr_esc user_esc pwd_esc db_esc
  ensure_file "${cfg}"
  addr_esc="$(escape_sed "${addr}")"
  user_esc="$(escape_sed "${user}")"
  pwd_esc="$(escape_sed "${pwd}")"
  db_esc="$(escape_sed "${db_name}")"
  sed -i \
    -e "/^instance_db_config:/,/^[^[:space:]#]/ s|^\([[:space:]]*\)driver: \".*\"|\1driver: \"${driver}\"|" \
    -e "/^instance_db_config:/,/^[^[:space:]#]/ s|^\([[:space:]]*\)addr: \".*\"|\1addr: \"${addr_esc}\"|" \
    -e "/^instance_db_config:/,/^[^[:space:]#]/ s|^\([[:space:]]*\)user: \".*\"|\1user: \"${user_esc}\"|" \
    -e "/^instance_db_config:/,/^[^[:space:]#]/ s|^\([[:space:]]*\)pwd: \".*\"|\1pwd: \"${pwd_esc}\"|" \
    -e "/^instance_db_config:/,/^[^[:space:]#]/ s|^\([[:space:]]*\)db_name: \".*\"|\1db_name: \"${db_esc}\"|" \
    "${cfg}"
}

# patch_conf_external_instance_db points one component conf.yaml (CubeMaster or
# CubeTemplateCenter) at the external SQL endpoint. Both must share it:
# TemplateCenter has no environment override for the database. No-op without an
# external host or without the file (older packages omit TC); otherwise the
# instance_db_config block must exist and end up on the requested driver, or it
# dies. PostgreSQL wins if both hosts are set.
patch_conf_external_instance_db() {
  local cfg="$1"
  [[ -f "${cfg}" ]] || return 0
  if [[ -z "${CUBE_EXTERNAL_POSTGRES_HOST:-}" && -z "${CUBE_EXTERNAL_MYSQL_HOST:-}" ]]; then
    return 0
  fi

  local block driver
  block="$(sed -n '/^instance_db_config:/,/^[^[:space:]#]/p' "${cfg}")"
  [[ -n "${block}" ]] \
    || die "${cfg}: instance_db_config block not found; cannot point it at the external database"

  if ! grep -qE '^[[:space:]]*driver:' <<<"${block}"; then
    sed -i '/^instance_db_config:/a\  driver: "mysql"' "${cfg}"
  fi

  if [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
    driver="postgres"
    log "patching ${cfg} for external PostgreSQL: ${CUBE_EXTERNAL_POSTGRES_HOST}:${CUBE_EXTERNAL_POSTGRES_PORT:-5432}/${CUBE_EXTERNAL_POSTGRES_DB:-cube_mvp}"
    patch_cubemaster_instance_db_config "${cfg}" "${driver}" \
      "${CUBE_EXTERNAL_POSTGRES_HOST}:${CUBE_EXTERNAL_POSTGRES_PORT:-5432}" \
      "${CUBE_EXTERNAL_POSTGRES_USER:-cube}" \
      "${CUBE_EXTERNAL_POSTGRES_PASSWORD:-}" \
      "${CUBE_EXTERNAL_POSTGRES_DB:-cube_mvp}"
  else
    driver="mysql"
    log "patching ${cfg} for external MySQL: ${CUBE_EXTERNAL_MYSQL_HOST}:${CUBE_EXTERNAL_MYSQL_PORT:-3306}/${CUBE_EXTERNAL_MYSQL_DB:-cube_mvp}"
    patch_cubemaster_instance_db_config "${cfg}" "${driver}" \
      "${CUBE_EXTERNAL_MYSQL_HOST}:${CUBE_EXTERNAL_MYSQL_PORT:-3306}" \
      "${CUBE_EXTERNAL_MYSQL_USER:-cube}" \
      "${CUBE_EXTERNAL_MYSQL_PASSWORD:-}" \
      "${CUBE_EXTERNAL_MYSQL_DB:-cube_mvp}"
  fi

  block="$(sed -n '/^instance_db_config:/,/^[^[:space:]#]/p' "${cfg}")"
  grep -qE "^[[:space:]]*driver: \"${driver}\"" <<<"${block}" \
    || die "${cfg}: instance_db_config.driver is not ${driver} after patching"
}

# one_click_skip_local_mysql is true when an external DB endpoint is configured.
# Key off host presence (not bare CUBE_DATABASE_DRIVER): driver=postgres with an
# empty host must not skip bundled MySQL if this env is later reused on control.
one_click_skip_local_mysql() {
  [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" || -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]
}

# validate_one_click_database_config mirrors Helm database.driver / postgres.*:
# mysql keeps bundled or CUBE_EXTERNAL_MYSQL_*; postgres is external-only and
# requires CUBE_EXTERNAL_POSTGRES_HOST. Engines do not share host/credential keys.
validate_one_click_database_config() {
  local driver="${CUBE_DATABASE_DRIVER:-mysql}"
  case "${driver}" in
    mysql|postgres) ;;
    *)
      die "CUBE_DATABASE_DRIVER must be mysql or postgres (got '${driver}')"
      ;;
  esac
  CUBE_DATABASE_DRIVER="${driver}"

  if [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" && -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
    die "CUBE_EXTERNAL_MYSQL_HOST and CUBE_EXTERNAL_POSTGRES_HOST are mutually exclusive; set CUBE_DATABASE_DRIVER to select one engine"
  fi

  if [[ "${driver}" == "postgres" ]]; then
    if [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" ]]; then
      die "CUBE_DATABASE_DRIVER=postgres cannot be combined with CUBE_EXTERNAL_MYSQL_HOST"
    fi
    if [[ -z "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
      die "CUBE_DATABASE_DRIVER=postgres requires CUBE_EXTERNAL_POSTGRES_HOST (one-click never ships a local PostgreSQL)"
    fi
  else
    if [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
      die "CUBE_EXTERNAL_POSTGRES_HOST requires CUBE_DATABASE_DRIVER=postgres"
    fi
  fi
}

# persist_one_click_database_runtime_env writes CUBE_DATABASE_DRIVER, the active
# engine's CUBE_EXTERNAL_* markers, and DATABASE_URL for CubeAPI/CubeOps.
# Opposite-engine keys are scrubbed so a driver switch cannot keep the previous
# endpoint alive via ":-" fallbacks.
persist_one_click_database_runtime_env() {
  local env_file="$1"
  local driver="${CUBE_DATABASE_DRIVER:-mysql}"
  local database_url_user database_url_pass database_url_host database_url_port database_url_db
  [[ -n "${env_file}" ]] || die "persist_one_click_database_runtime_env: env file path required"

  # driver=postgres with no host is not a usable external endpoint (compute
  # mirror). Persist bundled MySQL markers so reuse on control cannot skip
  # local MySQL or fail validate on a bare driver=postgres.
  if [[ "${driver}" == "postgres" && -z "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
    driver="mysql"
    CUBE_DATABASE_DRIVER="mysql"
  fi

  upsert_env_kv "${env_file}" "CUBE_DATABASE_DRIVER" "${driver}"

  if [[ "${driver}" == "postgres" ]]; then
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_POSTGRES_HOST" "${CUBE_EXTERNAL_POSTGRES_HOST}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_POSTGRES_PORT" "${CUBE_EXTERNAL_POSTGRES_PORT:-5432}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_POSTGRES_USER" "${CUBE_EXTERNAL_POSTGRES_USER:-cube}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_POSTGRES_PASSWORD" "${CUBE_EXTERNAL_POSTGRES_PASSWORD:-}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_POSTGRES_DB" "${CUBE_EXTERNAL_POSTGRES_DB:-cube_mvp}"
    database_url_user="$(urlencode "${CUBE_EXTERNAL_POSTGRES_USER:-cube}")"
    database_url_pass="$(urlencode "${CUBE_EXTERNAL_POSTGRES_PASSWORD:-}")"
    database_url_host="$(urlencode "${CUBE_EXTERNAL_POSTGRES_HOST}")"
    database_url_port="$(urlencode "${CUBE_EXTERNAL_POSTGRES_PORT:-5432}")"
    database_url_db="$(urlencode "${CUBE_EXTERNAL_POSTGRES_DB:-cube_mvp}")"
    # Scheme matches Helm cube.databaseURL (postgresql://...).
    upsert_env_kv "${env_file}" "DATABASE_URL" \
      "postgresql://${database_url_user}:${database_url_pass}@${database_url_host}:${database_url_port}/${database_url_db}"
    _remove_env_keys "${env_file}" \
      CUBE_EXTERNAL_MYSQL_HOST \
      CUBE_EXTERNAL_MYSQL_PORT \
      CUBE_EXTERNAL_MYSQL_USER \
      CUBE_EXTERNAL_MYSQL_PASSWORD \
      CUBE_EXTERNAL_MYSQL_DB
  elif [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" ]]; then
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_MYSQL_HOST" "${CUBE_EXTERNAL_MYSQL_HOST}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_MYSQL_PORT" "${CUBE_EXTERNAL_MYSQL_PORT:-3306}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_MYSQL_USER" "${CUBE_EXTERNAL_MYSQL_USER:-cube}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_MYSQL_PASSWORD" "${CUBE_EXTERNAL_MYSQL_PASSWORD:-}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_MYSQL_DB" "${CUBE_EXTERNAL_MYSQL_DB:-cube_mvp}"
    database_url_user="$(urlencode "${CUBE_EXTERNAL_MYSQL_USER:-cube}")"
    database_url_pass="$(urlencode "${CUBE_EXTERNAL_MYSQL_PASSWORD:-}")"
    database_url_host="$(urlencode "${CUBE_EXTERNAL_MYSQL_HOST}")"
    database_url_port="$(urlencode "${CUBE_EXTERNAL_MYSQL_PORT:-3306}")"
    database_url_db="$(urlencode "${CUBE_EXTERNAL_MYSQL_DB:-cube_mvp}")"
    upsert_env_kv "${env_file}" "DATABASE_URL" \
      "mysql://${database_url_user}:${database_url_pass}@${database_url_host}:${database_url_port}/${database_url_db}"
    _remove_env_keys "${env_file}" \
      CUBE_EXTERNAL_POSTGRES_HOST \
      CUBE_EXTERNAL_POSTGRES_PORT \
      CUBE_EXTERNAL_POSTGRES_USER \
      CUBE_EXTERNAL_POSTGRES_PASSWORD \
      CUBE_EXTERNAL_POSTGRES_DB
  else
    local local_mysql_host="127.0.0.1"
    local local_mysql_port="${CUBE_SANDBOX_MYSQL_PORT:-3306}"
    local local_mysql_user="${CUBE_SANDBOX_MYSQL_USER:-cube}"
    local local_mysql_password="${CUBE_SANDBOX_MYSQL_PASSWORD:-cube_pass}"
    local local_mysql_db="${CUBE_SANDBOX_MYSQL_DB:-cube_mvp}"
    upsert_env_kv "${env_file}" "DATABASE_URL" \
      "mysql://$(urlencode "${local_mysql_user}"):$(urlencode "${local_mysql_password}")@$(urlencode "${local_mysql_host}"):$(urlencode "${local_mysql_port}")/$(urlencode "${local_mysql_db}")"
    _remove_env_keys "${env_file}" \
      CUBE_EXTERNAL_MYSQL_HOST \
      CUBE_EXTERNAL_MYSQL_PORT \
      CUBE_EXTERNAL_MYSQL_USER \
      CUBE_EXTERNAL_MYSQL_PASSWORD \
      CUBE_EXTERNAL_MYSQL_DB \
      CUBE_EXTERNAL_POSTGRES_HOST \
      CUBE_EXTERNAL_POSTGRES_PORT \
      CUBE_EXTERNAL_POSTGRES_USER \
      CUBE_EXTERNAL_POSTGRES_PASSWORD \
      CUBE_EXTERNAL_POSTGRES_DB
  fi
}

# one_click_redis_db returns the single operator Redis DB index
# (CUBE_EXTERNAL_REDIS_DB, default 0). Valid range is 0-15.
# normalize_redis_db strips leading zeros without octal/overflow arithmetic.
one_click_redis_db() {
  local db="${CUBE_EXTERNAL_REDIS_DB:-0}"
  normalize_redis_db "${db}" "CUBE_EXTERNAL_REDIS_DB"
}

# Read redis.db_no from a YAML file without matching similarly named keys in
# other blocks. The redis block may itself be indented.
one_click_conf_redis_db() {
  local cfg="$1"
  [[ -f "${cfg}" ]] || return 1
  awk '
    function indentation(line) {
      match(line, /^[[:space:]]*/)
      return RLENGTH
    }
    /^[[:space:]]*redis:[[:space:]]*(#.*)?$/ {
      redis_count++
      in_redis = 1
      redis_indent = indentation($0)
      next
    }
    in_redis {
      if ($0 !~ /^[[:space:]]*(#.*)?$/ && indentation($0) <= redis_indent) {
        in_redis = 0
      } else if ($0 ~ /^[[:space:]]*db_no:[[:space:]]*/) {
        value = $0
        sub(/^[[:space:]]*db_no:[[:space:]]*/, "", value)
        sub(/[[:space:]]*(#.*)?$/, "", value)
        print value
        db_count++
      }
    }
    END {
      if (redis_count != 1 || db_count != 1) {
        exit 1
      }
    }
  ' "${cfg}"
}

# Preserve the logical DB selected by older one-click packages. Before the
# unified knob existed, Master conf.yaml and per-component env keys were the
# only persisted intent. Prefer a non-zero Master value when old keys conflict,
# because Master owns the scheduler reads; otherwise require all non-zero
# legacy values to agree.
derive_one_click_redis_db_from_legacy() {
  local env_file="$1"
  local master_cfg="$2"

  _one_click_db_intent_declared CUBE_EXTERNAL_REDIS_DB && return 0

  local old_unified=""
  if [[ -f "${env_file}" ]] && grep -q '^CUBE_EXTERNAL_REDIS_DB=' "${env_file}"; then
    old_unified="$(read_env_key "${env_file}" CUBE_EXTERNAL_REDIS_DB)"
  fi
  if [[ -n "${old_unified}" ]]; then
    CUBE_EXTERNAL_REDIS_DB="$(normalize_redis_db "${old_unified}" "persisted CUBE_EXTERNAL_REDIS_DB")"
    return 0
  fi

  local master_db="" master_rc=0
  if [[ -f "${master_cfg}" ]]; then
    master_db="$(one_click_conf_redis_db "${master_cfg}")" || master_rc=$?
    if [[ "${master_rc}" -ne 0 ]]; then
      [[ -z "${master_db}" ]] \
        || die "ambiguous redis.db_no in ${master_cfg}: got '${master_db}'"
      log "WARNING: no redis.db_no found in ${master_cfg}; falling back to .one-click.env"
      master_db=""
    else
      master_db="$(normalize_redis_db "${master_db}" "legacy CubeMaster redis.db_no")"
    fi
  fi

  local selected="" key value
  local legacy_keys=(REDIS_DB CUBE_PROXY_REGISTRY_REDIS_DB)
  for key in "${legacy_keys[@]}"; do
    [[ -f "${env_file}" ]] || continue
    grep -q "^${key}=" "${env_file}" || continue
    value="$(read_env_key "${env_file}" "${key}")"
    [[ -n "${value}" ]] || continue
    value="$(normalize_redis_db "${value}" "legacy ${key}")"
    [[ "${value}" != "0" ]] || continue
    if [[ -z "${selected}" ]]; then
      selected="${value}"
    elif [[ "${selected}" != "${value}" ]]; then
      if [[ -n "${master_db}" && "${master_db}" != "0" ]]; then
        log "WARNING: conflicting legacy Redis DB values; using CubeMaster redis.db_no=${master_db}"
        CUBE_EXTERNAL_REDIS_DB="${master_db}"
        return 0
      fi
      die "conflicting legacy Redis DB values in ${env_file}; set CUBE_EXTERNAL_REDIS_DB explicitly"
    fi
  done

  if [[ -n "${master_db}" && "${master_db}" != "0" ]]; then
    if [[ -n "${selected}" && "${selected}" != "${master_db}" ]]; then
      log "WARNING: legacy Redis DB differs from CubeMaster; using CubeMaster redis.db_no=${master_db}"
    fi
    CUBE_EXTERNAL_REDIS_DB="${master_db}"
  elif [[ -n "${selected}" ]]; then
    # Pre-PR Master conf is usually db_no:0. Promoting a stale per-component
    # REDIS_DB (e.g. CubeOps metrics only) would move the whole stack off DB 0
    # and abandon existing Master route keys / node metrics with no operator
    # intent. Keep Master 0 authoritative when the conf is present.
    if [[ "${master_db}" == "0" ]]; then
      log "WARNING: legacy Redis DB ${selected} ignored; CubeMaster redis.db_no=0 keeps the stack on DB 0"
      log "WARNING: set CUBE_EXTERNAL_REDIS_DB explicitly to move off DB 0 (abandons existing route keys/metrics)"
      CUBE_EXTERNAL_REDIS_DB="0"
    else
      CUBE_EXTERNAL_REDIS_DB="${selected}"
    fi
  fi

  if [[ -n "${CUBE_EXTERNAL_REDIS_DB:-}" ]]; then
    log "derived CUBE_EXTERNAL_REDIS_DB=${CUBE_EXTERNAL_REDIS_DB} from the previous installation"
  fi
}

# one_click_patch_conf_redis_db writes db_no under redis: in a CubeMaster /
# CubeTemplateCenter conf.yaml from CUBE_EXTERNAL_REDIS_DB. Uses awk (not
# sed a\ / sed -i -E) so indent and backrefs stay portable on GNU and BSD.
one_click_patch_conf_redis_db() {
  local cfg="$1"
  local redis_db tmp
  [[ -n "${cfg}" && -f "${cfg}" ]] || die "one_click_patch_conf_redis_db: conf path required"
  redis_db="$(one_click_redis_db)"
  # Preserve mode/ownership across the atomic replace (same pattern as
  # one_click_sed_in_place). Plain mktemp would leave conf.yaml as 0600.
  tmp="$(mktemp "${cfg}.XXXXXX")"
  cp -p "${cfg}" "${tmp}"
  if ! awk -v db="${redis_db}" '
    function indentation(line) {
      match(line, /^[[:space:]]*/)
      return RLENGTH
    }
    function finish_redis_block() {
      if (in_redis && db_count == 0) {
        print redis_prefix "  db_no: " db
        db_count = 1
      }
      in_redis = 0
    }
    /^[[:space:]]*redis:[[:space:]]*(#.*)?$/ {
      finish_redis_block()
      redis_count++
      in_redis = 1
      match($0, /^[[:space:]]*/)
      redis_prefix = substr($0, 1, RLENGTH)
      redis_indent = RLENGTH
      print
      next
    }
    {
      if (in_redis && $0 !~ /^[[:space:]]*(#.*)?$/ && indentation($0) <= redis_indent) {
        finish_redis_block()
      }
      if (in_redis && $0 ~ /^[[:space:]]*db_no:[[:space:]]*/) {
        match($0, /^[[:space:]]*/)
        print substr($0, 1, RLENGTH) "db_no: " db
        db_count++
        next
      }
      print
    }
    END {
      finish_redis_block()
      if (redis_count != 1 || db_count != 1) {
        exit 1
      }
    }
  ' "${cfg}" > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to patch redis.db_no in ${cfg}: expected exactly one redis block and db_no"
  fi

  local written_db
  written_db="$(one_click_conf_redis_db "${tmp}" || true)"
  if [[ "${written_db}" != "${redis_db}" ]]; then
    rm -f "${tmp}"
    die "failed to verify redis.db_no=${redis_db} in ${cfg}"
  fi
  mv -f "${tmp}" "${cfg}"
  printf '%s' "${redis_db}"
}

one_click_sed_in_place() {
  local cfg="$1"
  shift
  local tmp
  tmp="$(mktemp "${cfg}.XXXXXX")"
  cp -p "${cfg}" "${tmp}"
  if ! sed "$@" "${cfg}" > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to patch ${cfg}"
  fi
  mv -f "${tmp}" "${cfg}"
}

one_click_patch_conf_redis_endpoint() {
  local cfg="$1"
  local component="$2"
  local restore_bundled="${3:-0}"
  [[ -f "${cfg}" ]] || die "Redis config not found for ${component}: ${cfg}"

  # Remove stale Cluster config before selecting another mode.
  one_click_sed_in_place "${cfg}" -e '/^  cluster_nodes:/d'
  if [[ -n "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" ]]; then
    [[ -z "${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}" && -z "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}" && -z "${CUBE_EXTERNAL_REDIS_HOST:-}" ]] \
      || die "Redis Cluster cannot be combined with a standalone host or Sentinel"
    [[ "$(one_click_redis_db)" == "0" ]] || die "Redis Cluster requires DB 0"
    local nodes_esc pwd_esc
    nodes_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES}")"
    pwd_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_PASSWORD:-}")"
    one_click_sed_in_place "${cfg}" \
      -e '/^  master_name:/d' -e '/^  sentinel_nodes:/d' -e '/^  sentinel_password:/d' \
      -e "/^redis:/,/^[^[:space:]#]/{s|^  nodes:.*|  nodes: \"\"\\
  cluster_nodes: \"${nodes_esc}\"|; s|^  password:.*|  password: \"${pwd_esc}\"|;}"
    return
  fi
  if [[ -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}" ]]; then
    [[ -n "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}" ]] \
      || die "CUBE_EXTERNAL_REDIS_SENTINEL_NODES is required when CUBE_EXTERNAL_REDIS_MASTER_NAME is set"
    log "patching ${component} conf.yaml for external Redis Sentinel: master=${CUBE_EXTERNAL_REDIS_MASTER_NAME} sentinels=${CUBE_EXTERNAL_REDIS_SENTINEL_NODES}"
    local redis_master_esc redis_sentinel_esc redis_pwd_esc redis_sentinel_pwd_esc
    redis_master_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_MASTER_NAME}")"
    redis_sentinel_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES}")"
    redis_pwd_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_PASSWORD:-}")"
    redis_sentinel_pwd_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD:-}")"
    one_click_sed_in_place "${cfg}" \
      -e "s|password: \".*\"|password: \"${redis_pwd_esc}\"|"
    if grep -q 'master_name:' "${cfg}"; then
      one_click_sed_in_place "${cfg}" \
        -e "s|nodes: \".*\"|nodes: \"\"|" \
        -e "s|master_name: \".*\"|master_name: \"${redis_master_esc}\"|" \
        -e "s|sentinel_nodes: \".*\"|sentinel_nodes: \"${redis_sentinel_esc}\"|" \
        -e "s|sentinel_password: \".*\"|sentinel_password: \"${redis_sentinel_pwd_esc}\"|"
    else
      one_click_sed_in_place "${cfg}" \
        -e "s|nodes: \".*\"|nodes: \"\"\\
  master_name: \"${redis_master_esc}\"\\
  sentinel_nodes: \"${redis_sentinel_esc}\"\\
  sentinel_password: \"${redis_sentinel_pwd_esc}\"|"
    fi
  elif [[ -n "${CUBE_EXTERNAL_REDIS_HOST:-}" ]]; then
    log "patching ${component} conf.yaml for external Redis: ${CUBE_EXTERNAL_REDIS_HOST}:${CUBE_EXTERNAL_REDIS_PORT}"
    one_click_sed_in_place "${cfg}" \
      -e '/^  master_name:/d' \
      -e '/^  sentinel_nodes:/d' \
      -e '/^  sentinel_password:/d'
    local redis_nodes_esc redis_pwd_esc
    redis_nodes_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_HOST}:${CUBE_EXTERNAL_REDIS_PORT}")"
    redis_pwd_esc="$(escape_sed "${CUBE_EXTERNAL_REDIS_PASSWORD:-}")"
    one_click_sed_in_place "${cfg}" \
      -e "s|nodes: \".*\"|nodes: \"${redis_nodes_esc}\"|" \
      -e "s|password: \".*\"|password: \"${redis_pwd_esc}\"|"
  elif [[ "${restore_bundled}" == "1" ]]; then
    local redis_port="${CUBE_SANDBOX_REDIS_PORT:-6379}"
    local redis_password="${CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123}"
    local redis_nodes_esc redis_pwd_esc
    redis_nodes_esc="$(escape_sed "127.0.0.1:${redis_port}")"
    redis_pwd_esc="$(escape_sed "${redis_password}")"
    log "restoring bundled Redis nodes/password in ${component} conf.yaml: 127.0.0.1:${redis_port}"
    one_click_sed_in_place "${cfg}" \
      -e "s|nodes: \".*\"|nodes: \"${redis_nodes_esc}\"|" \
      -e "s|password: \".*\"|password: \"${redis_pwd_esc}\"|"
  fi
}

# persist_one_click_redis_runtime_env writes Redis keys for systemd
# EnvironmentFile consumers (cubeops, cubemaster, cube-proxy).
# --mode=install often starts from an empty .one-click.env; without
# CUBE_SANDBOX_REDIS_PASSWORD, local Redis still requirepass-es
# (up-support.sh defaults to ceuhvu123) while cubeops AUTH-skips and
# NOAUTH-fails.
#
# Uses the current shell's CUBE_EXTERNAL_* / CUBE_SANDBOX_REDIS_PASSWORD.
# Sentinel and standalone external branches persist
# CUBE_EXTERNAL_REDIS_PASSWORD; the local branch persists the resolved
# sandbox password.
#
# Logical DB: operators set only CUBE_EXTERNAL_REDIS_DB. Install/start
# scripts derive Master/TC db_no, Ops REDIS_DB and the Proxy registry DB
# from it. Stale per-component DB keys are stripped so old packages
# cannot leave Master/Ops/TC on different databases.
persist_one_click_redis_runtime_env() {
  local env_file="$1"
  [[ -n "${env_file}" ]] || die "persist_one_click_redis_runtime_env: env file path required"

  # Strip retired settings even when the upgrade merger preserved unknown
  # keys; .one-click.env is shared by all services. Keep old backups intact.
  sed -i -E '/^[[:blank:]]*(export[[:blank:]]+)?(CUBE_LCM_[A-Za-z0-9_]+|CUBE_SANDBOX_CUBE_LCM_IMAGE|CUBE_LIFECYCLE_MODE|CUBE_ADMIN_TOKEN|CUBE_PROXY_ADMIN_TOKEN|CUBE_SIDECAR_NGX_ADDR|CUBE_PROXY_RESUME_URL|ONE_CLICK_CONFIRM_LIFECYCLE_DRAINED)=/d' "${env_file}"
  unset "${!CUBE_LCM_@}" CUBE_ADMIN_TOKEN CUBE_PROXY_ADMIN_TOKEN CUBE_SANDBOX_CUBE_LCM_IMAGE CUBE_LIFECYCLE_MODE CUBE_SIDECAR_NGX_ADDR CUBE_PROXY_RESUME_URL ONE_CLICK_CONFIRM_LIFECYCLE_DRAINED
  local redis_db
  redis_db="$(one_click_redis_db)"
  upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_DB" "${redis_db}"
  # CubeOps prefers REDIS_URL over REDIS_DB; stripping without a trail makes
  # "where did my metrics go" hard to debug when the URL pointed elsewhere.
  if [[ -f "${env_file}" ]] && grep -q '^REDIS_URL=..*' "${env_file}"; then
    log "removing legacy REDIS_URL; CubeOps now derives its Redis endpoint from CUBE_EXTERNAL_REDIS_*"
  fi
  _remove_env_keys "${env_file}" \
    REDIS_URL \
    REDIS_DB \
    CUBE_PROXY_REGISTRY_REDIS_DB

  if [[ -n "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" ]]; then
    [[ -z "${CUBE_EXTERNAL_REDIS_HOST:-}" && -z "${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}" && -z "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}" ]] || die "Redis Cluster cannot use a standalone host or Sentinel"
    [[ "${redis_db}" == "0" ]] || die "Redis Cluster requires DB 0"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_CLUSTER_NODES" "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_PASSWORD" "${CUBE_EXTERNAL_REDIS_PASSWORD:-}"
    # Unified Cluster config replaces per-component endpoint overrides from
    # older installs, including exported variables in this install process.
    local stale_key
    for stale_key in \
      CUBE_PROXY_REDIS_IP CUBE_PROXY_REDIS_PORT CUBE_PROXY_REDIS_PASSWORD CUBE_PROXY_REDIS_CLUSTER_NODES \
      CUBE_PROXY_REDIS_MASTER_NAME CUBE_PROXY_REDIS_SENTINEL_NODES CUBE_PROXY_REDIS_SENTINEL_PASSWORD \
      CUBE_PROXY_REGISTRY_REDIS_HOST CUBE_PROXY_REGISTRY_REDIS_PORT CUBE_PROXY_REGISTRY_REDIS_PASSWORD \
      CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES CUBE_PROXY_REGISTRY_REDIS_MASTER_NAME \
      CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES CUBE_PROXY_REGISTRY_REDIS_SENTINEL_PASSWORD; do
      _remove_env_keys "${env_file}" "${stale_key}"
      unset "${stale_key}"
    done
    _remove_env_keys "${env_file}" CUBE_EXTERNAL_REDIS_HOST CUBE_EXTERNAL_REDIS_PORT \
      CUBE_EXTERNAL_REDIS_MASTER_NAME CUBE_EXTERNAL_REDIS_SENTINEL_NODES CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD \
      CUBE_PROXY_REDIS_MASTER_NAME CUBE_PROXY_REDIS_SENTINEL_NODES CUBE_PROXY_REDIS_SENTINEL_PASSWORD
    return
  fi
  _remove_env_keys "${env_file}" CUBE_EXTERNAL_REDIS_CLUSTER_NODES CUBE_PROXY_REDIS_CLUSTER_NODES CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES
  unset CUBE_PROXY_REDIS_CLUSTER_NODES CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES
  if [[ -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}" ]]; then
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_MASTER_NAME" "${CUBE_EXTERNAL_REDIS_MASTER_NAME}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_SENTINEL_NODES" "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_PASSWORD" "${CUBE_EXTERNAL_REDIS_PASSWORD:-}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD" "${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD:-}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_MASTER_NAME" "${CUBE_EXTERNAL_REDIS_MASTER_NAME}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_SENTINEL_NODES" "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_PASSWORD" "${CUBE_EXTERNAL_REDIS_PASSWORD:-}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_SENTINEL_PASSWORD" "${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD:-}"
    _remove_env_keys "${env_file}" \
      CUBE_EXTERNAL_REDIS_HOST \
      CUBE_EXTERNAL_REDIS_PORT \
      CUBE_PROXY_REDIS_IP \
      CUBE_PROXY_REDIS_PORT
  elif [[ -n "${CUBE_EXTERNAL_REDIS_HOST:-}" ]]; then
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_HOST" "${CUBE_EXTERNAL_REDIS_HOST}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_PORT" "${CUBE_EXTERNAL_REDIS_PORT:-6379}"
    upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_PASSWORD" "${CUBE_EXTERNAL_REDIS_PASSWORD:-}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_IP" "${CUBE_EXTERNAL_REDIS_HOST}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_PORT" "${CUBE_EXTERNAL_REDIS_PORT:-6379}"
    upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_PASSWORD" "${CUBE_EXTERNAL_REDIS_PASSWORD:-}"
    _remove_env_keys "${env_file}" \
      CUBE_EXTERNAL_REDIS_MASTER_NAME \
      CUBE_EXTERNAL_REDIS_SENTINEL_NODES \
      CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD \
      CUBE_PROXY_REDIS_MASTER_NAME \
      CUBE_PROXY_REDIS_SENTINEL_NODES \
      CUBE_PROXY_REDIS_SENTINEL_PASSWORD
  else
    # Back to bundled local Redis: drop every external Redis marker so
    # up-support / proxy do not keep skipping the local container or
    # wiring Sentinel from a previous install. Persist the password the
    # local container actually uses (operator override or ceuhvu123).
    # Keep CUBE_EXTERNAL_REDIS_DB — it is the shared logical-DB knob even
    # when using the bundled Redis instance.
    _remove_env_keys "${env_file}" \
      CUBE_EXTERNAL_REDIS_MASTER_NAME \
      CUBE_EXTERNAL_REDIS_SENTINEL_NODES \
      CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD \
      CUBE_EXTERNAL_REDIS_HOST \
      CUBE_EXTERNAL_REDIS_PORT \
      CUBE_EXTERNAL_REDIS_PASSWORD \
      CUBE_PROXY_REDIS_MASTER_NAME \
      CUBE_PROXY_REDIS_SENTINEL_NODES \
      CUBE_PROXY_REDIS_SENTINEL_PASSWORD \
      CUBE_PROXY_REDIS_IP \
      CUBE_PROXY_REDIS_PORT \
      CUBE_PROXY_REDIS_PASSWORD
    upsert_env_kv "${env_file}" "CUBE_SANDBOX_REDIS_PASSWORD" \
      "${CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123}"
  fi
}

redis_cli_help_output() {
  command -v redis-cli >/dev/null 2>&1 || return 1
  redis-cli --help 2>&1 || true
}

redis_cli_help_supports_flag() {
  local help_output="$1"
  local flag="$2"

  printf '%s\n' "${help_output}" | grep -Eq "(^|[[:space:]])${flag}([[:space:]]|$)"
}

run_with_timeout_if_available() {
  local timeout_secs="$1"
  shift

  if command -v timeout >/dev/null 2>&1; then
    if timeout --help 2>&1 | grep -q -- '-k'; then
      timeout -k 1 "${timeout_secs}" "$@"
    else
      timeout "${timeout_secs}" "$@"
    fi
  else
    "$@"
  fi
}

run_redis_preflight_cmd() {
  local use_timeout_wrapper="$1"
  local connect_timeout="$2"
  shift 2

  if [[ "${use_timeout_wrapper}" == "1" ]]; then
    run_with_timeout_if_available "${connect_timeout}" "$@"
  else
    "$@"
  fi
}

validate_interface_name() {
  local value="$1"
  local name="${2:-interface name}"
  [[ -n "${value}" ]] || die "${name} must not be empty"
  # Linux IFNAMSIZ is 16 including NUL, so names are at most 15 bytes. Restrict
  # to characters that are safe in the TOML replacement and shell logs.
  [[ "${value}" =~ ^[A-Za-z0-9_.:-]{1,15}$ ]] \
    || die "invalid ${name}: ${value} (expected 1-15 chars: letters, digits, '_', '.', ':', '-')"
}

validate_bool_01() {
  local value="$1"
  local name="${2:-value}"
  case "${value}" in
    0|1) ;;
    *) die "${name} must be 0 or 1 (got: '${value}')" ;;
  esac
}

# generate_alnum_secret: print a random ${1:-24}-char alphanumeric secret.
# Uses `openssl rand -hex` when available: hex output is shell-safe, and
# truncating in bash (instead of `head -c`) avoids a SIGPIPE under pipefail.
# Falls back to /dev/urandom when openssl is absent.
generate_alnum_secret() {
  local length="${1:-24}"
  local pass=""
  if command -v openssl >/dev/null 2>&1; then
    pass="$(openssl rand -hex "$(( (length + 1) / 2 ))" | tr -d '\n')"
    pass="${pass:0:${length}}"
  elif [[ -r /dev/urandom ]]; then
    pass="$(tr -dc 'A-Za-z0-9' </dev/urandom | dd bs="${length}" count=1 2>/dev/null || true)"
    pass="${pass:0:${length}}"
  fi
  [[ ${#pass} -eq "${length}" ]] || die "failed to generate a ${length}-character secret"
  printf '%s' "${pass}"
}

patch_cubelet_config_template() {
  local cubelet_config="$1"
  local eth_name="${2:-}"
  local network_cidr="${3:-}"
  local cube_router_enable="${4:-}"
  local cube_router_cidr="${5:-}"
  local cube_egress_admin_port="${6:-}"

  ensure_file "${cubelet_config}"
  if [[ -L "${cubelet_config}" ]]; then
    die "refusing to patch a symlink target: ${cubelet_config} -> $(readlink "${cubelet_config}")"
  fi

  if [[ -n "${eth_name}" ]]; then
    validate_interface_name "${eth_name}" "CUBE_SANDBOX_ETH_NAME"
    if grep -Eq '^[[:space:]]*eth_name = "' "${cubelet_config}"; then
      sed -i -E "s|^([[:space:]]*)eth_name = \"[^\"]*\"|\1eth_name = \"${eth_name}\"|" "${cubelet_config}"
      if ! grep -Eq "^[[:space:]]*eth_name = \"${eth_name}\"\$" "${cubelet_config}"; then
        log "WARNING: failed to patch eth_name in Cubelet config (${cubelet_config})"
      fi
    else
      log "WARNING: Cubelet config missing eth_name key; skipped NIC patch (${cubelet_config})"
    fi
  fi

  if [[ -n "${network_cidr}" ]]; then
    if grep -Eq '^[[:space:]]*cidr = "' "${cubelet_config}"; then
      sed -i -E "s|^([[:space:]]*)cidr = \"[^\"]*\"|\1cidr = \"${network_cidr}\"|" "${cubelet_config}"
      if ! grep -Eq "^[[:space:]]*cidr = \"${network_cidr}\"\$" "${cubelet_config}"; then
        log "WARNING: failed to patch cidr in Cubelet config (${cubelet_config})"
      fi
      log "patched cubevs CIDR: ${network_cidr}"
    else
      log "WARNING: Cubelet config missing cidr key; skipped CIDR patch (${cubelet_config})"
    fi
  fi

  if [[ -n "${cube_router_enable}" ]]; then
    validate_bool_01 "${cube_router_enable}" "CUBE_SANDBOX_CUBE_ROUTER_ENABLE"
    local cube_router_enable_toml="false"
    if [[ "${cube_router_enable}" == "1" ]]; then
      cube_router_enable_toml="true"
    fi
    if grep -Eq '^[[:space:]]*cube_router_enable = ' "${cubelet_config}"; then
      sed -i -E "s|^([[:space:]]*)cube_router_enable = .*|\1cube_router_enable = ${cube_router_enable_toml}|" "${cubelet_config}"
      if ! grep -Eq "^[[:space:]]*cube_router_enable = ${cube_router_enable_toml}\$" "${cubelet_config}"; then
        log "WARNING: failed to patch cube_router_enable in Cubelet config (${cubelet_config})"
      fi
      log "patched cube-router enable: ${cube_router_enable_toml}"
    else
      log "WARNING: Cubelet config missing cube_router_enable key; skipped cube-router enable patch (${cubelet_config})"
    fi
  fi

  if [[ -n "${cube_router_cidr}" ]]; then
    if grep -Eq '^[[:space:]]*cube_router_cidr = "' "${cubelet_config}"; then
      sed -i -E "s|^([[:space:]]*)cube_router_cidr = \"[^\"]*\"|\1cube_router_cidr = \"${cube_router_cidr}\"|" "${cubelet_config}"
      if ! grep -Eq "^[[:space:]]*cube_router_cidr = \"${cube_router_cidr}\"\$" "${cubelet_config}"; then
        log "WARNING: failed to patch cube_router_cidr in Cubelet config (${cubelet_config})"
      fi
      log "patched cube-router CIDR: ${cube_router_cidr}"
    else
      log "WARNING: Cubelet config missing cube_router_cidr key; skipped cube-router CIDR patch (${cubelet_config})"
    fi
  fi

  if [[ -n "${cube_egress_admin_port}" ]]; then
    case "${cube_egress_admin_port}" in
      *[!0-9]*|"")
        die "invalid CUBE_EGRESS_ADMIN_PORT: ${cube_egress_admin_port}"
        ;;
    esac
    local cube_egress_admin_url="http://127.0.0.1:${cube_egress_admin_port}"
    if grep -Eq '^[[:space:]]*cube_egress_admin_url = "' "${cubelet_config}"; then
      sed -i -E "s|^([[:space:]]*)cube_egress_admin_url = \"[^\"]*\"|\1cube_egress_admin_url = \"${cube_egress_admin_url}\"|" "${cubelet_config}"
      if ! grep -Eq "^[[:space:]]*cube_egress_admin_url = \"${cube_egress_admin_url}\"\$" "${cubelet_config}"; then
        log "WARNING: failed to patch cube_egress_admin_url in Cubelet config (${cubelet_config})"
      fi
      log "patched cube-egress admin URL: ${cube_egress_admin_url}"
    else
      log "WARNING: Cubelet config missing cube_egress_admin_url key; skipped admin URL patch (${cubelet_config})"
    fi
  fi
}

# ---------------------------------------------------------------------------
# Config-preserving upgrade helpers (M3-1/M3-2/M3-3).
#
# These power install.sh's `--mode upgrade` flow:
#   * detect_existing_install  - is there a prior one-click install?
#   * read_env_key             - read a KEY from an env file without sourcing
#   * read_version_field       - read a field from VERSION.txt
#   * version_lt               - best-effort semver "<" comparison
#   * merge_env_three_way      - merge old runtime env with new env.example
#   * resolve_install_mode     - decide install vs upgrade (with TTY prompt)
#   * preflight_upgrade        - role/downgrade/disk checks before upgrade
#   * backup_before_upgrade    - snapshot config before replacing artifacts
# ---------------------------------------------------------------------------

# assert_safe_install_prefix: refuse to perform a destructive full wipe of an
# obviously unsafe install root. Guards against a bad caller accidentally
# pointing a wipe at "/" or "/usr", or a foreign dir like "/usr/local" /
# "/var/lib", turning the wipe into a system-destroying `rm -rf`. Beyond the root/system/top-level denylist, a
# non-empty existing prefix is only wiped when it is a recognised CubeSandbox
# install (presence of a marker artifact such as .one-click.env / CubeMaster)
# or effectively empty. A lone '.backup' left over from an interrupted upgrade
# is fine only when it is a real directory, not a symlink. Non-existent prefixes
# are allowed (a fresh path the installer is about to create).
assert_safe_install_prefix() {
  local prefix="$1"

  [[ -n "${prefix}" ]] || die "refusing to wipe an empty install root"
  [[ "${prefix}" == /* ]] || die "refusing to wipe a non-absolute install root: ${prefix}"
  [[ ! -L "${prefix}" ]] || die "refusing to wipe a symlink install root: ${prefix}"

  # Normalize: drop a single trailing slash (but keep "/" detectable).
  local norm="${prefix%/}"
  [[ -n "${norm}" ]] || die "refusing to wipe the filesystem root: ${prefix}"
  [[ ! -L "${norm}" ]] || die "refusing to wipe a symlink install root: ${prefix}"

  case "${norm}" in
    /usr|/bin|/sbin|/lib|/lib64|/etc|/var|/boot|/dev|/proc|/sys|/run|/root|/home|/opt)
      die "refusing to wipe a system directory: ${prefix}"
      ;;
  esac

  if [[ -n "${HOME:-}" && "${norm}" == "${HOME%/}" ]]; then
    die "refusing to wipe the home directory: ${prefix}"
  fi

  # Require at least two non-empty path components (e.g. /a/b), so shallow
  # top-level directories cannot be wiped wholesale.
  local trimmed="${norm#/}"
  if [[ "${trimmed}" != */* ]]; then
    die "refusing to wipe a top-level directory: ${prefix} (install root must be at least two levels deep)"
  fi

  # Content sanity check: the custom-prefix wipe deletes every top-level entry
  # except '.backup' and '.config-baseline'. Refuse unless the prefix is a
  # recognised CubeSandbox install (a marker artifact is present) or effectively
  # empty (nothing to destroy; retained dirs alone are accepted only as real
  # directories). This closes the denylist gap -- e.g. /usr/local or /var/lib are
  # deep enough and not blacklisted, but hold foreign content with no CubeSandbox
  # markers.
  if [[ -d "${norm}" ]]; then
    _assert_no_top_level_symlinks "${norm}" "${prefix}"
    _assert_cube_prefix_marker_or_empty "${norm}" "${prefix}"
  fi
}

# A top-level symlink is refused unless it resolves inside the install root
# itself. A link that leaves the root means this is not the tree that was meant
# -- the wipe would delete the link, not what it points at, and the content
# would survive somewhere else. A link that stays inside is a versioned
# component pattern (a bare name pointing at a <name>-<version> directory beside
# it); refusing that would abort the upgrade of a tree this installer built.
_assert_no_top_level_symlinks() {
  local dir="$1"
  local display="$2"
  local root link target
  root="$(readlink -m -- "${display%/}" 2>/dev/null || true)"
  [[ -n "${root}" ]] || root="${display%/}"
  while IFS= read -r link; do
    [[ -n "${link}" ]] || continue
    target="$(readlink -m -- "${link}" 2>/dev/null || true)"
    if [[ -z "${target}" || "${target}" != "${root}/"* ]]; then
      die "refusing to wipe install root ${display}: top-level symlink ${link} resolves outside it (${target:-unresolvable}); move it away and retry"
    fi
  done < <(find "${dir}" -mindepth 1 -maxdepth 1 -type l -print 2>/dev/null)
}

_assert_cube_prefix_marker_or_empty() {
  local dir="$1"
  local display="$2"
  local cube_marker=""
  local m
  for m in .one-click.env CubeMaster CubeAPI Cubelet; do
    if [[ -e "${dir}/${m}" ]]; then
      cube_marker=1
      break
    fi
  done
  if [[ -z "${cube_marker}" ]]; then
    local stray
    stray="$(find "${dir}" -mindepth 1 -maxdepth 1 ! -name '.backup' ! -name '.config-baseline' -print -quit 2>/dev/null || true)"
    if [[ -n "${stray}" ]]; then
      die "refusing to wipe install root ${display}: directory is not empty and contains no CubeSandbox installation markers (.one-click.env / CubeMaster / CubeAPI / Cubelet). Remove the foreign content first."
    fi
  fi
}

wipe_custom_install_prefix_contents() {
  local prefix="$1"
  local norm before after

  assert_safe_install_prefix "${prefix}"
  norm="${prefix%/}"

  if [[ ! -d "${norm}" ]]; then
    mkdir -p "${norm}"
    return 0
  fi

  before="$(stat -c '%d:%i' -- "${norm}")" \
    || die "failed to stat install root before wipe: ${prefix}"

  (
    cd -- "${norm}" || die "failed to enter install root: ${prefix}"
    after="$(stat -c '%d:%i' -- .)" \
      || die "failed to stat install root after cd: ${prefix}"
    [[ "${before}" == "${after}" ]] \
      || die "install root changed while preparing to wipe: ${prefix}"

    # Re-run the marker/empty check against the pinned cwd. This closes the
    # gap between path validation and destructive deletion.
    _assert_no_top_level_symlinks "." "${prefix}"
    _assert_cube_prefix_marker_or_empty "." "${prefix}"
    find . -mindepth 1 -maxdepth 1 ! -name '.backup' ! -name '.config-baseline' -exec rm -rf -- {} +
  )
}

# detect_existing_install: an install is "present" when its runtime env file
# exists under the given prefix.
detect_existing_install() {
  local install_prefix="$1"
  [[ -f "${install_prefix}/.one-click.env" ]]
}

# read_env_key: extract the raw value of an active KEY=VALUE line from a file
# WITHOUT sourcing it (avoids executing arbitrary shell during preflight).
read_env_key() {
  local file="$1"
  local key="$2"
  # Validate the key is a plain env identifier before interpolating it into the
  # sed address; this prevents sed pattern/command injection if a future caller
  # passes user-controlled data.
  [[ "${key}" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || die "invalid env key name: ${key}"
  [[ -f "${file}" ]] || return 0
  sed -n "/^${key}=/{s/^${key}=//;p;q;}" "${file}" 2>/dev/null || true
}

# read_version_field: read `field=value` from a VERSION.txt-style file.
read_version_field() {
  local file="$1"
  local field="$2"
  # Validate the field name before interpolating it into the sed address.
  [[ "${field}" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || die "invalid version field name: ${field}"
  [[ -f "${file}" ]] || return 0
  sed -n "/^${field}=/{s/^${field}=//;p;q;}" "${file}" 2>/dev/null || true
}

# merge_env_three_way: produce a merged runtime env that preserves the user's
# existing values while adopting new keys/defaults from the new env.example.
#
#   merge_env_three_way NEW_EXAMPLE OLD_RUNTIME OLD_BASELINE NEW_DOTENV OUT DIFF
#
# OLD_BASELINE / NEW_DOTENV may be empty strings (absent). The merge is purely
# line-based: every value is preserved with its original right-hand side, so
# shell-sensitive payloads (${VAR} expansions, URLs with ://@, quotes) survive
# untouched. The new env.example provides the structural template (comments,
# ordering, new keys); old-only keys are appended verbatim and never dropped.
merge_env_three_way() {
  local new_example="$1"
  local old_runtime="$2"
  local old_baseline="$3"
  local new_dotenv="$4"
  local out_file="$5"
  local diff_file="$6"

  require_cmd python3
  ensure_file "${new_example}"
  ensure_file "${old_runtime}"

  python3 - "${new_example}" "${old_runtime}" "${old_baseline}" "${new_dotenv}" "${out_file}" "${diff_file}" <<'PY'
import re
import sys

new_example, old_runtime, old_baseline, new_dotenv, out_file, diff_file = sys.argv[1:7]

KV_RE = re.compile(r'^([A-Za-z_][A-Za-z0-9_]*)=(.*)$')


def fail(message):
    sys.stderr.write("[one-click] ERROR: %s\n" % message)
    sys.exit(1)


def read_lines(path, required=True):
    try:
        with open(path, "r", encoding="utf-8") as fh:
            return fh.read().splitlines()
    except FileNotFoundError:
        if required:
            fail("env merge input not found: %s" % path)
        return []
    except UnicodeDecodeError:
        fail("env merge input is not valid UTF-8: %s" % path)


def parse(path):
    """Ordered dict key -> raw value for active KEY=VALUE lines (last wins).

    KEY must start at column 0 (KV_RE is anchored); indented `KEY=value` lines
    are treated as structural text and preserved verbatim. The one-click env
    files never indent keys, so this is safe.
    """
    kv = {}
    if not path:
        return kv
    for line in read_lines(path, required=False):
        stripped = line.lstrip()
        if not stripped or stripped.startswith("#"):
            continue
        m = KV_RE.match(line)
        if m:
            kv[m.group(1)] = m.group(2)
    return kv


# Obsolete keys: removed from env.example and no longer read by any component.
# They are actively dropped on upgrade (rather than kept verbatim) so that stale
# plaintext secrets do not linger in the runtime env file. The AgentHub LLM
# config (key/provider/base_url/model/credential_mode) now lives encrypted in the
# database (configured via the WebUI), and the DB master key is auto-bootstrapped
# by CubeAPI, so AGENTHUB_SECRET_KEY is obsolete too.
DEPRECATED_KEYS = {
    "CUBE_CUBESTOR_SHARED_FALLBACK_LOW", "CUBE_CUBESTOR_SHARED_FALLBACK_HIGH",
    "ONE_CLICK_INSTALL_PREFIX",
    "ONE_CLICK_TOOLBOX_ROOT",
    "AGENTHUB_DEEPSEEK_API_KEY",
    "OPENCLAW_DEEPSEEK_API_KEY",
    "AGENTHUB_LLM_API_KEY",
    "OPENCLAW_LLM_API_KEY",
    "AGENTHUB_LLM_PROVIDER",
    "OPENCLAW_LLM_PROVIDER",
    "AGENTHUB_LLM_BASE_URL",
    "OPENCLAW_LLM_BASE_URL",
    "AGENTHUB_LLM_MODEL",
    "OPENCLAW_DEFAULT_MODEL",
    "AGENTHUB_LLM_CREDENTIAL_MODE",
    "AGENTHUB_SECRET_KEY",
    "CUBE_API_DATABASE_URL",
    # cube-proxy now pulls a pre-published image (MIRROR / CUBE_SANDBOX_CUBE_PROXY_IMAGE);
    # the old local-build knobs must not linger as kept-extra after upgrade.
    "CUBE_PROXY_IMAGE_TAG",
    "CUBE_PROXY_BASE_IMAGE",
    # cubestord now runs as a Docker container image (CUBE_CUBESTOR_CUBESTORD_IMAGE);
    # the old host binary path knob is obsolete.
    "CUBE_CUBESTOR_CUBESTORD_PATH",
    # Renamed to frontend-agnostic CUBE_CUBESTOR_IO_QUEUES (migrated below).
    "CUBE_CUBESTOR_NVME_IO_QUEUES",
    # Build-machine knobs used to live in env.example and could leak into
    # .one-click.env. They now live in build.env.example and are unused at
    # install/runtime, so drop them on upgrade instead of keeping them extra.
    "BUILDER_IMAGE",
    "ONE_CLICK_CUBEMASTER_BUILD_MODE",
    "ONE_CLICK_CUBELET_BUILD_MODE",
    "ONE_CLICK_CUBE_API_BUILD_MODE",
    "ONE_CLICK_CUBE_OPS_BUILD_MODE",
    "ONE_CLICK_CUBE_AGENT_BUILD_MODE",
    "ONE_CLICK_CUBE_SHIM_BUILD_MODE",
    "ONE_CLICK_CUBE_INIT_BUILD_MODE",
    "ONE_CLICK_BUILD_JOBS",
    "ONE_CLICK_DISABLE_PIGZ",
    "ONE_CLICK_SEQUENTIAL_WEB_BUILD",
    "CUBE_BUILD_TIME",
    "ONE_CLICK_CUBEMASTER_BIN",
    "ONE_CLICK_CUBEMASTERCLI_BIN",
    "ONE_CLICK_TEMPLATECENTER_BIN",
    "ENVD_LOCAL_PATH",
    "ONE_CLICK_CUBELET_BIN",
    "ONE_CLICK_CUBECLI_BIN",
    "ONE_CLICK_CUBE_API_BIN",
    "ONE_CLICK_CUBE_OPS_BIN",
    "ONE_CLICK_CUBE_AGENT_BIN",
    "ONE_CLICK_CUBE_INIT_BIN",
    "ONE_CLICK_CUBESHIM_BIN",
    "ONE_CLICK_CUBE_RUNTIME_BIN",
    "ONE_CLICK_GUEST_IMAGE_DOCKERFILE",
    "ONE_CLICK_GUEST_IMAGE_CONTEXT_DIR",
    "ONE_CLICK_GUEST_IMAGE_REF",
    "ONE_CLICK_GUEST_IMAGE_VERSION",
    "ONE_CLICK_GUEST_IMAGE_TAR",
    "ONE_CLICK_AGENT_EXT4_OUTPUT_DIR",
    "ONE_CLICK_CUBE_KERNEL_VMLINUX",
    "ONE_CLICK_CUBE_KERNEL_PVM_VMLINUX",
    "ONE_CLICK_RUNTIME_CFG_SRC",
    "ONE_CLICK_GUEST_IMAGE_RESERVED_BYTES",
    "ONE_CLICK_MKCERT_BIN",
    "ONE_CLICK_WEB_DIST_DIR",
}

LEGACY_CUBE_PROXY_CERT_DIR_DEFAULTS = {
    '"${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs"',
    "'${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs'",
    "${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs",
}

# Old one-click default for the locally-built cube-proxy image. Upgrades that
# still carry this exact value drop it (via DEPRECATED_KEYS) and adopt the
# pre-published TCR image selected by MIRROR; only non-default custom tags are
# migrated to CUBE_SANDBOX_CUBE_PROXY_IMAGE.
LEGACY_CUBE_PROXY_IMAGE_TAG_DEFAULT = "cube-proxy:one-click"


LEGACY_CUBESTORD_TCR_IMAGE_RE = re.compile(
    r"^cube-sandbox-(?:int|cn)\.tencentcloudcr\.com/cube-sandbox/cubestord:v[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9A-Za-z.]+)?$"
)
# Matches unpinned official TCR cube-proxy version tags (not @sha256 digests or
# custom registries) so upgrades release stale pins persisted by earlier versions.
LEGACY_CUBE_PROXY_TCR_IMAGE_RE = re.compile(
    r"^cube-sandbox-(?:int|cn)\.tencentcloudcr\.com/cube-sandbox/cube-proxy:v[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9A-Za-z.]+)?$"
)

# Missing or stored-off values stay off across upgrade.
UPGRADE_KEEP_OFF_UNLESS_SET = {
    "ONE_CLICK_ENABLE_CUBESTOR": "0",
    "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO": "0",
}


def normalize_legacy_value(key, val, tmpl_val):
    if key == "CUBE_PROXY_CERT_DIR" and val in LEGACY_CUBE_PROXY_CERT_DIR_DEFAULTS:
        return tmpl_val, True
    if key == "CUBE_CUBESTOR_CONTROL_SOCKET" and val == "/run/cubestord.ctl":
        return tmpl_val, True
    if key == "CUBE_CUBESTOR_CUBESTORD_IMAGE":
        stripped = val.strip().strip('"').strip("'")
        if not stripped or (
            LEGACY_CUBESTORD_TCR_IMAGE_RE.match(stripped) and stripped != tmpl_val
        ):
            return tmpl_val, True
    return val, False


new_defaults = parse(new_example)
old_values = parse(old_runtime)
old_baseline_vals = parse(old_baseline) if old_baseline else {}
new_overrides = parse(new_dotenv) if new_dotenv else {}
has_baseline = bool(old_baseline_vals)

added = []
updated_default = []
preserved = []
explicit = []
migrated_legacy = []
dropped = []

# Migrate legacy CUBE_CUBESTOR_NVME_IO_QUEUES into the unified
# CUBE_CUBESTOR_IO_QUEUES before iterating the new template so operator-tuned
# values are preserved while the deprecated NVMe-specific key is dropped.
legacy_nvme_io_queues = old_values.get("CUBE_CUBESTOR_NVME_IO_QUEUES", "").strip()
if legacy_nvme_io_queues and "CUBE_CUBESTOR_IO_QUEUES" not in old_values:
    old_values["CUBE_CUBESTOR_IO_QUEUES"] = legacy_nvme_io_queues
    if (has_baseline and "CUBE_CUBESTOR_NVME_IO_QUEUES" in old_baseline_vals
            and "CUBE_CUBESTOR_IO_QUEUES" not in old_baseline_vals):
        old_baseline_vals["CUBE_CUBESTOR_IO_QUEUES"] = old_baseline_vals[
            "CUBE_CUBESTOR_NVME_IO_QUEUES"
        ]
    migrated_legacy.append((
        "CUBE_CUBESTOR_NVME_IO_QUEUES",
        legacy_nvme_io_queues,
        "CUBE_CUBESTOR_IO_QUEUES=%s" % legacy_nvme_io_queues,
    ))

out_lines = []
template = read_lines(new_example)

for line in template:
    stripped = line.lstrip()
    if not stripped or stripped.startswith("#"):
        out_lines.append(line)
        continue
    m = KV_RE.match(line)
    if not m:
        out_lines.append(line)
        continue
    key = m.group(1)
    tmpl_val = m.group(2)
    chosen = tmpl_val
    # Treat a new-bundle .env value as an explicit operator override ONLY when it
    # differs from the new env.example default. This is intentional: the common
    # way to create a .env is `cp env.example .env`, which would otherwise make
    # every key an "override" and clobber the user's existing customizations.
    # (Installer toggle keys are NOT special-cased here: their this-run intent
    # is captured and re-applied around this merge by snapshot_one_click_toggles /
    # apply_one_click_toggles in install.sh, and persisted via upsert_env_kv
    # afterwards.)
    keep_off = UPGRADE_KEEP_OFF_UNLESS_SET.get(key)
    explicit_override = key in new_overrides and new_overrides[key] != new_defaults.get(key)
    if explicit_override:
        chosen = new_overrides[key]
        explicit.append(key)
    elif key in old_values:
        ov, migrated = normalize_legacy_value(key, old_values[key], tmpl_val)
        if migrated:
            migrated_legacy.append((key, old_values[key], ov))
        bare = ov.strip().strip('"').strip("'")
        # A stored off value stays off.
        if keep_off is not None and bare == keep_off:
            chosen = keep_off
            if keep_off != tmpl_val:
                preserved.append((key, keep_off))
        elif (has_baseline and key in old_baseline_vals
                and ov == old_baseline_vals[key] and ov != tmpl_val):
            chosen = tmpl_val
            updated_default.append((key, ov, tmpl_val))
        else:
            chosen = ov
            if ov != tmpl_val:
                preserved.append((key, ov))
    elif keep_off is not None:
        # A key the old runtime never had stays off.
        chosen = keep_off
        added.append((key, keep_off))
    else:
        added.append((key, tmpl_val))
    out_lines.append("%s=%s" % (key, chosen))

# Migrate a customized CUBE_PROXY_IMAGE_TAG into CUBE_SANDBOX_CUBE_PROXY_IMAGE
# before the obsolete key is dropped. The old default cube-proxy:one-click is
# NOT migrated: upgrades adopt the pre-published TCR image selected by MIRROR.
legacy_proxy_image_tag = old_values.get("CUBE_PROXY_IMAGE_TAG", "").strip()
if (legacy_proxy_image_tag
        and legacy_proxy_image_tag != LEGACY_CUBE_PROXY_IMAGE_TAG_DEFAULT
        and "CUBE_SANDBOX_CUBE_PROXY_IMAGE" not in old_values):
    old_values["CUBE_SANDBOX_CUBE_PROXY_IMAGE"] = legacy_proxy_image_tag
    migrated_legacy.append((
        "CUBE_PROXY_IMAGE_TAG",
        legacy_proxy_image_tag,
        "CUBE_SANDBOX_CUBE_PROXY_IMAGE=%s" % legacy_proxy_image_tag,
    ))

# Release official unpinned TCR cube-proxy version tags persisted in older
# .one-click.env files so upgrades adopt the new release's default image via
# MIRROR. Custom registries and @sha256 digest pins are preserved verbatim.
old_proxy_image = old_values.get("CUBE_SANDBOX_CUBE_PROXY_IMAGE", "").strip().strip('"').strip("'")
explicit_proxy_override = new_overrides.get("CUBE_SANDBOX_CUBE_PROXY_IMAGE", "").strip().strip('"').strip("'")
if (
    old_proxy_image
    and not explicit_proxy_override
    and LEGACY_CUBE_PROXY_TCR_IMAGE_RE.match(old_proxy_image)
):
    old_values.pop("CUBE_SANDBOX_CUBE_PROXY_IMAGE", None)
    migrated_legacy.append((
        "CUBE_SANDBOX_CUBE_PROXY_IMAGE",
        old_proxy_image,
        "auto (release default via MIRROR)",
    ))

# Comment out untouched legacy CUBE_CUBESTOR_THREADS=16 on upgrade so cubestord
# auto-derives worker threads; preserve explicit overrides and post-migration values.
_new_t = new_overrides.get("CUBE_CUBESTOR_THREADS", "").strip().strip("\"'")
_old_t = old_values.get("CUBE_CUBESTOR_THREADS", "").strip().strip("\"'")
_base_t = old_baseline_vals.get("CUBE_CUBESTOR_THREADS", "").strip().strip("\"'")
if _new_t:
    old_values["CUBE_CUBESTOR_THREADS"] = new_overrides["CUBE_CUBESTOR_THREADS"]
    explicit.append("CUBE_CUBESTOR_THREADS")
elif "CUBE_CUBESTOR_THREADS" in old_values and (
    not _old_t or (_old_t == "16" and (not has_baseline or _base_t == "16"))
):
    old_values.pop("CUBE_CUBESTOR_THREADS")
    if _old_t:
        migrated_legacy.append(("CUBE_CUBESTOR_THREADS", _old_t, "auto"))

# Migrate untouched legacy CUBE_CUBESTOR_RECLAIM_LOW=10G / HIGH=100G pair on
# upgrade so cubestord derives watermarks from local filesystem capacity.
# v0.9.0/v0.9.1 shipped them uncommented; rc1 commented them out while keeping
# existing runtime values, so migrate the exact pair regardless of baseline,
# then apply any explicit per-key overrides from the new .env.
def _norm_reclaim_legacy(raw):
    text = raw.strip()
    if text and text[0] in ("'", '"') and text[-1:] == text[0]:
        text = text[1:-1]
    else:
        text = re.sub(r"\s+#.*$", "", text)
    return text.strip().upper()

_old_rl = _norm_reclaim_legacy(old_values.get("CUBE_CUBESTOR_RECLAIM_LOW", ""))
_old_rh = _norm_reclaim_legacy(old_values.get("CUBE_CUBESTOR_RECLAIM_HIGH", ""))
if _old_rl == "10G" and _old_rh == "100G":
    for _rk, _rv in (("CUBE_CUBESTOR_RECLAIM_LOW", "10G"), ("CUBE_CUBESTOR_RECLAIM_HIGH", "100G")):
        if _rk not in new_overrides:
            old_values.pop(_rk, None)
            migrated_legacy.append((_rk, _rv, "auto"))
for _rk in ("CUBE_CUBESTOR_RECLAIM_LOW", "CUBE_CUBESTOR_RECLAIM_HIGH"):
    if _rk in new_overrides:
        _rv = new_overrides[_rk].strip().strip("\"'")
        if _rv:
            old_values[_rk] = new_overrides[_rk]
            explicit.append(_rk)
        elif _rk in old_values:
            old_values.pop(_rk)
            explicit.append(_rk)

# Old-only keys (present in old runtime, absent from the new template) are
# host/user specific (NODE_IP, ROLE, control-plane addr, custom vars). Never
# drop them: append verbatim so the running system keeps working.
dropped = [k for k in old_values if k in DEPRECATED_KEYS]
if any(k.startswith("CUBE_CUBESTOR_SHARED_FALLBACK_") for k in dropped):
    sys.stderr.write("[one-click] NOTE: removed obsolete CUBE_CUBESTOR_SHARED_FALLBACK_LOW/HIGH from the runtime environment.\n")
extra = [(k, v) for k, v in old_values.items()
         if k not in new_defaults and k not in DEPRECATED_KEYS]
if extra:
    out_lines.append("")
    out_lines.append("# --- preserved custom settings (not in env.example) ---")
    for k, v in extra:
        out_lines.append("%s=%s" % (k, v))

with open(out_file, "w", encoding="utf-8") as fh:
    fh.write("\n".join(out_lines) + "\n")

# Redact secret-bearing values in the human-readable diff report. The report
# is persisted to the (on-disk) upgrade backup directory, so it must not leak
# passwords/tokens/connection strings in plaintext. The merged output file
# (out_file) intentionally keeps the real values -- it IS the runtime env.
SECRET_RE = re.compile(
    r'(PASSWORD|PASSWD|SECRET|TOKEN|CREDENTIAL|PRIVATE_KEY|DATABASE_URL|API_KEY|ACCESS_KEY|CLIENT_SECRET|AUTH_TOKEN)',
    re.I)


def redact(key, val):
    return "***REDACTED***" if SECRET_RE.search(key) else val


report = []
report.append("env merge report (mode=%s)" % ("three-way" if has_baseline else "two-way-fallback"))
report.append("")
report.append("[added] new keys filled with new defaults: %d" % len(added))
for k, v in added:
    report.append("  + %s=%s" % (k, redact(k, v)))
report.append("[default-updated] untouched keys adopting new default: %d" % len(updated_default))
for k, ov, nv in updated_default:
    report.append("  ~ %s: %s -> %s" % (k, redact(k, ov), redact(k, nv)))
report.append("[preserved] kept your customized values: %d" % len(preserved))
for k, v in preserved:
    report.append("  = %s=%s" % (k, redact(k, v)))
report.append("[migrated-legacy] legacy defaults rewritten to new fixed defaults: %d" % len(migrated_legacy))
for k, ov, nv in migrated_legacy:
    report.append("  ^ %s: %s -> %s" % (k, redact(k, ov), redact(k, nv)))
report.append("[explicit] taken from new .env overrides: %d" % len(explicit))
for k in explicit:
    report.append("  ! %s" % k)
report.append("[kept-extra] old-only keys not in new env.example (kept): %d" % len(extra))
for k, v in extra:
    report.append("  > %s=%s" % (k, redact(k, v)))
report.append("[dropped] obsolete keys removed on upgrade: %d" % len(dropped))
for k in dropped:
    report.append("  - %s" % k)

with open(diff_file, "w", encoding="utf-8") as fh:
    fh.write("\n".join(report) + "\n")

sys.stderr.write(
    "[one-click] env merge: +%d new, ~%d default-updated, =%d preserved, ^%d migrated-legacy, >%d kept-extra, -%d dropped%s\n" % (
        len(added), len(updated_default), len(preserved), len(migrated_legacy), len(extra), len(dropped),
        "" if has_baseline else " (two-way fallback: no baseline)"))
PY
}

# resolve_install_mode: decide between "install" (full reinstall) and
# "upgrade" (config preserving). Prints the resolved mode to stdout; all
# human-facing output goes to stderr so it can be captured via $(...).
#
#   resolve_install_mode REQUESTED_MODE INSTALL_PREFIX ASSUME_YES
#
# REQUESTED_MODE is one of "", install, upgrade, auto. When empty and an
# existing install is detected, defaults to upgrade: prompts on a TTY
# (default: Y) and proceeds with upgrade when non-interactive. Use
# --mode=install to wipe and reinstall.
resolve_install_mode() {
  local requested="$1"
  local install_prefix="$2"
  local assume_yes="$3"

  local existing="no"
  detect_existing_install "${install_prefix}" && existing="yes"

  case "${requested}" in
    install)
      printf 'install\n'
      return 0
      ;;
    upgrade)
      if [[ "${existing}" != "yes" ]]; then
        die "no existing installation found under ${install_prefix} (missing .one-click.env); cannot upgrade. Run without --mode=upgrade for a fresh install."
      fi
      printf 'upgrade\n'
      return 0
      ;;
    auto)
      if [[ "${existing}" == "yes" ]]; then
        printf 'upgrade\n'
      else
        printf 'install\n'
      fi
      return 0
      ;;
  esac

  # Unset mode: fresh install if nothing is present; otherwise preserve config.
  if [[ "${existing}" != "yes" ]]; then
    printf 'install\n'
    return 0
  fi

  if [[ "${assume_yes}" == "1" ]]; then
    log "existing installation detected; --yes given, running config-preserving upgrade."
    printf 'upgrade\n'
    return 0
  fi

  if [[ -t 0 ]]; then
    printf '%s' "[one-click] Existing installation detected under ${install_prefix}.
[one-click] Run a config-preserving UPGRADE (keep your .one-click.env)? [Y/n]: " >&2
    local reply=""
    read -r reply || reply=""
    case "${reply}" in
      [Nn]|[Nn][Oo])
        log "proceeding with full reinstall; existing config WILL be reset."
        printf 'install\n'
        ;;
      *)
        log "proceeding with config-preserving upgrade."
        printf 'upgrade\n'
        ;;
    esac
    return 0
  fi

  log "existing installation detected; running non-interactively without --mode, defaulting to config-preserving upgrade."
  log "to wipe and reinstall, re-run with --mode=install."
  printf 'upgrade\n'
  return 0
}

# preflight_upgrade: fail-fast checks before a config-preserving upgrade.
#
#   preflight_upgrade INSTALL_PREFIX BUNDLE_DIR PACKAGE_TAR NEW_ROLE \
#                     ALLOW_ROLE_CHANGE ALLOW_DOWNGRADE
preflight_upgrade() {
  local install_prefix="$1"
  local bundle_dir="$2"
  local package_tar="$3"
  local new_role="$4"
  local allow_role_change="$5"
  local allow_downgrade="$6"

  if [[ ! -d "${install_prefix}/scripts" ]]; then
    log "WARNING: ${install_prefix}/scripts not found; existing install may be incomplete"
  fi

  local old_role
  old_role="$(read_env_key "${install_prefix}/.one-click.env" ONE_CLICK_DEPLOY_ROLE)"
  old_role="${old_role:-control}"
  if [[ "${old_role}" != "${new_role}" ]]; then
    if [[ "${allow_role_change}" == "1" ]]; then
      log "WARNING: changing node role on upgrade: ${old_role} -> ${new_role} (--allow-role-change)"
    else
      die "refusing to change node role on upgrade: installed=${old_role}, requested=${new_role}. Re-run with the matching role, or pass --allow-role-change to override."
    fi
  fi

  local old_ver new_ver
  old_ver="$(read_version_field "${install_prefix}/VERSION.txt" release_version)"
  new_ver="$(read_version_field "${bundle_dir}/VERSION.txt" release_version)"
  if [[ -n "${old_ver}" && -n "${new_ver}" ]]; then
    log "upgrade version: ${old_ver} -> ${new_ver}"
    if [[ "${old_ver}" == "${new_ver}" ]]; then
      log "note: re-installing the same version (${new_ver})."
    elif version_lt "${new_ver}" "${old_ver}"; then
      if [[ "${allow_downgrade}" == "1" ]]; then
        log "WARNING: downgrade allowed: ${old_ver} -> ${new_ver} (--allow-downgrade)"
      else
        die "refusing to downgrade: installed=${old_ver}, package=${new_ver}. Pass --allow-downgrade to override."
      fi
    fi
  else
    log "version comparison skipped (missing/unparseable VERSION.txt); proceeding."
  fi

  preflight_upgrade_disk_space "${install_prefix}" "${package_tar}"
}

# preflight_upgrade_disk_space: ensure enough free space for extract + copy +
# backup. Best-effort: skips silently when df/stat are unavailable.
preflight_upgrade_disk_space() {
  local install_prefix="$1"
  local package_tar="$2"

  command -v df >/dev/null 2>&1 || { log "df unavailable; skipping disk space preflight"; return 0; }
  command -v stat >/dev/null 2>&1 || { log "stat unavailable; skipping disk space preflight"; return 0; }
  [[ -f "${package_tar}" ]] || return 0

  local pkg_bytes need_kb avail_kb check
  pkg_bytes="$(stat -c %s "${package_tar}" 2>/dev/null || echo 0)"
  # New artifacts + extraction headroom: ~3x the compressed package + 100MB.
  need_kb=$(( (pkg_bytes / 1024) * 3 + 102400 ))

  check="${install_prefix}"
  while [[ ! -e "${check}" ]]; do
    local parent
    parent="$(dirname "${check}")"
    [[ "${parent}" != "${check}" ]] || break
    check="${parent}"
  done

  avail_kb="$(df -Pk "${check}" 2>/dev/null | awk 'NR==2 {print $4}')"
  if [[ -n "${avail_kb}" && "${avail_kb}" =~ ^[0-9]+$ && "${need_kb}" -gt 0 && "${avail_kb}" -lt "${need_kb}" ]]; then
    die "insufficient disk space for upgrade under ${check}: need ~$((need_kb / 1024))MB, available $((avail_kb / 1024))MB"
  fi
  if [[ -n "${avail_kb}" && "${avail_kb}" =~ ^[0-9]+$ ]]; then
    log "disk space preflight OK ($((avail_kb / 1024))MB available, ~$((need_kb / 1024))MB required)"
  fi
}

# Component static config files that each release copies from the package. The
# installer does not merge them on upgrade (only .env, dynamicconf and the
# volume plugin configs are preserved), so record and baseline them.
ONE_CLICK_MANAGED_CONFIG_FILES=(
  "CubeMaster/conf.yaml"
  "CubeTemplateCenter/conf.yaml"
  "Cubelet/config/config.toml"
)

# managed_config_files: print the tracked component config paths (relative to
# the install root). Callers skip paths that are absent on the current role.
managed_config_files() {
  printf '%s\n' "${ONE_CLICK_MANAGED_CONFIG_FILES[@]}"
}

# save_config_baseline: after a successful install/upgrade, snapshot the
# rendered component configs into <prefix>/.config-baseline (root-only). The
# next upgrade compares against this to detect hand edits. The directory lives
# outside every path the installer wipes or replaces.
save_config_baseline() {
  local install_prefix="$1"
  local baseline_dir="${install_prefix}/.config-baseline"
  local staging="${install_prefix}/.config-baseline.new.$$"
  local rel src dst saved=0

  [[ ! -L "${baseline_dir}" ]] \
    || die "refusing to replace symlink config baseline directory: ${baseline_dir}"
  rm -rf "${staging}"
  mkdir -p "${staging}"
  chmod 700 "${staging}"

  while IFS= read -r rel; do
    src="${install_prefix}/${rel}"
    [[ -f "${src}" ]] || continue
    dst="${staging}/${rel}"
    mkdir -p "$(dirname "${dst}")"
    cp -f "${src}" "${dst}"
    saved=1
  done < <(managed_config_files)

  if [[ "${saved}" -eq 0 ]]; then
    rm -rf "${staging}"
    log "no component config files under ${install_prefix}; skipped config baseline"
    return 0
  fi
  find "${staging}" -type d -exec chmod 700 {} +
  find "${staging}" -type f -exec chmod 600 {} +
  rm -rf "${baseline_dir}"
  mv "${staging}" "${baseline_dir}"
  log "saved component config baseline to ${baseline_dir}"
}

# invalidate_config_baseline: drop the previous baseline once an upgrade has
# backed up the old configs and is about to replace files, so a mid-upgrade
# failure cannot leave new configs paired with an old baseline on retry.
invalidate_config_baseline() {
  local install_prefix="$1"
  local baseline_dir="${install_prefix}/.config-baseline"

  [[ ! -L "${baseline_dir}" ]] \
    || die "refusing to remove symlink config baseline directory: ${baseline_dir}"
  if [[ -d "${baseline_dir}" ]]; then
    rm -rf "${baseline_dir}"
  fi
}

# check_config_replacement_gate: before an upgrade touches services or files,
# refuse to silently replace tracked config files whose content differs from the
# saved baseline unless ONE_CLICK_CONFIRM_CONFIG_RESET=1. Without a baseline
# (first upgrade from an older release, or a file missing from the baseline)
# warn and continue; the backup record generated after backup_before_upgrade
# names the files and backup location.
check_config_replacement_gate() {
  local install_prefix="$1"
  local confirm="${ONE_CLICK_CONFIRM_CONFIG_RESET:-0}"
  local baseline_dir="${install_prefix}/.config-baseline"
  local rel cur base
  local -a modified=() missing_baseline=()

  [[ ! -L "${baseline_dir}" ]] \
    || die "refusing to use symlink config baseline directory: ${baseline_dir}"

  while IFS= read -r rel; do
    cur="${install_prefix}/${rel}"
    [[ -f "${cur}" ]] || continue
    base="${baseline_dir}/${rel}"
    if [[ ! -f "${base}" ]]; then
      missing_baseline+=("${rel}")
      continue
    fi
    if ! cmp -s "${base}" "${cur}"; then
      modified+=("${rel}")
    fi
  done < <(managed_config_files)

  if [[ ! -d "${baseline_dir}" ]]; then
    log "WARNING: no component config baseline at ${baseline_dir}; cannot tell whether component config files were customized (first upgrade from an older release?). They are replaced by the package; originals are backed up before replacement."
  else
    for rel in "${missing_baseline[@]}"; do
      log "WARNING: no baseline entry for ${install_prefix}/${rel}; cannot tell whether it was customized (it will be replaced by the package)."
    done
  fi

  if [[ "${#modified[@]}" -eq 0 ]]; then
    return 0
  fi

  if [[ "${confirm}" == "1" ]]; then
    log "WARNING: replacing manually modified component config files (ONE_CLICK_CONFIRM_CONFIG_RESET=1):"
    for rel in "${modified[@]}"; do
      log "  - ${install_prefix}/${rel}"
    done
    return 0
  fi

  log "refusing to upgrade: component config files were modified since the last install:"
  for rel in "${modified[@]}"; do
    log "  - ${install_prefix}/${rel}"
    log "    review: diff -u ${baseline_dir}/${rel} ${install_prefix}/${rel}"
  done
  die "refusing to upgrade: these component config files are replaced (not merged) by the package. Review the diff command(s) above, then set ONE_CLICK_CONFIRM_CONFIG_RESET=1 to continue anyway; originals will be backed up under ${install_prefix}/.backup/upgrade-<timestamp>/ with a diff of your edits."
}

# write_config_replacement_record: write config-replacement.txt and (when a
# baseline exists) config-changes.diff into the upgrade backup dir, and print
# the operator-facing warning naming the replaced files and backup location.
write_config_replacement_record() {
  local install_prefix="$1"
  local backup_dir="$2"
  local baseline_dir="${install_prefix}/.config-baseline"
  local report="${backup_dir}/config-replacement.txt"
  local diff_file="${backup_dir}/config-changes.diff"
  local baseline_present=0 rel cur base backup_file diff_rc
  local modified_count=0 unknown_count=0 unchanged_count=0

  [[ ! -L "${baseline_dir}" ]] \
    || die "refusing to use symlink config baseline directory: ${baseline_dir}"

  ensure_dir "${backup_dir}"
  [[ -d "${baseline_dir}" ]] && baseline_present=1

  (umask 077; : > "${report}")
  chmod 600 "${report}"
  if [[ "${baseline_present}" == "1" ]]; then
    (umask 077; : > "${diff_file}")
    chmod 600 "${diff_file}"
  fi

  {
    printf 'CubeSandbox one-click component config replacement record\n'
    printf 'install_prefix: %s\n' "${install_prefix}"
    printf 'backup_dir: %s\n' "${backup_dir}"
    if [[ "${baseline_present}" == "1" ]]; then
      printf 'baseline_dir: %s\n' "${baseline_dir}"
    else
      printf 'baseline_dir: %s (missing)\n' "${baseline_dir}"
    fi
    printf '\nReplaced component config files:\n'
  } >> "${report}"

  log "WARNING: upgrade replaces component config files; manual edits are NOT merged:"
  while IFS= read -r rel; do
    cur="${install_prefix}/${rel}"
    [[ -f "${cur}" ]] || continue
    base="${baseline_dir}/${rel}"
    backup_file="${backup_dir}/${rel}"
    if [[ -f "${base}" ]]; then
      if cmp -s "${base}" "${cur}"; then
        printf -- '- %s: unchanged since last install (matches baseline)\n' "${rel}" >> "${report}"
        log "  - ${cur} (unchanged since last install)"
        unchanged_count=$((unchanged_count + 1))
      else
        printf -- '- %s: MODIFIED since last install (manual edits will be replaced)\n' "${rel}" >> "${report}"
        if [[ -f "${backup_file}" ]]; then
          printf '    backup: %s\n' "${backup_file}" >> "${report}"
        fi
        log "  - ${cur} (MODIFIED since last install)"
        modified_count=$((modified_count + 1))
        diff_rc=0
        diff -u --label "baseline/${rel}" --label "current/${rel}" "${base}" "${cur}" >> "${diff_file}" || diff_rc=$?
        if [[ "${diff_rc}" -gt 1 ]]; then
          log "WARNING: failed to generate unified diff for ${rel}"
        fi
      fi
    else
      printf -- '- %s: unknown (no baseline; manual changes cannot be detected)\n' "${rel}" >> "${report}"
      if [[ -f "${backup_file}" ]]; then
        printf '    backup: %s\n' "${backup_file}" >> "${report}"
      fi
      log "  - ${cur} (unknown: no baseline)"
      unknown_count=$((unknown_count + 1))
    fi
  done < <(managed_config_files)

  {
    printf '\nSummary: %s modified, %s unchanged, %s unknown (no baseline)\n' \
      "${modified_count}" "${unchanged_count}" "${unknown_count}"
    if [[ "${baseline_present}" == "0" ]]; then
      printf 'No historical config baseline exists; manual changes cannot be detected. Old files were backed up to %s.\n' "${backup_dir}"
    elif [[ "${modified_count}" -gt 0 ]]; then
      printf 'Unified diff of local modifications: %s\n' "${diff_file}"
    elif [[ "${unknown_count}" -gt 0 ]]; then
      printf '%s file(s) had no baseline entry and cannot be judged; tracked files with a baseline matched.\n' "${unknown_count}"
    else
      printf 'No manual modifications detected against baseline.\n'
    fi
    printf 'Preserved automatically: .env three-way merge, .one-click.env, Cubelet/dynamicconf/conf.yaml and restored volume plugin configs.\n'
    printf 'Restore a file by copying it back from %s/<relative-path> and restarting the service, or re-apply edits from the diff.\n' "${backup_dir}"
  } >> "${report}"

  if [[ "${baseline_present}" == "0" ]]; then
    log "  No historical config baseline at ${baseline_dir}; cannot tell whether the files above were customized."
    log "  The files will be replaced by the package. Old copies are backed up under ${backup_dir}."
  elif [[ "${modified_count}" -gt 0 ]]; then
    log "  Manual edits detected; unified diff of your changes: ${diff_file}"
  elif [[ "${unknown_count}" -gt 0 ]]; then
    log "  ${unknown_count} file(s) had no baseline entry and cannot be judged."
  fi
  log "  Backup directory: ${backup_dir}"
  log "  Replacement record: ${report}"
  log "  To restore after upgrade, copy the file back from ${backup_dir}/<relative-path> and restart its service."
}

# backup_before_upgrade: snapshot the runtime env + component configs + version
# metadata into a timestamped backup dir. Prints the backup dir to stdout.
backup_before_upgrade() {
  local install_prefix="$1"
  local ts backup_root backup_dir rel
  ts="$(date +%Y%m%d-%H%M%S)"
  backup_root="${install_prefix}/.backup"
  [[ ! -L "${backup_root}" ]] || die "refusing to use symlink backup directory: ${backup_root}"
  backup_dir="${backup_root}/upgrade-${ts}"
  mkdir -p "${backup_dir}"
  # The backup holds secret-bearing config (.one-click.env, conf files); keep
  # it owner-only so secrets are not world/group readable on disk.
  chmod 700 "${backup_root}" 2>/dev/null || true
  chmod 700 "${backup_dir}" 2>/dev/null || true

  for rel in \
    ".one-click.env" \
    "env.example" \
    "VERSION.txt" \
    "release-manifest.json" \
    "CubeMaster/conf.yaml" \
    "CubeTemplateCenter/conf.yaml" \
    "CubeMaster/plugin/volume-cos.conf" \
    "CubeMaster/plugin/volume-s3.conf" \
    "CubeMaster/plugin/volume-juicefs.conf" \
    "Cubelet/config/config.toml" \
    "Cubelet/plugin/volume-cos.conf" \
    "Cubelet/plugin/volume-s3.conf" \
    "Cubelet/plugin/volume-juicefs.conf" \
    "cube-shim/conf/config-cube.toml" \
    "network-agent/network-agent.yaml" \
    "cubeproxy/global.conf" \
    "cubeproxy/nginx.conf" \
    "coredns/Corefile" \
    "coredns/resolv.conf.upstream" \
    "webui/nginx.generated.conf"
  do
    if [[ -f "${install_prefix}/${rel}" ]]; then
      mkdir -p "${backup_dir}/$(dirname "${rel}")"
      cp -a "${install_prefix}/${rel}" "${backup_dir}/${rel}"
      # Secret-bearing config files: restrict to owner-only in the backup.
      case "${rel}" in
        ".one-click.env"|"env.example"|*conf.yaml|*config.toml|*.yaml|*.conf)
          chmod 600 "${backup_dir}/${rel}" 2>/dev/null || true
          ;;
      esac
    fi
  done

  if [[ -d "${install_prefix}/Cubelet/dynamicconf" ]]; then
    mkdir -p "${backup_dir}/Cubelet"
    cp -a "${install_prefix}/Cubelet/dynamicconf" "${backup_dir}/Cubelet/dynamicconf" \
      || die "could not back up Cubelet/dynamicconf before upgrade"
  fi

  # Snapshot the previous CubeMaster config baseline before invalidate_config_baseline
  # removes .config-baseline so host-mount staging can tell pre-switch upgrades apart
  # from post-switch configs where the operator omitted enable_host_mount.
  if [[ ! -L "${install_prefix}/.config-baseline" \
        && ! -L "${install_prefix}/.config-baseline/CubeMaster" \
        && -f "${install_prefix}/.config-baseline/CubeMaster/conf.yaml" \
        && ! -L "${install_prefix}/.config-baseline/CubeMaster/conf.yaml" ]]; then
    mkdir -p "${backup_dir}/.config-baseline/CubeMaster"
    chmod 700 "${backup_dir}/.config-baseline" "${backup_dir}/.config-baseline/CubeMaster" 2>/dev/null || true
    cp -f "${install_prefix}/.config-baseline/CubeMaster/conf.yaml" "${backup_dir}/.config-baseline/CubeMaster/conf.yaml"
    chmod 600 "${backup_dir}/.config-baseline/CubeMaster/conf.yaml" 2>/dev/null || true
  fi

  log "backed up existing config to ${backup_dir}"
  printf '%s\n' "${backup_dir}"
}

# restore_volume_plugin_config_from_upgrade_backup: on upgrade, put operator-edited
# volume-cos.conf back after the packaged CubeMaster/Cubelet trees are replaced.
# volume-s3.conf is rewritten from CUBE_S3_* so it is not restored.
restore_volume_plugin_config_from_upgrade_backup() {
  local install_prefix="$1"
  local install_mode="$2"
  local backup_dir="$3"
  local rel src dst

  [[ "${install_mode}" == "upgrade" && -n "${backup_dir}" && -d "${backup_dir}" ]] || return 0

  for rel in \
    "CubeMaster/plugin/volume-cos.conf" \
    "Cubelet/plugin/volume-cos.conf" \
    "CubeMaster/plugin/volume-juicefs.conf" \
    "Cubelet/plugin/volume-juicefs.conf"
  do
    src="${backup_dir}/${rel}"
    dst="${install_prefix}/${rel}"
    if [[ -f "${src}" ]]; then
      mkdir -p "$(dirname "${dst}")"
      cp -a "${src}" "${dst}"
      chmod 600 "${dst}" 2>/dev/null || true
      log "restored ${rel} from upgrade backup"
    fi
  done
}

# restore_host_mount_config_from_upgrade_backup: preserve extra_conf.enable_host_mount across upgrades
# (materializing missing keys from pre-switch releases as explicit true, while null or post-switch
# omitted keys stay false).
restore_host_mount_config_from_upgrade_backup() {
  local install_prefix="$1"
  local install_mode="$2"
  local backup_dir="$3"
  local rel src dst cli baseline
  local -a stage_args

  [[ "${install_mode}" == "upgrade" ]] || return 0

  rel="CubeMaster/conf.yaml"
  dst="${install_prefix}/${rel}"
  [[ -f "${dst}" ]] || return 0

  if [[ -z "${backup_dir}" || ! -d "${backup_dir}" ]]; then
    log "WARNING: no upgrade backup directory; leaving packaged host-mount switch in ${rel}"
    return 0
  fi
  src="${backup_dir}/${rel}"
  if [[ ! -f "${src}" ]]; then
    log "WARNING: no backed-up ${rel}; leaving packaged host-mount switch"
    return 0
  fi

  cli="${install_prefix}/CubeMaster/bin/cubemastercli"
  [[ -f "${cli}" ]] || die "cannot preserve host-mount switch: ${cli} is missing"
  chmod +x "${cli}" 2>/dev/null || true
  [[ -x "${cli}" ]] || die "cannot preserve host-mount switch: ${cli} is not executable"
  stage_args=(config stage "--staged=${dst}" "--installed=${src}")
  baseline="${backup_dir}/.config-baseline/${rel}"
  if [[ -f "${baseline}" ]]; then
    stage_args+=("--baseline=${baseline}")
  fi
  if ! "${cli}" "${stage_args[@]}"; then
    die "failed to preserve host-mount switch from ${src}"
  fi
  log "preserved host-mount switch from upgrade backup (${src})"
}

# seed_volume_plugin_config: create volume-cos.conf from the shipped example on
# first install; skip when the file already exists (including after restore).
seed_volume_plugin_config() {
  local install_prefix="$1"
  local deploy_role="$2"
  local plugin_dir example conf

  for plugin_dir in \
    "CubeMaster/plugin" \
    "Cubelet/plugin"
  do
    [[ "${deploy_role}" == "compute" && "${plugin_dir}" == CubeMaster/plugin ]] && continue
    [[ -d "${install_prefix}/${plugin_dir}" ]] || continue
    example="${install_prefix}/${plugin_dir}/volume-cos.conf.example"
    conf="${install_prefix}/${plugin_dir}/volume-cos.conf"
    if [[ ! -f "${conf}" && -f "${example}" ]]; then
      cp -a "${example}" "${conf}"
      chmod 600 "${conf}"
      log "seeded ${plugin_dir}/volume-cos.conf from example (edit COS credentials before use)"
    fi
  done
}

# local_minio_s3_endpoint: the CUBE_S3_ENDPOINT install.sh fills from the
# bundled MinIO. Single source of truth so the MinIO/S3 exclusivity check and
# the fill cannot drift apart.
local_minio_s3_endpoint() {
  local bind port
  bind="${CUBE_SANDBOX_MINIO_API_BIND:-${CUBE_SANDBOX_NODE_IP:-127.0.0.1}}"
  port="${CUBE_SANDBOX_MINIO_API_PORT:-9000}"
  printf 'http://%s:%s' "${bind}" "${port}"
}

# True when CUBE_S3_* is the leftover fill from a previous local-MinIO install
# (not an operator-supplied external store). After a bind/IP change the endpoint
# may still point at the old node IP; matching MinIO root credentials is enough,
# because fill_s3_from_local_minio rewrites CUBE_S3_*.
s3_config_is_local_minio_fill() {
  local expected
  expected="$(local_minio_s3_endpoint)"
  [[ "${CUBE_S3_ENDPOINT:-}" == "${expected}" ]] && return 0
  [[ -n "${CUBE_S3_ACCESS_KEY_ID:-}" \
     && -n "${CUBE_S3_SECRET_ACCESS_KEY:-}" \
     && -n "${CUBE_SANDBOX_MINIO_ROOT_USER:-}" \
     && -n "${CUBE_SANDBOX_MINIO_ROOT_PASSWORD:-}" \
     && "${CUBE_S3_ACCESS_KEY_ID}" == "${CUBE_SANDBOX_MINIO_ROOT_USER}" \
     && "${CUBE_S3_SECRET_ACCESS_KEY}" == "${CUBE_SANDBOX_MINIO_ROOT_PASSWORD}" ]] && return 0
  return 1
}

# A user-supplied CUBE_S3_ENDPOINT means an external store, which cannot be
# combined with installing local MinIO. A previous install's filled local
# endpoint (or matching MinIO credentials after an IP/bind change) is allowed so
# upgrades can re-run; fill_s3_from_local_minio then rewrites CUBE_S3_*.
check_minio_not_combined_with_user_s3() {
  [[ "${CUBE_SANDBOX_MINIO_ENABLED:-}" == "1" ]] || return 0
  [[ -n "${CUBE_S3_ENDPOINT:-}" ]] || return 0
  if s3_config_is_local_minio_fill; then
    return 0
  fi
  die "CUBE_SANDBOX_MINIO_ENABLED=1 cannot be combined with CUBE_S3_ENDPOINT; set CUBE_SANDBOX_MINIO_ENABLED=0 to use an external S3 backend"
}

# warn_compute_s3_missing: warn (do not abort) when a compute node has no S3
# backend configured. Compute nodes never deploy MinIO (install.sh forces
# CUBE_SANDBOX_MINIO_ENABLED=0), so the volume plugin resolves the S3 store
# solely from CUBE_S3_*. Installing without it is allowed, but the volume
# plugin stays disabled until the values are provided and install is re-run.
warn_compute_s3_missing() {
  is_compute_role || return 0
  [[ -n "${CUBE_S3_ENDPOINT:-}" ]] && return 0
  warn "compute node has no CUBE_S3_* backend configured; the S3 volume
plugin will stay disabled until you set one. To fix this:

  1. On the control node, run: grep '^CUBE_S3_' /usr/local/services/cubetoolbox/.one-click.env
     (empty output means the control node itself has no S3 backend)
  2. Paste the output into this node's .env
  3. Re-run: sudo ./install-compute.sh

With bundled MinIO, also allow TCP 9000 from this node to the control node."
  return 0
}

# Print KEY='value' so bash `source` of volume-s3.conf is safe. Apostrophes in
# value become '"'"' (close quote, literal ', reopen). Do not use printf %q:
# Helm emits the same quoting, and $'...' forms would not match.
shell_assign() {
  local key="$1"
  local value="$2"
  printf "%s='%s'\n" "${key}" "${value//\'/\'\"\'\"\'}"
}

# write_volume_s3_conf is always rendered from CUBE_S3_* (never from MinIO
# deploy vars). Local MinIO fills CUBE_S3_* in install.sh before this runs.
write_volume_s3_conf_file() {
  local conf="$1"
  local access_key="$2"
  local secret_key="$3"
  local bucket="$4"
  local endpoint="$5"
  local region="$6"
  local extra_opts="$7"

  mkdir -p "$(dirname "${conf}")"
  {
    shell_assign ACCESS_KEY_ID "${access_key}"
    shell_assign SECRET_ACCESS_KEY "${secret_key}"
    shell_assign BUCKET "${bucket}"
    shell_assign ENDPOINT "${endpoint}"
    shell_assign REGION "${region}"
    if [[ -n "${extra_opts}" ]]; then
      shell_assign S3FS_EXTRA_OPTS "${extra_opts}"
    fi
  } > "${conf}"
  chmod 600 "${conf}"
}

remove_volume_s3_conf() {
  local install_prefix="$1"
  local deploy_role="$2"
  local plugin_dir conf
  for plugin_dir in \
    "CubeMaster/plugin" \
    "Cubelet/plugin"
  do
    [[ "${deploy_role}" == "compute" && "${plugin_dir}" == CubeMaster/plugin ]] && continue
    conf="${install_prefix}/${plugin_dir}/volume-s3.conf"
    [[ -f "${conf}" ]] || continue
    rm -f "${conf}"
    log "removed ${plugin_dir}/volume-s3.conf (no S3 backend configured)"
  done
}

write_volume_s3_conf() {
  local install_prefix="$1"
  local deploy_role="$2"
  local plugin_dir conf

  if [[ -z "${CUBE_S3_ENDPOINT:-}" ]]; then
    remove_volume_s3_conf "${install_prefix}" "${deploy_role}"
    return 0
  fi

  for plugin_dir in \
    "CubeMaster/plugin" \
    "Cubelet/plugin"
  do
    [[ "${deploy_role}" == "compute" && "${plugin_dir}" == CubeMaster/plugin ]] && continue
    [[ -d "${install_prefix}/${plugin_dir}" ]] || continue
    conf="${install_prefix}/${plugin_dir}/volume-s3.conf"
    write_volume_s3_conf_file \
      "${conf}" \
      "${CUBE_S3_ACCESS_KEY_ID:-}" \
      "${CUBE_S3_SECRET_ACCESS_KEY:-}" \
      "${CUBE_S3_BUCKET:-cube-volumes}" \
      "${CUBE_S3_ENDPOINT}" \
      "${CUBE_S3_REGION:-us-east-1}" \
      "${CUBE_S3_S3FS_EXTRA_OPTS:-}"
    log "wrote ${plugin_dir}/volume-s3.conf endpoint=${CUBE_S3_ENDPOINT} bucket=${CUBE_S3_BUCKET:-cube-volumes}"
  done
}

# install_s3_volume_host_deps: install s3fs for the S3 volume plugin.
#
# The plugin binary has a built-in S3 client, so create/destroy need no host
# tool. Only the mount path needs s3fs, and a control node runs Cubelet too in
# single-node deployments, so both roles get it.
install_s3_volume_host_deps() {
  local install_prefix="$1"
  local deploy_role="$2"
  local script

  if [[ "${deploy_role}" == "compute" ]]; then
    script="${install_prefix}/Cubelet/plugin/install-s3-deps.sh"
  else
    script="${install_prefix}/CubeMaster/plugin/install-s3-deps.sh"
    [[ -f "${script}" ]] || script="${install_prefix}/Cubelet/plugin/install-s3-deps.sh"
  fi
  [[ -f "${script}" ]] || {
    log "WARNING: S3 volume install-s3-deps.sh not found; skip host tool install"
    return 0
  }
  chmod +x "${script}"
  if ! "${script}" --s3fs --jq; then
    log "WARNING: S3 volume host deps install failed; s3fs may be missing (volume attach will fail until it is installed)"
  fi
}

# prepare_volume_plugin_install: restore operator-edited plugin config, install
# the bundled JuiceFS client, and ensure plugin executables are runnable.
# pkg_root is the freshly extracted package: compute nodes do not copy support/
# into the install prefix, so the bundled client must be read from there.
prepare_volume_plugin_install() {
  local install_prefix="$1"
  local install_mode="$2"
  local backup_dir="$3"
  local deploy_role="$4"
  local pkg_root="$5"
  local plugin_bin

  restore_volume_plugin_config_from_upgrade_backup \
    "${install_prefix}" "${install_mode}" "${backup_dir}"
  seed_volume_plugin_config "${install_prefix}" "${deploy_role}"
  write_volume_s3_conf "${install_prefix}" "${deploy_role}"

  install_juicefs_volume_client "${pkg_root}"

  for plugin_bin in \
    "${install_prefix}/CubeMaster/plugin/cube-volume-cos" \
    "${install_prefix}/Cubelet/plugin/cube-volume-cos" \
    "${install_prefix}/CubeMaster/plugin/cube-volume-s3" \
    "${install_prefix}/Cubelet/plugin/cube-volume-s3" \
    "${install_prefix}/CubeMaster/plugin/cube-volume-juicefs" \
    "${install_prefix}/Cubelet/plugin/cube-volume-juicefs" \
    "${install_prefix}/CubeMaster/plugin/install-deps.sh" \
    "${install_prefix}/Cubelet/plugin/install-deps.sh" \
    "${install_prefix}/CubeMaster/plugin/install-s3-deps.sh" \
    "${install_prefix}/Cubelet/plugin/install-s3-deps.sh" \
    "${install_prefix}/CubeMaster/plugin/install-juicefs-deps.sh" \
    "${install_prefix}/Cubelet/plugin/install-juicefs-deps.sh"
  do
    [[ -f "${plugin_bin}" ]] || continue
    chmod +x "${plugin_bin}"
  done

  local conf
  for conf in "CubeMaster/plugin/volume-juicefs.conf" "Cubelet/plugin/volume-juicefs.conf"; do
    [[ "${deploy_role}" == "compute" && "${conf}" == CubeMaster/* ]] && continue
    [[ -d "${install_prefix}/$(dirname "${conf}")" ]] || continue
    [[ -f "${install_prefix}/${conf}" ]] && continue
    log "juicefs volume plugin is bundled but not configured: edit ${install_prefix}/${conf} to enable it"
  done

  install_s3_volume_host_deps "${install_prefix}" "${deploy_role}"
}

# install_juicefs_volume_client <pkg_root>: install the packaged JuiceFS client
# at /usr/local/bin/juicefs. The plugin script resolves it from PATH; the
# explicit path in the self-check keeps `sudo`'s secure_path out of the picture.
install_juicefs_volume_client() {
  local pkg_root="${1:-}"
  local src dest
  src="${pkg_root}/support/bin/juicefs"
  # CUBE_JUICEFS_INSTALL_BIN is a test/repair seam; the default is the path the
  # plugin resolves from PATH and the systemd units have on PATH.
  dest="${CUBE_JUICEFS_INSTALL_BIN:-/usr/local/bin/juicefs}"

  [[ -f "${src}" ]] || die "bundled juicefs client not found at ${src}; package is incomplete"
  install -m 0755 "${src}" "${dest}"
  "${dest}" version >/dev/null 2>&1 \
    || die "installed ${dest} cannot run (version check failed)"
  log "installed juicefs client $( "${dest}" version 2>/dev/null | head -n1 )"
}

detect_pkg_manager() {
  if command -v apt-get >/dev/null 2>&1; then
    printf 'apt'
  elif command -v yum >/dev/null 2>&1; then
    printf 'yum'
  else
    die "unsupported package manager: neither apt-get nor yum found"
  fi
}

# Snap Docker cannot read /usr/local/services (#1753).
# Checks the docker CLI on PATH; assumes it belongs to the running daemon.
docker_bin_is_snap() {
  local p="${1:-}" resolved
  [[ -n "${p}" ]] || return 1
  resolved="$(readlink -f "${p}" 2>/dev/null || true)"
  [[ "${p}" == /snap/* || "${resolved}" == /snap/* || "${resolved}" == /usr/bin/snap ]]
}

reject_snap_docker() {
  docker_bin_is_snap "${1:-$(command -v docker 2>/dev/null || true)}" || return 0
  cat >&2 <<'EOF'
[one-click] ERROR: snap Docker is not supported; it cannot read /usr/local/services.
[one-click]   sudo snap remove docker
[one-click]   then install docker-ce: https://docs.docker.com/engine/install/ubuntu/
EOF
  exit 1
}

# Print one key from an os-release file (quotes stripped); missing prints nothing.
host_os_release_field() {
  local key="$1"
  local release="${2:-/etc/os-release}"
  local line value
  [[ -r "${release}" ]] || return 0
  line="$(grep -E "^${key}=" "${release}" | head -n 1 || true)"
  value="${line#"${key}"=}"
  value="${value#\"}"
  value="${value%\"}"
  printf '%s\n' "${value}"
}

# True when ID or ID_LIKE names OpenCloudOS.
host_is_opencloudos() {
  local release="${1:-/etc/os-release}"
  local id like
  id="$(host_os_release_field ID "${release}")"
  like="$(host_os_release_field ID_LIKE "${release}")"
  case " ${id} ${like} " in
    *opencloudos*) return 0 ;;
  esac
  return 1
}

# die_yum_docker_packages_missing <packages> [release]: report a failed yum
# install. OpenCloudOS ships docker-compose only in EPOL, not AppStream (#1959).
die_yum_docker_packages_missing() {
  local packages="$1"
  local release="${2:-/etc/os-release}"
  printf '[one-click] ERROR: failed to install %s with yum.\n' "${packages}" >&2
  if host_is_opencloudos "${release}"; then
    cat >&2 <<'EOF'
[one-click]   A common cause on OpenCloudOS: docker comes from moby in
[one-click]   AppStream, while docker-compose is published only in EPOL.
[one-click]   If that is the cause here, enable EPOL and rerun this installer:
[one-click]     sudo dnf install -y epol-release
EOF
    printf '[one-click]     sudo dnf install -y %s\n' "${packages}" >&2
    cat >&2 <<'EOF'
[one-click]   If docker-compose is still missing, the EPOL mirror does not contain it.
[one-click]   Check with: dnf repolist; rpm -q epol-release
EOF
  else
    cat >&2 <<'EOF'
[one-click]   The packages were not found in the enabled repositories, or the
[one-click]   package manager returned an error. Install them manually, then
[one-click]   rerun this installer.
EOF
  fi
  exit 1
}

# yum_install_docker_or_die <package>...: install via yum, or abort with the
# Docker-specific hint. Do not reuse for other packages.
yum_install_docker_or_die() {
  local packages="$*"
  yum install -y "$@" || die_yum_docker_packages_missing "${packages}"
}

install_docker() {
  reject_snap_docker
  if command -v docker >/dev/null 2>&1; then
    return 0
  fi
  local pm
  pm="$(detect_pkg_manager)"
  log "installing docker via ${pm}..."
  case "${pm}" in
    apt)
      apt-get update -qq
      apt-get install -y -qq docker.io docker-compose
      ;;
    yum)
      yum_install_docker_or_die docker docker-compose
      ;;
  esac
  systemctl enable docker && systemctl start docker
  command -v docker >/dev/null 2>&1 || die "failed to install docker"
}

install_docker_compose() {
  if docker compose version >/dev/null 2>&1; then
    return 0
  fi
  if command -v docker-compose >/dev/null 2>&1; then
    return 0
  fi
  local pm
  pm="$(detect_pkg_manager)"
  log "installing docker-compose via ${pm}..."
  case "${pm}" in
    apt)
      apt-get update -qq && apt-get install -y -qq docker-compose
      ;;
    yum)
      yum_install_docker_or_die docker-compose
      ;;
  esac
  if ! docker compose version >/dev/null 2>&1 && ! command -v docker-compose >/dev/null 2>&1; then
    die "failed to install docker-compose"
  fi
}

install_dependencies() {
  log "checking and installing dependencies..."
  install_docker
  install_docker_compose
}

detect_node_ip() {
  if [[ -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
    printf '%s\n' "${CUBE_SANDBOX_NODE_IP}"
    return 0
  fi

  local detected_ip=""
  if command -v ip >/dev/null 2>&1; then
    local detected_iface
    detected_iface="$(detect_primary_interface || true)"
    if [[ -n "${detected_iface}" ]]; then
      detected_ip="$(ip -4 addr show dev "${detected_iface}" 2>/dev/null \
        | grep -oP 'inet \K[0-9.]+' | head -1 || true)"
      if [[ -n "${detected_ip}" ]]; then
        log "auto-detected node IP from ${detected_iface}: ${detected_ip}"
        printf '%s\n' "${detected_ip}"
        return 0
      fi
    fi

    detected_ip="$(ip -4 addr show scope global 2>/dev/null \
      | grep -oP 'inet \K[0-9.]+' | head -1 || true)"
  fi

  if [[ -n "${detected_ip}" ]]; then
    log "auto-detected node IP from first global IPv4 address: ${detected_ip}"
    printf '%s\n' "${detected_ip}"
    return 0
  fi

  die "cannot auto-detect node IP. Please set CUBE_SANDBOX_NODE_IP or pass --node-ip=<ip>"
}

detect_primary_interface() {
  # Honor explicit override first.
  if [[ -n "${CUBE_SANDBOX_ETH_NAME:-}" ]]; then
    printf '%s\n' "${CUBE_SANDBOX_ETH_NAME}"
    return 0
  fi

  # `ip` is required for auto-detection.
  command -v ip >/dev/null 2>&1 || return 1

  local iface
  # Preferred path: resolve interface from default IPv4 route.
  iface="$(ip -o -4 route show to default 2>/dev/null | awk '{print $5; exit}')"
  if [[ -n "${iface}" ]]; then
    printf '%s\n' "${iface}"
    return 0
  fi

  # Fallback: first non-loopback interface that is currently up.
  iface="$(ip -o link show up 2>/dev/null \
    | awk -F': ' '$2 != "lo" {print $2; exit}' \
    | cut -d@ -f1)"
  [[ -n "${iface}" ]] || return 1
  printf '%s\n' "${iface}"
}

ensure_kernel_vmlinux() {
  local vmlinux_path="$1"
  local default_dir="$2"

  if [[ -f "${vmlinux_path}" ]]; then
    return 0
  fi

  cat >&2 <<EOF

============================================================
  ERROR: Kernel vmlinux file not found!
============================================================

  Missing: ${vmlinux_path}

  The vmlinux file is a required Linux kernel image used to
  boot guest VMs. You must provide it before building.

  How to fix:

    Option A — Place it in the default location:

      cp /path/to/your/vmlinux ${default_dir}/vmlinux

    Option B — Set a custom path via environment variable:

      export ONE_CLICK_CUBE_KERNEL_VMLINUX=/path/to/vmlinux

  Then re-run the build script.

  For more details, see: docs/guide/one-click-deploy.md
============================================================

EOF
  exit 1
}

# ---------------------------------------------------------------------------
# CIDR / network helper functions for CubeSandbox local network validation.
# ---------------------------------------------------------------------------

# ip_to_int: Convert an IPv4 dotted-quad string to a 32-bit integer.
# Uses 10# prefix to force base-10 and prevent octal interpretation
# of leading zeros (e.g., 010 -> 8 would be wrong).
ip_to_int() {
  local ip="$1"
  local a b c d

  if ! [[ "${ip}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    die "ip_to_int: malformed IPv4 address: '${ip}'"
  fi

  IFS=. read -r a b c d <<< "${ip}"
  if [[ -z "${a}" || -z "${b}" || -z "${c}" || -z "${d}" ]]; then
    die "ip_to_int: malformed IPv4 address: '${ip}'"
  fi

  echo "$(( (10#${a} << 24) + (10#${b} << 16) + (10#${c} << 8) + 10#${d} ))"
}

# ip_int_to_dot: Convert a 32-bit integer back to IPv4 dotted-quad string.
ip_int_to_dot() {
  local n="$1"
  echo "$(( (n >> 24) & 255 )).$(( (n >> 16) & 255 )).$(( (n >> 8) & 255 )).$(( n & 255 ))"
}

is_cube_tap_netdev() {
  local iface="$1"
  iface="${iface%%@*}"
  # Current: dotted IPv4. Legacy: z + IPv4 (names that still fit IFNAMSIZ).
  [[ "${iface}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] \
    || [[ "${iface}" =~ ^z[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]
}

is_cube_managed_netdev() {
  local iface="$1"
  iface="${iface%%@*}"
  [[ "${iface}" == "cube-dev" || "${iface}" == "cube-router" ]] || is_cube_tap_netdev "${iface}"
}

resolv_conf_candidates() {
  printf '%s\n' \
    "/run/systemd/resolve/resolv.conf" \
    "/run/systemd/resolve/stub-resolv.conf" \
    "/run/NetworkManager/no-stub-resolv.conf" \
    "/var/run/NetworkManager/no-stub-resolv.conf" \
    "/run/resolvconf/resolv.conf" \
    "/etc/resolvconf/run/resolv.conf" \
    "/etc/resolv.conf"
}

canonicalize_resolv_conf_path() {
  local path="$1"
  if command -v readlink >/dev/null 2>&1; then
    readlink -f "${path}" 2>/dev/null || printf '%s\n' "${path}"
    return 0
  fi
  printf '%s\n' "${path}"
}

# _check_cidr_conflict: Detect overlap between the specified CIDR and
# existing host network interfaces, routes and DNS nameservers. Exits with die()
# on conflict.
_check_cidr_conflict() {
  local cidr="$1"
  local cidr_label="${2:-CUBE_SANDBOX_NETWORK_CIDR}"
  require_cmd ip

  local ip="${cidr%/*}"
  local mask="${cidr#*/}"

  # Compute CIDR range in 32-bit space
  local cidr_net_int
  cidr_net_int=$(ip_to_int "${ip}")
  # NOTE: Use 10# prefix to prevent octal interpretation of leading-zero masks (e.g., /08)
  local host_bits=$(( 32 - 10#${mask} ))
  local cidr_mask_int=$(( (0xFFFFFFFF << host_bits) & 0xFFFFFFFF ))
  local cidr_net_start=$(( cidr_net_int & cidr_mask_int ))
  local cidr_net_end=$(( cidr_net_start | (0xFFFFFFFF & ~cidr_mask_int) ))

  local conflicts=()
  # cubesandbox's own gateway interface network (e.g., "192.168.0.1/18"),
  # recorded when the residual cube-dev interface is found. Empty otherwise.
  local cubedev_cidr=""

  # --- Check interface addresses ---
  # Format: "IP/MASK IFACE" (e.g., "10.0.0.5/24 eth0")
  local line
  while IFS= read -r line; do
    [[ -n "${line}" ]] || continue
    local iface_cidr="${line%% *}"
    local iface_name="${line#* }"

    # cubesandbox's own dummy gateway (constant name "cube-dev"): record its
    # network for reuse/change detection below and skip -- it is cube's own
    # residue, not a foreign host conflict.
    if [[ "${iface_name}" == "cube-dev" ]]; then
      cubedev_cidr="${iface_cidr}"
      continue
    fi
    # Other cube-managed devices, including the optional cube-router and
    # persistent TAP devices named "<ipv4>" (legacy "z<ipv4>"), are also
    # deployment residue.
    if is_cube_managed_netdev "${iface_name}"; then
      continue
    fi

    local iface_ip="${iface_cidr%%/*}"
    local iface_mask="${iface_cidr##*/}"
    # Bare IP (no mask) -> assume /32
    if [[ "${iface_ip}" == "${iface_cidr}" ]]; then
      iface_mask="32"
    fi

    local iface_int
    iface_int=$(ip_to_int "${iface_ip}")
    local iface_host_bits=$(( 32 - iface_mask ))
    local iface_mask_int=$(( (0xFFFFFFFF << iface_host_bits) & 0xFFFFFFFF ))
    local iface_net_start=$(( iface_int & iface_mask_int ))
    local iface_net_end=$(( iface_net_start | (0xFFFFFFFF & ~iface_mask_int) ))

    # Overlap test: two ranges overlap if start_A <= end_B AND end_A >= start_B
    if (( cidr_net_start <= iface_net_end && cidr_net_end >= iface_net_start )); then
      conflicts+=("interface ${iface_name} (${iface_cidr})")
    fi
  done < <(ip -4 addr show scope global 2>/dev/null | awk '/inet / {print $2, $NF}' || true)

  # --- Check routes for overlap ---
  # Parse line-by-line so we can read each route's output device and skip
  # routes owned by cube-dev (cube's own residue). grep -oP then extracts ANY
  # CIDR token from the surviving line (handles policy routes like
  # "from 10.0.0.0/8 table 100" where the CIDR is not the first field).
  local route_text
  route_text="$(ip -4 route show 2>/dev/null || true)"
  if [[ -n "${route_text}" ]]; then
    local route_line
    while IFS= read -r route_line; do
      [[ -n "${route_line}" ]] || continue

      # Skip routes attached to cubesandbox-managed interfaces.
      if [[ "${route_line}" =~ dev[[:space:]]+([^[:space:]]+) ]]; then
        if is_cube_managed_netdev "${BASH_REMATCH[1]}"; then
          continue
        fi
      fi

      local route_cidr
      while IFS= read -r route_cidr; do
        [[ -n "${route_cidr}" ]] || continue

        # Skip well-known non-conflicting ranges
        [[ "${route_cidr}" != 169.254.* ]] || continue
        [[ "${route_cidr}" != 224.* ]] || continue
        [[ "${route_cidr}" != 127.* ]] || continue
        # Skip default route (0.0.0.0/0 should never conflict)
        [[ "${route_cidr}" != "0.0.0.0/0" ]] || continue

        local route_ip="${route_cidr%/*}"
        local route_mask="${route_cidr#*/}"
        [[ "${route_mask}" =~ ^[0-9]+$ ]] || continue

        local route_int
        route_int=$(ip_to_int "${route_ip}")
        local route_host_bits=$(( 32 - route_mask ))
        local route_mask_int=$(( (0xFFFFFFFF << route_host_bits) & 0xFFFFFFFF ))
        local route_net_start=$(( route_int & route_mask_int ))
        local route_net_end=$(( route_net_start | (0xFFFFFFFF & ~route_mask_int) ))

        if (( cidr_net_start <= route_net_end && cidr_net_end >= route_net_start )); then
          conflicts+=("route ${route_cidr}")
        fi
      done < <(echo "${route_line}" | grep -oP '\b[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+\b' || true)
    done < <(echo "${route_text}")
  fi

  # --- Check resolver nameservers for overlap ---
  # A host DNS upstream inside the sandbox CIDR can later route DNS/image-pull
  # traffic into Cube-owned addresses even when routes do not make it obvious.
  local resolv_path
  local seen_resolv_paths=()
  while IFS= read -r resolv_path; do
    [[ -n "${resolv_path}" && -f "${resolv_path}" ]] || continue

    local canonical_resolv_path
    canonical_resolv_path="$(canonicalize_resolv_conf_path "${resolv_path}")"

    local already_seen=0
    local seen_path
    for seen_path in "${seen_resolv_paths[@]}"; do
      if [[ "${seen_path}" == "${canonical_resolv_path}" ]]; then
        already_seen=1
        break
      fi
    done
    [[ "${already_seen}" -eq 0 ]] || continue
    seen_resolv_paths+=("${canonical_resolv_path}")

    local nameserver
    while IFS= read -r nameserver; do
      [[ "${nameserver}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || continue

      local ns_int
      ns_int=$(ip_to_int "${nameserver}")
      if (( ns_int >= cidr_net_start && ns_int <= cidr_net_end )); then
        conflicts+=("nameserver ${nameserver} (${resolv_path})")
      fi
    done < <(awk '$1 == "nameserver" {print $2}' "${resolv_path}")
  done < <(resolv_conf_candidates)

  # A genuine conflict with a foreign host interface/route/resolver -> hard fail.
  if [[ "${#conflicts[@]}" -gt 0 ]]; then
    local conflict_list
    conflict_list="$(printf '\n  - %s' "${conflicts[@]}")"
    die "${cidr_label} '${cidr}' conflicts with existing host network:${conflict_list}

  The cubevs CIDR must not overlap with any existing interface IPs, routes, or DNS nameservers.
  Choose a private IP range that does not conflict, such as:
    10.0.0.0/8      (any subnet within)
    172.16.0.0/12   (any subnet within)
    192.168.0.0/16  (any non-conflicting subnet)

  To bypass this check (not recommended), set:
    CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK=1"
  fi

  # No foreign conflict. If a residual cube-dev exists (leftover from a
  # previous cubesandbox deployment), decide between reuse and CIDR change.
  if [[ -n "${cubedev_cidr}" ]]; then
    local cd_ip="${cubedev_cidr%/*}"
    local cd_mask="${cubedev_cidr#*/}"
    if [[ "${cd_ip}" == "${cubedev_cidr}" ]]; then
      cd_mask="32"
    fi

    local cd_int
    cd_int=$(ip_to_int "${cd_ip}")
    local cd_host_bits=$(( 32 - 10#${cd_mask} ))
    local cd_mask_int=$(( (0xFFFFFFFF << cd_host_bits) & 0xFFFFFFFF ))
    local cd_net_start=$(( cd_int & cd_mask_int ))
    local cd_net_end=$(( cd_net_start | (0xFFFFFFFF & ~cd_mask_int) ))
    local cd_network
    cd_network="$(ip_int_to_dot "${cd_net_start}")"

    if (( cd_net_start == cidr_net_start )) && (( 10#${cd_mask} == 10#${mask} )); then
      # Same network -> reinstall reuse. The residual cube-dev IS this CIDR's
      # gateway; not a conflict.
      log "reusing existing cube-dev network (${cd_network}/${cd_mask}); CIDR self-conflict skipped"
    elif (( cidr_net_start <= cd_net_end && cidr_net_end >= cd_net_start )); then
      # Different network that overlaps the requested CIDR -> disruptive change
      # on a host that already has a cube network. A reboot alone is NOT enough
      # because the systemd target is enabled and cubelet's embedded network
      # runtime rebuilds the old network from config.toml; a deterministic reset
      # is required.
      die "${cidr_label} '${cidr}' overlaps an existing cube-dev network (${cd_network}/${cd_mask}).

  Changing the sandbox CIDR on a host that already has a cube network is
  disruptive: the old cube-dev and the persistent TAP devices are left
  stale. A reboot alone is NOT enough -- the systemd target is enabled and
  cubelet's embedded network runtime rebuilds the old network from config.toml on boot.

  To change the CIDR, fully reset the cube network first:
    sudo systemctl stop 'cube-sandbox-*.target'
    sudo ip link delete cube-dev 2>/dev/null || true
    sudo ip link delete cube-router 2>/dev/null || true
    ip tuntap show | awk -F: '
      \$1 ~ /^(z)?[0-9]+\\.[0-9]+\\.[0-9]+\\.[0-9]+\$/ { print \$1 }
    ' \\
      | xargs -r -n1 -I{} sudo ip tuntap del dev {} mode tap
  then re-run install with the new CIDR.

  Or keep the existing CIDR (${cd_network}/${cd_mask}) to reuse the current network.

  To bypass this check (not recommended), set:
    CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK=1"
    fi
    # else: cube-dev exists but does not overlap the requested CIDR -> allow;
    # Cubelet's embedded network runtime will reconcile cube-dev to the new network.
  fi
}

# check_cidr_preflight: Validate CIDR format and detect host network conflicts.
# Called during install preflight before dependency installation or deployment
# replacement. The caller passes either CUBE_SANDBOX_NETWORK_CIDR or the fixed
# packaged default.
#
# SECURITY: Format validation MUST run before the SKIP_CONFLICT_CHECK bypass
# to prevent sed command injection (sed 'w' flag) and env file shell injection.
check_cidr_preflight() {
  local cidr="${1:-}"
  # Optional second arg forces skipping host-conflict detection (format
  # validation is always enforced). Defaults to the env bypass flag. The
  # upgrade flow passes 1 here: the preserved CIDR is already in use by this
  # cluster's own cubevs bridge/route, which would otherwise be misdetected as
  # a conflict and block the upgrade.
  local skip_conflict="${2:-${CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK:-0}}"
  local cidr_label="${3:-CUBE_SANDBOX_NETWORK_CIDR}"
  local max_mask="${4:-24}"
  local min_mask="${5:-16}"

  # Empty CIDR means there is nothing to validate.
  if [[ -z "${cidr}" ]]; then
    return 0
  fi

  # ======================================================================
  # FORMAT VALIDATION -- MUST run before any bypass check.
  #
  # The SKIP_CONFLICT_CHECK flag only skips NETWORK CONFLICT detection.
  # Format validation is always enforced to prevent:
  #   - sed 'w' flag file write injection (requires '|' in value)
  #   - shell injection via .one-click.env sourcing
  #   - config.toml corruption
  # ======================================================================

  # 1. Format validation (IPv4 dotted + mask)
  if ! [[ "${cidr}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+$ ]]; then
    die "${cidr_label} '${cidr}' is not a valid IPv4 CIDR format (e.g., 10.0.0.0/16)"
  fi

  local ip="${cidr%/*}"
  local mask="${cidr#*/}"

  # 2. Valid IPv4 octets (force base-10 to prevent octal interpretation)
  local octets
  IFS=. read -r o1 o2 o3 o4 <<< "${ip}"
  octets=("${o1}" "${o2}" "${o3}" "${o4}")
  for octet in "${octets[@]}"; do
    # Reject IP octets with more than 3 digits (bash arithmetic overflow)
    if [[ "${#octet}" -gt 3 ]]; then
      die "${cidr_label} '${cidr}' has an invalid IP octet: '${octet}' (max 3 digits)"
    fi
    if (( 10#${octet} < 0 || 10#${octet} > 255 )); then
      die "${cidr_label} '${cidr}' has an invalid IP octet: ${octet}"
    fi
  done

  # 3. Valid mask range [min_mask, max_mask] (use 10# prefix to prevent octal interpretation)
  if ! [[ "${min_mask}" =~ ^[0-9]+$ ]] || ! [[ "${max_mask}" =~ ^[0-9]+$ ]] \
    || (( 10#${min_mask} < 0 || 10#${max_mask} > 32 || 10#${min_mask} > 10#${max_mask} )); then
    die "${cidr_label} mask range must be valid (got: ${min_mask}-${max_mask})"
  fi
  if ! [[ "${mask}" =~ ^[0-9]+$ ]] || (( 10#${mask} < 10#${min_mask} || 10#${mask} > 10#${max_mask} )); then
    die "${cidr_label} mask must be between ${min_mask} and ${max_mask} (got: ${mask})"
  fi

  # 4. Network address alignment check
  local ip_int=0
  for octet in "${octets[@]}"; do
    ip_int=$(( (ip_int << 8) + 10#${octet} ))
  done
  local host_bits=$(( 32 - 10#${mask} ))
  # & 0xFFFFFFFF truncates to 32 bits (bash uses signed 64-bit internally)
  local mask_int=$(( (0xFFFFFFFF << host_bits) & 0xFFFFFFFF ))
  local network_int=$(( ip_int & mask_int ))
  if (( ip_int != network_int )); then
    local suggested
    suggested=$(ip_int_to_dot ${network_int})
    die "${cidr_label} '${cidr}' is not aligned to its network address. Did you mean: ${suggested}/${mask}?"
  fi

  # If the caller does not pass skip_conflict, the env bypass flag controls
  # whether only host-network conflict detection is skipped.

  # ======================================================================
  # CONFLICT DETECTION -- bypassable with SKIP_CONFLICT_CHECK
  #
  # At this point the CIDR is known-valid. Only the host-network overlap
  # check is conditionally skipped.
  # ======================================================================

  # 5. Check bypass flag -- only skips conflict detection, not format validation
  if [[ "${skip_conflict}" == "1" ]]; then
    log "${cidr_label} conflict check SKIPPED -- CIDR: ${cidr}"
    return 0
  fi

  # 6. CIDR conflict detection with host interfaces, routes and resolvers
  _check_cidr_conflict "${cidr}" "${cidr_label}"

  log "${cidr_label} preflight OK: ${cidr}"
}

# check_glibc_preflight: Verify the system glibc version meets the minimum
# requirement (2.31, matching the highest GLIBC_X.Y symbol version required
# by binaries built with the ubuntu:20.04 builder image).  Fails fast to
# prevent installation on unsupported older distributions (Ubuntu 18.04,
# CentOS 7, Debian 10).
check_glibc_preflight() {
  local min_major=2
  local min_minor=31

  local glibc_ver
  if ! glibc_ver="$(detect_glibc_version)"; then
    die "unable to detect glibc version (ldd --version failed)"
  fi

  # glibc version format is MAJOR.MINOR (e.g., 2.31, 2.35).
  # Strip any patch level or distro suffix beyond the second component.
  local major="${glibc_ver%%.*}"
  local minor="${glibc_ver#*.}"
  minor="${minor%%.*}"
  [[ "${minor}" =~ ^[0-9]+$ ]] || minor=0
  [[ "${major}" =~ ^[0-9]+$ ]] || major=0

  if (( major < min_major )) || { (( major == min_major )) && (( minor < min_minor )); }; then
    cat >&2 <<EOF
[one-click] ERROR: glibc version ${glibc_ver} is too old (minimum required: ${min_major}.${min_minor}).
[one-click]
[one-click]   This system has glibc ${glibc_ver}, but Cube Sandbox requires
[one-click]   glibc >= ${min_major}.${min_minor} (Ubuntu 20.04 LTS baseline).
[one-click]
[one-click]   Supported distributions include:
[one-click]     - Ubuntu 20.04+
[one-click]     - Debian 11+
[one-click]     - RHEL / CentOS 8+
[one-click]     - OpenCloudOS 8+
[one-click]
[one-click]   Please upgrade to a newer distribution and retry.
EOF
    exit 3
  fi

  log "glibc version ${glibc_ver} OK (>= ${min_major}.${min_minor})"
}

# check_compute_control_plane_preflight: fail fast when a compute node is
# missing the mandatory control plane address (CubeMaster + CubeOps).
# Mirrors resolve_control_plane_cubemaster_addr / resolve_control_plane_cubeops_addr.
check_compute_control_plane_preflight() {
  local role
  role="$(one_click_deploy_role)"

  [[ "${role}" == "compute" ]] || return 0

  local addr="${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR:-}"
  local ip="${ONE_CLICK_CONTROL_PLANE_IP:-}"
  local cubeops_addr="${ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR:-}"
  local cubemaster_port=8089
  local cubeops_port=3010

  # Guard: when both variables are set they MUST resolve to the same address.
  if [[ -n "${addr}" && -n "${ip}" ]]; then
    local ip_resolved="${ip}:${cubemaster_port}"
    if [[ "${addr}" != "${ip_resolved}" ]]; then
      die "ONE_CLICK_CONTROL_PLANE_IP (resolves to ${ip_resolved}) and ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR (${addr}) conflict. Use only one of them; if you need a custom port, use ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR=<host>:<port>."
    fi
  fi

  if [[ -n "${addr}" ]]; then
    validate_host_port "${addr}" "ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR"
    log "control plane cubemaster address preflight OK: ${addr}"
  elif [[ -n "${ip}" ]]; then
    validate_ipv4_literal "${ip}" "ONE_CLICK_CONTROL_PLANE_IP"
    validate_host_port "${ip}:${cubemaster_port}" "ONE_CLICK_CONTROL_PLANE_IP-derived cubemaster address"
    log "control plane IP preflight OK: ${ip} (cubemaster port ${cubemaster_port})"
  else
    cat >&2 <<'EOF'

╔══════════════════════════════════════════════════════════════════╗
║  [!!] CONTROL PLANE ADDRESS NOT CONFIGURED                     ║
╠══════════════════════════════════════════════════════════════════╣
║                                                                  ║
║  This is a COMPUTE node (ONE_CLICK_DEPLOY_ROLE=compute).         ║
║  The control plane address is REQUIRED but not configured.       ║
║                                                                  ║
║  Set ONE of these variables in your .env file:                   ║
║                                                                  ║
║    Option A — control plane IP (recommended):                    ║
║      ONE_CLICK_CONTROL_PLANE_IP=<control-plane-ip>               ║
║                                                                  ║
║    Option B — full CubeMaster host:port:                         ║
║      ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR=<host>:<port>       ║
║                                                                  ║
║  Or pass as environment variables:                               ║
║    ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 ./install-compute.sh     ║
║                                                                  ║
╚══════════════════════════════════════════════════════════════════╝

EOF
    die "ONE_CLICK_CONTROL_PLANE_IP or ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR is required for compute role"
  fi

  # CubeOps address: prefer explicit, otherwise derive from the control
  # plane IP or the CubeMaster addr host (port 3010).
  if [[ -n "${cubeops_addr}" ]]; then
    validate_host_port "${cubeops_addr}" "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR"
    log "control plane cubeops address preflight OK: ${cubeops_addr}"
  elif [[ -n "${ip}" ]]; then
    validate_host_port "${ip}:${cubeops_port}" "ONE_CLICK_CONTROL_PLANE_IP-derived cubeops address"
    log "control plane cubeops address preflight OK: ${ip}:${cubeops_port} (derived)"
  elif [[ -n "${addr}" ]]; then
    local cubeops_host="${addr%%:*}"
    validate_host_port "${cubeops_host}:${cubeops_port}" "ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR-derived cubeops address"
    log "control plane cubeops address preflight OK: ${cubeops_host}:${cubeops_port} (derived from cubemaster addr)"
  else
    die "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR or ONE_CLICK_CONTROL_PLANE_IP is required for CubeOps registration"
  fi
}
