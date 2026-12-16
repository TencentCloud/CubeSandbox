#!/usr/bin/env bash
set -euo pipefail

ONE_CLICK_RUNTIME_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TOOLBOX_ROOT="/usr/local/services/cubetoolbox"
ENV_FILE="${ONE_CLICK_RUNTIME_ENV_FILE:-${TOOLBOX_ROOT}/.one-click.env}"

# shellcheck source=../common/validation.sh
source "${ONE_CLICK_RUNTIME_SCRIPT_DIR}/../common/validation.sh"
if [[ -f "${ENV_FILE}" ]]; then
  reject_shared_idle_settings "${ENV_FILE}"
  had_nounset=0
  [[ $- == *u* ]] && had_nounset=1
  set +u
  set -a
  # shellcheck disable=SC1090
  source "${ENV_FILE}"
  set +a
  if [[ "${had_nounset}" == "1" ]]; then
    set -u
  fi
fi

RUNTIME_DIR="${ONE_CLICK_RUNTIME_DIR:-/var/run/cube-sandbox-one-click}"
LOG_DIR="${ONE_CLICK_LOG_DIR:-/var/log/cube-sandbox-one-click}"

log() {
  echo "[one-click-runtime] $*" >&2
}

die() {
  echo "[one-click-runtime] ERROR: $*" >&2
  exit 1
}

# shellcheck source=../common/cubelet_config.sh
source "${ONE_CLICK_RUNTIME_SCRIPT_DIR}/../common/cubelet_config.sh"

