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

# Live [cow.s3] header: optional indent, then the table name. Comments and
# in-line mentions do not count.
cubelet_s3_header_re() {
  printf '%s' '^[[:space:]]*\[plugins\."io\.cubelet\.internal\.v1\.storage"\.cow\.s3\]'
}

count_live_cubelet_s3_headers() {
  grep -Ec "$(cubelet_s3_header_re)" "${1}" || true
}

# write_cubelet_s3lvol_enable CONFIG_PATH 0|1
# Flip [cow.s3] enable from ONE_CLICK_ENABLE_S3LVOL. socket_path is left
# alone when already set. If the section is missing, insert it after
# cow.log / before images; if neither anchor exists, append at EOF.
# Pre-scan live (uncommented) headers only: never insert when a real
# [cow.s3] table already exists anywhere, so TOML does not gain a second table.
write_cubelet_s3lvol_enable() {
  local config_path="${1:-}"
  local flag="${2:-}"
  local enable_toml
  local header='[plugins."io.cubelet.internal.v1.storage".cow.s3]'
  local cow_log='[plugins."io.cubelet.internal.v1.storage".cow.log]'
  local images='[plugins."io.cubelet.internal.v1.images"]'
  local sock="/var/run/s3lvol.sock"
  local tmp
  local header_count
  local enable_in_section=0
  [[ -n "${config_path}" ]] || die "write_cubelet_s3lvol_enable requires a config path"
  [[ -f "${config_path}" ]] || die "required file not found: ${config_path}"
  case "${flag}" in
    0) enable_toml="false" ;;
    1) enable_toml="true" ;;
    *) die "write_cubelet_s3lvol_enable requires 0 or 1 (got: '${flag}')" ;;
  esac
  tmp="$(mktemp "${config_path}.XXXXXX")"
  if grep -Eq "$(cubelet_s3_header_re)" "${config_path}"; then
    awk -v enable_toml="${enable_toml}" -v header="${header}" -v sock="${sock}" '
      function is_table(line, name,    t) {
        t = line
        sub(/^[[:space:]]+/, "", t)
        return index(t, name) == 1
      }
      function flush_s3() {
        if (in_s3) {
          if (!found_enable) {
            print "    enable = " enable_toml
          }
          if (!found_socket) {
            print "    socket_path = \"" sock "\""
          }
          in_s3 = 0
        }
      }
      is_table($0, header) {
        in_s3 = 1
        print
        next
      }
      in_s3 && /^[[:space:]]*\[/ {
        flush_s3()
      }
      in_s3 && /^[[:space:]]*enable[[:space:]]*=/ {
        print "    enable = " enable_toml
        found_enable = 1
        next
      }
      in_s3 && /^[[:space:]]*socket_path[[:space:]]*=/ {
        found_socket = 1
        print
        next
      }
      { print }
      END { flush_s3() }
    ' "${config_path}" > "${tmp}"
  else
    awk -v enable_toml="${enable_toml}" -v header="${header}" \
        -v cow_log="${cow_log}" -v images="${images}" -v sock="${sock}" '
      function is_table(line, name,    t) {
        t = line
        sub(/^[[:space:]]+/, "", t)
        return index(t, name) == 1
      }
      function emit_section() {
        print "    " header
        print "    enable = " enable_toml
        print "    socket_path = \"" sock "\""
        print ""
        inserted = 1
      }
      is_table($0, cow_log) {
        in_log = 1
        print
        next
      }
      in_log && /^[[:space:]]*\[/ {
        in_log = 0
        if (!inserted) {
          emit_section()
        }
      }
      !inserted && is_table($0, images) {
        emit_section()
      }
      { print }
      END {
        if (!inserted) {
          emit_section()
        }
      }
    ' "${config_path}" > "${tmp}"
  fi
  header_count="$(count_live_cubelet_s3_headers "${tmp}")"
  if [[ "${header_count}" -ne 1 ]]; then
    rm -f "${tmp}"
    die "expected exactly one live ${header} (got ${header_count})"
  fi
  enable_in_section="$(awk -v header="${header}" -v enable_toml="${enable_toml}" '
    function is_table(line, name,    t) {
      t = line
      sub(/^[[:space:]]+/, "", t)
      return index(t, name) == 1
    }
    is_table($0, header) { in_s3 = 1; next }
    in_s3 && /^[[:space:]]*\[/ { in_s3 = 0 }
    in_s3 && $0 ~ ("^[[:space:]]*enable[[:space:]]*=[[:space:]]*" enable_toml "[[:space:]]*$") {
      found = 1
    }
    END { print found + 0 }
  ' "${tmp}")"
  if [[ "${enable_in_section}" -ne 1 ]]; then
    rm -f "${tmp}"
    die "failed to set ${header} enable = ${enable_toml}"
  fi
  mv -f "${tmp}" "${config_path}"
  log "updated cubelet cow.s3 enable=${enable_toml}"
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

# write_cubelet_cubestor_config CONFIG_PATH LOCAL_DIR SHARED_DIR CLI_PATH SOCKET_PATH [0|1] [CONFIG_FILE] [COMMAND_TIMEOUT_MS] [SYNC_TIMEOUT_MS] [VERIFY_CRC]
# Keep [cow.cubestor] aligned with the installed layout and the one-click switch.
# scripts/systemd/cubestor-mount.sh configures cubestor too, but a package upgrade replaces
# config.toml wholesale, so every Cubelet start must re-apply the desired state
# from .one-click.env exactly like cow.jfs does. An empty SHARED_DIR is left
# empty on purpose: Cubelet then resolves <data_path>/cubestor/share itself.
# CONFIG_FILE is the cubestor.conf shared by cubestord and cubestorcli; it is
# what lets Cubelet's CLI calls omit --unix/--local-dir/--shared-dir.
# An empty COMMAND_TIMEOUT_MS / SYNC_TIMEOUT_MS / VERIFY_CRC leaves the existing
# keys alone, so Cubelet keeps its own defaults instead of being pinned to an
# empty value.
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
  local enable_toml verify_crc_toml=""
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
    -v verify_crc_toml="${verify_crc_toml}" '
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
  { print }
  END { flush_block() }
  ' "${config_path}" > "${tmp}"
  mv -f "${tmp}" "${config_path}"
  log "updated Cubelet cow.cubestor enable=${enable_toml} local=${local_dir} verify_crc=${verify_crc_toml:-unchanged}"
}

# Live [images] header for artifact path keys. Comments do not count.
cubelet_images_header_re() {
  printf '%s' '^[[:space:]]*\[plugins\."io\.cubelet\.internal\.v1\.images"\]'
}

# _cubelet_assert_abs_env_path NAME VALUE
_cubelet_assert_abs_env_path() {
  local name="${1:-}"
  local value="${2:-}"
  [[ -n "${value}" ]] || return 0
  [[ "${value}" == /* ]] || die "${name} must be an absolute path (got: '${value}')"
  # Unquoted forms: *\"* / *\\* match a bare quote or a single backslash.
  # Quoted *'\"'* / *'\\'*) only match the two-character sequences \" and \\.
  case "${value}" in
    *$'\n'*|*$'\r'*|*\\*|*\"*)
      die "${name} must not contain quotes, backslashes, or newlines"
      ;;
  esac
}

# write_cubelet_image_base_path CONFIG_PATH IMAGE_BASE_PATH
# Rewrite image_base_path under the images plugin. Empty is a no-op.
# Non-empty values must be absolute and the key must already exist (shipped as "").
# Install/upgrade only. shared_kernel_path is intentionally not exposed.
write_cubelet_image_base_path() {
  local config_path="${1:-}"
  local image_base_path="${2:-}"
  local header='[plugins."io.cubelet.internal.v1.images"]'
  local tmp
  [[ -n "${config_path}" ]] || die "write_cubelet_image_base_path requires a config path"
  [[ -f "${config_path}" ]] || die "required file not found: ${config_path}"
  if [[ -L "${config_path}" ]]; then
    die "refusing to patch a symlink target: ${config_path} -> $(readlink "${config_path}")"
  fi
  [[ -n "${image_base_path}" ]] || return 0
  _cubelet_assert_abs_env_path "CUBE_IMAGE_BASE_PATH" "${image_base_path}"
  grep -Eq "$(cubelet_images_header_re)" "${config_path}" \
    || die "Cubelet config is missing ${header}"

  tmp="$(mktemp "${config_path}.XXXXXX")"
  awk -v header="${header}" -v image_base_path="${image_base_path}" '
    function is_table(line, name,    t) {
      t = line
      sub(/^[[:space:]]+/, "", t)
      return index(t, name) == 1
    }
    is_table($0, header) { in_images = 1; print; next }
    in_images && /^[[:space:]]*\[/ { in_images = 0 }
    in_images && /^[[:space:]]*image_base_path[[:space:]]*=/ {
      print "    image_base_path = \"" image_base_path "\""
      saw_image = 1
      next
    }
    { print }
    END { if (!saw_image) exit 2 }
  ' "${config_path}" > "${tmp}" || {
    rm -f "${tmp}"
    die "failed to patch image_base_path in ${config_path} (key must already exist under ${header})"
  }
  grep -Fq "    image_base_path = \"${image_base_path}\"" "${tmp}" \
    || { rm -f "${tmp}"; die "failed to set image_base_path=${image_base_path}"; }
  mv -f "${tmp}" "${config_path}"
  log "updated cubelet image_base_path=${image_base_path}"
}
