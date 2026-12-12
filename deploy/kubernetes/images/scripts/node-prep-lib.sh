#!/bin/sh
# Shared helpers for node-prep / pvm-host sentinels (Big Pod + PVM DS).
# Source from pvm-host-bootstrap / wait-pvm-host / cube-node-init /
# write-node-prep-ready / wait-node-prep.
#
# The node-prep fingerprint records host networking only when enabled.
#
# Fingerprint fields for pvm-host-ready (version=1):
#   version, kernel, boot_args, desired_pattern
# Presence alone is NEVER enough — waiters compare against live uname/cmdline.
#
# pvm-mutating: set while host kernel/bootloader mutation is in progress so
# waiters fail closed across the invalidate → reboot window.

STATE_DIR="${STATE_DIR:-/var/lib/cube-node-bootstrap}"
HOST_ROOT="${HOST_ROOT:-}"
NODE_PREP_READY_NAME="${NODE_PREP_READY_NAME:-node-prep-ready}"
SHARED_MOUNTS_READY_NAME="${SHARED_MOUNTS_READY_NAME:-shared-mounts-ready}"
NODE_PREP_BOOT_ID_FILE="${NODE_PREP_BOOT_ID_FILE:-/proc/sys/kernel/random/boot_id}"
PVM_HOST_READY_NAME="${PVM_HOST_READY_NAME:-pvm-host-ready}"
EFFECTIVE_PVM_NAME="${EFFECTIVE_PVM_NAME:-effective-pvm}"
PVM_MUTATING_NAME="${PVM_MUTATING_NAME:-pvm-mutating}"
PREP_GENERATION="${PREP_GENERATION:-1}"
PVM_ENABLED="${PVM_ENABLED:-0}"
NODE_INIT_ENABLED="${NODE_INIT_ENABLED:-0}"
PREP_MODE="${PREP_MODE:-}"
KERNEL_BOOT_ARGS="${KERNEL_BOOT_ARGS:-${PVM_KERNEL_BOOT_ARGS:-}}"
DESIRED_KERNEL_PATTERN="${DESIRED_KERNEL_PATTERN:-}"

node_prep_host_path() {
  if [ -n "$HOST_ROOT" ] && [ "$HOST_ROOT" != "/" ]; then
    printf '%s%s' "$HOST_ROOT" "$1"
  else
    printf '%s' "$1"
  fi
}

node_prep_state_dir() {
  node_prep_host_path "$STATE_DIR"
}

node_prep_ready_path() {
  node_prep_host_path "${STATE_DIR}/${NODE_PREP_READY_NAME}"
}

shared_mounts_ready_path() {
  node_prep_host_path "${STATE_DIR}/${SHARED_MOUNTS_READY_NAME}"
}

node_prep_boot_id() {
  tr -d '[:space:]' < "${NODE_PREP_BOOT_ID_FILE}" 2>/dev/null || true
}

# Canonical colon-separated absolute paths. Empty input or any invalid path fails.
node_prep_normalize_shared_mnt_paths() {
  raw="$1"
  [ -n "$raw" ] || return 1
  oldifs=$IFS
  IFS=:
  set -f
  # shellcheck disable=SC2086
  set -- $raw
  set +f
  IFS=$oldifs
  out=""
  for p in "$@"; do
    [ -n "$p" ] || continue
    while [ "$p" != "/" ] && [ "${p%/}" != "$p" ]; do
      p="${p%/}"
    done
    case "$p" in
      /*) ;;
      *) return 1 ;;
    esac
    [ "$p" != "/" ] || return 1
    case "$p" in
      *"/../"*|*/..) return 1 ;;
    esac
    if [ -n "$out" ]; then
      out="${out}:${p}"
    else
      out="$p"
    fi
  done
  [ -n "$out" ] || return 1
  printf '%s' "$out"
}

pvm_host_ready_path() {
  node_prep_host_path "${STATE_DIR}/${PVM_HOST_READY_NAME}"
}

effective_pvm_path() {
  node_prep_host_path "${STATE_DIR}/${EFFECTIVE_PVM_NAME}"
}

pvm_mutating_path() {
  node_prep_host_path "${STATE_DIR}/${PVM_MUTATING_NAME}"
}

node_prep_resolve_mode() {
  if [ -n "$PREP_MODE" ]; then
    printf '%s' "$PREP_MODE"
    return 0
  fi
  if [ "$PVM_ENABLED" != "1" ] && [ "$PVM_ENABLED" != "true" ] \
    && [ "$NODE_INIT_ENABLED" != "1" ] && [ "$NODE_INIT_ENABLED" != "true" ]; then
    printf 'noop'
  else
    printf 'full'
  fi
}

