# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Shared validation helpers for one-click installer/runtime scripts.
# This file is sourced by callers that already define die().

if [[ "${ONE_CLICK_VALIDATION_LIB_LOADED:-0}" == "1" ]]; then
  return 0
fi
ONE_CLICK_VALIDATION_LIB_LOADED=1

if ! type die >/dev/null 2>&1; then
  die() {
    echo "[validation] ERROR: $*" >&2
    exit 1
  }
fi

reject_shared_idle_settings() {
  local file="$1"
  if [[ -f "${file}" ]] && grep -Eq '^[[:blank:]]*(export[[:blank:]]+)?(CUBE_IDLE_[A-Za-z0-9_]+|CUBE_PROXY_ADMIN_TOKEN)=' "${file}"; then
    die "use per-role /etc/cubesandbox/lifecycle files, not the shared environment file ${file}"
  fi
}

# Root-provisioned role files contain literal KEY=VALUE records, not shell.
# Never source them, interpolate secrets into a command, or load another role's
# file into a long-lived process. Export only the allowlisted variables.
load_idle_role_env() {
  local role="$1" dir="${2:-/etc/cubesandbox/lifecycle}" line key value file
  # Provision these files before installation; never fall back to unauthenticated access.
  # An operator's bash -x must not expose file records in journald or CI.
  set +x
  file="${dir}/${role}.env"
  [[ ! -L "${dir}" && -d "${dir}" && $(stat -c '%u:%a' "${dir}") == 0:700 ]] || die "${dir} must be a root-owned 0700 directory"
  [[ ! -L "${file}" && -f "${file}" && $(stat -c '%u:%a' "${file}") =~ ^0:(400|600)$ ]] || die "${file} must be a root-owned 0400 or 0600 file"
  unset CUBE_IDLE_NODE_TOKENS CUBE_IDLE_NODE_TOKEN CUBE_IDLE_NODE_TOKEN_FILE CUBE_IDLE_PROXY_TOKEN CUBE_IDLE_MASTER_ADDR CUBE_IDLE_OBSERVATION_READY CUBE_PROXY_ADMIN_TOKEN CUBE_ADMIN_TOKEN
  local -A seen=()
  while IFS= read -r line || [[ -n "${line}" ]]; do
    case "${line}" in ''|'#'*) continue ;; esac
    [[ "${line}" == *=* ]] || die "invalid record in ${file}"
    key="${line%%=*}"; value="${line#*=}"
    case "${role}:${key}" in
      cubemaster:CUBE_IDLE_NODE_TOKENS|cubemaster:CUBE_IDLE_PROXY_TOKEN|cubemaster:CUBE_PROXY_ADMIN_TOKEN|cube-proxy:CUBE_IDLE_MASTER_ADDR|cube-proxy:CUBE_IDLE_PROXY_TOKEN|cube-proxy:CUBE_PROXY_ADMIN_TOKEN|cubelet:CUBE_IDLE_NODE_TOKEN|cubelet:CUBE_IDLE_OBSERVATION_READY) ;;
      *) die "unexpected setting in ${file}" ;;
    esac
    [[ ! ${seen[${key}]+x} ]] || die "duplicate setting in ${file}"
    seen[${key}]=1
    export "${key}=${value}"
  done < "${file}"
  case "${role}" in
    cubemaster)
      python3 - <<'PY' || die "invalid or non-unique lifecycle credentials in cubemaster.env"
import json, os, re, sys

