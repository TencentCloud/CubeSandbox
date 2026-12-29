#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for cleanup-node-host.sh mount classification, single-layer stack
# peeling, DATA_SHARED protection, stale FUSE fallback, and path validation.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./cleanup-node-host.sh
source "${SCRIPT_DIR}/cleanup-node-host.sh"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT
BASE="$(realpath -m "${TMP_DIR}")"
ESC_SPACE='\040'

assert_eq() {
  local desc="$1" expected="$2" actual="$3"
  if [[ "${expected}" != "${actual}" ]]; then
    echo "FAIL: ${desc}" >&2
    echo "  expected:" >&2
    printf '    %s\n' "${expected}" >&2
    echo "  actual:" >&2
    printf '    %s\n' "${actual}" >&2
    exit 1
  fi
}

assert_contains() {
  local desc="$1" needle="$2" haystack="$3"
  if ! printf '%s\n' "${haystack}" | grep -Fq -- "${needle}"; then
    echo "FAIL: ${desc}: missing '${needle}' in output:" >&2
    printf '%s\n' "${haystack}" >&2
    exit 1
  fi
}

assert_not_contains() {
  local desc="$1" needle="$2" haystack="$3"
  if printf '%s\n' "${haystack}" | grep -Fq -- "${needle}"; then
    echo "FAIL: ${desc}: unexpected '${needle}' in output:" >&2
    printf '%s\n' "${haystack}" >&2
    exit 1
  fi
}

dry_run_stubs() {
  DRY_RUN=1
  id() { echo 0; }
  command() { return 1; }
}

# Remove the last (topmost) mountinfo line whose raw $5 matches $1.
pop_top_mount_entry() {
  local raw_mp="${1// /\\040}"
  TARGET_MP="${raw_mp}" awk '
    { lines[NR] = $0; if ($5 == ENVIRON["TARGET_MP"]) drop = NR }
    END { for (i = 1; i <= NR; i++) if (i != drop) print lines[i] }
  ' "${MOUNTINFO_FILE}" >"${MOUNTINFO_FILE}.tmp"
  mv "${MOUNTINFO_FILE}.tmp" "${MOUNTINFO_FILE}"
}

# Shared fake umount that logs calls and pops the topmost mountinfo entry.
# If FAKE_UMOUNT_FAIL_PATH is set, regular umount fails for that path.
install_fake_umount() {
  FAKE_UMOUNT_LOG="$1"
  FAKE_UMOUNT_FAIL_PATH="${2:-}"
  : >"${FAKE_UMOUNT_LOG}"

  umount() {
    local lazy=0
    if [[ "${1:-}" == "-l" ]]; then
      lazy=1
      shift
    fi
    [[ "${1:-}" == "--" ]] && shift
    local mp="${1:-}"
    if [[ "${lazy}" -eq 1 ]]; then
      printf 'umount -l %s\n' "${mp}" >>"${FAKE_UMOUNT_LOG}"
      pop_top_mount_entry "${mp}"
      return 0
    fi
    printf '%s\n' "${mp}" >>"${FAKE_UMOUNT_LOG}"
    if [[ -n "${FAKE_UMOUNT_FAIL_PATH}" && "${mp}" == "${FAKE_UMOUNT_FAIL_PATH}" ]]; then
      return 1
    fi
    pop_top_mount_entry "${mp}"
    return 0
  }
}

# 1. Deepest-first unmounting of Cube-managed mounts on loopback XFS:
#    fuse.juicefs under DATA_CUBELET/ and legacy self-bind state, while
#    ignoring sibling paths with a shared prefix.
(
  WORK="${BASE}/t1"
  CUBELET="${WORK}/cubelet"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-managed"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state ${CUBELET}/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
102 100 0:60 / ${CUBELET}/storage/cubestor/share rw,relatime shared:52 - fuse.juicefs JuiceFS:cubestor rw
103 100 0:61 / ${CUBELET}/storage/jfs rw,relatime shared:53 - fuse.juicefs JuiceFS:jfs rw
105 25 253:1 /sibling ${WORK}/cubelet2 rw,relatime shared:55 - ext4 /dev/vda1 rw
EOF
  DATA_CUBELET="${CUBELET}"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-1.log"
  unmount_managed_tree "${CUBELET}" >/dev/null

  expected="$(printf '%s\n' \
    "${CUBELET}/storage/cubestor/share" \
    "${CUBELET}/storage/jfs" \
    "${CUBELET}/state" \
    "${CUBELET}")"
  assert_eq "unmounts managed mounts deepest-first then parent" "${expected}" "$(cat "${TMP_DIR}/umount-1.log")"
  if ! is_mounted "${WORK}/cubelet2"; then
    echo "FAIL: sibling prefix ${WORK}/cubelet2 must remain mounted" >&2
    exit 1
  fi
)

