#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Guard test for cleanup-node-host.sh nested mount unmounting and safety guards.
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
SCRIPT="$SCRIPT_DIR/cleanup-node-host.sh"

bash -n "$SCRIPT"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# shellcheck source=deploy/kubernetes/chart/scripts/cleanup-node-host.sh
. "$SCRIPT"

UMOUNT_RETRY_SLEEP=0

# Shared fake umount that strips the topmost matching entry from MOUNTINFO_FILE.
fake_umount() {
  local target="$1"
  if [[ "$target" == "--" ]]; then
    target="$2"
  fi
  printf '%s\n' "$target" >>"$CALL_LOG"
  if [[ -n "${FAIL_COUNTER_FILE:-}" && -f "${FAIL_COUNTER_FILE}" ]]; then
    local remaining
    remaining="$(cat "$FAIL_COUNTER_FILE")"
    if [[ "$remaining" -gt 0 ]]; then
      printf '%s\n' "$((remaining - 1))" >"$FAIL_COUNTER_FILE"
      return 1
    fi
  fi
  TARGET_PATH="$target" awk "${MOUNTINFO_AWK_LIB}"'
    BEGIN { p = ENVIRON["TARGET_PATH"] }
    { lines[NR] = $0; if (unescape_mountinfo($5) == p) last = NR }
    END { for (i = 1; i <= NR; i++) if (i != last) print lines[i] }
  ' "$MOUNTINFO_FILE" >"$MOUNTINFO_FILE.tmp"
  mv "$MOUNTINFO_FILE.tmp" "$MOUNTINFO_FILE"
}

assert_eq() {
  local label="$1" expected="$2" actual="$3"
  if [[ "$actual" != "$expected" ]]; then
    echo "FAIL ($label):" >&2
    diff -u <(printf '%s\n' "$expected") <(printf '%s\n' "$actual") >&2 || true
    exit 1
  fi
}

# 1. Default loopback XFS topology with nested self-bind (/data/cubelet/state,
#    root=/state) AND leftover Cube-managed fuse.juicefs mounts (/data/cubelet/storage/jfs
#    and /data/cubelet/storage/cubestor/share). All must unmount deepest-first before
#    /data/cubelet itself.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-loopback-xfs"
  CALL_LOG="$TMP_DIR/calls-loopback-xfs.log"
  cat >"$MOUNTINFO_FILE" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
102 101 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
103 100 0:60 / /data/cubelet/storage/jfs rw,relatime shared:52 - fuse.juicefs JuiceFS:cube rw
104 100 0:62 / /data/cubelet/storage/cubestor/share rw,relatime shared:53 - fuse.juicefs JuiceFS:cubestor rw
EOF
  : >"$CALL_LOG"
  DRY_RUN=0
  mountpoint() { return 1; }
  umount() { fake_umount "$@"; }

  unmount_managed_tree "/data/cubelet" "/data/shared" >/dev/null
  expected="$(printf '%s\n' \
    '/data/cubelet/storage/cubestor/share' \
    '/data/cubelet/storage/jfs' \
    '/data/cubelet/state' \
    '/data/cubelet/state' \
    '/data/cubelet')"
  assert_eq "loopback XFS + fuse.juicefs nested unmount" "$expected" "$(cat "$CALL_LOG")"
)

# 2. Root-fs self-bind topology: deepest-first unmount, stacked mounts, escaped
#    spaces (\040), single quotes (no command injection), and sibling isolation.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-managed"
  CALL_LOG="$TMP_DIR/calls-managed.log"
  PWN_MARKER="$TMP_DIR/pwned-should-not-exist"
  cat >"$MOUNTINFO_FILE" <<EOF
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 253:1 /data/cubelet /data/cubelet rw,relatime shared:50 - ext4 /dev/vda1 rw
101 100 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
102 101 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
103 100 253:1 /data/cubelet/my\040state/sub /data/cubelet/my\040state/sub rw,relatime shared:52 - ext4 /dev/vda1 rw
104 100 253:1 /data/cubelet/x';touch\040${PWN_MARKER};# /data/cubelet/x';touch\040${PWN_MARKER};# rw,relatime shared:53 - ext4 /dev/vda1 rw
105 25 253:1 /data/cubelet-other /data/cubelet-other rw,relatime shared:54 - ext4 /dev/vda1 rw
EOF
  : >"$CALL_LOG"
  DRY_RUN=0
  mountpoint() { return 1; }
  umount() { fake_umount "$@"; }

  unmount_managed_tree "/data//cubelet///" "/data/shared" >/dev/null

  if [[ -e "$PWN_MARKER" ]]; then
    echo "FAIL: command injection executed via mountinfo path!" >&2
    exit 1
  fi

  expected="$(printf '%s\n' \
    "/data/cubelet/x';touch ${PWN_MARKER};#" \
    '/data/cubelet/my state/sub' \
    '/data/cubelet/state' \
    '/data/cubelet/state' \
    '/data/cubelet')"
  assert_eq "managed unmount order + quotes + spaces" "$expected" "$(cat "$CALL_LOG")"

  if ! is_mounted "/data/cubelet-other"; then
    echo "FAIL: sibling mount /data/cubelet-other must remain mounted" >&2
    exit 1
  fi
)