node_prep_bool01() {
  case "$1" in
    1|true|TRUE|yes|YES) printf '1' ;;
    *) printf '0' ;;
  esac
}

node_prep_missing_boot_args() {
  [ -n "$KERNEL_BOOT_ARGS" ] || return 0
  cmdline=" $(cat /proc/cmdline 2>/dev/null || true) "
  missing=""
  for arg in $KERNEL_BOOT_ARGS; do
    case "$cmdline" in
      *" ${arg} "*) ;;
      *) missing="${missing}${missing:+ }${arg}" ;;
    esac
  done
  [ -z "$missing" ] || printf '%s' "$missing"
}

node_prep_normalize_boot_args() {
  printf '%s' "$KERNEL_BOOT_ARGS" | tr -s ' ' | sed 's/^ //;s/ $//'
}

# Prefer per-node effective-pvm (written by wait-pvm-host) over Helm env.
apply_effective_pvm_env() {
  path="$(effective_pvm_path)"
  [ -f "$path" ] || return 0
  val="$(tr -d '[:space:]' < "$path" 2>/dev/null || true)"
  case "$val" in
    0|1)
      PVM_ENABLED="$val"
      CUBE_PVM_ENABLE="$val"
      export PVM_ENABLED CUBE_PVM_ENABLE
      ;;
  esac
}

write_effective_pvm() {
  val="$(node_prep_bool01 "$1")"
  dir="$(node_prep_state_dir)"
  mkdir -p "$dir"
  path="$(effective_pvm_path)"
  tmp="${path}.tmp"
  printf '%s\n' "$val" > "$tmp"
  mv -f "$tmp" "$path"
  PVM_ENABLED="$val"
  CUBE_PVM_ENABLE="$val"
  export PVM_ENABLED CUBE_PVM_ENABLE
  printf '[node-prep] wrote %s=%s\n' "$path" "$val"
}

mark_pvm_mutating() {
  dir="$(node_prep_state_dir)"
  mkdir -p "$dir"
  path="$(pvm_mutating_path)"
  tmp="${path}.tmp"
  printf '1\n' > "$tmp"
  mv -f "$tmp" "$path"
  printf '[node-prep] marked %s\n' "$path"
}

clear_pvm_mutating() {
  path="$(pvm_mutating_path)"
  if [ -e "$path" ] || [ -e "${path}.tmp" ]; then
    rm -f "$path" "${path}.tmp"
    printf '[node-prep] cleared %s\n' "$path"
  fi
}

pvm_is_mutating() {
  [ -f "$(pvm_mutating_path)" ]
}

node_prep_compute_fingerprint() {
  apply_effective_pvm_env
  mode="$(node_prep_resolve_mode)"
  kernel="$(uname -r 2>/dev/null || true)"
  pvm="$(node_prep_bool01 "$PVM_ENABLED")"
  ninit="$(node_prep_bool01 "$NODE_INIT_ENABLED")"
  boot_args=""
  if [ "$mode" = "full" ] && [ "$pvm" = "1" ]; then
    boot_args="$(node_prep_normalize_boot_args)"
  fi
  printf 'version=1\n'
  printf 'mode=%s\n' "$mode"
  printf 'kernel=%s\n' "$kernel"
  printf 'boot_args=%s\n' "$boot_args"
  printf 'prep_generation=%s\n' "$PREP_GENERATION"
  printf 'pvm_enabled=%s\n' "$pvm"
  printf 'node_init_enabled=%s\n' "$ninit"
  if [ "${CUBE_NODE_HOST_NETWORK:-false}" = true ]; then
    printf 'host_network=true\n'
  fi
  printf 'host_ports=%s\n' "${HOST_PORT_RESERVED_PORTS:-}"
  # Recorded only when set, so sentinels written before this field existed keep
  # matching while Cubestor (and any other always-on host listener) stays off.
  if [ -n "${ALWAYS_HOST_PORT_RESERVED_PORTS:-}" ]; then
    printf 'always_host_ports=%s\n' "$ALWAYS_HOST_PORT_RESERVED_PORTS"
  fi
}

