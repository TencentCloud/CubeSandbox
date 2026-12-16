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

UMOUNT_RETRY_SLEEP=0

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

# Remove the last (topmost) mountinfo line whose unescaped $5 equals $1.
pop_top_mount_entry() {
  local mp="$1"
  TARGET_MP="${mp}" awk '
    function unescape(s,    out, i, len, c, oct, val) {
      out = ""
      len = length(s)
      for (i = 1; i <= len; i++) {
        c = substr(s, i, 1)
        if (c == "\\" && i + 3 <= len) {
          oct = substr(s, i + 1, 3)
          if (oct ~ /^[0-7][0-7][0-7]$/) {
            val = (substr(oct, 1, 1) + 0) * 64 + (substr(oct, 2, 1) + 0) * 8 + (substr(oct, 3, 1) + 0)
            out = out sprintf("%c", val)
            i += 3
            continue
          }
        }
        out = out c
      }
      return out
    }
    { lines[NR] = $0; if (unescape($5) == ENVIRON["TARGET_MP"]) drop = NR }
    END { for (i = 1; i <= NR; i++) if (i != drop) print lines[i] }
  ' "${MOUNTINFO_FILE}" >"${MOUNTINFO_FILE}.tmp"
  mv "${MOUNTINFO_FILE}.tmp" "${MOUNTINFO_FILE}"
}

# Shared fake umount that logs calls and pops the topmost mountinfo entry.
# Set FAKE_UMOUNT_FAIL_PATH + FAKE_UMOUNT_FAIL_COUNT to simulate failures.
install_fake_umount() {
  FAKE_UMOUNT_LOG="$1"
  FAKE_UMOUNT_FAIL_PATH="${2:-}"
  FAKE_UMOUNT_FAIL_COUNT="${3:-0}"
  FAKE_UMOUNT_ATTEMPTS_FILE="${TMP_DIR}/attempts-$$-$RANDOM"
  : >"${FAKE_UMOUNT_LOG}"
  printf '0\n' >"${FAKE_UMOUNT_ATTEMPTS_FILE}"

  umount() {
    local lazy=0
    if [[ "${1:-}" == "-l" ]]; then
      lazy=1
      shift
    fi
    [[ "${1:-}" == "--" ]] && shift
    local mp="$1"
    if [[ "${lazy}" -eq 1 ]]; then
      printf 'umount -l %s\n' "${mp}" >>"${FAKE_UMOUNT_LOG}"
      pop_top_mount_entry "${mp}"
      return 0
    fi
    printf '%s\n' "${mp}" >>"${FAKE_UMOUNT_LOG}"
    if [[ -n "${FAKE_UMOUNT_FAIL_PATH}" && "${mp}" == "${FAKE_UMOUNT_FAIL_PATH}" ]]; then
      local n
      n="$(cat "${FAKE_UMOUNT_ATTEMPTS_FILE}")"
      n=$((n + 1))
      printf '%d\n' "${n}" >"${FAKE_UMOUNT_ATTEMPTS_FILE}"
      if [[ "${FAKE_UMOUNT_FAIL_COUNT}" == "always" || "${n}" -le "${FAKE_UMOUNT_FAIL_COUNT}" ]]; then
        return 1
      fi
    fi
    pop_top_mount_entry "${mp}"
    return 0
  }
}

# 1. Deepest-first unmounting of Cube-managed mounts on default loopback XFS:
#    fuse.juicefs under DATA_CUBELET/, overlay under DATA_CUBELET/root/tmpmounts/,
#    and legacy self-bind /data/cubelet/state, while ignoring siblings.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-managed"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
102 100 0:60 / /data/cubelet/storage/cubestor/share rw,relatime shared:52 - fuse.juicefs JuiceFS:cubestor rw
103 100 0:61 / /data/cubelet/storage/jfs rw,relatime shared:53 - fuse.juicefs JuiceFS:jfs rw
104 100 0:62 / /data/cubelet/root/tmpmounts/img-1 rw,relatime shared:54 - overlay overlay rw
105 25 253:1 /data/cubelet2 /data/cubelet2 rw,relatime shared:55 - ext4 /dev/vda1 rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-1.log"
  unmount_managed_tree "/data/cubelet" "/data/shared" >/dev/null

  expected="$(printf '%s\n' \
    "/data/cubelet/storage/cubestor/share" \
    "/data/cubelet/root/tmpmounts/img-1" \
    "/data/cubelet/storage/jfs" \
    "/data/cubelet/state" \
    "/data/cubelet")"
  assert_eq "unmounts managed mounts deepest-first then parent" "${expected}" "$(cat "${TMP_DIR}/umount-1.log")"
  if ! is_mounted "/data/cubelet2"; then
    echo "FAIL: sibling prefix /data/cubelet2 must remain mounted" >&2
    exit 1
  fi
)