def unique(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError()
    return result

try:
    nodes = json.loads(os.environ['CUBE_IDLE_NODE_TOKENS'], object_pairs_hook=unique)
    tokens = [os.environ['CUBE_IDLE_PROXY_TOKEN'], os.environ['CUBE_PROXY_ADMIN_TOKEN'], *nodes.values()]
    valid = bool(nodes) and all(isinstance(k, str) and k.strip() == k and k for k in nodes)
    valid = valid and all(isinstance(t, str) and re.fullmatch(r'[A-Za-z0-9_-]{32,256}', t) for t in tokens)
    valid = valid and len(tokens) == len(set(tokens))
except (AttributeError, KeyError, TypeError, ValueError):
    valid = False
sys.exit(0 if valid else 1)
PY
      ;;
    cube-proxy)
      [[ ${CUBE_IDLE_PROXY_TOKEN:-} =~ ^[A-Za-z0-9_-]{32,256}$ && ${CUBE_PROXY_ADMIN_TOKEN:-} =~ ^[A-Za-z0-9_-]{32,256}$ && ${CUBE_PROXY_ADMIN_TOKEN} != "${CUBE_IDLE_PROXY_TOKEN}" ]] || die "invalid or reused token in ${file}"
      [[ ${CUBE_IDLE_MASTER_ADDR:-} =~ ^[A-Za-z0-9][A-Za-z0-9.-]*:[0-9]{1,5}$ ]] || die "CUBE_IDLE_MASTER_ADDR must be a fixed host:port"
      validate_host_port "${CUBE_IDLE_MASTER_ADDR}" CUBE_IDLE_MASTER_ADDR
      ;;
    cubelet)
      [[ ${CUBE_IDLE_NODE_TOKEN:-} =~ ^[A-Za-z0-9_-]{32,256}$ ]] || die "invalid token in ${file}"
      case "${CUBE_IDLE_OBSERVATION_READY:-false}" in true|false) ;; *) die "observation readiness must be true or false" ;; esac
      export CUBE_IDLE_OBSERVATION_READY="${CUBE_IDLE_OBSERVATION_READY:-false}"
      ;;
    *) die "unsupported lifecycle role" ;;
  esac
}

_generate_idle_token() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 32
  else
    head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'
  fi
}

# Auto-generate isolated per-role credentials for a fresh single-host control
# install when none have been pre-provisioned, matching MySQL/Redis/CubeAPI UX.
# Compute-only nodes still require an operator-provisioned cubelet.env matching
# the remote Master.
ensure_local_idle_credentials() {
  local role="$1" dir="${2:-/etc/cubesandbox/lifecycle}"
  [[ "${role}" == control ]] || return 0
  if [[ -e "${dir}/cubemaster.env" || -e "${dir}/cube-proxy.env" || -e "${dir}/cubelet.env" ]]; then
    return 0
  fi
  set +x
  local node_id="${CUBE_SANDBOX_NODE_ID:-${CUBE_SANDBOX_NODE_IP:-}}"
  [[ -n "${node_id}" ]] || die "cannot auto-generate lifecycle credentials without node identity"
  local master_port="${CUBE_MASTER_HTTP_PORT:-8089}"
  local node_tok proxy_tok admin_tok
  node_tok="$(_generate_idle_token)"
  proxy_tok="$(_generate_idle_token)"
  admin_tok="$(_generate_idle_token)"
  if (( EUID == 0 )); then
    install -d -m 0700 -o 0 -g 0 "${dir}"
  else
    install -d -m 0700 "${dir}"
  fi
  (
    umask 0177
    printf 'CUBE_IDLE_NODE_TOKENS={"%s":"%s"}\nCUBE_IDLE_PROXY_TOKEN=%s\nCUBE_PROXY_ADMIN_TOKEN=%s\n' \
      "${node_id}" "${node_tok}" "${proxy_tok}" "${admin_tok}" > "${dir}/cubemaster.env"
    printf 'CUBE_IDLE_MASTER_ADDR=127.0.0.1:%s\nCUBE_IDLE_PROXY_TOKEN=%s\nCUBE_PROXY_ADMIN_TOKEN=%s\n' \
      "${master_port}" "${proxy_tok}" "${admin_tok}" > "${dir}/cube-proxy.env"
    printf 'CUBE_IDLE_NODE_TOKEN=%s\nCUBE_IDLE_OBSERVATION_READY=false\n' \
      "${node_tok}" > "${dir}/cubelet.env"
  )
  chmod 0600 "${dir}/cubemaster.env" "${dir}/cube-proxy.env" "${dir}/cubelet.env"
}