node_prep_kernel_ready() {
  # True when running kernel already satisfies pvm pattern + required boot args
  # (or pvm is disabled).
  pvm="$(node_prep_bool01 "$PVM_ENABLED")"
  [ "$pvm" = "1" ] || return 0
  [ -n "$DESIRED_KERNEL_PATTERN" ] || return 1
  current_kernel="$(uname -r 2>/dev/null || true)"
  printf '%s' "$current_kernel" | grep -q "$DESIRED_KERNEL_PATTERN" || return 1
  missing="$(node_prep_missing_boot_args)"
  [ -z "$missing" ]
}

pvm_host_compute_fingerprint() {
  kernel="$(uname -r 2>/dev/null || true)"
  boot_args="$(node_prep_normalize_boot_args)"
  printf 'version=1\n'
  printf 'kernel=%s\n' "$kernel"
  printf 'boot_args=%s\n' "$boot_args"
  printf 'desired_pattern=%s\n' "$DESIRED_KERNEL_PATTERN"
}

pvm_host_fingerprint_matches_file() {
  # File must exist AND match what live uname/cmdline would produce now.
  # Fail closed while mutation is in progress.
  pvm_is_mutating && return 1
  ready="$(pvm_host_ready_path)"
  [ -f "$ready" ] || return 1
  node_prep_kernel_ready || return 1
  expected="$(pvm_host_compute_fingerprint)"
  actual="$(cat "$ready")"
  [ "$expected" = "$actual" ]
}

write_pvm_host_ready() {
  # Only call after live kernel already satisfies pattern + boot args.
  if ! node_prep_kernel_ready; then
    printf '[node-prep] ERROR: refusing to write pvm-host-ready; live kernel not ready\n' >&2
    return 1
  fi
  dir="$(node_prep_state_dir)"
  mkdir -p "$dir"
  ready="$(pvm_host_ready_path)"
  tmp="${ready}.tmp"
  pvm_host_compute_fingerprint > "$tmp"
  mv -f "$tmp" "$ready"
  clear_pvm_mutating
  printf '[node-prep] wrote %s\n' "$ready"
}

node_prep_fingerprint_matches_file() {
  ready="$(node_prep_ready_path)"
  [ -f "$ready" ] || return 1
  expected="$(node_prep_compute_fingerprint)"
  actual="$(cat "$ready")"
  [ "$expected" = "$actual" ] || return 1
  # When this node is in PVM mode, also require live PVM host readiness.
  # Prevents accepting a self-consistent but wrong-kernel node-prep-ready.
  pvm="$(node_prep_bool01 "$PVM_ENABLED")"
  if [ "$pvm" = "1" ]; then
    pvm_is_mutating && return 1
    node_prep_kernel_ready || return 1
    pvm_host_fingerprint_matches_file || return 1
  fi
  return 0
}

node_prep_host_sentinel_is_ready() {
  ready="$(node_prep_ready_path)"
  [ -f "$ready" ] || return 1
  pvm_is_mutating && return 1

  version="$(sed -n 's/^version=//p' "$ready")"
  mode="$(sed -n 's/^mode=//p' "$ready")"
  kernel="$(sed -n 's/^kernel=//p' "$ready")"
  boot_args="$(sed -n 's/^boot_args=//p' "$ready")"
  prep_generation="$(sed -n 's/^prep_generation=//p' "$ready")"
  pvm="$(sed -n 's/^pvm_enabled=//p' "$ready")"
  ninit="$(sed -n 's/^node_init_enabled=//p' "$ready")"
  host_network="$(sed -n 's/^host_network=//p' "$ready")"
  always_ports="$(sed -n 's/^always_host_ports=//p' "$ready")"

  [ "$version" = "1" ] || return 1
  case "$mode" in full|noop) ;; *) return 1 ;; esac
  [ -n "$kernel" ] && [ "$kernel" = "$(uname -r 2>/dev/null || true)" ] || return 1
  [ -n "$prep_generation" ] || return 1
  case "$pvm" in 0|1) ;; *) return 1 ;; esac
  case "$ninit" in 0|1) ;; *) return 1 ;; esac
  [ "${host_network:-false}" = "${CUBE_NODE_HOST_NETWORK:-false}" ] || return 1
  # Missing line and an empty env are the same: Cubestor (or another always-on
  # host listener) is not part of this prep generation.
  [ "$always_ports" = "${ALWAYS_HOST_PORT_RESERVED_PORTS:-}" ] || return 1

  if [ "$pvm" = "1" ]; then
    pvm_ready="$(pvm_host_ready_path)"
    [ -f "$pvm_ready" ] || return 1
    desired_pattern="$(sed -n 's/^desired_pattern=//p' "$pvm_ready")"
    [ -n "$desired_pattern" ] || return 1
    PVM_ENABLED=1
    KERNEL_BOOT_ARGS="$boot_args"
    DESIRED_KERNEL_PATTERN="$desired_pattern"
    export PVM_ENABLED KERNEL_BOOT_ARGS DESIRED_KERNEL_PATTERN
    pvm_host_fingerprint_matches_file || return 1
  fi
  if [ -n "${CUBELET_SHARED_MNT_PATHS:-}" ]; then
    shared_mounts_sentinel_is_ready || return 1
  fi
  return 0
}

