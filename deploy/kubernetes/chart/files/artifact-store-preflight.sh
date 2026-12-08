#!/bin/bash
# Helm pre-upgrade gate: prevent silently detaching local cube-master-storage
# or switching an existing non-S3 release to s3Backed=true without ack.
if [[ "${CUBE_ARTIFACT_STORE_PREFLIGHT_SOURCE_ONLY:-0}" != "1" ]]; then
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

fail() {
  printf 'artifact-store preflight: ERROR: %s\n' "$*" >&2
  exit 1
}

normalize_bool() {
  case "${1:-}" in
    true|True|TRUE|1) printf 'true\n' ;;
    *) printf 'false\n' ;;
  esac
}

check_artifact_store_migration() {
  local ns="$1" master="$2"
  local desired_s3 desired_persist ack
  local live_name live_pvc live_hostpath live_s3_env live_has_persistent live_has_s3

  ack="$(normalize_bool "${CUBE_ARTIFACT_STORAGE_MIGRATION_ACK:-false}")"
  if [[ "${ack}" == "true" ]]; then
    return 0
  fi

  desired_s3="$(normalize_bool "${CUBE_ARTIFACT_DESIRED_S3_BACKED:-false}")"
  desired_persist="$(normalize_bool "${CUBE_MASTER_DESIRED_PERSISTENCE_ENABLED:-false}")"

  live_name="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get deployment "${master}" \
    --ignore-not-found -o 'jsonpath={.metadata.name}')" || fail "cannot inspect ${ns}/${master}"
  if [[ -z "${live_name}" ]]; then
    return 0
  fi

  live_pvc="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get deployment "${master}" \
    -o 'jsonpath={.spec.template.spec.volumes[?(@.name=="cube-master-storage")].persistentVolumeClaim.claimName}')" \
    || fail "cannot inspect storage volume on ${ns}/${master}"
  live_hostpath="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get deployment "${master}" \
    -o 'jsonpath={.spec.template.spec.volumes[?(@.name=="cube-master-storage")].hostPath.path}')" \
    || fail "cannot inspect hostPath volume on ${ns}/${master}"
  live_s3_env="$(kubectl "${kubectl_opts[@]}" -n "${ns}" get deployment "${master}" \
    -o 'jsonpath={.spec.template.spec.containers[?(@.name=="cube-master")].env[?(@.name=="CUBE_S3_ENDPOINT")].name}')" \
    || fail "cannot inspect S3 env on ${ns}/${master}"

  live_has_persistent=false
  if [[ -n "${live_pvc}${live_hostpath}" ]]; then
    live_has_persistent=true
  fi
  live_has_s3=false
  if [[ -n "${live_s3_env}" ]]; then
    live_has_s3=true
  fi

  if [[ "${live_has_persistent}" == "true" && "${desired_persist}" != "true" ]] \
    || [[ "${desired_s3}" == "true" && "${live_has_s3}" != "true" ]]; then
    fail "existing ${ns}/${master} uses local/non-S3 template artifact storage (persistentVolume=${live_has_persistent}, CUBE_S3_ENDPOINT=${live_has_s3}), while this upgrade sets s3Backed=${desired_s3} and master.persistence.enabled=${desired_persist}. Keep existing local storage with controlPlane.artifactStore.s3Backed=false, controlPlane.master.persistence.enabled=true, controlPlane.master.replicas=1, controlPlane.templateCenter.replicas=1; or confirm S3 migration with controlPlane.artifactStore.storageMigrationAck=true"
  fi
}

main() {
  local ns master
  ns="${RELEASE_NAMESPACE:-}"
  master="${CUBE_MASTER_NAME:-}"
  [[ -n "${ns}" ]] || fail "RELEASE_NAMESPACE is required"
  [[ -n "${master}" ]] || fail "CUBE_MASTER_NAME is required"
  check_artifact_store_migration "${ns}" "${master}"
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
