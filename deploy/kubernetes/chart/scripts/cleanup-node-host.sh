#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Cleanup host leftovers after `helm uninstall cube -n cube-system` before a
# fresh cube-node install. Run on each compute node (or via a DaemonSet Job).
#
# Usage:
#   sudo ./cleanup-node-host.sh
#   TOOLBOX_ROOT=/usr/local/services/cubetoolbox DATA_CUBELET=/data/cubelet sudo ./cleanup-node-host.sh
set -euo pipefail

TOOLBOX_ROOT="${TOOLBOX_ROOT:-/usr/local/services/cubetoolbox}"
DATA_CUBELET="${DATA_CUBELET:-/data/cubelet}"
DEV_SHM="${DEV_SHM:-/dev/shm}"
DATA_CUBE_SHIM="${DATA_CUBE_SHIM:-/data/cube-shim}"
DATA_CUBE_SHARED="${DATA_CUBE_SHARED:-/data/cube-shared}"
DATA_SHARED="${DATA_SHARED:-/data/shared}"
TMP_CUBE="${TMP_CUBE:-/tmp/cube}"
BOOTSTRAP_STATE="${BOOTSTRAP_STATE:-/var/lib/cube-node-bootstrap}"
ANCHOR_PIN_DIR="${ANCHOR_PIN_DIR:-/run/cube-node-mntns}"
ANCHOR_PIN_FILE="${ANCHOR_PIN_FILE:-${ANCHOR_PIN_DIR}/anchor}"
DRY_RUN="${DRY_RUN:-0}"

log() { printf '[cleanup-node-host] %s\n' "$*"; }
run() {
  if [[ "${DRY_RUN}" == "1" ]]; then
    log "DRY_RUN: $*"
  else
    log "+ $*"
    eval "$@"
  fi
}

unmount_path() {
  local target="$1"
  local attempt
  for attempt in 1 2 3 4; do
    if ! mountpoint -q "${target}" 2>/dev/null; then
      return 0
    fi
    run "umount '${target}'"
    if [[ "${DRY_RUN}" == "1" ]]; then
      return 0
    fi
  done
}

# Returns 0 only when the topmost mount at $1 is a self-bind (root == mountpoint),
# such as the shared peer mountpoints created by cube-mntns-init. Avoids
# unmounting a dedicated operator disk/NFS filesystem mounted on DATA_SHARED.
is_self_bind() {
  local target="$1"
  awk -v p="${target}" '$5 == p { root = $4 } END { exit !(root == p) }' /proc/self/mountinfo 2>/dev/null
}

[[ "$(id -u)" -eq 0 ]] || { echo "must run as root" >&2; exit 1; }

log "unmounting Big Pod anchor mount namespace ${ANCHOR_PIN_DIR}"
unmount_path "${ANCHOR_PIN_FILE}"
unmount_path "${ANCHOR_PIN_DIR}"
run "rm -rf '${ANCHOR_PIN_DIR}'"

log "removing toolbox hostPath ${TOOLBOX_ROOT}"
run "rm -rf '${TOOLBOX_ROOT}'"

log "removing bootstrap state ${BOOTSTRAP_STATE}"
run "rm -rf '${BOOTSTRAP_STATE}'"

log "unmounting dataplane host mounts created for Big Pod"
for dir in "${DATA_CUBELET}" "${DATA_CUBE_SHIM}" "${DATA_CUBE_SHARED}" "${TMP_CUBE}"; do
  unmount_path "${dir}"
done
if is_self_bind "${DATA_SHARED}"; then
  unmount_path "${DATA_SHARED}"
fi

log "removing data dirs ${DATA_CUBELET} ${DATA_CUBE_SHIM} ${DATA_CUBE_SHARED} ${TMP_CUBE}"
run "rm -rf '${DATA_CUBELET}' '${DATA_CUBE_SHIM}' '${DATA_CUBE_SHARED}' '${TMP_CUBE}'"

# Cube paths under the host tmpfs. Keep the /dev/shm mount.
log "removing Cube runtime state under ${DEV_SHM}"
run "rm -rf '${DEV_SHM}/cubelet' '${DEV_SHM}/cubevs' '${DEV_SHM}/cube-s3lvol'"
run "rm -rf ${DEV_SHM}/ivshmem-*"
run "rm -rf /data/cubelet-xfs.img /data/log/Cubelet /data/log/CubeShim /data/log/CubeVmm /data/snapshot_pack || true"

# Best-effort residual dataplane cleanup (safe if devices/rules absent).
if command -v ip >/dev/null 2>&1; then
  for dev in cube-dev; do
    if ip link show "${dev}" >/dev/null 2>&1; then
      run "ip link delete '${dev}' || true"
    fi
  done
  # z* TAP leftovers from CubeVS naming
  while read -r ifc; do
    [[ -n "${ifc}" ]] || continue
    run "ip link delete '${ifc}' || true"
  done < <(ip -o link show | awk -F': ' '$2 ~ /^z/ {print $2}' | cut -d'@' -f1 || true)
fi

if command -v iptables >/dev/null 2>&1; then
  run "iptables -t mangle -F CUBE_TPROXY 2>/dev/null || true"
  run "iptables -t nat -F CUBE_TPROXY 2>/dev/null || true"
fi

log "done. Reinstall with:"
log "  helm upgrade --install cube ./deploy/kubernetes/chart -n cube-system -f values-tke.yaml -f runtime-values.yaml"
