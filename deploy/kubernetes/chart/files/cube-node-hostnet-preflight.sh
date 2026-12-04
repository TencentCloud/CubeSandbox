#!/bin/bash
# Helm pre-install/pre-upgrade/pre-rollback: prevent overlap with the legacy
# DaemonSets and require acknowledgement after draining an existing release.
# pre-rollback runs from the *target* revision's stored manifest: it gates
# helm rollback / --atomic only when that revision already shipped this Hook.
if [[ "${CUBE_NODE_HOSTNET_PREFLIGHT_SOURCE_ONLY:-0}" != "1" ]]; then
  set -euo pipefail
fi

# alpine/k8s kubectl does not auto-load in-cluster config.
if [[ -f /var/run/secrets/kubernetes.io/serviceaccount/token ]]; then
  kubectl() {
    command kubectl \
      --server="https://${KUBERNETES_SERVICE_HOST}:${KUBERNETES_SERVICE_PORT}" \
      --token="$(cat /var/run/secrets/kubernetes.io/serviceaccount/token)" \
      --certificate-authority=/var/run/secrets/kubernetes.io/serviceaccount/ca.crt \
      "$@"
  }
fi

kubectl_opts=(--request-timeout=30s)

log() { printf 'cube-node-hostnet preflight: %s\n' "$*"; }
fail() {
  printf 'cube-node-hostnet preflight: ERROR: %s\n' "$*" >&2
  exit 1
}

# Kubernetes omits hostNetwork when it is false, so anything that is not "true"
# means the Pod network.
normalize_bool() {
  case "${1:-}" in
    true|True|TRUE) printf 'true\n' ;;
    *) printf 'false\n' ;;
  esac
}

# juicefs_change_decision <live|absent> <live_hash> <desired> <desired_hash> <ack> <fresh_install>
#   keep    - a fresh installation (nothing to disrupt), no lifecycle change on
#             an existing release, or an absent DaemonSet staying absent
#   ack-ok  - the lifecycle changes and the operator acknowledged the disruption
#   block   - the lifecycle changes without an acknowledgement
juicefs_change_decision() {
  local live_state="$1" live_hash="$2" desired ack desired_hash fresh_install
  desired="$(normalize_bool "${3:-}")"
  desired_hash="$4"
  ack="$(normalize_bool "${5:-}")"
  fresh_install="$(normalize_bool "${6:-false}")"

  if [[ "${live_state}" == "absent" ]]; then
    # Creating the DaemonSet. A fresh installation has no running sandbox to
    # disrupt, but enabling on an existing release recreates every cube-node
    # Pod, so it keeps requiring the acknowledgement there.
    if [[ "${desired}" == "false" || "${fresh_install}" == "true" ]]; then
      printf 'keep\n'
      return 0
    fi
  fi
  if [[ "${live_state}" == "present" && "${desired}" == "true" && -n "${live_hash}" && "${live_hash}" == "${desired_hash}" ]]; then
    printf 'keep\n'
    return 0
  fi
  if [[ "${ack}" == "true" ]]; then
    printf 'ack-ok\n'
    return 0
  fi
  printf 'block\n'
}

check_juicefs_existing_release() {
  local ns="$1" fresh_install="$2"
  local ds desired desired_hash ack live_hash err decision state
  ds="${CUBE_JUICEFS_DS_NAME:-}"
  desired="${CUBE_JUICEFS_DESIRED_ENABLED:-false}"
  desired_hash="${CUBE_JUICEFS_DESIRED_HASH:-}"
  ack="${CUBE_JUICEFS_LIFECYCLE_CHANGE_ACK:-false}"
  [[ -n "${ds}" ]] || fail "CUBE_JUICEFS_DS_NAME is required"
  [[ -n "${desired_hash}" ]] || fail "CUBE_JUICEFS_DESIRED_HASH is required"

  err="$(mktemp)"
  if live_hash="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get daemonset "${ds}" \
    -o jsonpath='{.metadata.annotations.cube\.tencent\.com/juicefs-config-hash}' 2>"${err}")"; then
    state=present
  elif grep -q "NotFound" "${err}"; then
    state=absent
    live_hash=""
  else
    cat "${err}" >&2
    rm -f "${err}"
    fail "could not read JuiceFS DaemonSet ${ns}/${ds}"
  fi
  rm -f "${err}"

  decision="$(juicefs_change_decision "${state}" "${live_hash}" "${desired}" "${desired_hash}" "${ack}" "${fresh_install}")"
  case "${decision}" in
    keep)
      if [[ "$(normalize_bool "${ack}")" == "true" ]]; then
        log "WARNING: cubeJuiceFS.lifecycleChangeAck is set while JuiceFS lifecycle is unchanged; remove it"
      fi
      ;;
    ack-ok)
      log "WARNING: applying acknowledged JuiceFS lifecycle change; every compute node must already be drained"
      ;;
    block)
      fail "JuiceFS lifecycle changes on an existing release require draining every compute node first. Keep the current cubeJuiceFS settings, or set cubeJuiceFS.lifecycleChangeAck: true after the drain and remove it after the upgrade."
      ;;
  esac
}

