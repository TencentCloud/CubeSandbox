#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Big Pod / Installer per-component entrypoint (REV3.1).
# Env:
#   CUBE_COMPONENT  cubelet|cube-shim|cube-kernel|cube-guest|cube-agent
#   CUBE_ROLE       install|run
#     install — artifact-only components on cube-node-installer Pod: stage + pause
#     run     — cubelet on Big Pod: self-stage then start the process
#   IMAGE_ROOT      default /opt/cube-image
#   TOOLBOX_ROOT    default /usr/local/services/cubetoolbox
set -euo pipefail

IMAGE_ROOT="${IMAGE_ROOT:-/opt/cube-image}"
TOOLBOX_ROOT="${TOOLBOX_ROOT:-/usr/local/services/cubetoolbox}"
COMPONENT_VERSIONS_ROOT="${COMPONENT_VERSIONS_ROOT:-/data/cubelet/root/component_versions}"
CUBE_COMPONENT="${CUBE_COMPONENT:-}"
CUBE_ROLE="${CUBE_ROLE:-install}"
CUBE_PID_DIR="${CUBE_PID_DIR:-/run/cube-node}"
STATE_DIR="${STATE_DIR:-/var/lib/cube-node-bootstrap}"

log() { printf '[cube-component:%s:%s] %s\n' "${CUBE_COMPONENT:-?}" "${CUBE_ROLE}" "$*"; }
fail() { printf '[cube-component:%s:%s] ERROR: %s\n' "${CUBE_COMPONENT:-?}" "${CUBE_ROLE}" "$*" >&2; exit 1; }

# Components staged into COMPONENT_VERSIONS_ROOT before toolbox replace.
is_inventory_component() {
  case "$1" in
    cube-shim|cube-kernel|cube-guest|cube-agent) return 0 ;;
    *) return 1 ;;
  esac
}

# Read "version" under a nested JSON object key (no jq).
json_object_version() {
  local file="$1" key="$2"
  local collapsed
  [[ -f "${file}" ]] || return 0
  collapsed="$(tr '\n' ' ' < "${file}" 2>/dev/null || true)"
  [[ -n "${collapsed}" ]] || return 0
  printf '%s' "${collapsed}" | sed -n \
    "s/.*\"${key}\"[[:space:]]*:[[:space:]]*{[^}]*\"version\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" \
    | head -n1
}