# 2. Stacked-mount bypass regression: a Cube-managed self-bind stacked on top of
#    an operator NFS mount at the same path peels ONLY the managed top layer,
#    re-reads mountinfo, detects the underlying operator mount as unmanaged,
#    leaves the operator mount intact, and skips unmounting /data/cubelet.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-stacked"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:80 /export/team /data/cubelet/nested rw,relatime shared:51 - nfs4 10.0.0.1:/export/team rw
102 101 0:80 /export/team /data/cubelet/nested rw,relatime shared:52 - nfs4 10.0.0.1:/export/team rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-2.log"
  if out="$(unmount_managed_tree "/data/cubelet" "/data/shared" 2>&1)"; then
    echo "FAIL: unmount_managed_tree must return non-zero when an underlying operator mount is exposed" >&2
    exit 1
  fi
  assert_eq "peels only the top managed self-bind layer" "/data/cubelet/nested" "$(cat "${TMP_DIR}/umount-2.log")"
  if ! is_mounted "/data/cubelet/nested"; then
    echo "FAIL: underlying operator NFS mount at /data/cubelet/nested must remain mounted" >&2
    exit 1
  fi
  if ! is_mounted "/data/cubelet"; then
    echo "FAIL: /data/cubelet must remain mounted when underlying operator mount remains" >&2
    exit 1
  fi
  if ! printf '%s\n' "${out}" | grep -q 'umount -- /data/cubelet/nested'; then
    echo "FAIL: expected manual umount hint for exposed operator mount; got: ${out}" >&2
    exit 1
  fi
)

# 3. Allowlist boundaries: arbitrary tmpfs under DATA_CUBELET and fuse.juicefs
#    outside DATA_CUBELET are unmanaged (never unmounted).
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-allowlist"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:70 / /data/cubelet/operator-tmpfs rw,relatime shared:51 - tmpfs none rw
102 25 253:1 /data/cube-shared /data/cube-shared rw,relatime shared:52 - ext4 /dev/vda1 rw
103 102 0:71 / /data/cube-shared/other-jfs rw,relatime shared:53 - fuse.juicefs JuiceFS:other rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-3.log"
  if unmount_managed_tree "/data/cubelet" "/data/shared" >/dev/null 2>&1; then
    echo "FAIL: arbitrary tmpfs under DATA_CUBELET must be treated as unmanaged" >&2
    exit 1
  fi
  if unmount_managed_tree "/data/cube-shared" "/data/shared" >/dev/null 2>&1; then
    echo "FAIL: fuse.juicefs outside DATA_CUBELET must be treated as unmanaged" >&2
    exit 1
  fi
  assert_eq "no unmanaged mounts were unmounted" "" "$(cat "${TMP_DIR}/umount-3.log")"
)

# 4. Stale fuse.juicefs mount (ENOTCONN): falls back to fusermount -uz / umount -l
#    after regular umount fails 4 times.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-stale-fuse"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / /data/cubelet/storage/cubestor/share rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-4.log" "/data/cubelet/storage/cubestor/share" "always"
  fusermount() {
    [[ "${1:-}" == "-uz" && "${2:-}" == "--" ]] || return 1
    printf 'fusermount -uz %s\n' "$3" >>"${TMP_DIR}/umount-4.log"
    pop_top_mount_entry "$3"
    return 0
  }
  unmount_managed_tree "/data/cubelet" "/data/shared" >/dev/null
  if ! grep -qx 'fusermount -uz /data/cubelet/storage/cubestor/share' "${TMP_DIR}/umount-4.log"; then
    echo "FAIL: expected fusermount -uz fallback for stale fuse.juicefs; log:" >&2
    cat "${TMP_DIR}/umount-4.log" >&2
    exit 1
  fi
  if is_mounted "/data/cubelet"; then
    echo "FAIL: /data/cubelet should be unmounted after stale fuse.juicefs fallback succeeds" >&2
    exit 1
  fi
)

