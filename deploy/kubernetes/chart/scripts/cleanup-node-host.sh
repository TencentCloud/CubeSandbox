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
MOUNTINFO_FILE="${MOUNTINFO_FILE:-/proc/self/mountinfo}"
CUBE_NETWORK_CIDR="${CUBE_NETWORK_CIDR:-172.16.0.0/18}"
CUBE_NETWORK_DEVICE="${CUBE_NETWORK_DEVICE:-eth0}"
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

is_mounted() {
  local target="${1%/}"
  [[ -n "${target}" ]] || return 1
  if [[ -r "${MOUNTINFO_FILE}" ]]; then
    awk -v p="${target}" '$5 == p { found = 1; exit } END { exit !found }' "${MOUNTINFO_FILE}" 2>/dev/null && return 0
  fi
  mountpoint -q "${target}" 2>/dev/null
}

unmount_path() {
  local target="${1%/}"
  local attempt
  [[ -n "${target}" ]] || return 0
  for attempt in 1 2 3 4; do
    if ! is_mounted "${target}"; then
      return 0
    fi
    run "umount '${target}'"
    if [[ "${DRY_RUN}" == "1" ]]; then
      return 0
    fi
  done
}

# Lists unique mountpoints strictly beneath $1, deepest paths first, so nested
# mounts (such as ${DATA_CUBELET}/state self-bind mounts or FUSE submounts) are
# unmounted before their parent directory and before rm -rf.
list_nested_mounts() {
  local target="${1%/}"
  [[ -n "${target}" && -r "${MOUNTINFO_FILE}" ]] || return 0
  awk -v p="${target}/" '
    index($5, p) == 1 && !seen[$5]++ {
      printf "%d\t%s\n", length($5), $5
    }
  ' "${MOUNTINFO_FILE}" 2>/dev/null | sort -t $'\t' -k1,1nr -k2,2r | cut -f2-
}

unmount_tree() {
  local target="${1%/}"
  local sub
  [[ -n "${target}" ]] || return 0
  while IFS= read -r sub; do
    [[ -n "${sub}" ]] || continue
    unmount_path "${sub}"
  done < <(list_nested_mounts "${target}")
  unmount_path "${target}"
}

# Returns 0 only when the topmost mount at $1 is a self-bind (root == mountpoint),
# such as the shared peer mountpoints created by cube-mntns-init. Avoids
# unmounting a dedicated operator disk/NFS filesystem mounted on DATA_SHARED.
is_self_bind() {
  local target="${1%/}"
  [[ -n "${target}" && -r "${MOUNTINFO_FILE}" ]] || return 1
  awk -v p="${target}" '$5 == p { root = $4 } END { exit !(root == p) }' "${MOUNTINFO_FILE}" 2>/dev/null
}

ipv4_number() {
  local first second third fourth
  [[ "$1" =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || return 1
  first=$((10#${BASH_REMATCH[1]})); second=$((10#${BASH_REMATCH[2]}))
  third=$((10#${BASH_REMATCH[3]})); fourth=$((10#${BASH_REMATCH[4]}))
  (( first <= 255 && second <= 255 && third <= 255 && fourth <= 255 )) || return 1
  printf '%s\n' "$(((first << 24) | (second << 16) | (third << 8) | fourth))"
}

main() {
  [[ "$(id -u)" -eq 0 ]] || { echo "must run as root" >&2; exit 1; }
  network_address="$(ipv4_number "${CUBE_NETWORK_CIDR%/*}")" || { echo 'invalid CUBE_NETWORK_CIDR' >&2; exit 1; }
  network_bits="${CUBE_NETWORK_CIDR#*/}"
  [[ "${network_bits}" =~ ^([1-9]|[12][0-9]|3[0-2])$ ]] || { echo 'invalid CUBE_NETWORK_CIDR prefix length' >&2; exit 1; }
  host_bits=$((32 - network_bits))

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
    unmount_tree "${dir}"
  done
  if is_self_bind "${DATA_SHARED}"; then
    unmount_path "${DATA_SHARED}"
  fi

  log "removing data dirs ${DATA_CUBELET} ${DATA_CUBE_SHIM} ${DATA_CUBE_SHARED} ${TMP_CUBE}"
  run "rm -rf '${DATA_CUBELET}' '${DATA_CUBE_SHIM}' '${DATA_CUBE_SHARED}' '${TMP_CUBE}'"

  # Cube paths under the host tmpfs. Keep the /dev/shm mount.
  log "removing Cube runtime state under ${DEV_SHM}"
  run "rm -rf '${DEV_SHM}/cubelet' '${DEV_SHM}/cubevs'"
  run "rm -rf ${DEV_SHM}/ivshmem-*"
  run "rm -rf /data/cubelet-xfs.img /data/log/Cubelet /data/log/CubeShim /data/log/CubeVmm /data/snapshot_pack || true"

  # Best-effort residual dataplane cleanup (safe if devices/rules absent).
  if command -v ip >/dev/null 2>&1; then
    for dev in cube-dev; do
      if ip link show "${dev}" >/dev/null 2>&1; then
        run "ip link delete '${dev}' || true"
      fi
    done
    while read -r ifc; do
      tap_address="$(ipv4_number "${ifc#z}")" || continue
      if (( tap_address >> host_bits == network_address >> host_bits )); then
        run "ip tuntap del dev '${ifc}' mode tap"
      fi
    done < <(ip -d -o link show type tun | awk '/ tun type tap / {sub(/:$/, "", $2); print $2}')
  fi

  if command -v tc >/dev/null 2>&1 && [[ "${CUBE_NETWORK_DEVICE}" =~ ^[[:alnum:]_.-]+$ ]]; then
    if tc filter show dev "${CUBE_NETWORK_DEVICE}" ingress pref 1 2>/dev/null | grep -q 'handle 0x1 from_world direct-action'; then
      run "tc filter del dev '${CUBE_NETWORK_DEVICE}' ingress protocol all pref 1 handle 1 bpf"
    fi
  fi

  for tool in iptables iptables-legacy; do
    command -v "${tool}" >/dev/null 2>&1 || continue
    for chain in TRANSPROXY CUBE_TPROXY; do
      if "${tool}" -t mangle -S "${chain}" 2>/dev/null | grep -q -- '-i cube-dev'; then
        if "${tool}" -t mangle -C PREROUTING -j "${chain}" >/dev/null 2>&1; then
          run "${tool} -t mangle -D PREROUTING -j ${chain}"
        fi
        run "${tool} -t mangle -F ${chain}"
        run "${tool} -t mangle -X ${chain}"
      fi
    done
  done

  for pin in from_world from_cube from_envoy mvmip_to_ifindex ifindex_to_mvmmeta \
    remote_port_mapping local_port_mapping egress_sessions ingress_sessions snat_iplist direct_neigh \
    allow_out allow_out_v2 allow_out_v3 deny_out dns_allow dns_allow_v2 dns_query_track dns_query_scratch \
    dns_query_state dns_response_state sandbox_metrics dns_tail_calls dns_track_rl dns_events \
    dns_parse_chunk dns_rev_chunk dns_finish dns_handle_response_prog dns_response_finish_prog; do
    [[ ! -e "/sys/fs/bpf/${pin}" ]] || run "rm -f '/sys/fs/bpf/${pin}'"
  done

  log "done. Reinstall with:"
  log "  helm upgrade --install cube ./deploy/kubernetes/chart -n cube-system -f values-tke.yaml -f runtime-values.yaml"
}

if [[ "${BASH_SOURCE[0]:-$0}" == "${0}" ]]; then
  main "$@"
fi