shared_mounts_sentinel_is_ready() {
  want="$(node_prep_normalize_shared_mnt_paths "${CUBELET_SHARED_MNT_PATHS:-}")" || return 1
  ready="$(shared_mounts_ready_path)"
  [ -f "$ready" ] || return 1
  version="$(sed -n 's/^version=//p' "$ready")"
  boot_id="$(sed -n 's/^boot_id=//p' "$ready")"
  paths="$(sed -n 's/^paths=//p' "$ready")"
  [ "$version" = "1" ] || return 1
  [ -n "$boot_id" ] && [ "$boot_id" = "$(node_prep_boot_id)" ] || return 1
  [ "$paths" = "$want" ] || return 1
  return 0
}

write_shared_mounts_ready() {
  paths="$(node_prep_normalize_shared_mnt_paths "$1")" || return 1
  boot_id="$(node_prep_boot_id)"
  [ -n "$boot_id" ] || return 1
  dir="$(node_prep_state_dir)"
  mkdir -p "$dir"
  ready="$(shared_mounts_ready_path)"
  tmp="${ready}.tmp"
  {
    printf 'version=1\n'
    printf 'boot_id=%s\n' "$boot_id"
    printf 'paths=%s\n' "$paths"
  } > "$tmp"
  mv -f "$tmp" "$ready"
  printf '[node-prep] wrote %s\n' "$ready"
}

invalidate_shared_mounts_ready() {
  ready="$(shared_mounts_ready_path)"
  if [ -e "$ready" ] || [ -e "${ready}.tmp" ]; then
    rm -f "$ready" "${ready}.tmp"
    printf '[node-prep] invalidated %s\n' "$ready"
  fi
}

invalidate_node_prep_ready() {
  ready="$(node_prep_ready_path)"
  if [ -e "$ready" ] || [ -e "${ready}.tmp" ]; then
    rm -f "$ready" "${ready}.tmp"
    printf '[node-prep] invalidated %s\n' "$ready"
  fi
}

write_node_prep_ready() {
  apply_effective_pvm_env
  pvm="$(node_prep_bool01 "$PVM_ENABLED")"
  if [ "$pvm" = "1" ]; then
    if pvm_is_mutating; then
      printf '[node-prep] ERROR: refusing to write node-prep-ready while pvm-mutating\n' >&2
      return 1
    fi
    if ! node_prep_kernel_ready; then
      printf '[node-prep] ERROR: refusing to write node-prep-ready; live PVM kernel not ready\n' >&2
      return 1
    fi
    if ! pvm_host_fingerprint_matches_file; then
      printf '[node-prep] ERROR: refusing to write node-prep-ready; pvm-host-ready fingerprint mismatch\n' >&2
      return 1
    fi
  fi
  dir="$(node_prep_state_dir)"
  mkdir -p "$dir"
  ready="$(node_prep_ready_path)"
  tmp="${ready}.tmp"
  # Write fingerprint directly (do not capture via $(); trailing newlines matter).
  node_prep_compute_fingerprint > "$tmp"
  mv -f "$tmp" "$ready"
  printf '[node-prep] wrote %s\n' "$ready"
}

invalidate_pvm_host_ready() {
  ready="$(pvm_host_ready_path)"
  if [ -e "$ready" ] || [ -e "${ready}.tmp" ]; then
    rm -f "$ready" "${ready}.tmp"
    printf '[node-prep] invalidated %s\n' "$ready"
  fi
}

invalidate_effective_pvm() {
  path="$(effective_pvm_path)"
  if [ -e "$path" ] || [ -e "${path}.tmp" ]; then
    rm -f "$path" "${path}.tmp"
    printf '[node-prep] invalidated %s\n' "$path"
  fi
}

# Call before any host mutate that may reboot (PVM install / boot-args change).
invalidate_pvm_gate_sentinels() {
  mark_pvm_mutating
  invalidate_node_prep_ready
  invalidate_pvm_host_ready
  invalidate_effective_pvm
  invalidate_shared_mounts_ready
}