# 5. Protected DATA_SHARED:
#    (a) When DATA_SHARED is mounted beneath a target, it is never unmounted AND
#        never printed in manual `umount --` hints.
#    (b) In main(), if DATA_CUBELET is an ancestor of DATA_SHARED (even if
#        DATA_SHARED is just a plain directory, not mounted), main() fails fast
#        BEFORE calling unmount_managed_tree (zero umount on DATA_CUBELET) and
#        keeps LOOPBACK_IMAGE_PATH.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-protected"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 253:1 /data/cubelet /data/cubelet rw,relatime shared:50 - ext4 /dev/vda1 rw
101 100 0:61 /export/shared /data/cubelet/shared rw,relatime shared:51 - nfs4 10.0.0.1:/export/shared rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-5a.log"
  if out="$(unmount_managed_tree "/data/cubelet" "/data/cubelet/shared" 2>&1)"; then
    echo "FAIL: unmount_managed_tree must skip target containing mounted DATA_SHARED" >&2
    exit 1
  fi
  assert_eq "protected DATA_SHARED never unmounted" "" "$(cat "${TMP_DIR}/umount-5a.log")"
  if printf '%s\n' "${out}" | grep -q 'umount -- /data/cubelet/shared'; then
    echo "FAIL: protected DATA_SHARED must NOT be printed in manual umount hint; got: ${out}" >&2
    exit 1
  fi

  # (b) Plain-dir DATA_SHARED under DATA_CUBELET=/data/cube in main()
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-ancestor"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 259:1 / /data/cube rw,relatime shared:50 - ext4 /dev/nvme0n1 rw
EOF
  DATA_CUBELET="/data/cube"
  DATA_SHARED="/data/cube/shared"
  LOOPBACK_IMAGE_PATH="/mnt/custom-xfs.img"
  DRY_RUN=1
  id() { echo 0; }
  command() { return 1; }
  if out="$(main 2>&1)"; then
    echo "FAIL: main() must return non-zero when DATA_CUBELET is ancestor of DATA_SHARED" >&2
    exit 1
  fi
  if printf '%s\n' "${out}" | grep -q 'DRY_RUN: umount -- /data/cube'; then
    echo "FAIL: main() must skip DATA_CUBELET BEFORE unmounting when it contains DATA_SHARED; got: ${out}" >&2
    exit 1
  fi
  if printf '%s\n' "${out}" | grep -q 'DRY_RUN: rm -rf -- /mnt/custom-xfs.img'; then
    echo "FAIL: custom LOOPBACK_IMAGE_PATH must be kept when DATA_CUBELET is skipped; got: ${out}" >&2
    exit 1
  fi
)

# 6. Escaped mountinfo paths (spaces and single quotes) are decoded without eval
#    injection, and transient single-layer umount errors recover via retry.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-special"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 253:1 /data/cubelet /data/cubelet rw,relatime shared:50 - ext4 /dev/vda1 rw
101 100 253:1 /data/cubelet/dir\040with\040'quote' /data/cubelet/dir\040with\040'quote' rw,relatime shared:51 - ext4 /dev/vda1 rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-6.log" "/data/cubelet/dir with 'quote'" 2
  unmount_managed_tree "/data/cubelet" "/data/shared" >/dev/null
  expected="$(printf '%s\n' \
    "/data/cubelet/dir with 'quote'" \
    "/data/cubelet/dir with 'quote'" \
    "/data/cubelet/dir with 'quote'" \
    "/data/cubelet")"
  assert_eq "retries transient failure and decodes spaces/quotes safely" "${expected}" "$(cat "${TMP_DIR}/umount-6.log")"
)

# 7. Persistent umount failure does not abort under set -e and skips parent unmount.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-busy"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-7.log" "/data/cubelet/state" "always"
  if unmount_managed_tree "/data/cubelet" "/data/shared" >/dev/null 2>&1; then
    echo "FAIL: persistent busy submount must return non-zero" >&2
    exit 1
  fi
  expected="$(printf '%s\n' \
    "/data/cubelet/state" \
    "/data/cubelet/state" \
    "/data/cubelet/state" \
    "/data/cubelet/state")"
  assert_eq "retries 4 times then stops without unmounting parent" "${expected}" "$(cat "${TMP_DIR}/umount-7.log")"
)

# 8. Pure-bash normalize_abs_path and validate_cleanup_dir reject unsafe and top-level paths.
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