# Prefer version.json, else single-line version file. Empty means fail upstream.
resolve_component_version() {
  local src="$1"
  local component="$2"
  local json="${src}/version.json"
  local ver="" key

  if [[ -f "${json}" ]]; then
    case "${component}" in
      cube-shim)
        for key in containerd-shim-cube-rs cube-runtime; do
          ver="$(json_object_version "${json}" "${key}")"
          [[ -n "${ver}" ]] && break
        done
        ;;
      cube-kernel)
        ;;
      cube-guest)
        ver="$(json_object_version "${json}" "guest-image")"
        ;;
      cube-agent)
        ver="$(json_object_version "${json}" "cube-agent")"
        ;;
    esac
  fi

  if [[ -z "${ver}" && -f "${src}/version" ]]; then
    ver="$(tr -d '[:space:]' < "${src}/version" 2>/dev/null || true)"
  fi

  ver="$(printf '%s' "${ver}" | tr -d '[:space:]')"
  case "${ver}" in
    ""|unknown|UNKNOWN) return 0 ;;
  esac
  if [[ "${ver}" == */* || "${ver}" == *..* ]]; then
    return 0
  fi
  printf '%s\n' "${ver}"
}

# Copy src into COMPONENT_VERSIONS_ROOT/<rel>/<version>/ (skip if present).
inventory_component_version() {
  local src="$1"
  local rel="$2"
  local ver dst parent
  ver="$(resolve_component_version "${src}" "${CUBE_COMPONENT}")"
  [[ -n "${ver}" ]] || fail "cannot resolve version for ${CUBE_COMPONENT} under ${src} (need version.json or version; unknown forbidden)"
  dst="${COMPONENT_VERSIONS_ROOT}/${rel}/${ver}"
  if [[ -d "${dst}" ]]; then
    log "inventory skip (exists): ${dst}"
    return 0
  fi
  parent="$(dirname "${dst}")"
  mkdir -p "${parent}"
  log "inventory ${src} -> ${dst}"
  atomic_replace_dir "${src}" "${dst}"
}

file_sha256_hex() {
  local path="$1"
  local digest=""
  [[ -f "${path}" ]] || return 1
  if command -v sha256sum >/dev/null 2>&1; then
    digest="$(sha256sum -- "${path}" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    digest="$(shasum -a 256 -- "${path}" | awk '{print $1}')"
  else
    return 1
  fi
  [[ -n "${digest}" ]] || return 1
  printf '%s\n' "${digest}"
}

# Inventory each present kernel variant by content short-hash.
inventory_kernel_content_variants() {
  local src="$1"
  local rel="$2"
  local file variant digest short_key dst tmp parent

  [[ -d "${src}" ]] || fail "kernel image bypass missing: ${src}"

  for variant in bm pvm; do
    file="${src}/vmlinux-${variant}"
    [[ -f "${file}" ]] || continue
    digest="$(file_sha256_hex "${file}")" || fail "cannot hash ${file}"
    short_key="sha256-${digest:0:12}"
    dst="${COMPONENT_VERSIONS_ROOT}/${rel}/${short_key}"
    if [[ -d "${dst}" ]]; then
      log "inventory skip (exists): ${dst}"
      continue
    fi
    parent="$(dirname "${dst}")"
    mkdir -p "${parent}"
    tmp="${dst}.new.$$"
    rm -rf "${tmp}"
    mkdir -p "${tmp}"
    cp -a "${file}" "${tmp}/vmlinux-${variant}"
    ln -sfn "vmlinux-${variant}" "${tmp}/vmlinux"
    printf '%s\n' "${variant}" > "${tmp}/variant"
    printf 'sha256:%s\n' "${digest}" > "${tmp}/version"
    if [[ -e "${dst}" ]]; then
      rm -rf "${tmp}"
      log "inventory skip (race exists): ${dst}"
      continue
    fi
    mv "${tmp}" "${dst}"
    log "inventory kernel ${variant} -> ${dst}"
  done
  if [[ ! -f "${src}/vmlinux-bm" && ! -f "${src}/vmlinux-pvm" ]]; then
    fail "cube-kernel inventory requires vmlinux-bm and/or vmlinux-pvm under ${src}"
  fi
}

apply_effective_pvm_from_state() {
  local path="${STATE_DIR}/effective-pvm"
  local val
  [[ -f "${path}" ]] || return 0
  val="$(tr -d '[:space:]' < "${path}" 2>/dev/null || true)"
  case "${val}" in
    0|1)
      CUBE_PVM_ENABLE="${val}"
      export CUBE_PVM_ENABLE
      log "CUBE_PVM_ENABLE overridden from ${path}=${val}"
      ;;
  esac
}

component_relpath() {
  case "$1" in
    cubelet) echo "Cubelet" ;;
    cube-shim) echo "cube-shim" ;;
    cube-kernel) echo "cube-kernel-scf" ;;
    cube-guest) echo "cube-image" ;;
    cube-agent) echo "cube-agent" ;;
    *) fail "unknown CUBE_COMPONENT=$1" ;;
  esac
}

component_sentinel() {
  case "$1" in
    cubelet) echo "${TOOLBOX_ROOT}/.staged-cubelet" ;;
    cube-shim) echo "${TOOLBOX_ROOT}/.staged-cube-shim" ;;
    cube-kernel) echo "${TOOLBOX_ROOT}/.staged-cube-kernel" ;;
    cube-guest) echo "${TOOLBOX_ROOT}/.staged-cube-guest" ;;
    cube-agent) echo "${TOOLBOX_ROOT}/.staged-cube-agent" ;;
    *) fail "unknown CUBE_COMPONENT=$1" ;;
  esac
}

wait_sentinel() {
  local path="$1"
  local name="$2"
  local i
  for i in $(seq 1 300); do
    if [[ -f "${path}" ]]; then
      log "sentinel ready: ${name} (${path})"
      return 0
    fi
    sleep 1
  done
  fail "timeout waiting for sentinel ${name} at ${path}"
}

# Absolute mountpoints at dst or under it (from this mount namespace).
# mountinfo field 5 is the mountpoint; optional fields follow mount options.
list_mounts_under() {
  local dst="$1"
  local canon=""
  canon="$(readlink -f "${dst}" 2>/dev/null || true)"
  [[ -n "${canon}" ]] || return 0
  awk -v p="${canon}" '
    {
      mp = $5
      gsub(/\\040/, " ", mp)
      gsub(/\\011/, "\t", mp)
      gsub(/\\012/, "\n", mp)
      gsub(/\\134/, "\\", mp)
      if (mp == p || index(mp, p "/") == 1) print mp
    }
  ' /proc/self/mountinfo
}

path_is_exact_mount() {
  local path="$1"
  local m
  for m in "${_CUBE_PRESERVE_MOUNTS[@]}"; do
    [[ "${path}" == "${m}" ]] && return 0
  done
  return 1
}

# True when path is a preserved mount or an ancestor directory of one.
# Never unlink/rename these: kubelet file binds follow the dentry.
path_is_mount_or_ancestor() {
  local path="$1"
  local m
  for m in "${_CUBE_PRESERVE_MOUNTS[@]}"; do
    [[ "${path}" == "${m}" || "${m}" == "${path}"/* ]] && return 0
  done
  return 1
}

# Overlay src onto dst without renaming dst (keeps bind mounts on live paths).
overlay_dir_preserving_mounts() {
  local src="$1"
  local dst="$2"
  local rel path_src path_dst

  while IFS= read -r -d '' rel; do
    rel="${rel#./}"
    [[ -n "${rel}" ]] || continue
    path_src="${src}/${rel}"
    path_dst="${dst}/${rel}"
    if path_is_exact_mount "${path_dst}"; then
      continue
    fi
    if [[ -d "${path_src}" && ! -L "${path_src}" ]]; then
      mkdir -p "${path_dst}"
      chmod --reference="${path_src}" "${path_dst}" 2>/dev/null || true
      continue
    fi
    mkdir -p "$(dirname "${path_dst}")"
    cp -a "${path_src}" "${path_dst}"
  done < <(cd "${src}" && find . -mindepth 1 -print0)

  while IFS= read -r -d '' rel; do
    rel="${rel#./}"
    [[ -n "${rel}" ]] || continue
    path_dst="${dst}/${rel}"
    path_src="${src}/${rel}"
    [[ -e "${path_dst}" || -L "${path_dst}" ]] || continue
    if path_is_mount_or_ancestor "${path_dst}"; then
      continue
    fi
    if [[ -e "${path_src}" || -L "${path_src}" ]]; then
      continue
    fi
    rm -rf "${path_dst}"
  done < <(cd "${dst}" && find . -mindepth 1 -depth -print0)
}

# Promote a staged tree into place without rm -rf of the live directory.
# Rename-aside then rename-in leaves a brief ENOENT window; we keep a
# ".staging-<component>" marker for the whole window so the collector marks
# inventory_incomplete (and Master will not hard-delete). Requires src/dst on
# the same filesystem.
#
# If kubelet (or anything else) has bind-mounted files under dst — typically
# Cubelet/plugin/volume-s3.conf / volume-cos.conf — renaming dst would move
# those mounts onto Cubelet.legacy.* and rm -rf would EBUSY, while the new
# tree would lose the Secret. Overlay in place instead and skip mountpoints.
atomic_replace_dir() {
  local src="$1"
  local dst="$2"
  local parent new legacy recovered="" canon=""
  local -a _CUBE_PRESERVE_MOUNTS=()
  parent="$(dirname "${dst}")"
  mkdir -p "${parent}"

  # Crash recovery first: dst missing after rename-aside — restore newest legacy.
  if [[ ! -e "${dst}" ]]; then
    recovered="$(ls -1dt "${dst}.legacy."* 2>/dev/null | head -n1 || true)"
    if [[ -n "${recovered}" && -d "${recovered}" ]]; then
      log "recovering ${dst} from ${recovered}"
      mv "${recovered}" "${dst}" || fail "cannot restore ${dst} from ${recovered}"
    fi
  fi

  # Drop remaining orphans from prior crashed stages (same component is not concurrent).
  rm -rf "${dst}.new."* "${dst}.legacy."* 2>/dev/null || true

  new="${dst}.new.$$"
  legacy="${dst}.legacy.$$"
  rm -rf "${new}" "${legacy}"
  cp -a "${src}" "${new}"
  if [[ ! -e "${dst}" ]]; then
    mv "${new}" "${dst}"
    return 0
  fi

  mapfile -t _CUBE_PRESERVE_MOUNTS < <(list_mounts_under "${dst}")
  if ((${#_CUBE_PRESERVE_MOUNTS[@]} > 0)); then
    canon="$(readlink -f "${dst}" 2>/dev/null || printf '%s' "${dst}")"
    if path_is_exact_mount "${canon}"; then
      rm -rf "${new}"
      fail "cannot replace ${dst}: destination is a mount point"
    fi
    log "preserving ${#_CUBE_PRESERVE_MOUNTS[@]} bind mount(s) under ${dst}; overlay instead of rename-aside"
    overlay_dir_preserving_mounts "${new}" "${dst}"
    rm -rf "${new}"
    return 0
  fi

  if mv -T "${dst}" "${legacy}" 2>/dev/null || mv "${dst}" "${legacy}"; then
    if mv -T "${new}" "${dst}" 2>/dev/null || mv "${new}" "${dst}"; then
      rm -rf "${legacy}"
      return 0
    fi
    mv -T "${legacy}" "${dst}" 2>/dev/null || mv "${legacy}" "${dst}" || true
    rm -rf "${new}"
    fail "failed to promote staged tree into ${dst}"
  fi
  fail "cannot replace ${dst} (rename-aside failed)"
}

# Return vmlinux-bm|vmlinux-pvm from a symlink path, or empty.
kernel_symlink_target() {
  local link="$1"
  local base
  [[ -L "${link}" ]] || return 0
  base="$(basename "$(readlink "${link}")")"
  case "${base}" in
    vmlinux-bm|vmlinux-pvm) printf '%s\n' "${base}" ;;
  esac
}

# Capture active guest-kernel selection before a whole-tree replace.
preserve_guest_kernel_selection() {
  local dir="$1"
  local state_dir="${STATE_DIR:-/var/lib/cube-node-bootstrap}"
  local t=""
  t="$(kernel_symlink_target "${state_dir}/vmlinux-active")"
  if [[ -z "${t}" ]]; then
    t="$(kernel_symlink_target "${dir}/vmlinux")"
  fi
  printf '%s\n' "${t}"
}

stage_component() {
  local rel="$1"
  local src="${IMAGE_ROOT}/${rel}"
  local dst="${TOOLBOX_ROOT}/${rel}"
  local sentinel staging_marker preserved_kernel=""
  sentinel="$(component_sentinel "${CUBE_COMPONENT}")"
  staging_marker="${TOOLBOX_ROOT}/.staging-${CUBE_COMPONENT}"

  [[ -d "${src}" ]] || fail "image bypass missing: ${src}"
  mkdir -p "${TOOLBOX_ROOT}"
  # Mark in-flight before clearing the ready sentinel so collectors see incomplete
  # during the rename-aside ENOENT window. Cleared only on success — keep marker
  # on failure/crash so Incomplete is not a false negative.
  printf 'staging\n' > "${staging_marker}.tmp"
  mv -f "${staging_marker}.tmp" "${staging_marker}"
  rm -f "${sentinel}"

  if [[ "${CUBE_COMPONENT}" == "cube-kernel" ]]; then
    preserved_kernel="$(preserve_guest_kernel_selection "${dst}")"
    [[ -n "${preserved_kernel}" ]] && log "preserved guest kernel selection: ${preserved_kernel}"
  fi

  if is_inventory_component "${CUBE_COMPONENT}"; then
    if [[ "${CUBE_COMPONENT}" == "cube-kernel" ]]; then
      inventory_kernel_content_variants "${src}" "${rel}"
    else
      inventory_component_version "${src}" "${rel}"
    fi
  fi

  log "staging ${src} -> ${dst} (atomic replace)"
  atomic_replace_dir "${src}" "${dst}"

  case "${CUBE_COMPONENT}" in
    cubelet)
      chmod +x "${dst}/bin/cubelet" "${dst}/bin/cubecli" 2>/dev/null || true
      [[ -x "${dst}/bin/cubelet" ]] || fail "missing cubelet after stage"
      [[ -x "${dst}/bin/cubecli" ]] || fail "missing cubecli after stage"
      ;;
    cube-shim)
      chmod +x "${dst}/bin/cube-runtime" "${dst}/bin/containerd-shim-cube-rs" 2>/dev/null || true
      [[ -x "${dst}/bin/containerd-shim-cube-rs" ]] || fail "missing shim after stage"
      [[ -x "${dst}/bin/cube-runtime" ]] || fail "missing cube-runtime after stage"
      # containerd resolves io.containerd.cube.rs via PATH (same as one-click install.sh).
      mkdir -p /usr/local/bin
      ln -sf "${dst}/bin/containerd-shim-cube-rs" /usr/local/bin/containerd-shim-cube-rs
      ln -sf "${dst}/bin/cube-runtime" /usr/local/bin/cube-runtime
      ;;
    cube-kernel)
      [[ -e "${dst}/vmlinux-bm" || -e "${dst}/vmlinux-pvm" || -e "${dst}/vmlinux" ]] \
        || fail "missing guest kernel files under ${dst}"
      apply_effective_pvm_from_state
      select_guest_kernel "${preserved_kernel}"
      ;;
    cube-guest)
      [[ -d "${dst}" ]] || fail "missing guest image dir ${dst}"
      [[ -f "${dst}/cube-guest-image-cpu.img" ]] || fail "missing ${dst}/cube-guest-image-cpu.img"
      ;;
    cube-agent)
      [[ -f "${dst}/cube-agent.ext4" ]] || fail "missing ${dst}/cube-agent.ext4"
      [[ -f "${dst}/version" ]] || fail "missing ${dst}/version"
      ;;
  esac

  ensure_component_version_json "${CUBE_COMPONENT}" "${dst}"

  # Digest: informational change marker (completeness is write-order: cp then sentinel).
  {
    printf 'component=%s\n' "${CUBE_COMPONENT}"
    printf 'staged_at=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    find "${dst}" -type f -printf '%P %s %T@\n' 2>/dev/null | sort | head -n 50 || true
  } > "${sentinel}.tmp"
  mv -f "${sentinel}.tmp" "${sentinel}"
  rm -f "${staging_marker}"
  log "wrote sentinel ${sentinel}"
}

# Best-effort: if the image did not bake version.json, synthesize from guest markers.
json_escape() {
  # Minimal JSON string escape for version tokens (no control chars expected).
  printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

# Atomic tmp+mv write; body is read from stdin.
write_atomic() {
  local dest="$1"
  local tmp="${dest}.tmp.$$"
  cat > "${tmp}"
  mv -f "${tmp}" "${dest}"
}

# True when kernel version.json is missing digests for present vmlinux variants.
kernel_version_json_needs_digest_rewrite() {
  local dst="$1"
  local json="${dst}/version.json"
  local collapsed=""

  [[ -f "${dst}/vmlinux-bm" || -f "${dst}/vmlinux-pvm" ]] || return 1
  if [[ ! -f "${json}" ]]; then
    return 0
  fi
  collapsed="$(tr '\n' ' ' < "${json}" 2>/dev/null || true)"
  if [[ -f "${dst}/vmlinux-bm" ]]; then
    printf '%s' "${collapsed}" | grep -Eq '"bm"[[:space:]]*:[[:space:]]*\{[^}]*"digest_sha256"[[:space:]]*:[[:space:]]*"sha256:[0-9a-f]{64}"' \
      || return 0
  fi
  if [[ -f "${dst}/vmlinux-pvm" ]]; then
    printf '%s' "${collapsed}" | grep -Eq '"pvm"[[:space:]]*:[[:space:]]*\{[^}]*"digest_sha256"[[:space:]]*:[[:space:]]*"sha256:[0-9a-f]{64}"' \
      || return 0
  fi
  return 1
}

write_kernel_version_json_from_content() {
  local dst="$1"
  local json="${dst}/version.json"
  local bm_digest pvm_digest bm_short pvm_short first=1

  {
    printf '{\n  "schema_version": 1,\n  "variants": {\n'
    if [[ -f "${dst}/vmlinux-bm" ]]; then
      bm_digest="$(file_sha256_hex "${dst}/vmlinux-bm")" || true
      if [[ -n "${bm_digest}" ]]; then
        bm_short="sha256-${bm_digest:0:12}"
        printf '    "bm": {"version": "%s", "digest_sha256": "sha256:%s"}' \
          "$(json_escape "${bm_short}")" "$(json_escape "${bm_digest}")"
        first=0
        printf 'sha256:%s\n' "${bm_digest}" > "${dst}/version"
      fi
    fi
    if [[ -f "${dst}/vmlinux-pvm" ]]; then
      pvm_digest="$(file_sha256_hex "${dst}/vmlinux-pvm")" || true
      if [[ -n "${pvm_digest}" ]]; then
        pvm_short="sha256-${pvm_digest:0:12}"
        [[ "${first}" == "1" ]] || printf ','
        printf '\n    "pvm": {"version": "%s", "digest_sha256": "sha256:%s"}' \
          "$(json_escape "${pvm_short}")" "$(json_escape "${pvm_digest}")"
      fi
    fi
    printf '\n  }\n}\n'
  } | write_atomic "${json}"
  log "wrote content-addressed ${json}"
}

ensure_component_version_json() {
  local component="$1"
  local dst="$2"
  local json="${dst}/version.json"

  case "${component}" in
    cube-guest)
      [[ -f "${json}" ]] && return 0
      local img_ver
      img_ver="$(tr -d '[:space:]' < "${dst}/version" 2>/dev/null || true)"
      [[ -n "${img_ver}" ]] || return 0
      {
        printf '{\n  "schema_version": 1,\n  "components": {\n'
        printf '    "guest-image": {"version": "%s"}\n' "$(json_escape "${img_ver}")"
        printf '  }\n}\n'
      } | write_atomic "${json}"
      log "synthesized ${json}"
      ;;
    cube-agent)
      [[ -f "${json}" ]] && return 0
      local agent_ver
      agent_ver="$(tr -d '[:space:]' < "${dst}/version" 2>/dev/null || true)"
      [[ -n "${agent_ver}" ]] || return 0
      {
        printf '{\n  "schema_version": 1,\n  "components": {\n'
        printf '    "cube-agent": {"version": "%s"}\n' "$(json_escape "${agent_ver}")"
        printf '  }\n}\n'
      } | write_atomic "${json}"
      log "synthesized ${json}"
      ;;
    cube-kernel)
      if kernel_version_json_needs_digest_rewrite "${dst}"; then
        write_kernel_version_json_from_content "${dst}"
      fi
      ;;
  esac
}

stage_cubevs_tools() {
  local src="${IMAGE_ROOT}/cube-vs/network/bin/cubevsmapdump"
  local dst_dir="${TOOLBOX_ROOT}/cube-vs/network/bin"
  local dst="${dst_dir}/cubevsmapdump"
  local tmp="${dst}.tmp.$$"
  [[ -f "${src}" ]] || fail "image bypass missing: ${src}"
  mkdir -p "${dst_dir}"
  cp "${src}" "${tmp}"
  chmod +x "${tmp}"
  mv -f "${tmp}" "${dst}"
  [[ -x "${dst}" ]] || fail "missing cubevsmapdump after cube-vs install"
  if [[ -f "${IMAGE_ROOT}/cube-vs/version.json" ]]; then
    cp "${IMAGE_ROOT}/cube-vs/version.json" "${TOOLBOX_ROOT}/cube-vs/version.json.tmp.$$"
    mv -f "${TOOLBOX_ROOT}/cube-vs/version.json.tmp.$$" "${TOOLBOX_ROOT}/cube-vs/version.json"
  fi
  mkdir -p /usr/local/bin
  ln -sf "${dst}" /usr/local/bin/cubevsmapdump
  log "installed cubevsmapdump -> ${dst}"
}

run_install() {
  stage_component "$(component_relpath "${CUBE_COMPONENT}")"
  log "install complete; pausing"
  exec sleep infinity
}

sed_escape_replacement() {
  printf '%s' "$1" | sed -e 's/[\\&|]/\\&/g' -e 's/[/]/\\\//g'
}

# normalize_uint <value>
# Prints <value> without leading zeros ("0300" -> "300"); TOML integers may not have any.
normalize_uint() {
  local normalized
  normalized="$(printf '%s' "$1" | sed 's/^0*//')"
  printf '%s\n' "${normalized:-0}"
}

# patch_int_key_in_section <cfg> <section> <key> <int-value>
#
# Sets <key> = <value> in one TOML table, replacing a live or commented line or
# appending the key if absent. Fails unless the table appears exactly once.
patch_int_key_in_section() {
  local cfg="$1"
  local section="$2"
  local key="$3"
  local value="$4"
  local header="[plugins.\"${section}\"]"
  local tmp
  local section_count
  local key_count
  local counts

  tmp="$(mktemp "${cfg}.XXXXXX")"
  awk -v header="${header}" -v key="${key}" -v value="${value}" '
    function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
    function flush() {
      if (in_section && !written) {
        print "    " key " = " value
        written = 1
      }
    }
    {
      t = trim($0)
      if (t == header) {
        in_section = 1
        written = 0
        print
        next
      }
      if (in_section && substr(t, 1, 1) == "[") {
        flush()
        in_section = 0
      }
      if (in_section) {
        candidate = t
        sub(/^#[[:space:]]*/, "", candidate)
        if (candidate ~ ("^" key "[[:space:]]*=")) {
          if (!written) {
            print "    " key " = " value
            written = 1
          }
          next
        }
      }
      print
    }
    END { flush() }
  ' "${cfg}" > "${tmp}"

  # Count the target table and its key/value line; keys in other tables are irrelevant.
  counts="$(awk -v header="${header}" -v key="${key}" -v value="${value}" '
    function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
    {
      t = trim($0)
      if (t == header) {
        section_count++
        in_section = 1
        next
      }
      if (in_section && substr(t, 1, 1) == "[") {
        in_section = 0
      }
      if (in_section && t !~ /^#/) {
        eq = index(t, "=")
        if (eq > 0 && trim(substr(t, 1, eq - 1)) == key && trim(substr(t, eq + 1)) == value) {
          key_count++
        }
      }
    }
    END { printf "%d %d\n", section_count + 0, key_count + 0 }
  ' "${tmp}")"
  section_count="${counts%% *}"
  key_count="${counts##* }"
  if [[ "${section_count}" -ne 1 || "${key_count}" -ne 1 ]]; then
    rm -f "${tmp}"
    fail "cannot set ${key} in ${header}: section_count=${section_count} key_count=${key_count}"
  fi
  cat "${tmp}" > "${cfg}"
  rm -f "${tmp}"
}

patch_cow_jfs_opt_in() {
  local cfg="$1"
  local mount_path="$2"
  local root="$3"
  local cache_dir="$4"
  local header='[plugins."io.cubelet.internal.v1.storage".cow.jfs]'
  local tmp

  [[ -n "${mount_path}" ]] || fail "CUBE_JFS_MOUNT_PATH is empty"
  [[ -n "${root}" ]] || fail "CUBE_JFS_ROOT is empty"
  [[ -n "${cache_dir}" ]] || fail "CUBE_JFS_CACHE_DIR is empty"

  tmp="$(mktemp "${cfg}.XXXXXX")"
  awk \
    -v header="${header}" \
    -v mount_path="${mount_path}" \
    -v root="${root}" \
    -v cache_dir="${cache_dir}" '
    function is_table(line, name,    t) {
      t = line
      sub(/^[[:space:]]+/, "", t)
      return index(t, name) == 1
    }
    function flush_jfs() {
      if (!in_jfs) return
      if (!found_enable) print "    enable = true"
      if (!found_mount) print "    mount_path = \"" mount_path "\""
      if (!found_root) print "    root = \"" root "\""
      if (!found_cache) print "    cache_dir = \"" cache_dir "\""
      in_jfs = 0
    }
    is_table($0, header) {
      flush_jfs()
      in_jfs = 1
      seen_header++
      found_enable = found_mount = found_root = found_cache = 0
      print
      next
    }
    in_jfs && /^[[:space:]]*\[/ {
      flush_jfs()
    }
    in_jfs && /^[[:space:]]*enable[[:space:]]*=/ {
      print "    enable = true"; found_enable = 1; next
    }
    in_jfs && /^[[:space:]]*mount_path[[:space:]]*=/ {
      print "    mount_path = \"" mount_path "\""; found_mount = 1; next
    }
    in_jfs && /^[[:space:]]*root[[:space:]]*=/ {
      print "    root = \"" root "\""; found_root = 1; next
    }
    in_jfs && /^[[:space:]]*cache_dir[[:space:]]*=/ {
      print "    cache_dir = \"" cache_dir "\""; found_cache = 1; next
    }
    { print }
    END {
      flush_jfs()
      if (seen_header == 0) {
        print ""
        print "    " header
        print "    enable = true"
        print "    mount_path = \"" mount_path "\""
        print "    root = \"" root "\""
        print "    cache_dir = \"" cache_dir "\""
      }
    }
  ' "${cfg}" > "${tmp}"

  if [[ "$(grep -Ec '^[[:space:]]*\[plugins\."io\.cubelet\.internal\.v1\.storage"\.cow\.jfs\]' "${tmp}" || true)" -ne 1 ]]; then
    rm -f "${tmp}"
    fail "expected exactly one live ${header}"
  fi
  mv -f "${tmp}" "${cfg}"
  log "cow.jfs enable=true mount_path=${mount_path} root=${root} cache_dir=${cache_dir}"
}

install_cubestorcli_wrapper() {
  local real_bin="$1"
  local wrapper_path="$2"
  local host_netns="${3:-0}"
  local tmp

  [[ -x "${real_bin}" ]] || fail "missing staged cubestorcli binary: ${real_bin}"
  mkdir -p "$(dirname "${wrapper_path}")"
  tmp="$(mktemp "${wrapper_path}.XXXXXX")"
  if [[ "${host_netns}" == "1" ]]; then
    cat > "${tmp}" <<EOF
#!/bin/sh
exec nsenter --target 1 --net -- "${real_bin}" "\$@"
EOF
  else
    cat > "${tmp}" <<EOF
#!/bin/sh
exec "${real_bin}" "\$@"
EOF
  fi
  chmod 0755 "${tmp}"
  mv -f "${tmp}" "${wrapper_path}"
}

patch_cow_cubestor_opt_in() {
  local cfg="$1"
  local config_path="$2"
  local cli_path="$3"
  local socket_path="$4"
  local local_dir="$5"
  local shared_dir="$6"
  local cmd_timeout_ms="${7:-}"
  local sync_timeout_ms="${8:-}"
  local verify_crc="${9:-}"
  local header='[plugins."io.cubelet.internal.v1.storage".cow.cubestor]'
  local tmp

  [[ -n "${config_path}" ]] || fail "CUBE_CUBESTOR_CONFIG_PATH is empty"
  [[ -n "${cli_path}" ]] || fail "cubestorcli_path is empty"
  [[ -n "${socket_path}" ]] || fail "CUBE_CUBESTOR_CONTROL_SOCKET is empty"
  [[ -n "${local_dir}" ]] || fail "CUBE_CUBESTOR_LOCAL_DIR is empty"
  [[ -n "${shared_dir}" ]] || fail "CUBE_CUBESTOR_SHARE_DIR is empty"
  if [[ -n "${cmd_timeout_ms}" && ! "${cmd_timeout_ms}" =~ ^[0-9]+$ ]]; then
    fail "CUBE_CUBESTOR_COMMAND_TIMEOUT_MS must be an integer (got '${cmd_timeout_ms}')"
  fi
  if [[ -n "${sync_timeout_ms}" && ! "${sync_timeout_ms}" =~ ^[0-9]+$ ]]; then
    fail "CUBE_CUBESTOR_SYNC_TIMEOUT_MS must be an integer (got '${sync_timeout_ms}')"
  fi
  if [[ -n "${verify_crc}" && "${verify_crc}" != "true" && "${verify_crc}" != "false" ]]; then
    fail "CUBE_CUBESTOR_VERIFY_CRC must be true or false (got '${verify_crc}')"
  fi

  tmp="$(mktemp "${cfg}.XXXXXX")"
  awk \
    -v header="${header}" \
    -v config_path="${config_path}" \
    -v cli_path="${cli_path}" \
    -v socket_path="${socket_path}" \
    -v local_dir="${local_dir}" \
    -v shared_dir="${shared_dir}" \
    -v cmd_timeout_ms="${cmd_timeout_ms}" \
    -v sync_timeout_ms="${sync_timeout_ms}" \
    -v verify_crc="${verify_crc}" '
    function is_table(line, name,    t) {
      t = line
      sub(/^[[:space:]]+/, "", t)
      return index(t, name) == 1
    }
    function flush_cubestor() {
      if (!in_cs) return
      if (!found_enable) print "    enable = true"
      if (!found_config) print "    config_path = \"" config_path "\""
      if (!found_cli) print "    cubestorcli_path = \"" cli_path "\""
      if (!found_socket) print "    socket_path = \"" socket_path "\""
      if (!found_local) print "    local_dir = \"" local_dir "\""
      if (!found_shared) print "    shared_dir = \"" shared_dir "\""
      if (cmd_timeout_ms != "" && !found_cmd_timeout) print "    command_timeout_ms = " cmd_timeout_ms
      if (sync_timeout_ms != "" && !found_sync_timeout) print "    sync_timeout_ms = " sync_timeout_ms
      if (verify_crc != "" && !found_verify_crc) print "    verify_crc = " verify_crc
      in_cs = 0
    }
    is_table($0, header) {
      flush_cubestor()
      in_cs = 1
      seen_header++
      found_enable = found_config = found_cli = found_socket = found_local = found_shared = 0
      found_cmd_timeout = found_sync_timeout = found_verify_crc = 0
      print
      next
    }
    in_cs && /^[[:space:]]*\[/ {
      flush_cubestor()
    }
    in_cs && /^[[:space:]]*enable[[:space:]]*=/ {
      print "    enable = true"; found_enable = 1; next
    }
    in_cs && /^[[:space:]]*config_path[[:space:]]*=/ {
      print "    config_path = \"" config_path "\""; found_config = 1; next
    }
    in_cs && /^[[:space:]]*cubestorcli_path[[:space:]]*=/ {
      print "    cubestorcli_path = \"" cli_path "\""; found_cli = 1; next
    }
    in_cs && /^[[:space:]]*socket_path[[:space:]]*=/ {
      print "    socket_path = \"" socket_path "\""; found_socket = 1; next
    }
    in_cs && /^[[:space:]]*local_dir[[:space:]]*=/ {
      print "    local_dir = \"" local_dir "\""; found_local = 1; next
    }
    in_cs && /^[[:space:]]*shared_dir[[:space:]]*=/ {
      print "    shared_dir = \"" shared_dir "\""; found_shared = 1; next
    }
    in_cs && cmd_timeout_ms != "" && /^[[:space:]]*command_timeout_ms[[:space:]]*=/ {
      print "    command_timeout_ms = " cmd_timeout_ms; found_cmd_timeout = 1; next
    }
    in_cs && sync_timeout_ms != "" && /^[[:space:]]*sync_timeout_ms[[:space:]]*=/ {
      print "    sync_timeout_ms = " sync_timeout_ms; found_sync_timeout = 1; next
    }
    in_cs && verify_crc != "" && /^[[:space:]]*verify_crc[[:space:]]*=/ {
      print "    verify_crc = " verify_crc; found_verify_crc = 1; next
    }
    { print }
    END {
      flush_cubestor()
      if (seen_header == 0) {
        print ""
        print "    " header
        print "    enable = true"
        print "    config_path = \"" config_path "\""
        print "    cubestorcli_path = \"" cli_path "\""
        print "    socket_path = \"" socket_path "\""
        print "    local_dir = \"" local_dir "\""
        print "    shared_dir = \"" shared_dir "\""
        if (cmd_timeout_ms != "") print "    command_timeout_ms = " cmd_timeout_ms
        if (sync_timeout_ms != "") print "    sync_timeout_ms = " sync_timeout_ms
        if (verify_crc != "") print "    verify_crc = " verify_crc
      }
    }
  ' "${cfg}" > "${tmp}"

  if [[ "$(grep -Ec '^[[:space:]]*\[plugins\."io\.cubelet\.internal\.v1\.storage"\.cow\.cubestor\]' "${tmp}" || true)" -ne 1 ]]; then
    rm -f "${tmp}"
    fail "expected exactly one live ${header}"
  fi
  mv -f "${tmp}" "${cfg}"
  log "cow.cubestor enable=true config_path=${config_path} cubestorcli_path=${cli_path} socket_path=${socket_path} local_dir=${local_dir} shared_dir=${shared_dir}"
}

detect_primary_interface() {
  ip route get 1.1.1.1 2>/dev/null | awk '
    {
      for (i = 1; i <= NF; i++) {
        if ($i == "dev" && (i + 1) <= NF) {
          print $(i + 1)
          exit
        }
      }
    }'
}

# resolve_mvm_mtu <setting> <link_mtu> <config.toml>
# Echoes the mvm_mtu to patch in, or 0 to leave the packaged value alone.
#
# The sandbox tap is created with mvm_mtu and the hypervisor advertises that
# tap's MTU to the guest over VIRTIO_NET_F_MTU, so mvm_mtu is effectively the
# guest's MTU. It must not exceed the MTU of the interface the traffic leaves
# through: oversized frames are dropped on egress and the guest cannot learn a
# smaller path MTU, because inbound ICMP fragmentation-needed is not forwarded
# into it. The connection stalls instead of failing.
#
# "auto" lowers mvm_mtu to link_mtu and never raises it, so it is a no-op
# wherever the uplink is already >= the packaged value. An integer in
# 1280..65535 pins mvm_mtu; leading zeros are stripped first, because bash
# would read them as octal and TOML rejects them. 0 keeps the packaged value;
# so does an empty setting, though run_cubelet defaults an unset variable to
# "auto" before calling, so only a direct caller can reach that.
resolve_mvm_mtu() {
  local setting="$1" link_mtu="$2" cfg="$3"
  local packaged_mtu="" normalized=""

  if [[ -z "${setting}" || "${setting}" == "0" ]]; then
    printf '0\n'
    return 0
  fi

  if [[ "${setting}" != "auto" ]]; then
    [[ "${setting}" =~ ^[0-9]+$ ]] || fail "CUBE_SANDBOX_NETWORK_MTU must be \"auto\", 0, or a positive integer (got \"${setting}\")"
    # Strip leading zeros before any arithmetic or write-back. Bash reads a
    # leading-zero literal as octal ("010000" is 4096), and TOML rejects a
    # leading zero outright, so writing one back produces a config.toml that
    # cubelet cannot parse. Normalizing first also bounds the digit count
    # before (( )) ever sees the value, so an over-64-bit input cannot wrap.
    normalized="$(printf '%s' "${setting}" | sed 's/^0*//')"
    [[ -n "${normalized}" ]] || normalized="0"
    if [[ "${normalized}" == "0" ]]; then
      printf '0\n'
      return 0
    fi
    (( ${#normalized} <= 5 )) || fail "CUBE_SANDBOX_NETWORK_MTU ${setting} is above the maximum of 65535"
    (( normalized >= 1280 )) || fail "CUBE_SANDBOX_NETWORK_MTU ${setting} is below the virtio minimum of 1280"
    (( normalized <= 65535 )) || fail "CUBE_SANDBOX_NETWORK_MTU ${setting} is above the maximum of 65535"
    if [[ "${link_mtu}" =~ ^[0-9]+$ ]] && (( normalized > link_mtu )); then
      log "mvm_mtu ${normalized} exceeds the detected uplink MTU ${link_mtu}; frames larger than the uplink are dropped on egress" >&2
    fi
    printf '%s\n' "${normalized}"
    return 0
  fi

  # Leading zeros are stripped here too: this value is compared with (( )),
  # which would read "01500" as octal 768.
  packaged_mtu="$(sed -n 's/^[[:space:]]*mvm_mtu[[:space:]]*=[[:space:]]*\([0-9]\{1,\}\)[[:space:]]*\(#.*\)\{0,1\}$/\1/p' "${cfg}" 2>/dev/null | head -1 | sed 's/^0*//')"

  if [[ -z "${link_mtu}" || ! "${link_mtu}" =~ ^[0-9]+$ ]]; then
    log "mvm_mtu auto: no readable uplink MTU, keeping the packaged value" >&2
  elif [[ -z "${packaged_mtu}" ]]; then
    log "mvm_mtu auto: no plain decimal mvm_mtu key in ${cfg}, nothing to patch" >&2
  elif (( link_mtu < 1280 )); then
    log "mvm_mtu auto: uplink MTU ${link_mtu} is below the virtio minimum 1280, keeping the packaged value ${packaged_mtu}" >&2
  elif (( link_mtu < packaged_mtu )); then
    printf '%s\n' "${link_mtu}"
    return 0
  fi
  printf '0\n'
}

# mvm_mtu_is_pinned <setting>
# True when the operator named an explicit MTU, as opposed to the derived
# "auto" or the "keep the packaged value" sentinels.
mvm_mtu_is_pinned() {
  case "$1" in
    auto | 0 | "") return 1 ;;
    *) return 0 ;;
  esac
}

# patch_mvm_mtu <config.toml> <value> [pinned]
# Writes the resolved mvm_mtu back. A derived value is fail-open like the
# eth_name/cidr patches next to it, so an unexpected config cannot crash-loop
# the node. An explicit pin is not: see below.
patch_mvm_mtu() {
  local cfg="$1" value="$2" pinned="${3:-}" reason=""

  # Only a bare decimal literal is rewritten. TOML also accepts 0x5DC and
  # 1_500, which the digit match below would match on their leading digits
  # only, splicing the remainder onto the new number ("mvm_mtu = 14500x5DC")
  # and leaving a config.toml cubelet cannot parse. The anchor keeps a
  # commented example such as "# mvm_mtu = 1500" out of both patterns.
  if ! grep -Eq '^[[:space:]]*mvm_mtu[[:space:]]*=[[:space:]]*[0-9]+[[:space:]]*(#.*)?$' "${cfg}"; then
    if grep -Eq '^[[:space:]]*mvm_mtu[[:space:]]*=' "${cfg}"; then
      reason="mvm_mtu in ${cfg} is not a plain decimal literal"
    else
      reason="no mvm_mtu key in ${cfg}"
    fi
    # An explicit pin that cannot be applied is a misconfiguration, not a
    # surprise to absorb: the operator asked for a specific MTU and would
    # otherwise run with the packaged one while believing otherwise, which is
    # the silent-mismatch failure this change exists to remove. Only the
    # derived value stays fail-open.
    if [[ -n "${pinned}" ]]; then
      fail "CUBE_SANDBOX_NETWORK_MTU=${value} was requested but ${reason}"
    fi
    log "${reason}, nothing to patch"
    return 0
  fi

  sed -i "s/^\([[:space:]]*\)mvm_mtu[[:space:]]*=[[:space:]]*[0-9]\{1,\}/\1mvm_mtu = ${value}/" "${cfg}"
  log "patched mvm_mtu -> ${value}"
}

# select_guest_kernel [preserved_target]
# preserved_target is vmlinux-bm|vmlinux-pvm captured before whole-tree replace.
select_guest_kernel() {
  local preserved="${1:-}"
  local dir="${TOOLBOX_ROOT}/cube-kernel-scf"
  local target=""
  local state_dir="${STATE_DIR:-/var/lib/cube-node-bootstrap}"
  # 1) bootstrap effective-pvm wins
  if [[ -f "${state_dir}/effective-pvm" ]]; then
    case "$(tr -d '[:space:]' < "${state_dir}/effective-pvm" 2>/dev/null || true)" in
      1) target="vmlinux-pvm" ;;
      0) target="vmlinux-bm" ;;
    esac
  fi
  # 2) else restore pre-replace / on-disk selection (node history; beats Chart env)
  if [[ -z "${target}" ]]; then
    case "${preserved}" in
      vmlinux-bm|vmlinux-pvm) target="${preserved}" ;;
    esac
  fi
  # 3) else honor CUBE_PVM_ENABLE when explicitly set (first install / Chart intent)
  if [[ -z "${target}" && -n "${CUBE_PVM_ENABLE+x}" ]]; then
    case "${CUBE_PVM_ENABLE}" in
      1|true|TRUE|yes|YES) target="vmlinux-pvm" ;;
      0|false|FALSE|no|NO) target="vmlinux-bm" ;;
    esac
  fi
  # 4) else keep post-replace artifact symlink if already valid
  if [[ -z "${target}" ]]; then
    target="$(kernel_symlink_target "${dir}/vmlinux")"
  fi
  # 5) first-install default
  [[ -n "${target}" ]] || target="vmlinux-bm"
  [[ -f "${dir}/${target}" ]] || fail "missing guest kernel: ${dir}/${target}"
  ln -sfn "${target}" "${dir}/vmlinux"
  mkdir -p "${state_dir}"
  ln -sfn "${dir}/${target}" "${state_dir}/vmlinux-active"
  log "selected guest kernel: ${dir}/vmlinux -> ${target} (vmlinux-active updated)"
}