# 3. Non-self-bind operator mounts (NFS and cross-directory bind mount) beneath
#    DATA_CUBELET must NEVER be unmounted; warning names offending mounts and
#    unmount_managed_tree returns non-zero in both live mode and DRY_RUN=1.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-operator"
  CALL_LOG="$TMP_DIR/calls-operator.log"
  cat >"$MOUNTINFO_FILE" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
102 100 0:61 /export/team-data /data/cubelet/operator-nfs rw,relatime shared:52 - nfs4 10.0.0.1:/export/team-data rw
103 100 253:1 /srv/other-data /data/cubelet/operator-bind rw,relatime shared:53 - ext4 /dev/vda1 rw
EOF
  : >"$CALL_LOG"
  DRY_RUN=0
  mountpoint() { return 1; }
  umount() { fake_umount "$@"; }

  if live_out="$(unmount_managed_tree "/data/cubelet" "/data/shared")"; then
    echo "FAIL: unmount_managed_tree must return non-zero when operator mount remains" >&2
    exit 1
  fi
  assert_eq "only managed self-bind unmounted" "/data/cubelet/state" "$(cat "$CALL_LOG")"
  if [[ "$live_out" != *"/data/cubelet/operator-nfs"* || "$live_out" != *"/data/cubelet/operator-bind"* ]]; then
    echo "FAIL: warning must identify offending mounts; got: $live_out" >&2
    exit 1
  fi
  if ! is_mounted "/data/cubelet/operator-nfs" || ! is_mounted "/data/cubelet/operator-bind"; then
    echo "FAIL: operator mounts must remain mounted" >&2
    exit 1
  fi
  if ! is_mounted "/data/cubelet"; then
    echo "FAIL: parent mount must remain mounted when operator submount exists" >&2
    exit 1
  fi

  # Same protection must apply in DRY_RUN=1: no DRY_RUN umount proposed for operator mounts or parent.
  DRY_RUN=1
  if dry_out="$(unmount_managed_tree "/data/cubelet" "/data/shared")"; then
    echo "FAIL: DRY_RUN unmount_managed_tree must return non-zero when operator mount exists" >&2
    exit 1
  fi
  if printf '%s\n' "$dry_out" | grep -q 'DRY_RUN: umount -- /data/cubelet/operator-nfs'; then
    echo "FAIL: DRY_RUN must not propose unmounting operator-nfs" >&2
    exit 1
  fi
  if printf '%s\n' "$dry_out" | grep -q 'DRY_RUN: umount -- /data/cubelet$'; then
    echo "FAIL: DRY_RUN must not propose unmounting parent /data/cubelet" >&2
    exit 1
  fi
  if [[ "$dry_out" != *"/data/cubelet/operator-nfs"* ]]; then
    echo "FAIL: DRY_RUN warning must name offending mount; got: $dry_out" >&2
    exit 1
  fi
)

# 4. Ancestor DATA_CUBELET=/data must NOT bypass DATA_SHARED=/data/shared protection.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-ancestor"
  CALL_LOG="$TMP_DIR/calls-ancestor.log"
  cat >"$MOUNTINFO_FILE" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 253:1 /data/shared /data/shared rw,relatime shared:55 - ext4 /dev/vda1 rw
101 25 253:1 /data/state /data/state rw,relatime shared:56 - ext4 /dev/vda1 rw
EOF
  : >"$CALL_LOG"
  DRY_RUN=0
  mountpoint() { return 1; }
  umount() { fake_umount "$@"; }

  if unmount_managed_tree "/data" "/data/shared" >/dev/null; then
    echo "FAIL: unmount_managed_tree must return non-zero when protected DATA_SHARED is beneath target" >&2
    exit 1
  fi
  assert_eq "DATA_SHARED skipped during ancestor unmount" "/data/state" "$(cat "$CALL_LOG")"
  if ! is_mounted "/data/shared"; then
    echo "FAIL: DATA_SHARED must not be unmounted by ancestor cleanup" >&2
    exit 1
  fi
  if ! is_same_or_ancestor "/data" "/data/shared"; then
    echo "FAIL: is_same_or_ancestor must detect /data as ancestor of /data/shared" >&2
    exit 1
  fi
)

# 5. Retry behavior under set -e: transient EBUSY retries and succeeds; persistent
#    EBUSY exhausts 4 attempts and returns 1 without aborting the script.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-retry"
  CALL_LOG="$TMP_DIR/calls-retry.log"
  FAIL_COUNTER_FILE="$TMP_DIR/fail-count"
  cat >"$MOUNTINFO_FILE" <<'EOF'
101 25 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
EOF
  : >"$CALL_LOG"
  printf '2\n' >"$FAIL_COUNTER_FILE"
  DRY_RUN=0
  mountpoint() { return 1; }
  umount() { fake_umount "$@"; }

  unmount_path "/data/cubelet/state" >/dev/null
  assert_eq "transient EBUSY retries 3 times then succeeds" "3" "$(wc -l <"$CALL_LOG" | tr -d ' ')"

  cat >"$MOUNTINFO_FILE" <<'EOF'