# 9. is_self_bind detects self-bind on separate /data partition (including escaped
#    spaces) and rejects operator NFS and cross-directory bind mounts.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-bind"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
30 25 259:1 / /data rw,relatime shared:2 - ext4 /dev/nvme0n1 rw
106 30 0:61 /export/shared /data/shared rw,relatime shared:55 - nfs4 10.0.0.1:/export/shared rw
107 30 259:1 /shared\040self /data/shared\040self rw,relatime shared:56 - ext4 /dev/nvme0n1 rw
108 30 259:1 /other /data/cross-bind rw,relatime shared:57 - ext4 /dev/nvme0n1 rw
EOF
  if is_self_bind "/data/shared"; then
    echo "FAIL: operator NFS mount /data/shared must not be treated as self-bind" >&2
    exit 1
  fi
  if is_self_bind "/data/cross-bind"; then
    echo "FAIL: cross-directory bind mount /data/cross-bind must not be treated as self-bind" >&2
    exit 1
  fi
  if ! is_self_bind "/data/shared self"; then
    echo "FAIL: self-bind mount on separate /data partition with escaped space must be detected" >&2
    exit 1
  fi
)

# 10. main() honors custom LOOPBACK_IMAGE_PATH when DATA_CUBELET is cleanly unmounted,
#     and keeps it when DATA_CUBELET is skipped.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-main-ok"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / /data/cubelet/storage/cubestor/share rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
EOF
  LOOPBACK_IMAGE_PATH="/mnt/custom-cubelet-xfs.img"
  DRY_RUN=1
  id() { echo 0; }
  command() { return 1; }
  out="$(main 2>&1)"
  if ! printf '%s\n' "${out}" | grep -q 'DRY_RUN: rm -rf -- /mnt/custom-cubelet-xfs.img'; then
    echo "FAIL: expected custom LOOPBACK_IMAGE_PATH removal; got: ${out}" >&2
    exit 1
  fi
)

# 11. Symlinked ancestor (e.g. /data -> /mnt/ssd/data): mountinfo records the
#     canonicalized path, so query_mountinfo/is_mounted/unmount_managed_tree
#     must resolve symlinks and unmount nested JuiceFS + loopback XFS cleanly.
(
  real_base="${TMP_DIR}/real-ssd/data"
  link_base="${TMP_DIR}/data-link"
  mkdir -p "${real_base}/cubelet/storage/cubestor/share"
  ln -s "${real_base}" "${link_base}"
  canon_cubelet="$(resolve_mount_path "${link_base}/cubelet")"
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-symlink"
  cat >"${MOUNTINFO_FILE}" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / ${canon_cubelet} rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 0:60 / ${canon_cubelet}/storage/cubestor/share rw,relatime shared:51 - fuse.juicefs JuiceFS:cubestor rw
EOF
  DATA_CUBELET="${link_base}/cubelet"
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-11.log"
  if ! is_mounted "${DATA_CUBELET}"; then
    echo "FAIL: is_mounted must detect mount through symlinked ancestor" >&2
    exit 1
  fi
  unmount_managed_tree "${DATA_CUBELET}" "${TMP_DIR}/shared" >/dev/null
  expected="$(printf '%s\n' \
    "${canon_cubelet}/storage/cubestor/share" \
    "${canon_cubelet}")"
  assert_eq "unmounts nested JuiceFS and parent through symlinked ancestor" "${expected}" "$(cat "${TMP_DIR}/umount-11.log")"
  if is_mounted "${DATA_CUBELET}"; then
    echo "FAIL: symlinked DATA_CUBELET must be unmounted" >&2
    exit 1
  fi
)

# 12. Target-level stacked mount: a self-bind stacked over an operator NFS mount
#     on DATA_CUBE_SHIM peels ONLY the top self-bind, leaves the operator NFS
#     mount intact, and returns non-zero so the directory is not removed.
(
  MOUNTINFO_FILE="${TMP_DIR}/mountinfo-target-stacked"
  cat >"${MOUNTINFO_FILE}" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 0:80 /export/shim /data/cube-shim rw,relatime shared:50 - nfs4 10.0.0.1:/export/shim rw
101 100 0:80 /export/shim /data/cube-shim rw,relatime shared:51 - nfs4 10.0.0.1:/export/shim rw
EOF
  DRY_RUN=0
  install_fake_umount "${TMP_DIR}/umount-12.log"
  if unmount_managed_tree "/data/cube-shim" "/data/shared" >/dev/null 2>&1; then
    echo "FAIL: target-level self-bind over operator NFS must return non-zero" >&2
    exit 1
  fi
  assert_eq "peels only the top self-bind on target" "/data/cube-shim" "$(cat "${TMP_DIR}/umount-12.log")"
  if ! is_mounted "/data/cube-shim"; then
    echo "FAIL: underlying operator NFS mount at /data/cube-shim must remain mounted" >&2
    exit 1
  fi
)

echo "ok: cleanup-node-host.sh redesigned mount unmounting and safety checks passed"