# Ports cube-node binds on the host under hostNetwork; the chart overrides this
# via env, the default covers direct runs. CubeEgress always runs as a sidecar
# and is excluded: its server is indistinguishable from a foreign one by name
# or exe, so reserving those ports would false-positive on our own sidecar.
# They are not preflighted.
HOST_PORT_RESERVED_PORTS="${HOST_PORT_RESERVED_PORTS:-9998 9999 9966}"
# Holders that are not conflicts: our own components, including a Big Pod that
# is still exiting. Matched against /proc/<pid>/exe basename first (thread
# rename does not change exe), then comm.
HOST_PORT_ALLOWED_COMMS="${HOST_PORT_ALLOWED_COMMS:-cubelet cube-s3lvol s3lvol_tgt cubestord}"

# host_listen_ports <proc-net-dir>
#   Print "<port> <inode>" for every LISTENing TCP socket in that netns view.
#   The caller passes the HOST view (<host>/proc/1/net): /proc/net/tcp resolves
#   in the reader's own netns, so the container's /proc is a different one.
host_listen_ports() {
  local dir="$1" f
  for f in "${dir}/tcp" "${dir}/tcp6"; do
    [ -r "$f" ] || continue
    awk '
      function hex2dec(h,   i, c, d, n) {
        n = 0
        for (i = 1; i <= length(h); i++) {
          c = tolower(substr(h, i, 1))
          d = index("0123456789abcdef", c) - 1
          if (d < 0) return -1
          n = n * 16 + d
        }
        return n
      }
      $4 == "0A" { split($2, a, ":"); p = hex2dec(a[2]); if (p > 0) print p, $10 }
    ' "$f" 2>/dev/null
  done
}

# host_port_holder_exe_base <proc-pid-dir>
#   Basename of /proc/<pid>/exe, with the kernel's " (deleted)" suffix stripped.
#   Empty when exe is unreadable.
host_port_holder_exe_base() {
  local exe
  exe="$(readlink "$1/exe" 2>/dev/null || true)"
  exe="${exe##*/}"
  exe="${exe% (deleted)}"
  printf '%s\n' "$exe"
}

# host_port_name_allowed <name> <allowed-comms>
#   True when <name> is a non-empty token in the allow-list.
host_port_name_allowed() {
  local name="$1" allowed="$2"
  [ -n "$name" ] || return 1
  case " ${allowed} " in
    *" ${name} "*) return 0 ;;
  esac
  return 1
}

# host_listen_port_holder <host-proc-root> <inode> <allowed-comms>
#   Print "own" (exe basename or comm named in <allowed-comms>),
#   "foreign <pid> <comm>", or "unknown" when no reachable process holds the
#   socket. /proc lists tids as well as tgids; threads may rename comm but
#   share the process exe, so exe is tried first.
host_listen_port_holder() {
  local proc_root="$1" inode="$2" allowed="$3" pid fd target comm exe_base

  [ -n "$inode" ] || { printf 'unknown\n'; return 0; }
  for pid in "${proc_root}"/[0-9]*; do
    comm="$(cat "${pid}/comm" 2>/dev/null || true)"
    exe_base="$(host_port_holder_exe_base "${pid}")"
    [ -n "$comm" ] || [ -n "$exe_base" ] || continue
    for fd in "${pid}"/fd/*; do
      target="$(readlink "${fd}" 2>/dev/null || true)"
      [ "${target}" = "socket:[${inode}]" ] || continue
      if host_port_name_allowed "$exe_base" "$allowed" \
        || host_port_name_allowed "$comm" "$allowed"; then
        printf 'own\n'
      else
        printf 'foreign %s %s\n' "${pid##*/}" "${comm:-$exe_base}"
      fi
      return 0
    done
  done
  printf 'unknown\n'
}

# host_port_conflicts <host-proc-root>
#   Print "- port <n> held by <pid> <comm>" for every reserved port that is
#   LISTENing in the host netns and not held by our own components. Empty output
#   means no conflict.
host_port_conflicts() {
  local proc_root="$1" port inode holder

  host_listen_ports "${proc_root}/1/net" | while read -r port inode; do
    case " ${HOST_PORT_RESERVED_PORTS} " in
      *" ${port} "*) ;;
      *) continue ;;
    esac
    holder="$(host_listen_port_holder "${proc_root}" "${inode}" "${HOST_PORT_ALLOWED_COMMS}")"
    if [ "${holder}" != "own" ]; then
      printf -- '- port %s held by %s\n' "${port}" "${holder#foreign }"
    fi
  done
}
