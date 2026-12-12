#!/usr/bin/env bash
set +x # Never trace the shared credential file.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

usage() {
  cat <<'EOF'
Usage:
  sudo ./deploy-manual.sh /path/to/cube-manual-update-*.tar.gz

Copy the tarball, deploy-manual.sh, lib/ and scripts/ from the same manual
release, preserving lib/common.sh and scripts/common/validation.sh beside the script.

Environment overrides:
  ONE_CLICK_RUNTIME_DIR      Runtime dir, default: /var/run/cube-sandbox-one-click
  ONE_CLICK_LOG_DIR          Log dir, default: /var/log/cube-sandbox-one-click
  ONE_CLICK_MANUAL_PACKAGE_TAR
                             Package path if positional arg is omitted
  ONE_CLICK_SKIP_QUICKCHECK  Set to 1 to skip quickcheck after restart

Behavior:
  - backup current systemd-managed core binaries for the installed role
  - extract package and replace binaries
  - restart local systemd-managed core services
  - run quickcheck and print key status

For core binary updates only. Use install.sh for an internal-auth migration:
this package does not update CubeAPI, CubeProxy, OpsAgent or runtime scripts.
EOF
}

resolve_package_path() {
  local arg_path="${1:-}"
  if [[ -n "${arg_path}" ]]; then
    printf '%s\n' "${arg_path}"
    return 0
  fi
  if [[ -n "${ONE_CLICK_MANUAL_PACKAGE_TAR:-}" ]]; then
    printf '%s\n' "${ONE_CLICK_MANUAL_PACKAGE_TAR}"
    return 0
  fi

  local candidate
  for candidate in \
    "${PWD}"/cube-manual-update-*.tar.gz \
    "${SCRIPT_DIR}"/cube-manual-update-*.tar.gz
  do
    if [[ -f "${candidate}" ]]; then
      printf '%s\n' "${candidate}"
      return 0
    fi
  done
  return 1
}

restart_core_services() {
  local role="$1"
  local units=()
  local unit

  if [[ "${role}" == "compute" ]]; then
    units=(
      cube-sandbox-cubelet.service
      cube-sandbox-ops-agent.service
    )
  else
    units=(
      cube-sandbox-cubeops.service
      cube-sandbox-cubemaster.service
      cube-sandbox-cube-api.service
      cube-sandbox-cubelet.service
      cube-sandbox-ops-agent.service
    )
  fi

  for unit in "${units[@]}"; do
    log "restart ${unit}"
    systemctl restart "${unit}"
  done
}

main() {
  require_root
  require_cmd tar
  require_cmd install
  require_cmd curl
  require_cmd systemctl

  local package_tar
  package_tar="$(resolve_package_path "${1:-}")" || die "manual update package not specified"
  ensure_file "${package_tar}"

  local install_prefix="${CUBE_SANDBOX_INSTALL_ROOT}"
  local runtime_dir="${ONE_CLICK_RUNTIME_DIR:-/var/run/cube-sandbox-one-click}"
  local log_dir="${ONE_CLICK_LOG_DIR:-/var/log/cube-sandbox-one-click}"
  local backup_dir="${install_prefix}/.backup/manual-update-$(date +%Y%m%d-%H%M%S)"
  local runtime_env_file="${install_prefix}/.one-click.env"
  local role
  local work_dir
  work_dir="$(mktemp -d)"
  trap "rm -rf '${work_dir}'" EXIT

  ensure_dir "${install_prefix}"
  ensure_file "${runtime_env_file}"
  ensure_file "${install_prefix}/scripts/one-click/quickcheck.sh"
  load_env_file "${runtime_env_file}"
  role="$(one_click_deploy_role)"

  mkdir -p "${backup_dir}"
  log "backup current binaries to ${backup_dir}"
  if [[ "${role}" != "compute" ]]; then
    cp -a "${install_prefix}/CubeMaster/bin/cubemaster" "${backup_dir}/"
    cp -a "${install_prefix}/CubeMaster/bin/cubemastercli" "${backup_dir}/"
    cp -a "${install_prefix}/CubeOps/bin/cubeops" "${backup_dir}/"
    cp -a "${install_prefix}/CubeOps/bin/cubeopscli" "${backup_dir}/"
  fi
  cp -a "${install_prefix}/Cubelet/bin/cubelet" "${backup_dir}/"
  cp -a "${install_prefix}/Cubelet/bin/cubecli" "${backup_dir}/"
  if [[ -f "${install_prefix}/cube-vs/network/bin/cubevsmapdump" ]]; then
    cp -a "${install_prefix}/cube-vs/network/bin/cubevsmapdump" "${backup_dir}/"
  fi

  log "extract package ${package_tar}"
  tar -xzf "${package_tar}" -C "${work_dir}"

  if [[ "${role}" != "compute" ]]; then
    ensure_file "${work_dir}/cubemaster"
    ensure_file "${work_dir}/cubemastercli"
    ensure_file "${work_dir}/cubeops"
    ensure_file "${work_dir}/cubeopscli"
  fi
  ensure_file "${work_dir}/cubelet"
  ensure_file "${work_dir}/cubecli"
  ensure_file "${work_dir}/cubevsmapdump"

  log "replace binaries under ${install_prefix}"
  if [[ "${role}" != "compute" ]]; then
    install -m 0755 "${work_dir}/cubemaster" "${install_prefix}/CubeMaster/bin/cubemaster"
    install -m 0755 "${work_dir}/cubemastercli" "${install_prefix}/CubeMaster/bin/cubemastercli"
    install -m 0755 "${work_dir}/cubeops" "${install_prefix}/CubeOps/bin/cubeops"
    install -m 0755 "${work_dir}/cubeopscli" "${install_prefix}/CubeOps/bin/cubeopscli"
  fi
  install -m 0755 "${work_dir}/cubelet" "${install_prefix}/Cubelet/bin/cubelet"
  install -m 0755 "${work_dir}/cubecli" "${install_prefix}/Cubelet/bin/cubecli"
  install -d -m 0755 "${install_prefix}/cube-vs/network/bin"
  install -m 0755 "${work_dir}/cubevsmapdump" "${install_prefix}/cube-vs/network/bin/cubevsmapdump"
  ln -sf "${install_prefix}/cube-vs/network/bin/cubevsmapdump" /usr/local/bin/cubevsmapdump

  log "restart local systemd services"
  restart_core_services "${role}"

  if [[ "${ONE_CLICK_SKIP_QUICKCHECK:-0}" != "1" ]]; then
    ONE_CLICK_RUNTIME_DIR="${runtime_dir}" \
    ONE_CLICK_LOG_DIR="${log_dir}" \
      "${install_prefix}/scripts/one-click/quickcheck.sh"
  fi

  if [[ "${role}" != "compute" ]]; then
    log "node metadata after restart"
    internal_auth_curl CUBE_CONTROL_PLANE_TOKEN -fsS \
      http://127.0.0.1:3010/internal/v1/nodes || true
    printf '\n'
  fi

  log "manual update complete"
  log "backup dir: ${backup_dir}"
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi
# shellcheck source=./lib/common.sh
source "${SCRIPT_DIR}/lib/common.sh"
main "$@"
