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

check_juicefs_existing_release() {
  local ns="$1" desired live
  desired="$(normalize_bool "${CUBE_JUICEFS_DESIRED_ENABLED:-false}")"
  live="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get configmap "${CUBE_NODE_TEMPLATE_NAME}" \
    --ignore-not-found -o 'jsonpath={.data.juicefs-enabled}')" || fail 'cannot check the current JuiceFS lifecycle'
  if [[ "${CUBE_RELEASE_IS_INSTALL:-false}" == true || -z "${live}" || "${live}" == "${desired}" ]]; then
    return 0
  fi
  [[ "${CUBE_ROLLOUT_ALL_NODES:-false}" == true ]] || fail 'enabling or disabling JuiceFS requires a full nodeRollout'
  [[ "${CUBE_JUICEFS_LIFECYCLE_CHANGE_ACK:-false}" == true ]] || fail 'enabling or disabling JuiceFS requires draining every compute node and setting cubeJuiceFS.lifecycleChangeAck: true'
}

check_cubestor_existing_release() {
  local ns="$1" desired raw live
  desired="$(normalize_bool "${CUBE_CUBESTOR_DESIRED_ENABLED:-false}")"
  raw="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get configmap "${CUBE_NODE_TEMPLATE_NAME}" \
    --ignore-not-found -o 'go-template={{.metadata.name}}:{{if index .data "cubestor-enabled"}}{{index .data "cubestor-enabled"}}{{else}}false{{end}}')" \
    || fail 'cannot check the current Cubestor lifecycle'
  if [[ "${CUBE_RELEASE_IS_INSTALL:-false}" == true || -z "${raw}" ]]; then
    return 0
  fi
  live="$(normalize_bool "${raw##*:}")"
  if [[ "${live}" == "${desired}" ]]; then
    return 0
  fi
  [[ "${CUBE_ROLLOUT_ALL_NODES:-false}" == true ]] || fail 'enabling or disabling Cubestor requires a full nodeRollout (nodeRollout.enabled=true and no node filters)'
  [[ "${CUBE_CUBESTOR_LIFECYCLE_CHANGE_ACK:-false}" == true ]] || fail 'enabling or disabling Cubestor requires draining every compute node. To turn Cubestor on, set cubeCubestor.lifecycleChangeAck: true; to keep it off, set cubeCubestor.enabled: false.'
}

check_legacy_workloads() {
  local ns="$1" ack="$2" live daemonsets pods
  local instance="app.kubernetes.io/instance=${CUBE_RELEASE_INSTANCE}"
  local component="app.kubernetes.io/component in (cube-node,ops-agent,cube-node-installer,cube-node-bootstrap,cube-node-pvm,cube-juicefs,node-otelcol)"
  local -a names
  read -r -a names <<< "${CUBE_LEGACY_DS_NAMES:?}"
  local -a get=(kubectl "${kubectl_opts[@]}" -n "${ns}" get)
  live="$("${get[@]}" configmap "${CUBE_NODE_TEMPLATE_NAME}" --ignore-not-found \
    -o 'go-template={{.metadata.name}}{{if index .data "template-cube-node-installer.yaml"}}:unified{{end}}')" || fail 'cannot check the cube-node template'
  if [[ "${CUBE_RELEASE_IS_INSTALL:-false}" != true && "${live}" != *:unified && "${CUBE_ROLLOUT_ALL_NODES:-false}" != true ]]; then
    fail 'first migration to unified compute workloads requires a full nodeRollout (nodeRollout.enabled=true and no node filters)'
  fi
  daemonsets="$("${get[@]}" daemonset "${names[@]}" --ignore-not-found -o name)" || fail 'cannot check the legacy DaemonSets'
  pods="$("${get[@]}" pods -l "${instance},${component},!cube.tencent.com/node-key" -o name)" || fail 'cannot check the legacy Pods'
  if [[ -n "${daemonsets}${pods}" ]]; then
    fail "legacy DaemonSets or Pods still exist; drain sandboxes, run kubectl -n ${ns} delete daemonset ${names[*]} --ignore-not-found, and wait for their Pods to stop"
  fi
  if [[ -z "${live}" && "${CUBE_RELEASE_IS_INSTALL:-false}" != true && "$(normalize_bool "${ack}")" != true ]]; then
    fail 'migrating to cube-node StatefulSets requires cubeNode.hostNetworkChangeAck: true after draining and removing the old workloads'
  fi
}

check_network_mode() {
  local ns="$1" desired="$2" sets pods name mode
  local instance="app.kubernetes.io/instance=${CUBE_RELEASE_INSTANCE}"
  local -a get=(kubectl "${kubectl_opts[@]}" -n "${ns}" get)
  sets="$("${get[@]}" statefulsets -l "${instance},app.kubernetes.io/component=cube-node,cube.tencent.com/managed-by=cube-node-operator" \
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
  local ns ack

  ns="${RELEASE_NAMESPACE:-}"
  ack="${CUBE_NODE_HOSTNETWORK_CHANGE_ACK:-0}"

  [[ -n "${ns}" ]] || fail "RELEASE_NAMESPACE is required"
  check_legacy_workloads "${ns}" "${ack}"
  check_network_mode "${ns}" "$(normalize_bool "${CUBE_NODE_HOST_NETWORK:-false}")"
  check_juicefs_existing_release "${ns}"
  check_cubestor_existing_release "${ns}"
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
