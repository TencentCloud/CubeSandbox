#!/bin/sh
# Make the shared dataplane directories host mountpoints before later mounts.
set -eu

log() { printf '[prepare-shared-mounts] %s\n' "$*"; }
fail() { printf '[prepare-shared-mounts] ERROR: %s\n' "$*" >&2; exit 1; }

PATHS="${CUBELET_SHARED_MNT_PATHS:-}"
[ -n "$PATHS" ] || fail "CUBELET_SHARED_MNT_PATHS is empty"

validate_path() {
  p="$1"
  case "$p" in
    /*) ;;
    *) fail "invalid shared mount path '${p}' (must be absolute)" ;;
  esac
  [ "$p" != "/" ] || fail "invalid shared mount path '/' (must be non-root)"
  case "$p" in
    *"/../"*|*/..) fail "invalid shared mount path '${p}' (contains '..')" ;;
  esac
}

oldifs=$IFS
IFS=:
set -f
# shellcheck disable=SC2086
set -- $PATHS
set +f
IFS=$oldifs
[ "$#" -gt 0 ] || fail "CUBELET_SHARED_MNT_PATHS is empty"
normalized=""
for p in "$@"; do
  [ -n "$p" ] || continue
  while [ "$p" != "/" ] && [ "${p%/}" != "$p" ]; do
    p="${p%/}"
  done
  validate_path "$p"
  if [ -n "$normalized" ]; then
    normalized="${normalized}:${p}"
  else
    normalized="$p"
  fi
done
[ -n "$normalized" ] || fail "CUBELET_SHARED_MNT_PATHS is empty"

# Mount in the host mount namespace.
exec nsenter --target 1 --mount -- /bin/sh -s -- "$normalized" <<'EOF'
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