101 25 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
EOF
  : >"$CALL_LOG"
  printf '10\n' >"$FAIL_COUNTER_FILE"
  if unmount_path "/data/cubelet/state" >/dev/null; then
    echo "FAIL: persistent EBUSY must return non-zero" >&2
    exit 1
  fi
  assert_eq "persistent EBUSY attempts exactly 4 times" "4" "$(wc -l <"$CALL_LOG" | tr -d ' ')"
)

# 6. Unsafe path validation (covers /, ////, empty, relative, and .. before rm -rf).
(
  for bad in "" "/" "////" "relative/path" "/data/../etc" "/data/./cubelet"; do
    norm="$(normalize_abs_path "$bad")"
    if validate_cleanup_dir DATA_CUBELET "$norm" 2>/dev/null; then
      echo "FAIL: unsafe path '$bad' (normalized '$norm') must be rejected" >&2
      exit 1
    fi
  done
  assert_eq "normalize collapses slashes" "/data/cubelet" "$(normalize_abs_path "/data///cubelet///")"
  validate_cleanup_dir DATA_CUBELET "$(normalize_abs_path "/data///cubelet///")"
)

# 7. is_self_bind works on both separate /data partition and root-fs (including spaces),
#    and rejects operator NFS mounts and cross-directory bind mounts.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-bind"
  cat >"$MOUNTINFO_FILE" <<'EOF'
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
  if ! is_self_bind "/data/shared self///"; then
    echo "FAIL: self-bind mount on separate /data partition with escaped space must be detected" >&2
    exit 1
  fi
)

# 8. DRY_RUN=1 on default loopback XFS emits deepest-first umount commands and returns 0.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-dry-ok"
  cat >"$MOUNTINFO_FILE" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
EOF
  DRY_RUN=1
  mountpoint() { return 1; }
  out="$(unmount_managed_tree "/data/cubelet" "/data/shared")"
  expected="$(printf '%s\n' \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet/state" \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet")"
  assert_eq "DRY_RUN loopback XFS managed tree" "$expected" "$out"
)

# 9. main() keeps /data/cubelet-xfs.img and returns non-zero when /data/cubelet is skipped.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-main-skip"
  cat >"$MOUNTINFO_FILE" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
102 100 0:61 /export/team-data /data/cubelet/operator-nfs rw,relatime shared:52 - nfs4 10.0.0.1:/export/team-data rw
EOF
  DRY_RUN=1
  id() { echo 0; }
  mountpoint() { return 1; }
  command() { return 1; }

  if out="$(main 2>&1)"; then
    echo "FAIL: main() must return non-zero when a managed directory is skipped" >&2
    exit 1
  fi
  if printf '%s\n' "$out" | grep -q 'DRY_RUN: rm -rf -- /data/cubelet-xfs.img'; then
    echo "FAIL: /data/cubelet-xfs.img must NOT be deleted when /data/cubelet was skipped" >&2
    exit 1
  fi
  if ! printf '%s\n' "$out" | grep -q 'keeping /data/cubelet-xfs.img'; then
    echo "FAIL: expected warning about keeping /data/cubelet-xfs.img; got: $out" >&2
    exit 1
  fi
  if ! printf '%s\n' "$out" | grep -q 'umount -- /data/cubelet/operator-nfs'; then
    echo "FAIL: expected manual umount hint for unmanaged mount; got: $out" >&2
    exit 1
  fi
)

# 10. Nested Cube tmpfs scratch mounts (shimlog, cleanup, root/tmpmounts/*) are
#     treated as Cube-managed and unmounted deepest-first before /data/cubelet.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-tmpfs"
  cat >"$MOUNTINFO_FILE" <<'EOF'
25 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
100 25 7:0 / /data/cubelet rw,relatime shared:50 - xfs /dev/loop0 rw,prjquota
101 100 7:0 /state /data/cubelet/state rw,relatime shared:51 - xfs /dev/loop0 rw,prjquota
102 100 0:70 / /data/cubelet/shimlog rw,relatime shared:52 - tmpfs none rw,size=102400k
103 100 0:71 / /data/cubelet/cleanup rw,relatime shared:53 - tmpfs none rw,size=102400k
104 100 0:72 / /data/cubelet/root/tmpmounts/run1 rw,relatime shared:54 - tmpfs none rw
EOF
  DRY_RUN=1
  mountpoint() { return 1; }
  assert_eq "no unmanaged mounts for tmpfs scratch mounts" "" "$(list_unmanaged_nested_mounts "/data/cubelet" "/data/shared")"
  out="$(unmount_managed_tree "/data/cubelet" "/data/shared")"
  expected="$(printf '%s\n' \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet/root/tmpmounts/run1" \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet/shimlog" \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet/cleanup" \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet/state" \
    "[cleanup-node-host] DRY_RUN: umount -- /data/cubelet")"
  assert_eq "DRY_RUN tmpfs scratch mounts unmounted deepest-first" "$expected" "$out"
)

echo "ok: cleanup-node-host.sh nested mount unmounting and safety checks passed"