# 2. Stacked-mount bypass regression: a Cube-managed self-bind stacked on top of
#    an operator NFS mount at the same path peels ONLY the managed top layer,
#    re-reads mountinfo, detects the underlying operator mount as unmanaged,
#    leaves the operator mount intact, and skips unmounting the target.
(
  WORK="${BASE}/t2"
  CUBELET="${WORK}/cubelet"
  NESTED="${CUBELET}/nested"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-stacked"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:80 /export/team ${NESTED} rw,relatime shared:51 - nfs4 10.0.0.1:/export/team rw
102 101 0:80 /export/team ${NESTED} rw,relatime shared:52 - nfs4 10.0.0.1:/export/team rw
EOF
  DATA_CUBELET="${CUBELET}"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-2.log"
  if out="$(unmount_managed_tree "${CUBELET}" 2>&1)"; then
    echo "FAIL: unmount_managed_tree must return non-zero when an underlying operator mount is exposed" >&2
    exit 1
  fi
  assert_eq "peels only the top managed self-bind layer" "${NESTED}" "$(cat "${TMP_DIR}/umount-2.log")"
  if ! is_mounted "${NESTED}"; then
    echo "FAIL: underlying operator NFS mount at ${NESTED} must remain mounted" >&2
    exit 1
  fi
  if ! is_mounted "${CUBELET}"; then
    echo "FAIL: ${CUBELET} must remain mounted when underlying operator mount remains" >&2
    exit 1
  fi
  assert_contains "manual umount hint for exposed operator mount" "umount -- ${NESTED}" "${out}"
)

# 3. Allowlist boundaries: arbitrary tmpfs under DATA_CUBELET and fuse.juicefs
#    outside DATA_CUBELET are unmanaged (never unmounted).
(
  WORK="${BASE}/t3"
  CUBELET="${WORK}/cubelet"
  SHARED="${WORK}/cube-shared"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-allowlist"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:70 / ${CUBELET}/operator-tmpfs rw,relatime shared:51 - tmpfs none rw
102 25 253:1 /data/cube-shared ${SHARED} rw,relatime shared:52 - ext4 /dev/vda1 rw
103 102 0:71 / ${SHARED}/other-jfs rw,relatime shared:53 - fuse.juicefs JuiceFS:other rw
EOF
  DATA_CUBELET="${CUBELET}"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-3.log"
  if unmount_managed_tree "${CUBELET}" >/dev/null 2>&1; then
    echo "FAIL: arbitrary tmpfs under DATA_CUBELET must be treated as unmanaged" >&2
    exit 1
  fi
  if unmount_managed_tree "${SHARED}" >/dev/null 2>&1; then
    echo "FAIL: fuse.juicefs outside DATA_CUBELET must be treated as unmanaged" >&2
    exit 1
  fi
  assert_eq "no unmanaged mounts were unmounted" "" "$(cat "${TMP_DIR}/umount-3.log")"
)

