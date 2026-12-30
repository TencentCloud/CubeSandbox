# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Shared Cubelet config.toml helpers. Sourced by callers that already define
# log() and die().

if [[ "${ONE_CLICK_CUBELET_CONFIG_LIB_LOADED:-0}" == "1" ]]; then
  return 0
fi
ONE_CLICK_CUBELET_CONFIG_LIB_LOADED=1

if ! type die >/dev/null 2>&1; then
  die() {
    echo "[cubelet-config] ERROR: $*" >&2
    exit 1
  }
fi

if ! type log >/dev/null 2>&1; then
  log() {
    echo "[cubelet-config] $*" >&2
  }
fi

# write_cubelet_cubeops_addr CONFIG_PATH ADDR
# Warehouse downloads use the same CubeOps as node register/heartbeat.
# ADDR may omit a scheme; http:// is added when missing.
write_cubelet_cubeops_addr() {
  local config_path="${1:-}"
  local addr="${2:-}"
  [[ -n "${config_path}" ]] || die "write_cubelet_cubeops_addr requires a config path"
  [[ -n "${addr}" ]] || die "write_cubelet_cubeops_addr requires an address"
  [[ -f "${config_path}" ]] || die "required file not found: ${config_path}"
  if [[ "${addr}" != http://* && "${addr}" != https://* ]]; then
    addr="http://${addr}"
  fi
  if grep -Eq '^[[:space:]]*cubeops_addr[[:space:]]*=' "${config_path}"; then
    sed -i -e "s#^[[:space:]]*cubeops_addr[[:space:]]*=.*#    cubeops_addr = \"${addr}\"#" "${config_path}"
  else
    sed -i -e "/node_status_update_frequency/a\\    cubeops_addr = \"${addr}\"" "${config_path}"
  fi
  log "updated cubelet cubeops_addr=${addr}"
}

# write_cubelet_jfs_config CONFIG_PATH MOUNT_PATH ROOT CACHE_DIR [0|1]
# Enable the shared JuiceFS backend and keep its paths aligned with the mount
# service. The section is part of current Cubelet configs; refusing a missing
# section avoids silently appending it under the wrong TOML parent.
write_cubelet_jfs_config() {
  local config_path="${1:-}"
  local mount_path="${2:-}"
  local root="${3:-}"
  local cache_dir="${4:-}"
  local flag="${5:-1}"
  local enable_toml
  local header='[plugins."io.cubelet.internal.v1.storage".cow.jfs]'
  local tmp
  [[ -f "${config_path}" ]] || die "required file not found: ${config_path}"
  [[ -n "${mount_path}" && -n "${root}" && -n "${cache_dir}" ]] \
    || die "write_cubelet_jfs_config requires mount_path, root and cache_dir"
  case "${flag}" in
    0) enable_toml=false ;;
    1) enable_toml=true ;;
    *) die "write_cubelet_jfs_config enable must be 0 or 1" ;;
  esac
  for value in "${mount_path}" "${root}" "${cache_dir}"; do
    [[ "${value}" != *$'\n'* && "${value}" != *'"'* ]] \
      || die "invalid newline or quote in JuiceFS path/root"
  done
  grep -Fq "${header}" "${config_path}" \
    || die "Cubelet config is missing ${header}"
  tmp="$(mktemp "${config_path}.XXXXXX")"
  awk -v header="${header}" -v enable_toml="${enable_toml}" -v mount_path="${mount_path}" \
      -v root="${root}" -v cache_dir="${cache_dir}" '
    function is_table(line, name, t) {
      t = line
      sub(/^[[:space:]]+/, "", t)
      return t == name
    }
    function emit_missing() {
      if (!seen_enable) print "    enable = " enable_toml
      if (!seen_mount) print "    mount_path = \"" mount_path "\""
      if (!seen_root) print "    root = \"" root "\""
      if (!seen_cache) print "    cache_dir = \"" cache_dir "\""
    }
    is_table($0, header) { in_jfs = 1; print; next }
    in_jfs && /^[[:space:]]*\[/ { emit_missing(); in_jfs = 0 }
    in_jfs && /^[[:space:]]*enable[[:space:]]*=/ {
      print "    enable = " enable_toml; seen_enable = 1; next
    }
    in_jfs && /^[[:space:]]*mount_path[[:space:]]*=/ {
      print "    mount_path = \"" mount_path "\""; seen_mount = 1; next
    }
    in_jfs && /^[[:space:]]*root[[:space:]]*=/ {
      print "    root = \"" root "\""; seen_root = 1; next
    }
    in_jfs && /^[[:space:]]*#?[[:space:]]*cache_dir[[:space:]]*=/ {
      print "    cache_dir = \"" cache_dir "\""; seen_cache = 1; next
    }
    { print }
    END { if (in_jfs) emit_missing() }
  ' "${config_path}" > "${tmp}"
  mv -f "${tmp}" "${config_path}"
  log "updated Cubelet cow.jfs enable=${enable_toml} at ${mount_path}"
}