patch_common_yaml_list() {
  local key="$1"
  local raw_values="$2"
  local conf="${TOOLBOX_ROOT}/Cubelet/dynamicconf/conf.yaml"
  [[ -f "${conf}" ]] || return 0
  [[ -n "${raw_values//[[:space:],;]/}" ]] || return 0
  local tmp_file
  tmp_file="$(mktemp)"
  awk -v key="${key}" -v raw_values="${raw_values}" '
    BEGIN {
      gsub(/[,;]/, " ", raw_values)
      count = split(raw_values, raw, /[[:space:]]+/)
      for (i = 1; i <= count; i++) {
        if (raw[i] != "") values[++value_count] = raw[i]
      }
    }
    function emit(indent,    i) {
      print indent key ":"
      for (i = 1; i <= value_count; i++) print indent "  - " values[i]
    }
    {
      if ($0 ~ ("^[[:space:]]*" key ":")) {
        match($0, /^[[:space:]]*/)
        emit(substr($0, 1, RLENGTH))
        in_block = 1
        next
      }
      if (in_block) {
        if ($0 ~ /^[[:space:]]+- /) next
        in_block = 0
      }
      print
    }
  ' "${conf}" > "${tmp_file}"
  mv -f "${tmp_file}" "${conf}"
}

# patch_yaml_scalar_path <conf> <dot-path> <yaml-scalar-text>
#
# Text-anchored edit of the dynamicconf YAML, same philosophy as the OpsAgent
# quota writer: anchor the dot path level by level by indentation, rewrite only
# the leaf value line (keeping its indent and any trailing comment), and leave
# every other line byte-for-byte unchanged. Fails when any path segment does
# not resolve — a typo'd key must not degrade into a silently-skipped override.
# Idempotent: re-running yields byte-identical output.
#
# Anchoring requires each segment to be a DIRECT child: after a match, the
# depth of the next level is locked to the first key line deeper than the
# matched one, so a skipped level ("host.mem_limit" for host.quota.mem_limit)
# fails instead of silently patching a different key.
#
# <yaml-scalar-text> comes pre-rendered (and pre-escaped) by the chart. It is
# passed through the environment, not awk -v, because POSIX awk interprets
# backslash escapes in -v assignments and would mangle quoted values.
patch_yaml_scalar_path() {
  local conf="$1"
  local key="$2"
  local value="$3"
  local tmp
  tmp="$(mktemp "${conf}.XXXXXX")"
  if ! KEY="${key}" VALUE="${value}" awk '
    BEGIN { n = split(ENVIRON["KEY"], seg, "."); idx = 0; cur = -1; child = -1; line_no = 0; line_text = "" }
    function indent_of(s) { match(s, /[^[:space:]]/); return RSTART - 1 }
    function is_key(s) { return s ~ /^[[:space:]]*[^#[:space:]][^:]*:/ }
    # A " #" starts a trailing comment only when it sits outside double
    # quotes. Backslash-escaped quotes are skipped (not counted in the
    # parity), so a value like "x \" #y" cannot grow a fake comment on every
    # replay; quote parity makes the decision identical for the quoted value
    # written by the previous run, so replay stays byte-identical.
    function trailing_comment(line,    i, q, c) {
      q = 0
      for (i = 2; i <= length(line); i++) {
        c = substr(line, i, 1)
        if (c == "\\") { i++ }
        else if (c == "\"") q = 1 - q
        else if (c == "#" && substr(line, i - 1, 1) == " " && q == 0) return substr(line, i - 1)
      }
      return ""
    }
    {
      # Normalize the line to LF: a stray CR (a hand-edited or template-
      # generated CRLF file) would survive into the rewritten leaf line and
      # make yaml.v3 reject the whole file.
      sub(/\r$/, "")
      lines[NR] = $0
      if (idx >= n) next
      ind = indent_of($0)
      # The enclosing section ended before the next segment appeared.
      if (is_key($0) && ind <= cur) exit 3
      # Intermediate segments must be bare section headers ("quota:"), the
      # leaf must carry a value ("paused_resource_release_ratio: 0.0") — a
      # bare header has no scalar to anchor onto and rewriting it would
      # destroy the section.
      if (idx < n - 1) {
        pat = "^[[:space:]]*" seg[idx + 1] "[[:space:]]*:[[:space:]]*$"
      } else {
        pat = "^[[:space:]]*" seg[idx + 1] "[[:space:]]*:[[:space:]]*[^[:space:]#]"
      }
      if (ind > cur && is_key($0)) {
        # Lock the next level to the FIRST key line deeper than the matched
        # segment; a deeper key cannot be the next segment (skipped level).
        # Comments and list items never lock the level: a deeper-indented
        # banner comment or a commented-out block must not shadow real keys.
        if (child == -1) child = ind
        if (ind == child && $0 ~ pat) {
          cur = ind
          child = -1
          line_no = NR
          line_text = $0
          idx++
        }
      }
    }
    END {
      if (idx < n) exit 3
      # Flow-style containers ("default_dns_searches: []") carry a value, so
      # they match the leaf pattern, but a scalar override would silently
      # change the type of that key — refuse them like the render side
      # refuses list/map values.
      value = substr(line_text, index(line_text, ":") + 1)
      sub(/^[[:space:]]+/, "", value)
      if (value ~ /^[\[{]/) exit 3
      comment = trailing_comment(line_text)
      indent = substr(line_text, 1, match(line_text, /[^[:space:]]/) - 1)
      lines[line_no] = indent seg[n] ": " ENVIRON["VALUE"] comment
      for (i = 1; i <= NR; i++) print lines[i]
    }
  ' "${conf}" > "${tmp}"; then
    rm -f "${tmp}"
    fail "dynamicconf override '${key}' does not resolve in ${conf}"
  fi
  # Write in place, not mv/sed -i: the file must never be rename-replaced, so
  # a stray bind mount over it cannot turn staging into an EBUSY crashloop.
  cat "${tmp}" > "${conf}"
  rm -f "${tmp}"
  log "patched dynamicconf ${key}"
}

# apply_dynamicconf_overrides <conf>
#
# Replays cubeNode.dynamicconf.overrides into the staged dynamicconf after
# every staging, so values survive Pod recreation (helm upgrade, drain,
# eviction). CUBE_DYNAMICCONF_OVERRIDES carries newline-separated
# "key=value" records rendered by the chart; the value is split at the FIRST
# "=" and is safe YAML text by construction (strings arrive JSON-quoted).
#
# Concurrency note: ops-agent (same Pod) rewrites the quota domain with an
# unlocked read-merge-rename cycle. If its read lands before and its rename
# lands after the in-place write below, that rename installs a buffer without
# these overrides; the loss is bounded to the startup window (this runs once)
# and, on managed nodes, quota keys re-heal on the next reconcile — but a lost
# non-quota override stays lost until the next Pod restart. Cross-process
# locking lives in ops-agent's Go writer and is out of scope here.
apply_dynamicconf_overrides() {
  local conf="$1"
  local record key value
  [[ -n "${CUBE_DYNAMICCONF_OVERRIDES:-}" ]] || return 0
  while IFS= read -r record; do
    [[ -n "${record//[[:space:]]/}" ]] || continue
    key="${record%%=*}"
    value="${record#*=}"
    patch_yaml_scalar_path "${conf}" "${key}" "${value}"
  done <<< "${CUBE_DYNAMICCONF_OVERRIDES}"
}

configure_sandbox_dns() {
  if [[ "${CUBE_SANDBOX_DNS_FOLLOW_NODE:-false}" == "true" && -z "${CUBE_SANDBOX_DNS_SERVERS:-}" ]]; then
    CUBE_SANDBOX_DNS_SERVERS="$(
      awk '
        $1 == "nameserver" {
          ip = $2
          if (ip ~ /^127\./) next
          if (ip ~ /^169\.254\./) next
          if (ip == "::1") next
          if (seen[ip]++) next
          if (n++) printf ","
          printf "%s", ip
        }
      ' /etc/resolv.conf || true
    )"
    if [[ -z "${CUBE_SANDBOX_DNS_SERVERS}" ]]; then
      log "WARNING: no usable node DNS found; verify guest DNS and add DNS allow_out entries manually"
    else
      log "sandbox DNS follow-node nameservers: ${CUBE_SANDBOX_DNS_SERVERS}"
    fi
    if [[ -z "${CUBE_SANDBOX_DNS_SEARCHES:-}" ]]; then
      CUBE_SANDBOX_DNS_SEARCHES="$(
        awk '
          $1 ~ /^#/ { next }
          $1 == "search" {
            for (i = 2; i <= NF; i++) {
              if ($i ~ /^[#;]/) break
              if (seen[$i]++) continue
              if (n++) printf ","
              printf "%s", $i
            }
          }
        ' /etc/resolv.conf || true
      )"
      log "sandbox DNS follow-node searches: ${CUBE_SANDBOX_DNS_SEARCHES:-<empty>}"
    fi
    if [[ -z "${CUBE_SANDBOX_DNS_OPTIONS:-}" ]]; then
      CUBE_SANDBOX_DNS_OPTIONS="$(
        awk '
          $1 ~ /^#/ { next }
          $1 == "options" {
            for (i = 2; i <= NF; i++) {
              if ($i ~ /^[#;]/) break
              if (seen[$i]++) continue
              if (n++) printf ","
              printf "%s", $i
            }
          }
        ' /etc/resolv.conf || true
      )"
      log "sandbox DNS follow-node options: ${CUBE_SANDBOX_DNS_OPTIONS:-<empty>}"
    fi
  fi
  patch_common_yaml_list default_dns_servers "${CUBE_SANDBOX_DNS_SERVERS:-}"
  patch_common_yaml_list default_dns_searches "${CUBE_SANDBOX_DNS_SEARCHES:-}"
  patch_common_yaml_list default_dns_options "${CUBE_SANDBOX_DNS_OPTIONS:-}"
}

write_pidfile() {
  local name="$1"
  local pid="$2"
  mkdir -p "${CUBE_PID_DIR}"
  printf '%s\n' "${pid}" > "${CUBE_PID_DIR}/${name}.pid"
}

kill_pidfile() {
  local name="$1"
  local file="${CUBE_PID_DIR}/${name}.pid"
  local pid
  [[ -f "${file}" ]] || return 0
  pid="$(cat "${file}" 2>/dev/null || true)"
  [[ -n "${pid}" ]] || return 0
  if kill -0 "${pid}" 2>/dev/null; then
    log "stopping ${name} pid=${pid}"
    kill -TERM "${pid}" 2>/dev/null || true
  fi
  rm -f "${file}"
}



supervise_cubelet() {
  local bin="$1" cfg="$2" dyn="$3"
  local attempt status=0

  if [[ -n "${CUBE_SHUTDOWN_NODE:-}" ]]; then
    rm -f /run/cube-shutdown/drained
    exec 8>/run/cube-shutdown/cubelet.lock
    flock -n 8 || fail "another Cubelet is still running in the Pod"
  fi
  log "starting cubelet node_id=${CUBE_SANDBOX_NODE_ID:-} endpoint=${CUBE_SANDBOX_ENDPOINT_IP}"
  "${bin}" --config "${cfg}" --dynamic-conf-path "${dyn}" 8>&- 9>&- &
  local cubelet_pid=$!
  stop_cubelet() {
    trap '' TERM INT HUP
    kill -TERM "${cubelet_pid}" 2>/dev/null || true
    wait "${cubelet_pid}" || status=$?
    rm -f "${CUBE_PID_DIR}/cubelet.pid"
    exit "${status}"
  }
  trap stop_cubelet TERM INT HUP

  for attempt in $(seq 1 60); do
    kill -0 "${cubelet_pid}" 2>/dev/null || fail "cubelet exited before listening on 9999"
    if ss -lntp 2>/dev/null | grep -q ':9999'; then
      write_pidfile cubelet "${cubelet_pid}"
      log "cubelet ready pid=${cubelet_pid}"
      break
    fi
    if [[ "${attempt}" -eq 60 ]]; then
      kill -TERM "${cubelet_pid}" 2>/dev/null || true
      wait "${cubelet_pid}" || true
      fail "cubelet did not become ready"
    fi
    sleep 1
  done

  wait "${cubelet_pid}" || status=$?
  rm -f "${CUBE_PID_DIR}/cubelet.pid"
  fail "cubelet exited unexpectedly (status ${status})"
}

run_cubelet() {
  local bin="${TOOLBOX_ROOT}/Cubelet/bin/cubelet"
  local cfg="${TOOLBOX_ROOT}/Cubelet/config/config.toml"
  local dyn="${CUBELET_DYNAMICCONF:-${TOOLBOX_ROOT}/Cubelet/dynamicconf/conf.yaml}"

  # Self-stage (no separate cubelet-install container). CubeVS tools are bundled
  # with the cubelet image so cube-node-installer does not need an extra
  # CubeVS installer container.
  stage_component "$(component_relpath cubelet)"
  stage_cubevs_tools
  wait_sentinel "$(component_sentinel cube-shim)" "cube-shim"
  wait_sentinel "$(component_sentinel cube-kernel)" "cube-kernel"
  wait_sentinel "$(component_sentinel cube-guest)" "cube-guest"
  wait_sentinel "$(component_sentinel cube-agent)" "cube-agent"


  [[ -x "${bin}" ]] || fail "missing ${bin}"
  [[ -f "${cfg}" ]] || fail "missing ${cfg}"
  [[ -f "${dyn}" ]] || fail "missing ${dyn}"
  [[ -n "${CUBE_OPS_ENDPOINT:-}" ]] || fail "CUBE_OPS_ENDPOINT is required"
  [[ -n "${CUBE_MASTER_HTTP_ADDR:-}" ]] || fail "CUBE_MASTER_HTTP_ADDR is required"
  [[ -n "${CUBE_SANDBOX_NODE_ID:-}${CUBE_SANDBOX_NODE_IP:-}" ]] || fail "CUBE_SANDBOX_NODE_ID or CUBE_SANDBOX_NODE_IP is required"
  [[ -n "${CUBE_SANDBOX_ENDPOINT_IP:-}" ]] || fail "CUBE_SANDBOX_ENDPOINT_IP is required"

  apply_effective_pvm_from_state
  select_guest_kernel "$(preserve_guest_kernel_selection "${TOOLBOX_ROOT}/cube-kernel-scf")"

  local ops_esc master_http_esc cubeops_addr_esc cubeops_addr
  ops_esc="$(sed_escape_replacement "${CUBE_OPS_ENDPOINT}")"
  master_http_esc="$(sed_escape_replacement "${CUBE_MASTER_HTTP_ADDR}")"
  sed -i -e "s#^\([[:space:]]*meta_server_endpoint:[[:space:]]*\).*#\1\"${ops_esc}\"#" "${dyn}"
  sed -i -e "s#^\([[:space:]]*cubemaster_http_addr:[[:space:]]*\).*#\1\"${master_http_esc}\"#" "${dyn}"
  # Warehouse downloads use the same CubeOps as node register/heartbeat.
  cubeops_addr="${CUBE_OPS_ADDR:-${CUBE_OPS_ENDPOINT}}"
  if [[ "${cubeops_addr}" != http://* && "${cubeops_addr}" != https://* ]]; then
    cubeops_addr="http://${cubeops_addr}"
  fi
  cubeops_addr_esc="$(sed_escape_replacement "${cubeops_addr}")"
  if grep -Eq '^[[:space:]]*cubeops_addr[[:space:]]*=' "${cfg}"; then
    sed -i -e "s#^[[:space:]]*cubeops_addr[[:space:]]*=.*#    cubeops_addr = \"${cubeops_addr_esc}\"#" "${cfg}"
  else
    sed -i -e "/node_status_update_frequency/a\\    cubeops_addr = \"${cubeops_addr_esc}\"" "${cfg}"
  fi
  configure_sandbox_dns
  apply_dynamicconf_overrides "${dyn}"

  if [[ -z "${CUBE_SANDBOX_ETH_NAME:-}" && "${CUBE_SANDBOX_AUTO_DETECT_ETH:-true}" == "true" ]]; then
    CUBE_SANDBOX_ETH_NAME="$(detect_primary_interface || true)"
  fi
  if [[ -n "${CUBE_SANDBOX_ETH_NAME:-}" ]]; then
    local eth_esc
    eth_esc="$(sed_escape_replacement "${CUBE_SANDBOX_ETH_NAME}")"
    sed -i "s/eth_name = \"[^\"]*\"/eth_name = \"${eth_esc}\"/" "${cfg}"
  fi
  if [[ -n "${CUBE_SANDBOX_NETWORK_CIDR:-}" ]]; then
    local cidr_esc
    cidr_esc="$(sed_escape_replacement "${CUBE_SANDBOX_NETWORK_CIDR}")"
    sed -i "s|cidr = \"[^\"]*\"|cidr = \"${cidr_esc}\"|" "${cfg}"
  fi
  # Read the MTU with ip, not from /sys/class/net: sysfs is mounted from the
  # host here, so it reports the host NIC (1500) rather than the Pod netns
  # interface the sandbox traffic actually leaves through. ip goes through
  # netlink in the current netns, which is the same namespace, and the same
  # tool, that detect_primary_interface resolved the name in.
  local mvm_link_mtu="" mvm_mtu_target
  if [[ -n "${CUBE_SANDBOX_ETH_NAME:-}" ]]; then
    mvm_link_mtu="$(ip -o link show dev "${CUBE_SANDBOX_ETH_NAME}" 2>/dev/null \
      | sed -n 's/.* mtu \([0-9]\{1,\}\).*/\1/p' | head -1)"
  fi
  # resolve_mvm_mtu reports its own rejection and exits the substitution
  # subshell, so propagate that status rather than printing a second, vaguer
  # line over the specific one.
  local mvm_mtu_pinned=""
  mvm_mtu_is_pinned "${CUBE_SANDBOX_NETWORK_MTU:-auto}" && mvm_mtu_pinned=1
  mvm_mtu_target="$(resolve_mvm_mtu "${CUBE_SANDBOX_NETWORK_MTU:-auto}" "${mvm_link_mtu}" "${cfg}")" || exit 1
  [[ "${mvm_mtu_target}" =~ ^[0-9]+$ ]] || fail "resolve_mvm_mtu returned \"${mvm_mtu_target}\""
  if [[ "${mvm_mtu_target}" != "0" ]]; then
    patch_mvm_mtu "${cfg}" "${mvm_mtu_target}" "${mvm_mtu_pinned}"
  fi
  if [[ -n "${CUBE_EGRESS_ADMIN_PORT:-}" ]]; then
    [[ "${CUBE_EGRESS_ADMIN_PORT}" =~ ^[0-9]+$ ]] || fail "CUBE_EGRESS_ADMIN_PORT must be a positive integer"
    local egress_admin_url="http://127.0.0.1:${CUBE_EGRESS_ADMIN_PORT}"
    local egress_admin_url_esc
    egress_admin_url_esc="$(sed_escape_replacement "${egress_admin_url}")"
    sed -i "s|cube_egress_admin_url = \"[^\"]*\"|cube_egress_admin_url = \"${egress_admin_url_esc}\"|" "${cfg}"
  fi
  if [[ "${CUBE_JFS_ENABLED:-0}" == "1" ]]; then
    patch_cow_jfs_opt_in \
      "${cfg}" \
      "${CUBE_JFS_MOUNT_PATH:-/data/cubelet/storage/jfs}" \
      "${CUBE_JFS_ROOT:-.}" \
      "${CUBE_JFS_CACHE_DIR:-/data/cubelet/jfs-cache}"
  fi
  if [[ "${CUBE_CUBESTOR_ENABLED:-0}" == "1" ]]; then
    local cubestor_real_bin="${CUBE_CUBESTOR_STAGED_CLI:-${TOOLBOX_ROOT}/cubestor/bin/cubestorcli}"
    local cubestor_cli_wrapper="${CUBE_CUBESTOR_CLI_WRAPPER:-/usr/local/bin/cubestorcli}"
    install_cubestorcli_wrapper \
      "${cubestor_real_bin}" \
      "${cubestor_cli_wrapper}" \
      "${CUBE_CUBESTOR_CLI_HOST_NETNS:-0}"
    patch_cow_cubestor_opt_in \
      "${cfg}" \
      "${CUBE_CUBESTOR_CONFIG_PATH:-/etc/cubestor/cubestor.conf}" \
      "${cubestor_cli_wrapper}" \
      "${CUBE_CUBESTOR_CONTROL_SOCKET:-/run/cubestor/cubestord.ctl}" \
      "${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}" \
      "${CUBE_CUBESTOR_SHARE_DIR:-/data/cubelet/storage/cubestor/share}" \
      "${CUBE_CUBESTOR_COMMAND_TIMEOUT_MS:-}" \
      "${CUBE_CUBESTOR_SYNC_TIMEOUT_MS:-}" \
      "${CUBE_CUBESTOR_VERIFY_CRC:-}"
  fi
  if [[ -n "${CUBE_TAP_INIT_NUM:-}" ]]; then
    [[ "${CUBE_TAP_INIT_NUM}" =~ ^[0-9]+$ ]] || fail "CUBE_TAP_INIT_NUM must be a non-negative integer"
    patch_int_key_in_section "${cfg}" "io.cubelet.internal.v1.network" "tap_init_num" \
      "$(normalize_uint "${CUBE_TAP_INIT_NUM}")"
  fi
  if [[ -n "${CUBE_CGROUP_POOL_SIZE:-}" ]]; then
    [[ "${CUBE_CGROUP_POOL_SIZE}" =~ ^[0-9]+$ ]] || fail "CUBE_CGROUP_POOL_SIZE must be a non-negative integer"
    patch_int_key_in_section "${cfg}" "io.cubelet.internal.v1.cgroup" "pool_size" \
      "$(normalize_uint "${CUBE_CGROUP_POOL_SIZE}")"
  fi
  if [[ -n "${CUBE_WORKFLOW_CONCURRENT:-}" ]]; then
    [[ "${CUBE_WORKFLOW_CONCURRENT}" =~ ^[0-9]+$ ]] || fail "CUBE_WORKFLOW_CONCURRENT must be a non-negative integer"
    sed -i "s/concurrent = [0-9]\+/concurrent = ${CUBE_WORKFLOW_CONCURRENT}/g" "${cfg}"
  fi

  mkdir -p \
    /tmp/cube \
    /data/log/Cubelet \
    /data/log/CubeShim \
    /data/log/CubeVmm \
    /data/cube-shim/disks \
    /data/snapshot_pack/disks \
    /data/cubelet/state \
    "${TOOLBOX_ROOT}/cube-snapshot" \
    "${TOOLBOX_ROOT}/cube-vs/network"
  [[ -x "${TOOLBOX_ROOT}/cube-vs/network/bin/cubevsmapdump" ]] || fail "missing cubevsmapdump after cube-vs stage"
  mkdir -p /usr/local/bin
  ln -sf "${TOOLBOX_ROOT}/cube-vs/network/bin/cubevsmapdump" /usr/local/bin/cubevsmapdump

  if ! findmnt --mountpoint /data/cubelet/state >/dev/null 2>&1; then
    mount --bind /data/cubelet/state /data/cubelet/state
    log "bound /data/cubelet/state to hostPath (skip state tmpfs)"
  fi

  if [[ -z "${CUBE_SHUTDOWN_NODE:-}" ]]; then
    kill_pidfile cubelet
  fi
  supervise_cubelet "${bin}" "${cfg}" "${dyn}"
}

main() {
  [[ -n "${CUBE_COMPONENT}" ]] || fail "CUBE_COMPONENT is required"
  case "${CUBE_ROLE}" in
    install) run_install ;;
    run)
      case "${CUBE_COMPONENT}" in
        cubelet) run_cubelet ;;
        *) fail "CUBE_ROLE=run not supported for ${CUBE_COMPONENT}" ;;
      esac
      ;;
    *) fail "unknown CUBE_ROLE=${CUBE_ROLE}" ;;
  esac
}

if [[ -n "${CUBE_SHUTDOWN_NODE:-}" && "${CUBE_COMPONENT:-}" == "cubelet" && "${CUBE_ROLE:-}" == "run" ]]; then
  mkdir -p /data/cubelet/state
  exec 9>/data/cubelet/state/cubelet-entrypoint.lock
  flock -w 30 9 || fail "another Cubelet entrypoint still owns the host state"
fi

main "$@"