check_legacy_workloads() {
  local ns="$1" ds="$2" ack="$3" live daemonsets pods
  local instance="app.kubernetes.io/instance=${CUBE_RELEASE_INSTANCE}"
  local component="app.kubernetes.io/component"
  local -a get=(kubectl "${kubectl_opts[@]}" -n "${ns}" get)
  daemonsets="$("${get[@]}" daemonset "${ds}" "${CUBE_OPS_AGENT_DS_NAME}" --ignore-not-found -o name)" || fail 'cannot check the legacy DaemonSets'
  pods="$("${get[@]}" pods -l "${instance},${component} in (cube-node,ops-agent),!cube.tencent.com/node-key" -o name)" || fail 'cannot check the legacy Pods'
  if [[ -n "${daemonsets}${pods}" ]]; then
    fail 'legacy DaemonSets or Pods still exist; drain sandboxes, remove the DaemonSets, and wait for their Pods to stop before installing StatefulSets'
  fi
  live="$("${get[@]}" configmap "${CUBE_NODE_TEMPLATE_NAME}" --ignore-not-found -o name)" || fail 'cannot check the cube-node template'
  if [[ -z "${live}" && "${CUBE_RELEASE_IS_INSTALL:-false}" != true && "$(normalize_bool "${ack}")" != true ]]; then
    fail 'migrating to cube-node StatefulSets requires cubeNode.hostNetworkChangeAck: true after draining and removing the old workloads'
  fi
}

check_network_mode() {
  local ns="$1" desired="$2" sets pods name mode
  local instance="app.kubernetes.io/instance=${CUBE_RELEASE_INSTANCE}"
  local -a get=(kubectl "${kubectl_opts[@]}" -n "${ns}" get)
  sets="$("${get[@]}" statefulsets -l "${instance},cube.tencent.com/managed-by=cube-node-operator" \
    -o jsonpath='{range .items[*]}{.metadata.name}{"="}{.spec.template.spec.hostNetwork}{"\n"}{end}')" || fail 'cannot check cube-node StatefulSets'
  pods="$("${get[@]}" pods -l "${instance},app.kubernetes.io/component=cube-node,cube.tencent.com/node-key" \
    -o jsonpath='{range .items[*]}{.metadata.name}{"="}{.spec.hostNetwork}{"\n"}{end}')" || fail 'cannot check cube-node Pods'
  while IFS='=' read -r name mode; do
    [[ -n "$name" ]] || continue
    if [[ "$(normalize_bool "$mode")" != "$desired" ]]; then
      fail "${ns}/${name} still uses hostNetwork=$(normalize_bool "$mode"); drain and retire the old cube-node StatefulSets and Pods before changing cubeNode.hostNetwork"
    fi
  done <<< "$sets"$'\n'"$pods"
}

main() {
  local ns ds ack

  ns="${RELEASE_NAMESPACE:-}"
  ds="${CUBE_NODE_DS_NAME:-}"
  ack="${CUBE_NODE_HOSTNETWORK_CHANGE_ACK:-0}"

  [[ -n "${ns}" ]] || fail "RELEASE_NAMESPACE is required"
  [[ -n "${ds}" ]] || fail "CUBE_NODE_DS_NAME is required"

  check_legacy_workloads "${ns}" "${ds}" "${ack}"
  check_network_mode "${ns}" "$(normalize_bool "${CUBE_NODE_HOST_NETWORK:-false}")"
  if [[ -n "${CUBE_JUICEFS_DS_NAME:-}" ]]; then
    check_juicefs_existing_release "${ns}" "${CUBE_RELEASE_IS_INSTALL:-false}"
  fi
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