# Run in a subshell so no role secret reaches another service. Cross-check
# local peers only; remote node tokens must be provisioned by the operator.
validate_idle_host_credentials() (
  set +x
  local role="$1" dir="${2:-/etc/cubesandbox/lifecycle}" proxy admin node
  load_idle_role_env cubelet "${dir}"
  [[ "${role}" == control ]] || return 0
  node="${CUBE_IDLE_NODE_TOKEN}"
  load_idle_role_env cube-proxy "${dir}"
  proxy="${CUBE_IDLE_PROXY_TOKEN}"; admin="${CUBE_PROXY_ADMIN_TOKEN}"
  load_idle_role_env cubemaster "${dir}"
  [[ "${CUBE_IDLE_PROXY_TOKEN}" == "${proxy}" && "${CUBE_PROXY_ADMIN_TOKEN}" == "${admin}" ]] || die "Proxy wake and admin credentials must match Master"
  CUBE_IDLE_NODE_TOKEN="${node}" python3 - "${CUBE_SANDBOX_NODE_ID:-${CUBE_SANDBOX_NODE_IP:-}}" <<'PY' || die "local Cubelet token must match its registered node ID in cubemaster.env"
import json, os, sys
sys.exit(json.loads(os.environ['CUBE_IDLE_NODE_TOKENS']).get(sys.argv[1]) != os.environ['CUBE_IDLE_NODE_TOKEN'])
PY
)

# A stopped local service cannot prove that work accepted elsewhere has drained.
require_executor_drain_ack() {
  local prefix="$1" ack="$2"
  if [[ -d "${prefix}/cube-lifecycle-manager" || -f "${prefix}/systemd/cube-sandbox-cube-lifecycle-manager.service" ]]; then
    [[ "${ack}" == 1 ]] || die "fence ingress/writes, drain all old executors cluster-wide, stop/disable them and remove their containers; then rerun with ONE_CLICK_CONFIRM_LIFECYCLE_DRAINED=1 (see README)"
  fi
}

# Do not kill an executor: it may still own an in-flight pause or resume.
# Reject stopped containers too (including renamed Compose services), since
# a restart policy or a unit could bring them back after the upgrade.
check_retired_executor_absent() {
  local service=cube-lifecycle-manager old_unit=cube-sandbox-cube-lifecycle-manager.service containers active_units unit_files unit_state
  containers=$(docker ps -a --format '{{.Names}} {{.Image}} {{.Label "com.docker.compose.service"}}') || die "cannot verify retired executor containers are absent"
  if awk -v name="${CUBE_LCM_CONTAINER_NAME:-${service}}" -v svc="${service}" '$1==name || $1==svc || $3==svc || $2 ~ /(^|\/)cube-lifecycle-manager([:@]|$)/ {found=1} END {exit !found}' <<<"${containers}"; then
    die "drain all legacy lifecycle executors and remove their containers before starting Master"
  fi
  # Do not pass a unit pattern or --state filter to list-units / list-unit-files:
  # systemd 247+ (including 255) exits 1 when a filtered list-unit-files query
  # matches zero units, which breaks both fresh installs and already-disabled upgrades.
  active_units=$(systemctl list-units --no-legend --plain) || die "cannot verify retired executor unit is stopped"
  if awk -v unit="${old_unit}" '$1 == unit && ($3 == "active" || $3 == "activating" || $3 == "deactivating" || $3 == "reloading") { found=1; exit } END { exit !found }' <<<"${active_units}"; then
    die "drain and disable ${old_unit} before starting Master"
  fi
  unit_files=$(systemctl list-unit-files --no-legend) || die "cannot verify retired executor unit is disabled"
  unit_state=$(awk -v unit="${old_unit}" '$1 == unit { print $2; exit }' <<<"${unit_files}")
  case "${unit_state}" in
    enabled|enabled-runtime)
      die "disable ${old_unit} before starting Master"
      ;;
  esac
  if pgrep -f '^([^[:space:]]*/)?cube-lifecycle-manager([[:space:]]|$)' >/dev/null; then
    die "a legacy lifecycle process is still running; drain and stop it before starting Master"
  else
    [[ $? == 1 ]] || die "cannot verify retired executor processes are absent"
  fi
}

