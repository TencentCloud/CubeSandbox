#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Shared Docker LSM (AppArmor / SELinux) detection and --security-opt builder
# for one-click JuiceFS mount containers (cubestor-mount.sh, cube-jfs-mount.sh)
# and prerequisite checks (scripts/cubestor/check.sh).

DOCKER_LSM_APPARMOR_ENABLED_PATH="${DOCKER_LSM_APPARMOR_ENABLED_PATH:-/sys/module/apparmor/parameters/enabled}"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${DOCKER_LSM_SELINUX_ENFORCE_PATH:-/sys/fs/selinux/enforce}"
DOCKER_LSM_INFO_TIMEOUT_SECS="${DOCKER_LSM_INFO_TIMEOUT_SECS:-3}"
# shellcheck disable=SC2034 # consumed by callers via "${DOCKER_LSM_SECURITY_OPTS[@]}"
DOCKER_LSM_SECURITY_OPTS=()

_docker_lsm_log() {
  if declare -F log >/dev/null 2>&1; then
    log "$*"
  else
    printf '[docker-lsm] %s\n' "$*"
  fi
}

# Query Docker's reported SecurityOptions (e.g. "[name=apparmor name=seccomp...]")
# with a short timeout. Prints the string and returns 0 on success; returns 1
# when docker is missing, fails, times out, or produces empty output.
docker_lsm_query_security_options() {
  local out=""
  command -v docker >/dev/null 2>&1 || return 1
  if command -v timeout >/dev/null 2>&1; then
    out="$(timeout "${DOCKER_LSM_INFO_TIMEOUT_SECS}" docker info --format '{{.SecurityOptions}}' 2>/dev/null)" || return 1
  else
    out="$(docker info --format '{{.SecurityOptions}}' 2>/dev/null)" || return 1
  fi
  [[ -n "${out}" ]] || return 1
  printf '%s\n' "${out}"
}

# Return 0 when the host kernel reports AppArmor enabled via sysfs.
# Used only as an advisory hint in preflight checks when dockerd cannot be queried.
docker_lsm_host_apparmor_enabled() {
  local enabled=""
  if [[ -r "${DOCKER_LSM_APPARMOR_ENABLED_PATH}" ]]; then
    read -r enabled < "${DOCKER_LSM_APPARMOR_ENABLED_PATH}" 2>/dev/null || true
  fi
  [[ "${enabled}" == "Y" ]]
}

# Return 0 when the host kernel has SELinux in enforcing mode (enforce == 1).
docker_lsm_host_selinux_enforcing() {
  local enforce=""
  if [[ -r "${DOCKER_LSM_SELINUX_ENFORCE_PATH}" ]]; then
    read -r enforce < "${DOCKER_LSM_SELINUX_ENFORCE_PATH}" 2>/dev/null || true
    [[ "${enforce}" == "1" ]]
    return $?
  fi
  if [[ "${DOCKER_LSM_SELINUX_ENFORCE_PATH}" == "/sys/fs/selinux/enforce" ]] \
      && command -v getenforce >/dev/null 2>&1; then
    [[ "$(getenforce 2>/dev/null || true)" == "Enforcing" ]]
    return $?
  fi
  return 1
}

# Populate DOCKER_LSM_SECURITY_OPTS for a JuiceFS FUSE mount container and log
# any applied relaxation or LSM warnings.
#
# - Docker explicitly reports name=apparmor -> add --security-opt apparmor=unconfined
#   (Docker's default docker-default profile denies mount(2) for FUSE) and log.
# - Docker reports name=selinux AND host SELinux is enforcing -> warn only
#   (do not disable container SELinux label isolation automatically).
# - Docker query fails or times out -> warn and fail closed (no relaxation).
docker_lsm_build_fuse_security_opts() {
  local container_desc="$1"
  local secopts=""

  DOCKER_LSM_SECURITY_OPTS=()

  if ! secopts="$(docker_lsm_query_security_options)"; then
    _docker_lsm_log "WARNING: failed to query Docker SecurityOptions within ${DOCKER_LSM_INFO_TIMEOUT_SECS}s; keeping Docker default LSM confinement for ${container_desc}"
    return 0
  fi

  if [[ "${secopts}" == *"name=apparmor"* ]]; then
    DOCKER_LSM_SECURITY_OPTS+=(--security-opt "apparmor=unconfined")
    _docker_lsm_log "Docker reports AppArmor enabled; starting ${container_desc} with --security-opt apparmor=unconfined so FUSE mount(2) is permitted (relaxes this container's AppArmor profile only)"
  fi

  if [[ "${secopts}" == *"name=selinux"* ]] && docker_lsm_host_selinux_enforcing; then
    _docker_lsm_log "WARNING: Docker reports SELinux enabled and host SELinux is enforcing; keeping default container SELinux labels for ${container_desc} (check audit/AVC logs if FUSE mount or bind-mount access is denied)"
  fi
}
