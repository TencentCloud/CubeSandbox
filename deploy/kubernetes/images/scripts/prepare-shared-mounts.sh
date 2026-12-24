#!/bin/sh
# Make the shared dataplane directories host mountpoints before later mounts.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
# shellcheck disable=SC1091
. "${SCRIPT_DIR}/node-prep-lib.sh"

log() { printf '[prepare-shared-mounts] %s\n' "$*"; }
fail() { printf '[prepare-shared-mounts] ERROR: %s\n' "$*" >&2; exit 1; }

normalized="$(node_prep_normalize_shared_mnt_paths "${CUBELET_SHARED_MNT_PATHS:-}")" \
  || fail "invalid CUBELET_SHARED_MNT_PATHS"

# Mount in the host mount namespace, then record the per-boot sentinel.
nsenter --target 1 --mount -- /bin/sh -s -- "$normalized" <<'EOF'
set -eu
log() { printf '[prepare-shared-mounts] %s\n' "$*"; }
fail() { printf '[prepare-shared-mounts] ERROR: %s\n' "$*" >&2; exit 1; }
command -v mount >/dev/null 2>&1 || fail "host mount(8) is required"
command -v mountpoint >/dev/null 2>&1 || fail "host mountpoint(1) is required"
paths="$1"
oldifs=$IFS
IFS=:
set -f
# shellcheck disable=SC2086
set -- $paths
set +f
IFS=$oldifs
for p in "$@"; do
  [ -n "$p" ] || continue
  mkdir -p "$p"
  if ! mountpoint -q "$p"; then
    log "recursive self-bind ${p}"
    mount --rbind "$p" "$p"
  else
    log "${p} is already a mountpoint; skipping self-bind"
  fi
  mount --make-shared "$p"
  log "shared mount ready: ${p}"
done
EOF

write_shared_mounts_ready "$normalized" || fail "failed to record shared-mounts-ready"
log "recorded shared-mounts-ready"

# kubelet reads Localhost seccomp profiles from the node filesystem.
HOST_ROOT="${HOST_ROOT:-/host}"
SECCOMP_SRC="${CUBE_EGRESS_SECCOMP_SRC:-/etc/cube-egress/cube-egress-seccomp.json}"
SECCOMP_DST="${HOST_ROOT}/var/lib/kubelet/seccomp/cube-egress.json"
[ -f "$SECCOMP_SRC" ] || fail "missing CubeEgress seccomp profile: ${SECCOMP_SRC}"
mkdir -p "$(dirname "$SECCOMP_DST")"
cp "$SECCOMP_SRC" "$SECCOMP_DST"
chmod 644 "$SECCOMP_DST"
log "installed CubeEgress seccomp profile at ${SECCOMP_DST}"