# 4. Stale fuse.juicefs mount (ENOTCONN): regular umount failure falls back to
#    one lazy detach.
(
  WORK="${BASE}/t4"
  CUBELET="${WORK}/cubelet"
  SHARE="${CUBELET}/storage/cubestor/share"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-stale-fuse"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / ${SHARE} rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
EOF
  DATA_CUBELET="${CUBELET}"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-4.log" "${SHARE}"
  unmount_managed_tree "${CUBELET}" >/dev/null
  expected="$(printf '%s\n' \
    "${SHARE}" \
    "umount -l ${SHARE}" \
    "${CUBELET}")"
  assert_eq "stale fuse falls back to one lazy detach" "${expected}" "$(cat "${TMP_DIR}/umount-4.log")"
  if is_mounted "${CUBELET}"; then
    echo "FAIL: ${CUBELET} should be unmounted after stale fuse fallback succeeds" >&2
    exit 1
  fi

  SHARE_SUB="${SHARE}/sub"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-stale-fuse-child"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / ${SHARE} rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
102 101 0:80 /export/team ${SHARE_SUB} rw,relatime shared:52 - nfs4 10.0.0.1:/export/team rw
EOF
  install_fake_umount "${TMP_DIR}/umount-4b.log" "${SHARE}"
  if unmount_managed_tree "${CUBELET}" >/dev/null 2>&1; then
    echo "FAIL: lazy detach must not be used when an unmanaged mount is nested beneath the fuse mount" >&2
    exit 1
  fi
  assert_eq "no lazy detach over unmanaged descendant" "${SHARE}" "$(cat "${TMP_DIR}/umount-4b.log")"
  if ! is_mounted "${SHARE}" || ! is_mounted "${SHARE_SUB}"; then
    echo "FAIL: fuse parent and nested operator mount must remain mounted" >&2
    exit 1
  fi
)

# 5. DATA_SHARED protection in main():
#    (a) Target containing DATA_SHARED is skipped before any unmount, and the
#        loopback image is kept.
#    (b) When DATA_SHARED is an ancestor of DATA_CUBELET, nested Cube mounts
#        are still managed and cleaned (no ancestor-prefix misclassification).
(
  WORK="${BASE}/t5a"
  CUBELET="${WORK}/cube"
  DATA_CUBELET="${CUBELET}"
  DATA_SHARED="${CUBELET}/shared"
  LOOPBACK_IMAGE_PATH="${WORK}/xfs.img"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-ancestor-skip"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
30 25 0:61 /export/shared ${DATA_SHARED} rw,relatime shared:52 - nfs4 10.0.0.1:/export/shared rw
EOF
  dry_run_stubs
  if out="$(main 2>&1)"; then
    echo "FAIL: main() must return non-zero when DATA_CUBELET contains DATA_SHARED" >&2
    exit 1
  fi
  assert_not_contains "main skip before unmount" "DRY_RUN: umount -- ${CUBELET}" "${out}"
  assert_not_contains "main skip removal" "DRY_RUN: rm -rf -- ${CUBELET}" "${out}"
  assert_not_contains "loopback image kept" "DRY_RUN: rm -rf -- ${LOOPBACK_IMAGE_PATH}" "${out}"
  assert_not_contains "operator DATA_SHARED not unmounted" "DRY_RUN: umount -- ${DATA_SHARED}" "${out}"
  assert_contains "DATA_SHARED skip warning" "skipping unmount and removal of ${CUBELET}" "${out}"
)

