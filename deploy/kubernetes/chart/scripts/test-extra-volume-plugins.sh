#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

chart="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

render() {
  helm template volume-plugins "${chart}" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test "$@"
}

master_plugins() {
  sed -n '/^    volume_plugins:$/,$p' "$1" | sed -n '/^---$/q; /^      - name: /s/^      - name: //p' | tr -d '"'
}

render -s templates/master-config-secret.yaml -s templates/node-operator.yaml >"${tmp}/default"
[[ "$(master_plugins "${tmp}/default")" == $'s3\ncos' ]]
if grep -Fq 'CUBE_EXTRA_VOLUME_PLUGINS' "${tmp}/default"; then
  echo 'unexpected Cubelet volume plugin environment in default chart' >&2
  exit 1
fi

cat >"${tmp}/extras.yaml" <<'YAML'
volumePlugins:
  extra:
    - name: my-fs
      type: rpc
      master:
        socketPath: my-fs-controller.my-fs.svc:9200
      node:
        socketPath: '/data/cube-shared/my-fs/socket $(POD_IP)'
    - name: archive_fs
      type: binary
      master:
        binaryPath: /opt/cube-plugins/archive-controller
      node:
        binaryPath: /data/cube-shared/opt/archive
YAML

render -f "${tmp}/extras.yaml" --set volumeJuicefs.enabled=true \
  --set-string volumeJuicefs.metaURL=redis://redis.example:6379/0 \
  --set-string volumeJuicefs.metaPasswordSecretName=juicefs-meta \
  -s templates/master-config-secret.yaml -s templates/node-operator.yaml >"${tmp}/both"
[[ "$(master_plugins "${tmp}/both")" == $'s3\ncos\njuicefs\nmy-fs\narchive_fs' ]]
grep -Fq 'socket_path: "my-fs-controller.my-fs.svc:9200"' "${tmp}/both"
grep -Fq 'binary_path: "/opt/cube-plugins/archive-controller"' "${tmp}/both"
grep -A1 'name: CUBE_EXTRA_VOLUME_PLUGINS' "${tmp}/both" | grep -F \
  'my-fs|rpc|/data/cube-shared/my-fs/socket $$(POD_IP);archive_fs|binary|/data/cube-shared/opt/archive' >/dev/null

render -f "${tmp}/extras.yaml" --set cubeNode.enabled=false \
  -s templates/master-config-secret.yaml >"${tmp}/master"
[[ "$(master_plugins "${tmp}/master")" == $'s3\ncos\nmy-fs\narchive_fs' ]]

render -f "${tmp}/extras.yaml" --set controlPlane.enabled=false \
  --set externalControlPlane.enabled=true \
  --set-string externalControlPlane.masterEndpoint=http://master.example:8089 \
  --set-string externalControlPlane.opsEndpoint=http://ops.example:3010 \
  --set-string externalControlPlane.apiEndpoint=http://api.example:3000 \
  -s templates/node-operator.yaml >"${tmp}/node"
grep -Fq 'CUBE_EXTRA_VOLUME_PLUGINS' "${tmp}/node"

expect_failure() {
  local message="$1"
  shift
  if render "$@" >"${tmp}/bad" 2>&1; then
    printf 'expected Helm validation failure for %s\n' "$*" >&2
    exit 1
  fi
  if ! grep -Fq "${message}" "${tmp}/bad"; then
    cat "${tmp}/bad" >&2
    exit 1
  fi
}

expect_failure 'volumePlugins.extra must be a list' --set volumePlugins.extra.name=bad
expect_failure 'volumePlugins.extra[0].name must match' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].name=bad.name'
for reserved in s3 cos juicefs; do
  expect_failure 'uses a reserved volume plugin name' -f "${tmp}/extras.yaml" \
    --set-string "volumePlugins.extra[0].name=${reserved}"
done
expect_failure 'uses a duplicate volume plugin name' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[1].name=my-fs'
expect_failure '.type must be rpc or binary' -f "${tmp}/extras.yaml" \
  --set 'volumePlugins.extra[0].type=builtin,cubeNode.enabled=false'
expect_failure '.master must be a map with socketPath' -f "${tmp}/extras.yaml" \
  --set 'volumePlugins.extra[0].master=null'
expect_failure '.node must be a map with socketPath' -f "${tmp}/extras.yaml" \
  --set 'volumePlugins.extra[0].node=null,cubeNode.enabled=false'
expect_failure '.node.socketPath must be a nonempty string' -f "${tmp}/extras.yaml" \
  --set 'volumePlugins.extra[0].node.socketPath=42'
expect_failure '.master.binaryPath is incompatible' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].master.binaryPath=/bin/wrong'
expect_failure 'cubeNode.env must not override CUBE_EXTRA_VOLUME_PLUGINS' \
  --set-string 'cubeNode.env[0].name=CUBE_EXTRA_VOLUME_PLUGINS,cubeNode.env[0].value=override'

# A values file preserves characters that Helm flag parsing would alter.
for path in '"/bad\\q"' '"/bad\ntruncated"' '"/bad\r"' '"/bad\t"' '"/bad\"quote"' '"/bad|pipe"' '"/bad;semi"' '" /bad"'; do
  cat >"${tmp}/invalid-path.yaml" <<YAML
volumePlugins:
  extra:
    - name: invalid_path
      type: rpc
      master:
        socketPath: controller:9200
      node:
        socketPath: ${path}
YAML
  expect_failure '.node.socketPath must be a nonempty string' -f "${tmp}/invalid-path.yaml"
done
echo 'extra volume plugin chart checks passed'