# write_cubelet_cubestor_config CONFIG_PATH LOCAL_DIR SHARED_DIR CLI_PATH SOCKET_PATH [0|1] [CONFIG_FILE] [COMMAND_TIMEOUT_MS] [SYNC_TIMEOUT_MS] [VERIFY_CRC] [MEMORY_DEVICE_IDLE_TTL]
# Keep [cow.cubestor] aligned with the installed layout and the one-click switch.
# scripts/systemd/cubestor-mount.sh configures cubestor too, but a package upgrade replaces
# config.toml wholesale, so every Cubelet start must re-apply the desired state
# from .one-click.env exactly like cow.jfs does. An empty SHARED_DIR is left
# empty on purpose: Cubelet then resolves <data_path>/cubestor/share itself.
# CONFIG_FILE is the cubestor.conf shared by cubestord and cubestorcli; it is
# what lets Cubelet's CLI calls omit --unix/--local-dir/--shared-dir.
# An empty COMMAND_TIMEOUT_MS / SYNC_TIMEOUT_MS / VERIFY_CRC /
# MEMORY_DEVICE_IDLE_TTL leaves the existing keys alone, so Cubelet keeps its
# own defaults instead of being pinned to an empty value.
write_cubelet_cubestor_config() {
  local config_path="${1:-}"
  local local_dir="${2:-}"
  local shared_dir="${3:-}"
  local cli_path="${4:-}"
  local socket_path="${5:-}"
  local flag="${6:-0}"
  local cubestor_conf="${7:-}"
  local command_timeout_ms="${8:-}"
  local sync_timeout_ms="${9:-}"
  local verify_crc_raw="${10:-}"
  local memory_device_idle_ttl_raw="${11:-}"
  local enable_toml verify_crc_toml="" memory_device_idle_ttl=""
  local header='[plugins."io.cubelet.internal.v1.storage".cow.cubestor]'
  local tmp
  [[ -f "${config_path}" ]] || die "required file not found: ${config_path}"
  [[ -n "${local_dir}" && -n "${cli_path}" && -n "${socket_path}" ]] \
    || die "write_cubelet_cubestor_config requires local_dir, cubestorcli_path and socket_path"
  case "${flag}" in
    0) enable_toml=false ;;
    1) enable_toml=true ;;
    *) die "write_cubelet_cubestor_config enable must be 0 or 1 (got: '${flag}')" ;;
  esac
  case "${verify_crc_raw}" in
    "") verify_crc_toml="" ;;
    true|TRUE|1|yes|YES|on|ON) verify_crc_toml=true ;;
    false|FALSE|0|no|NO|off|OFF) verify_crc_toml=false ;;
    *) die "write_cubelet_cubestor_config verify_crc must be true/false/1/0 (got: '${verify_crc_raw}')" ;;
  esac
  if [[ -n "${memory_device_idle_ttl_raw}" ]]; then
    [[ "${memory_device_idle_ttl_raw}" =~ ^[0-9]+$ ]] \
      || die "write_cubelet_cubestor_config memory_device_idle_ttl must be a non-negative integer (got: '${memory_device_idle_ttl_raw}')"
    memory_device_idle_ttl="${memory_device_idle_ttl_raw#"${memory_device_idle_ttl_raw%%[!0]*}"}"
    memory_device_idle_ttl="${memory_device_idle_ttl:-0}"
    if (( ${#memory_device_idle_ttl} > 10 || 10#${memory_device_idle_ttl} > 4294967295 )); then
      die "write_cubelet_cubestor_config memory_device_idle_ttl must be <= 4294967295 (got: '${memory_device_idle_ttl_raw}')"
    fi
  fi
  for value in "${local_dir}" "${shared_dir}" "${cli_path}" "${socket_path}" "${cubestor_conf}"; do
    [[ "${value}" != *$'\n'* && "${value}" != *'"'* ]] \
      || die "invalid newline or quote in Cubestor path"
  done
  grep -Fq "${header}" "${config_path}" \
    || die "Cubelet config is missing ${header}"
  tmp="$(mktemp "${config_path}.XXXXXX")"
  awk -v header="${header}" -v enable_toml="${enable_toml}" \
    -v local_dir="${local_dir}" -v shared_dir="${shared_dir}" \
    -v cli_path="${cli_path}" -v socket_path="${socket_path}" \
    -v cubestor_conf="${cubestor_conf}" \
    -v command_timeout_ms="${command_timeout_ms}" \
    -v sync_timeout_ms="${sync_timeout_ms}" \
    -v verify_crc_toml="${verify_crc_toml}" \
    -v memory_device_idle_ttl="${memory_device_idle_ttl}" '
  function is_table(line, name, t) {
    t = line
    sub(/^[[:space:]]+/, "", t)
    return t == name
  }
  # emit_missing appends keys the block never had. flush_block appends any
  # unseen keys when leaving [cow.cubestor] at the next table header or EOF.
  function emit_missing() {
    if (!seen_enable) print "    enable = " enable_toml
    if (!seen_cli) print "    cubestorcli_path = \"" cli_path "\""
    if (!seen_socket) print "    socket_path = \"" socket_path "\""
    if (!seen_local) print "    local_dir = \"" local_dir "\""
    if (!seen_shared) print "    shared_dir = \"" shared_dir "\""
    if (!seen_conf && cubestor_conf != "") print "    config_path = \"" cubestor_conf "\""
  }
  function flush_block() {
    if (in_cubestor) {
      emit_missing()
      if (!seen_cmd_timeout && command_timeout_ms != "") print "    command_timeout_ms = " command_timeout_ms
      if (!seen_sync_timeout && sync_timeout_ms != "") print "    sync_timeout_ms = " sync_timeout_ms
      if (!seen_verify_crc && verify_crc_toml != "") print "    verify_crc = " verify_crc_toml
      if (!seen_mem_idle_ttl && memory_device_idle_ttl != "") print "    memory_device_idle_ttl = " memory_device_idle_ttl
      in_cubestor = 0
    }
  }
  is_table($0, header) { in_cubestor = 1; print; next }
  in_cubestor && /^[[:space:]]*\[/ { flush_block() }
  in_cubestor && /^[[:space:]]*enable[[:space:]]*=/ {
    print "    enable = " enable_toml; seen_enable = 1; next
  }
  in_cubestor && /^[[:space:]]*cubestorcli_path[[:space:]]*=/ {
    print "    cubestorcli_path = \"" cli_path "\""; seen_cli = 1; next
  }
  in_cubestor && /^[[:space:]]*socket_path[[:space:]]*=/ {
    print "    socket_path = \"" socket_path "\""; seen_socket = 1; next
  }
  in_cubestor && /^[[:space:]]*local_dir[[:space:]]*=/ {
    print "    local_dir = \"" local_dir "\""; seen_local = 1; next
  }
  in_cubestor && /^[[:space:]]*shared_dir[[:space:]]*=/ {
    print "    shared_dir = \"" shared_dir "\""; seen_shared = 1; next
  }
  in_cubestor && /^[[:space:]]*config_path[[:space:]]*=/ {
    if (cubestor_conf != "") {
      print "    config_path = \"" cubestor_conf "\""; seen_conf = 1
    }
    next
  }
  # Timeout keys are rewritten only when a value was supplied; otherwise the
  # existing line (already the Cubelet default) is preserved unchanged.
  in_cubestor && /^[[:space:]]*command_timeout_ms[[:space:]]*=/ {
    if (command_timeout_ms != "") print "    command_timeout_ms = " command_timeout_ms
    else print
    seen_cmd_timeout = 1; next
  }
  in_cubestor && /^[[:space:]]*sync_timeout_ms[[:space:]]*=/ {
    if (sync_timeout_ms != "") print "    sync_timeout_ms = " sync_timeout_ms
    else print
    seen_sync_timeout = 1; next
  }
  in_cubestor && /^[[:space:]]*verify_crc[[:space:]]*=/ {
    if (verify_crc_toml != "") print "    verify_crc = " verify_crc_toml
    else print
    seen_verify_crc = 1; next
  }
  in_cubestor && /^[[:space:]]*memory_device_idle_ttl[[:space:]]*=/ {
    if (memory_device_idle_ttl != "") print "    memory_device_idle_ttl = " memory_device_idle_ttl
    else print
    seen_mem_idle_ttl = 1; next
  }
  { print }
  END { flush_block() }
  ' "${config_path}" > "${tmp}"
  mv -f "${tmp}" "${config_path}"
  log "updated Cubelet cow.cubestor enable=${enable_toml} local=${local_dir} verify_crc=${verify_crc_toml:-unchanged} memory_device_idle_ttl=${memory_device_idle_ttl:-unchanged}"
}
