#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Guard test for cleanup-node-host.sh nested mount unmounting.
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
SCRIPT="$SCRIPT_DIR/cleanup-node-host.sh"

bash -n "$SCRIPT"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# shellcheck source=deploy/kubernetes/chart/scripts/cleanup-node-host.sh
. "$SCRIPT"

write_mountinfo() {
  cat >"$1" <<'EOF'
100 25 253:1 /data/cubelet /data/cubelet rw,relatime shared:50 - ext4 /dev/vda1 rw
101 100 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
102 101 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
103 100 0:60 / /data/cubelet/storage/jfs rw,relatime shared:52 - fuse.juicefs JuiceFS:cube rw
104 103 253:1 /data/cubelet/storage/jfs/vol-1 /data/cubelet/storage/jfs/vol-1 rw,relatime shared:53 - ext4 /dev/vda1 rw
105 25 253:1 /data/cubelet-other /data/cubelet-other rw,relatime shared:54 - ext4 /dev/vda1 rw
106 25 0:61 /export/shared /data/shared rw,relatime shared:55 - nfs4 10.0.0.1:/export/shared rw
107 25 253:1 /data/shared-self /data/shared-self rw,relatime shared:56 - ext4 /dev/vda1 rw
EOF
}

# 1. Verify deepest-first unmount ordering, stacked mounts, and sibling isolation.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-live"
  CALL_LOG="$TMP_DIR/umount-calls.log"
  write_mountinfo "$MOUNTINFO_FILE"
  : >"$CALL_LOG"
  DRY_RUN=0

  mountpoint() { return 1; }
  umount() {
    local target="$1"
    printf '%s\n' "$target" >>"$CALL_LOG"
    # Simulate Linux umount removing the topmost (last) matching mountinfo entry.
    awk -v p="$target" '
      { lines[NR] = $0; if ($5 == p) last = NR }
      END { for (i = 1; i <= NR; i++) if (i != last) print lines[i] }
    ' "$MOUNTINFO_FILE" >"$MOUNTINFO_FILE.tmp"
    mv "$MOUNTINFO_FILE.tmp" "$MOUNTINFO_FILE"
  }

  unmount_tree "/data/cubelet/" >/dev/null

  expected="$(printf '%s\n' \
    '/data/cubelet/storage/jfs/vol-1' \
    '/data/cubelet/storage/jfs' \
    '/data/cubelet/state' \
    '/data/cubelet/state' \
    '/data/cubelet')"
  actual="$(cat "$CALL_LOG")"
  if [[ "$actual" != "$expected" ]]; then
    echo "FAIL: unexpected unmount order:" >&2
    diff -u <(printf '%s\n' "$expected") <(printf '%s\n' "$actual") >&2 || true
    exit 1
  fi

  # Sibling with matching prefix must remain mounted.
  if ! is_mounted "/data/cubelet-other"; then
    echo "FAIL: sibling mount /data/cubelet-other should not be unmounted" >&2
    exit 1
  fi

  # Root target must be a safe no-op.
  : >"$CALL_LOG"
  unmount_tree "/" >/dev/null
  if [[ -s "$CALL_LOG" ]]; then
    echo "FAIL: unmount_tree / must be a no-op" >&2
    exit 1
  fi
)

# 2. Verify DRY_RUN emits deepest-first umount commands without mutating mountinfo.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-dry"
  write_mountinfo "$MOUNTINFO_FILE"
  DRY_RUN=1
  mountpoint() { return 1; }

  out="$(unmount_tree "/data/cubelet")"
  expected="$(printf '%s\n' \
    "[cleanup-node-host] DRY_RUN: umount '/data/cubelet/storage/jfs/vol-1'" \
    "[cleanup-node-host] DRY_RUN: umount '/data/cubelet/storage/jfs'" \
    "[cleanup-node-host] DRY_RUN: umount '/data/cubelet/state'" \
    "[cleanup-node-host] DRY_RUN: umount '/data/cubelet'")"
  if [[ "$out" != "$expected" ]]; then
    echo "FAIL: unexpected DRY_RUN output:" >&2
    diff -u <(printf '%s\n' "$expected") <(printf '%s\n' "$out") >&2 || true
    exit 1
  fi
)

# 3. Verify is_self_bind distinguishes self-bind from operator mounts.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-bind"
  write_mountinfo "$MOUNTINFO_FILE"
  if is_self_bind "/data/shared"; then
    echo "FAIL: operator NFS mount /data/shared must not be treated as self-bind" >&2
    exit 1
  fi
  if ! is_self_bind "/data/shared-self/"; then
    echo "FAIL: self-bind mount /data/shared-self must be detected" >&2
    exit 1
  fi
)

# 4. Verify orphan nested mount (parent already unmounted) and no-mount no-op.
(
  MOUNTINFO_FILE="$TMP_DIR/mountinfo-orphan"
  CALL_LOG="$TMP_DIR/umount-orphan.log"
  cat >"$MOUNTINFO_FILE" <<'EOF'
101 25 253:1 /data/cubelet/state /data/cubelet/state rw,relatime shared:51 - ext4 /dev/vda1 rw
EOF
  : >"$CALL_LOG"
  DRY_RUN=0
  mountpoint() { return 1; }
  umount() {
    local target="$1"
    printf '%s\n' "$target" >>"$CALL_LOG"
    awk -v p="$target" '
      { lines[NR] = $0; if ($5 == p) last = NR }
      END { for (i = 1; i <= NR; i++) if (i != last) print lines[i] }
    ' "$MOUNTINFO_FILE" >"$MOUNTINFO_FILE.tmp"
    mv "$MOUNTINFO_FILE.tmp" "$MOUNTINFO_FILE"
  }

  unmount_tree "/data/cube-shim" >/dev/null
  if [[ -s "$CALL_LOG" ]]; then
    echo "FAIL: unmounted tree /data/cube-shim should not invoke umount" >&2
    exit 1
  fi

  unmount_tree "/data/cubelet" >/dev/null
  if [[ "$(cat "$CALL_LOG")" != "/data/cubelet/state" ]]; then
    echo "FAIL: orphan nested mount /data/cubelet/state must be unmounted" >&2
    exit 1
  fi
)

echo "ok: cleanup-node-host.sh nested mount unmounting checks passed"