require_cmd() {
  local cmd="$1"
  command -v "${cmd}" >/dev/null 2>&1 || die "required command not found: ${cmd}"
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

require_root() {
  if [[ "${EUID}" -ne 0 ]]; then
    die "this script must run as root"
  fi
}

ensure_file() {
  local path="$1"
  [[ -f "${path}" ]] || die "required file not found: ${path}"
}

ensure_dir() {
  local path="$1"
  [[ -d "${path}" ]] || die "required directory not found: ${path}"
}

ensure_not_directory_for_file() {
  local path="$1"
  if [[ ! -d "${path}" ]]; then
    return 0
  fi

  if rmdir "${path}" 2>/dev/null; then
    log "removed empty directory at file path: ${path}"
    return 0
  fi

  die "expected file path is a non-empty directory: ${path}; move it away and retry"
}

prepare_file_output() {
  local path="$1"
  ensure_not_directory_for_file "${path}"
  mkdir -p "$(dirname "${path}")"
}

ensure_bind_mount_file() {
  local path="$1"
  ensure_not_directory_for_file "${path}"
  [[ -f "${path}" ]] || die "required bind mount source file not found: ${path}"
}

# Escape VALUE so it can be safely interpolated into the replacement text of a
# sed `s<delim>...<delim>...<delim>` expression. Escapes backslashes, '&' (the
# whole-match reference) and the substitution delimiter (default '/'); pass the
# delimiter actually used at the call site (e.g. '#') so values containing it do
# not terminate the command. Backslash is written as '\\' in the bracket
# expression so it is unambiguously a member across POSIX and GNU sed (GNU sed
# treats a bare '\<delim>' as the plain delimiter, dropping backslash from the
# set). Embedded newlines / carriage returns are stripped as defense-in-depth:
# an unescaped newline would terminate the sed command and allow a crafted value
# (e.g. a password read from .env) to inject arbitrary sed script. This is the
# single shared helper for every one-click runtime script; do not re-define it
# per-script (that historically caused inconsistent escaping semantics).
escape_sed() {
  local value="$1"
  local delim="${2:-/}"
  printf '%s' "${value}" | tr -d '\n\r' | sed "s/[\\\\${delim}&]/\\\\&/g"
}

render_template_atomic() {
  local template="$1"
  local output="$2"
  shift 2

  ensure_file "${template}"
  prepare_file_output "${output}"

  local tmp="${output}.tmp.$$"
  rm -f "${tmp}"
  if ! sed "$@" "${template}" > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to render template ${template} to ${output}"
  fi
  mv -f "${tmp}" "${output}"
  ensure_bind_mount_file "${output}"
}

mkdir -p "${RUNTIME_DIR}" "${LOG_DIR}"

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

resolve_control_plane_cubemaster_addr() {
  local role
  role="$(one_click_deploy_role)"
  local addr="${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR:-}"
  local ip="${ONE_CLICK_CONTROL_PLANE_IP:-}"
  local default_addr="${CUBEMASTER_ADDR:-127.0.0.1:8089}"
  # 8089 is the cubemaster protocol port (a fixed constant), NOT derived from
  # CUBEMASTER_ADDR -- that variable is the control node's local listen address;
  # using its port here was an accidental coupling that broke when they differed.
  local cubemaster_port=8089

  if [[ "${role}" != "compute" ]]; then
    printf '%s\n' "${default_addr}"
    return 0
  fi

  if [[ -n "${addr}" ]]; then
    validate_host_port "${addr}" "ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR"
    printf '%s\n' "${addr}"
    return 0
  fi

  if [[ -n "${ip}" ]]; then
    validate_ipv4_literal "${ip}" "ONE_CLICK_CONTROL_PLANE_IP"
    validate_host_port "${ip}:${cubemaster_port}" "ONE_CLICK_CONTROL_PLANE_IP-derived cubemaster address"
    printf '%s:%s\n' "${ip}" "${cubemaster_port}"
    return 0
  fi

  die "ONE_CLICK_CONTROL_PLANE_IP or ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR is required for compute role"
}

resolve_control_plane_cubeops_addr() {
  local role
  role="$(one_click_deploy_role)"
  local addr="${ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR:-}"
  local ip="${ONE_CLICK_CONTROL_PLANE_IP:-}"
  local default_addr="${CUBEOPS_ADDR:-127.0.0.1:3010}"
  local cubeops_port=3010

  if [[ "${role}" != "compute" ]]; then
    printf '%s\n' "${default_addr}"
    return 0
  fi

  if [[ -n "${addr}" ]]; then
    validate_host_port "${addr}" "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR"
    printf '%s\n' "${addr}"
    return 0
  fi

  if [[ -n "${ip}" ]]; then
    validate_ipv4_literal "${ip}" "ONE_CLICK_CONTROL_PLANE_IP"
    validate_host_port "${ip}:${cubeops_port}" "ONE_CLICK_CONTROL_PLANE_IP-derived cubeops address"
    printf '%s:%s\n' "${ip}" "${cubeops_port}"
    return 0
  fi

  die "ONE_CLICK_CONTROL_PLANE_IP or ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR is required for compute role"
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

command_output_contains_fixed_string() {
  local needle="$1"
  shift

  require_cmd grep

  local output
  output="$("$@" 2>/dev/null || true)"
  [[ -n "${output}" ]] || return 1
  grep -Fq -- "${needle}" <<<"${output}"
}

start_with_pidfile() {
  local name="$1"
  local cmd="$2"
  local pid_file="${RUNTIME_DIR}/${name}.pid"
  local log_file="${LOG_DIR}/${name}.log"
  local clean_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
  local clean_home="${HOME:-/root}"
  local clean_lang="${LANG:-C.UTF-8}"

  if [[ -f "${pid_file}" ]]; then
    local pid
    pid="$(<"${pid_file}")"
    if [[ -n "${pid}" ]] && kill -0 "${pid}" >/dev/null 2>&1; then
      log "${name} already running pid=${pid}"
      return 0
    fi
    rm -f "${pid_file}"
  fi

  local -a keys=()
  case "${name}" in
    cubemaster)
      keys=(CUBE_INTERNAL_AUTH_MODE CUBE_INTERNAL_AUTH_MODE_FILE CUBE_NODE_TOKEN CUBE_NODE_TOKEN_FILE CUBE_CONTROL_PLANE_TOKEN CUBE_CONTROL_PLANE_TOKEN_FILE)
      local role_init
      printf -v role_init 'source %q; load_idle_role_env %q; ' \
        "${ONE_CLICK_RUNTIME_SCRIPT_DIR}/../common/validation.sh" "${name}"
      cmd="${role_init}${cmd}"
      ;;
    cubelet)
      keys=(CUBE_SANDBOX_NODE_ID CUBE_INTERNAL_AUTH_MODE CUBE_INTERNAL_AUTH_MODE_FILE CUBE_NODE_TOKEN CUBE_NODE_TOKEN_FILE)
      ;;
    cube-api)
      keys=(CUBE_CONTROL_PLANE_TOKEN CUBE_CONTROL_PLANE_TOKEN_FILE)
      ;;
  esac
  # Feed the clean shell over stdin so role credentials never appear in argv.
  nohup env -i \
    PATH="${clean_path}" \
    HOME="${clean_home}" \
    LANG="${clean_lang}" \
    SHELL="/bin/bash" \
    bash -se < <(
      set +x
      # Bash < 4.4 treats an empty array as unset under set -u.
      if (( ${#keys[@]} )); then
        for key in "${keys[@]}"; do
          if [[ -n "${!key:-}" ]]; then
            printf 'export %s=%q\n' "${key}" "${!key}"
          fi
        done
      fi
      printf '%s\n' "${cmd}"
    ) >"${log_file}" 2>&1 &
  local new_pid=$!
  echo "${new_pid}" >"${pid_file}"
  log "started ${name} pid=${new_pid} log=${log_file}"
}

first_pid_by_pattern() {
  local pattern="$1"
  local pids=()

  mapfile -t pids < <(pgrep -f -- "${pattern}" || true)
  if [[ "${#pids[@]}" -eq 0 ]]; then
    return 1
  fi

  printf '%s\n' "${pids[0]}"
}

pid_matches_pattern() {
  local pid="$1"
  local pattern="${2:-}"

  if [[ -z "${pattern}" ]]; then
    return 0
  fi

  command_output_has_exact_line "${pid}" pgrep -f -- "${pattern}"
}

refresh_pidfile_from_pattern() {
  local name="$1"
  local pattern="$2"
  local retries="${3:-20}"
  local delay="${4:-1}"
  local pid_file="${RUNTIME_DIR}/${name}.pid"
  local pid
  local i

  for ((i = 1; i <= retries; i++)); do
    if pid="$(first_pid_by_pattern "${pattern}")"; then
      printf '%s\n' "${pid}" > "${pid_file}"
      log "refreshed ${name} pid=${pid}"
      return 0
    fi
    sleep "${delay}"
  done

  return 1
}

stop_by_pidfile() {
  local name="$1"
  local pattern="${2:-}"
  local pid_file="${RUNTIME_DIR}/${name}.pid"
  local pid=""

  if [[ -f "${pid_file}" ]]; then
    pid="$(<"${pid_file}")"
    if [[ -n "${pid}" ]] && ! kill -0 "${pid}" >/dev/null 2>&1; then
      pid=""
    fi
    if [[ -n "${pid}" ]] && ! pid_matches_pattern "${pid}" "${pattern}"; then
      pid=""
    fi
  fi

  if [[ -z "${pid}" ]] && [[ -n "${pattern}" ]]; then
    pid="$(first_pid_by_pattern "${pattern}" || true)"
    if [[ -n "${pid}" ]]; then
      printf '%s\n' "${pid}" > "${pid_file}"
    fi
  fi

  if [[ -z "${pid}" ]]; then
    rm -f "${pid_file}"
    return 0
  fi

  kill "${pid}" >/dev/null 2>&1 || true
  for _ in {1..20}; do
    if ! kill -0 "${pid}" >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  if kill -0 "${pid}" >/dev/null 2>&1; then
    kill -9 "${pid}" >/dev/null 2>&1 || true
  fi

  rm -f "${pid_file}"
}

container_exists() {
  local name="$1"
  command_output_has_exact_line "${name}" docker ps -a --format '{{.Names}}'
}

docker_rm_if_exists() {
  local name="$1"
  local stop_timeout="${2:-10}"
  if ! container_exists "${name}"; then
    return 0
  fi
  # Graceful path: ask the container to stop, then remove it. We deliberately
  # avoid `docker rm -f` (SIGKILL) so workloads like MySQL/Redis get to flush
  # state. The systemd units that own these containers set TimeoutStopSec to
  # cover this graceful stop.
  docker stop -t "${stop_timeout}" "${name}" >/dev/null 2>&1 || true
  docker rm "${name}" >/dev/null 2>&1 || true
}

docker_image_exists() {
  local image_ref="$1"
  docker image inspect "${image_ref}" >/dev/null 2>&1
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

wait_for_health() {
  local container="$1"
  local retries="${2:-40}"
  local delay="${3:-2}"
  local status
  local i
  for ((i = 1; i <= retries; i++)); do
    status="$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "${container}" 2>/dev/null || true)"
    if [[ "${status}" == "healthy" || "${status}" == "running" ]]; then
      log "${container} is ${status}"
      return 0
    fi
    sleep "${delay}"
  done
  return 1
}
