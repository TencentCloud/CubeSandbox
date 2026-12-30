#!/usr/bin/env bash
# Check only callback fields. Other chart credentials can vary across renders.
set -euo pipefail

chart="$(cd "$(dirname "$0")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

render() {
  "${HELM:-helm}" template callback "$chart" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test \
    --set hostMount.enabled=false \
    --set cubeEgress.ca.mode=existingSecret,cubeEgress.ca.existingSecret=test-ca \
    --set cubeProxy.tls.mode=existingSecret,cubeProxy.tls.existingSecret=test-tls \
    "$@" >"$tmp/rendered.yaml"
}

check_refs() {
  local component actual
  for component in master templatecenter; do
    actual="$(awk -v source="cube/templates/$component.yaml" '
      /^# Source: / { selected = ($3 == source) }
      selected && $3 == "CUBE_TEMPLATE_CALLBACK_TOKEN" {
        for (i = 0; i < 4; i++) { getline; gsub(/[" ]/, ""); print }
      }
    ' "$tmp/rendered.yaml")"
    if [[ "$actual" != "$(printf 'valueFrom:\nsecretKeyRef:\nname:%s\nkey:%s' "$1" "$2")" ]]; then
      echo "Unexpected callback reference in $component" >&2
      exit 1
    fi
  done
}

reject() {
  local expected="$1"
  shift
  if render "$@" 2>"$tmp/error"; then
    echo "Expected render failure for $expected" >&2
    exit 1
  fi
  grep -Fq "$expected" "$tmp/error" || { cat "$tmp/error" >&2; exit 1; }
}

render
check_refs callback-cube-secret cube-template-callback-token
grep -Eq '^  cube-template-callback-token: "[a-zA-Z0-9]{32}"$' "$tmp/rendered.yaml"

external=(--set-string controlPlane.templateCallback.existingSecret=build-callback)
for mode in install upgrade; do
  flags=("${external[@]}")
  if [[ "$mode" == upgrade ]]; then flags+=(--is-upgrade); fi
  render "${flags[@]}"
  check_refs build-callback token
  grep -q '^  cube-admin-token:' "$tmp/rendered.yaml"
  if grep -q 'cube-template-callback-token' "$tmp/rendered.yaml"; then
    echo "Chart-managed callback token still present on $mode" >&2
    exit 1
  fi
done

render "${external[@]}" --set-string controlPlane.templateCallback.existingSecretKey=build.token-v2
check_refs build-callback build.token-v2

endpoints=(--set externalControlPlane.enabled=true
  --set-string externalControlPlane.masterEndpoint=master:8089
  --set-string externalControlPlane.opsEndpoint=ops:3010)
render "${external[@]}" "${endpoints[@]}"
check_refs build-callback token
render "${external[@]}" "${endpoints[@]}" --set controlPlane.enabled=false
if grep -qE 'CUBE_TEMPLATE_CALLBACK_TOKEN|cube-template-callback-token|build-callback' "$tmp/rendered.yaml"; then
  echo "Callback credentials present in compute-only mode" >&2
  exit 1
fi

reject 'existingSecretKey requires' --set-string controlPlane.templateCallback.existingSecretKey=custom
reject 'release Secret' --set-string controlPlane.templateCallback.existingSecret=callback-cube-secret
reject 'existingSecret' --set-string controlPlane.templateCallback.existingSecret=invalid/name
for key in '' 'bad/key' '..data'; do
  reject 'existingSecretKey' "${external[@]}" --set-string "controlPlane.templateCallback.existingSecretKey=$key"
done
for scope in global controlPlane.master controlPlane.templateCenter; do
  reject "$scope.env must not override" "${external[@]}" --set-string "$scope.env[0].name=CUBE_TEMPLATE_CALLBACK_TOKEN"
done
echo "Template callback Secret checks passed"