normalize_s3_addressing_style() {
  local value="$1"
  local LC_ALL=C
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "${value,,}"
}

is_ipv4_literal() {
  local value="${1:-}"
  local a b c d octet
  [[ "${value}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  IFS=. read -r a b c d <<< "${value}"
  for octet in "${a}" "${b}" "${c}" "${d}"; do
    [[ "${octet}" =~ ^[0-9]{1,3}$ ]] || return 1
    (( 10#${octet} >= 0 && 10#${octet} <= 255 )) || return 1
  done
  return 0
}

validate_ipv4_literal() {
  local value="$1"
  local name="${2:-IPv4 address}"
  is_ipv4_literal "${value}" \
    || die "invalid ${name}: ${value} (expected IPv4 address)"
}

# True when the value is an IPv4/IPv6 endpoint literal.
is_ip_endpoint() {
  local value="${1:-}" host
  local LC_ALL=C
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  value="${value,,}"
  value="${value#*://}"
  value="${value%%[/?#]*}"
  value="${value##*@}"
  if [[ "${value}" == \[*\]* ]]; then
    host="${value#[}"
    host="${host%%]*}"
  elif [[ "${value}" == *:*:* ]]; then
    host="${value}"
  elif [[ "${value}" == *:* ]]; then
    host="${value%:*}"
  else
    host="${value}"
  fi
  host="${host%.}"
  is_ipv4_literal "${host}" && return 0
  [[ "${host}" == *:* ]] && return 0
  return 1
}

validate_host_port() {
  local value="$1"
  local name="${2:-host:port}"
  local host port
  [[ -n "${value}" ]] || die "${name} must not be empty"
  # This value is written into env files and later into YAML/TOML snippets.
  # Keep it intentionally narrow: hostnames/IPv4 plus :port, no quotes,
  # whitespace, slash, comments, or control characters.
  [[ "${value}" =~ ^[A-Za-z0-9.-]+:[0-9]+$ ]] \
    || die "invalid ${name}: ${value} (expected host:port)"
  host="${value%:*}"
  port="${value##*:}"
  [[ -n "${host}" && -n "${port}" ]] || die "invalid ${name}: ${value}"
  (( 10#${port} >= 1 && 10#${port} <= 65535 )) \
    || die "invalid ${name}: ${value} (port out of range)"
}

normalize_redis_db() {
  local value="$1"
  local name="${2:-Redis DB}"
  # systemd EnvironmentFile and shell `source` strip quotes / trailing
  # comments; read_env_key returns the raw text. Tolerate the same forms
  # before the strict 0-15 check so a previously working install can upgrade.
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  if [[ "${#value}" -ge 2 ]]; then
    case "${value}" in
      \"*\") value="${value:1:$((${#value} - 2))}" ;;
      \'*\') value="${value:1:$((${#value} - 2))}" ;;
    esac
  fi
  value="${value%%#*}"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  [[ "${value}" =~ ^[0-9]+$ ]] \
    || die "${name} must be an integer in 0-15, got: ${value}"
  while [[ "${#value}" -gt 1 && "${value:0:1}" == "0" ]]; do
    value="${value:1}"
  done
  case "${value}" in
    [0-9]|1[0-5]) ;;
    *) die "${name} must be an integer in 0-15, got: ${value}" ;;
  esac
  printf '%s' "${value}"
}
