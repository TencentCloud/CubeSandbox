# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Install-time hints for layered EROFS template rootfs (CUBE_ROOTFS_FORMAT).
# Everything here is advisory: it prints what a node or a setting is missing
# and never fails an install. Sourced by install.sh, which defines log() and
# warn(); fallbacks keep the helpers usable from tests.

if [[ "${ONE_CLICK_EROFS_PREFLIGHT_LIB_LOADED:-0}" == "1" ]]; then
  return 0
fi
ONE_CLICK_EROFS_PREFLIGHT_LIB_LOADED=1

if ! type log >/dev/null 2>&1; then
  log() {
    echo "[one-click] $*" >&2
  }
fi

if ! type warn >/dev/null 2>&1; then
  warn() {
    echo "[one-click] WARNING: $*" >&2
  }
fi

# erofs_rootfs_format prints CUBE_ROOTFS_FORMAT normalized the way CubeMaster
# reads it (trimmed, lower case); empty means ext4.
erofs_rootfs_format() {
  printf '%s' "${CUBE_ROOTFS_FORMAT:-}" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]'
}

# erofs_artifact_object_store_configured succeeds when template artifacts go
# to an object store layered EROFS blobs can live in, mirroring CubeMaster:
# CUBE_ARTIFACT_STORE_BACKEND=fs, or s3 with endpoint, bucket and both keys.
erofs_artifact_object_store_configured() {
  local backend
  backend="$(printf '%s' "${CUBE_ARTIFACT_STORE_BACKEND:-s3}" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
  [[ "${backend}" == "fs" ]] && return 0
  [[ -n "${CUBE_S3_ENDPOINT:-}" && -n "${CUBE_S3_BUCKET:-}" ]] || return 1
  [[ -n "${CUBE_S3_ACCESS_KEY_ID:-${CUBE_S3_ACCESS_KEY:-}}" ]] || return 1
  [[ -n "${CUBE_S3_SECRET_ACCESS_KEY:-${CUBE_S3_SECRET_KEY:-}}" ]] || return 1
}

# erofs_rootfs_format_hint ROLE warns when CUBE_ROOTFS_FORMAT is set to
# something CubeMaster will not act on. CubeMaster builds ext4 in both cases,
# so the install goes on; the warning only saves a confused first build.
erofs_rootfs_format_hint() {
  local role="${1:-control}" format
  format="$(erofs_rootfs_format)"
  case "${format}" in
    ""|ext4)
      return 0
      ;;
    erofs)
      ;;
    *)
      warn "CUBE_ROOTFS_FORMAT=${CUBE_ROOTFS_FORMAT} is neither ext4 nor erofs; CubeMaster ignores it and builds ext4 templates."
      return 0
      ;;
  esac
  if [[ "${role}" == "compute" ]]; then
    log "CUBE_ROOTFS_FORMAT is read by CubeMaster on the control node; it has no effect on a compute node."
    return 0
  fi
  if ! erofs_artifact_object_store_configured; then
    warn "CUBE_ROOTFS_FORMAT=erofs needs an artifact object store, but CUBE_ARTIFACT_STORE_BACKEND=${CUBE_ARTIFACT_STORE_BACKEND:-s3} has no complete CUBE_S3_* set.
  CubeMaster keeps building ext4 templates until CUBE_S3_ENDPOINT, CUBE_S3_BUCKET,
  CUBE_S3_ACCESS_KEY_ID and CUBE_S3_SECRET_ACCESS_KEY are set (the bundled MinIO
  fills them), or CUBE_ARTIFACT_STORE_BACKEND=fs."
  fi
  return 0
}

# erofs_template_image_dir prints the Cubelet template image directory
# (images.image_base_path). one-click keeps Cubelet's default, the
# cubebox_os_image directory under the install root.
erofs_template_image_dir() {
  printf '%s/cubebox_os_image\n' "${CUBE_SANDBOX_INSTALL_ROOT:-/usr/local/services/cubetoolbox}"
}

# erofs_existing_ancestor DIR prints DIR, or its nearest existing ancestor
# when DIR does not exist yet (a fresh install creates it later).
erofs_existing_ancestor() {
  local path="$1" parent
  while [[ ! -d "${path}" ]]; do
    parent="$(dirname "${path}")"
    [[ "${parent}" != "${path}" ]] || break
    path="${parent}"
  done
  printf '%s\n' "${path}"
}

# erofs_reflink_clone SRC DST clones SRC into DST sharing its extents, or
# fails. Exit status 2 means this host cannot tell (cp has no --reflink).
erofs_reflink_clone() {
  if ! cp --help 2>&1 | grep -q -- '--reflink'; then
    return 2
  fi
  cp --reflink=always -- "$1" "$2" 2>/dev/null
}

# erofs_reflink_probe DIR prints "supported", "unsupported" or "unknown" for
# the filesystem that holds DIR (or its nearest existing ancestor), by
# cloning a small scratch file there. Cubelet runs the same kind of check
# (FICLONERANGE) before it reports the erofs capability.
erofs_reflink_probe() {
  local dir scratch rc=0
  dir="$(erofs_existing_ancestor "$1")"
  scratch="$(mktemp -d "${dir%/}/.cube-reflink-probe.XXXXXX" 2>/dev/null)" || {
    echo unknown
    return 0
  }
  if ! head -c 65536 /dev/zero > "${scratch}/src" 2>/dev/null; then
    rm -rf "${scratch}"
    echo unknown
    return 0
  fi
  erofs_reflink_clone "${scratch}/src" "${scratch}/dst" || rc=$?
  rm -rf "${scratch}"
  case "${rc}" in
    0) echo supported ;;
    2) echo unknown ;;
    *) echo unsupported ;;
  esac
}

# erofs_filesystem_type DIR prints the filesystem type holding DIR, or empty.
erofs_filesystem_type() {
  df -T "$(erofs_existing_ancestor "$1")" 2>/dev/null | awk 'NR==2 {print $2}'
}

# check_template_dir_reflink_preflight tells the operator whether this node's
# template image directory can hold layered EROFS templates. Cubelet composes
# their read-only rootfs there with reflink; a node without it simply never
# reports the erofs capability and keeps running ext4 templates, so this only
# informs. It warns (instead of logging) when this install opts into erofs.
check_template_dir_reflink_preflight() {
  local dir result fs_type
  dir="$(erofs_template_image_dir)"
  result="$(erofs_reflink_probe "${dir}")"
  case "${result}" in
    supported)
      log "template image directory ${dir} supports reflink: this node can run layered EROFS templates"
      return 0
      ;;
    unknown)
      log "could not check reflink support for ${dir}; layered EROFS templates need it (Cubelet reports whether this node has it)"
      return 0
      ;;
  esac
  fs_type="$(erofs_filesystem_type "${dir}")"
  local msg="template image directory ${dir} (filesystem ${fs_type:-unknown}) does not support reflink.
  This node runs ext4 templates as usual but will not run layered EROFS templates
  (CUBE_ROOTFS_FORMAT=erofs): Cubelet composes their rootfs with reflink.
  To enable them, put ${dir} on XFS created with reflink=1 (the mkfs.xfs default
  since xfsprogs 5.1) or another reflink-capable filesystem."
  if [[ "$(erofs_rootfs_format)" == "erofs" ]]; then
    warn "${msg}"
  else
    log "note: ${msg}"
  fi
  return 0
}