(
  WORK="${BASE}/t5b"
  DATA_SHARED="${WORK}/mnt-data"
  DATA_CUBELET="${DATA_SHARED}/cubelet"
  LOOPBACK_IMAGE_PATH="${WORK}/xfs.img"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-ancestor-shared"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
30 25 253:1 ${DATA_SHARED} ${DATA_SHARED} rw,relatime shared:2 - ext4 /dev/vda1 rw
100 25 7:0 / ${DATA_CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / ${DATA_CUBELET}/storage/jfs rw,relatime shared:51 - fuse.juicefs JuiceFS:jfs rw
EOF
  dry_run_stubs
  out="$(main 2>&1)"
  assert_not_contains "DATA_SHARED ancestor must not skip cleanup" "skipping unmount and removal of ${DATA_CUBELET}" "${out}"
  assert_contains "nested fuse managed under DATA_SHARED ancestor" "DRY_RUN: umount -- ${DATA_CUBELET}/storage/jfs" "${out}"
  assert_contains "target unmount under DATA_SHARED ancestor" "DRY_RUN: umount -- ${DATA_CUBELET}" "${out}"
  assert_contains "target removal under DATA_SHARED ancestor" "DRY_RUN: rm -rf -- ${DATA_CUBELET}" "${out}"
  assert_contains "DATA_SHARED self-bind unmounted" "DRY_RUN: umount -- ${DATA_SHARED}" "${out}"
)

# 6. Escaped mountinfo paths (spaces and single quotes) are decoded without
#    eval injection, and a failed regular umount is not retried.
(
  WORK="${BASE}/t6a"
  CUBELET="${WORK}/cubelet"
  SPECIAL="${CUBELET}/dir with 'quote'"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-special"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /dir${ESC_SPACE}with${ESC_SPACE}'quote' ${CUBELET}/dir${ESC_SPACE}with${ESC_SPACE}'quote' rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
EOF
  DATA_CUBELET="${CUBELET}"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-6.log"
  unmount_managed_tree "${CUBELET}" >/dev/null
  expected="$(printf '%s\n' "${SPECIAL}" "${CUBELET}")"
  assert_eq "decodes spaces/quotes safely" "${expected}" "$(cat "${TMP_DIR}/umount-6.log")"
)

(
  WORK="${BASE}/t6b"
  CUBELET="${WORK}/cubelet"
  STATE="${CUBELET}/state"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-busy"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state ${STATE} rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
EOF
  DATA_CUBELET="${CUBELET}"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-7.log" "${STATE}"
  if unmount_managed_tree "${CUBELET}" >/dev/null 2>&1; then
    echo "FAIL: persistent busy submount must return non-zero" >&2
    exit 1
  fi
  assert_eq "failed umount is attempted once and stops before parent" "${STATE}" "$(cat "${TMP_DIR}/umount-7.log")"
  if ! is_mounted "${CUBELET}"; then
    echo "FAIL: parent ${CUBELET} must remain mounted when child unmount fails" >&2
    exit 1
  fi
)

# 7. normalize_abs_path and validate_cleanup_dir reject unsafe and top-level paths.
(
  for bad in "" "/" "////" "/data" "/usr" "/var" "/tmp" "relative/path" "/data/../etc" "/data/./cubelet"; do
    norm="$(normalize_abs_path "${bad}")"
    if validate_cleanup_dir DATA_CUBELET "${norm}" 2>/dev/null; then
      echo "FAIL: unsafe path '${bad}' (normalized '${norm}') must be rejected" >&2
      exit 1
    fi
  done
  assert_eq "normalize collapses slashes" "/data/cubelet" "$(normalize_abs_path "/data///cubelet///")"
  assert_eq "normalize preserves root" "/" "$(normalize_abs_path "////")"
  validate_cleanup_dir DATA_CUBELET "$(normalize_abs_path "/data///cubelet///")"
)

# 8. is_self_bind detects self-bind on a separate /data partition (including
#    escaped spaces) and rejects operator NFS and cross-directory binds.
(
  DATA_ROOT="${BASE}/t8/data"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-bind"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
30 25 259:1 / ${DATA_ROOT} rw,relatime shared:2 - ext4 /dev/nvme0n1 rw
106 30 0:61 /export/shared ${DATA_ROOT}/shared rw,relatime shared:55 - nfs4 10.0.0.1:/export/shared rw
107 30 259:1 /shared${ESC_SPACE}self ${DATA_ROOT}/shared${ESC_SPACE}self rw,relatime shared:56 - ext4 /dev/nvme0n1 rw
108 30 259:1 /other ${DATA_ROOT}/cross-bind rw,relatime shared:57 - ext4 /dev/nvme0n1 rw
EOF
  if is_self_bind "${DATA_ROOT}/shared"; then
    echo "FAIL: operator NFS mount must not be treated as self-bind" >&2
    exit 1
  fi
  if is_self_bind "${DATA_ROOT}/cross-bind"; then
    echo "FAIL: cross-directory bind mount must not be treated as self-bind" >&2
    exit 1
  fi
  if ! is_self_bind "${DATA_ROOT}/shared self"; then
    echo "FAIL: self-bind on separate /data partition with escaped space must be detected" >&2
    exit 1
  fi
)

# 9. Symlinked ancestor (e.g. /data -> /mnt/ssd/data): mountinfo records the
#    canonicalized path, so lookups must resolve symlinks and unmount nested
#    JuiceFS + loopback XFS cleanly.
(
  real_base="${BASE}/t9/real-ssd/data"
  link_base="${BASE}/t9/data-link"
  mkdir -p "${real_base}/cubelet/storage/cubestor/share"
  ln -s "${real_base}" "${link_base}"
  DATA_CUBELET="${link_base}/cubelet"
  canon_cubelet="$(resolve_mount_path "${DATA_CUBELET}")"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-symlink"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${canon_cubelet} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / ${canon_cubelet}/storage/cubestor/share rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-9.log"
  if ! is_mounted "${DATA_CUBELET}"; then
    echo "FAIL: is_mounted must detect mount through symlinked ancestor" >&2
    exit 1
  fi
  unmount_managed_tree "${DATA_CUBELET}" >/dev/null
  expected="$(printf '%s\n' \
    "${canon_cubelet}/storage/cubestor/share" \
    "${canon_cubelet}")"
  assert_eq "unmounts nested JuiceFS and parent through symlinked ancestor" "${expected}" "$(cat "${TMP_DIR}/umount-9.log")"
  if is_mounted "${DATA_CUBELET}"; then
    echo "FAIL: symlinked DATA_CUBELET must be unmounted" >&2
    exit 1
  fi
)

# 10. Target-level stacked mount: a self-bind stacked over an operator NFS mount
#     on DATA_CUBE_SHIM peels ONLY the top self-bind, leaves the operator NFS
#     mount intact, and returns non-zero so the directory is not removed.
(
  SHIM="${BASE}/t10/cube-shim"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-target-stacked"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 0:80 /export/shim ${SHIM} rw,relatime shared:50 - nfs4 10.0.0.1:/export/shim rw
101 100 0:80 /export/shim ${SHIM} rw,relatime shared:51 - nfs4 10.0.0.1:/export/shim rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-10.log"
  if unmount_managed_tree "${SHIM}" >/dev/null 2>&1; then
    echo "FAIL: target-level self-bind over operator NFS must return non-zero" >&2
    exit 1
  fi
  assert_eq "peels only the top self-bind on target" "${SHIM}" "$(cat "${TMP_DIR}/umount-10.log")"
  if ! is_mounted "${SHIM}"; then
    echo "FAIL: underlying operator NFS mount at ${SHIM} must remain mounted" >&2
    exit 1
  fi

  WORK="${BASE}/t10b"
  CUBELET="${WORK}/cubelet"
  DATA_CUBELET="${CUBELET}"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-xfs-stack"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 259:1 / ${CUBELET} rw,relatime shared:50 - xfs /dev/nvme0n1 rw
101 100 7:0 / ${CUBELET} rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
102 101 7:0 / ${CUBELET} rw,relatime shared:52 - xfs /dev/loop0 rw,prjquota
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-10b.log"
  if unmount_managed_tree "${CUBELET}" >/dev/null 2>&1; then
    echo "FAIL: operator XFS exposed beneath Cube XFS must return non-zero" >&2
    exit 1
  fi
  expected="$(printf '%s\n' "${CUBELET}" "${CUBELET}")"
  assert_eq "peels self-bind and one Cube XFS layer, keeps operator XFS" "${expected}" "$(cat "${TMP_DIR}/umount-10b.log")"
  if ! is_mounted "${CUBELET}"; then
    echo "FAIL: underlying operator XFS at ${CUBELET} must remain mounted" >&2
    exit 1
  fi
)

# 11. main() honors custom LOOPBACK_IMAGE_PATH when DATA_CUBELET is cleanly
#     unmounted and announced for removal.
(
  WORK="${BASE}/t11"
  DATA_CUBELET="${WORK}/cubelet"
  LOOPBACK_IMAGE_PATH="${WORK}/custom-cubelet-xfs.img"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-main-ok"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${DATA_CUBELET} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / ${DATA_CUBELET}/storage/cubestor/share rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
EOF
  dry_run_stubs
  out="$(main 2>&1)"
  assert_contains "nested fuse umount" "DRY_RUN: umount -- ${DATA_CUBELET}/storage/cubestor/share" "${out}"
  assert_contains "custom loopback image removal" "DRY_RUN: rm -rf -- ${LOOPBACK_IMAGE_PATH}" "${out}"
)

echo "ok: cleanup-node-host.sh mount cleanup and safety checks passed"
