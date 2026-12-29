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

# 1. Default values render zero extra plugin artifacts.
render -s templates/master-config-secret.yaml -s templates/node-operator.yaml >"${tmp}/default"
[[ "$(master_plugins "${tmp}/default")" == $'s3\ncos' ]]
for forbidden in CUBE_EXTRA_VOLUME_PLUGINS_FILE checksum/volume-plugins-extra volume-plugins-extra; do
  if grep -Fq "${forbidden}" "${tmp}/default"; then
    echo "unexpected ${forbidden} in default chart render" >&2
    exit 1
  fi
done
if render -s templates/volume-plugins-extra-config.yaml >"${tmp}/default-cm" 2>/dev/null; then
  if grep -Fq 'kind: ConfigMap' "${tmp}/default-cm"; then
    echo 'unexpected ConfigMap rendered when volumePlugins.extra is empty' >&2
    exit 1
  fi
fi

# 1b. Missing/null volumePlugins (e.g. `helm upgrade --reuse-values` from older charts) renders identically to default.
for null_flag in 'volumePlugins=null' 'volumePlugins.extra=null'; do
  render --set "${null_flag}" -s templates/master-config-secret.yaml -s templates/node-operator.yaml >"${tmp}/null-case"
  diff -u "${tmp}/default" "${tmp}/null-case"
done

# 2. Mixed mode (master: rpc + node: binary) and dual-RPC mode.
cat >"${tmp}/extras.yaml" <<'YAML'
volumePlugins:
  extra:
    - name: my-fs
      master:
        socketPath: my-fs-controller.my-fs.svc:9200
      node:
        binaryPath: /data/cube-shared/plugins/my-fs-node
    - name: archive_rpc
      master:
        binaryPath: /opt/cube-plugins/archive-controller
      node:
        socketPath: /data/cube-shared/run/archive/node.sock
YAML

render -f "${tmp}/extras.yaml" --set volumeJuicefs.enabled=true \
  --set-string volumeJuicefs.metaURL=redis://redis.example:6379/0 \
  --set-string volumeJuicefs.metaPasswordSecretName=juicefs-meta \
  -s templates/master-config-secret.yaml \
  -s templates/volume-plugins-extra-config.yaml \
  -s templates/node-operator.yaml >"${tmp}/both"

[[ "$(master_plugins "${tmp}/both")" == $'s3\ncos\njuicefs\nmy-fs\narchive_rpc' ]]
grep -Fq 'socket_path: "my-fs-controller.my-fs.svc:9200"' "${tmp}/both"
grep -Fq 'binary_path: "/opt/cube-plugins/archive-controller"' "${tmp}/both"
grep -Fq 'name: volume-plugins-cube-volume-plugins-extra' "${tmp}/both"
grep -Fq 'extra-volume-plugins.yaml: |' "${tmp}/both"
grep -Fq 'name: CUBE_EXTRA_VOLUME_PLUGINS_FILE' "${tmp}/both"
grep -Fq 'value: /etc/cube/volume-plugins/extra-volume-plugins.yaml' "${tmp}/both"
grep -Fq 'mountPath: /etc/cube/volume-plugins' "${tmp}/both"
grep -Fq 'checksum/volume-plugins-extra:' "${tmp}/both"

# Verify rendered ConfigMap data is pure, valid YAML matching Cubelet schema.
render -f "${tmp}/extras.yaml" -s templates/volume-plugins-extra-config.yaml >"${tmp}/cm1.yaml"
grep -Fq 'type: "binary"' "${tmp}/cm1.yaml"
grep -Fq 'binary_path: "/data/cube-shared/plugins/my-fs-node"' "${tmp}/cm1.yaml"
grep -Fq 'type: "rpc"' "${tmp}/cm1.yaml"
grep -Fq 'socket_path: "/data/cube-shared/run/archive/node.sock"' "${tmp}/cm1.yaml"

# Verify YAML quoting preserves literal path characters without shell expansion.
cat >"${tmp}/quoted-path.yaml" <<'YAML'
volumePlugins:
  extra:
    - name: quoted-fs
      master:
        socketPath: quoted-fs-controller.svc:9200
      node:
        binaryPath: /data/cube-shared/plugins/my fs/driver-$literal
YAML
render -f "${tmp}/quoted-path.yaml" -s templates/volume-plugins-extra-config.yaml >"${tmp}/cm-quoted.yaml"
grep -Fq 'binary_path: "/data/cube-shared/plugins/my fs/driver-$literal"' "${tmp}/cm-quoted.yaml"

# 3. Updating node plugin config changes checksum/volume-plugins-extra.
sum1="$(grep 'checksum/volume-plugins-extra:' "${tmp}/both" | awk '{print $2}')"
render -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].node.binaryPath=/data/cube-shared/plugins/my-fs-node-v2' \
  -s templates/node-operator.yaml >"${tmp}/both-updated"
sum2="$(grep 'checksum/volume-plugins-extra:' "${tmp}/both-updated" | awk '{print $2}')"
[[ -n "${sum1}" && -n "${sum2}" && "${sum1}" != "${sum2}" ]]

# 4. Control-plane-only release may omit node config.
cat >"${tmp}/master-only.yaml" <<'YAML'
volumePlugins:
  extra:
    - name: my-fs
      master:
        socketPath: my-fs-controller.my-fs.svc:9200
YAML
render -f "${tmp}/master-only.yaml" --set cubeNode.enabled=false \
  -s templates/master-config-secret.yaml >"${tmp}/master"
[[ "$(master_plugins "${tmp}/master")" == $'s3\ncos\nmy-fs' ]]
if render -f "${tmp}/master-only.yaml" --set cubeNode.enabled=false \
  -s templates/volume-plugins-extra-config.yaml >"${tmp}/master-cm" 2>/dev/null; then
  if grep -Fq 'kind: ConfigMap' "${tmp}/master-cm"; then
    echo 'unexpected node ConfigMap when cubeNode.enabled=false' >&2
    exit 1
  fi
fi

# 5. Compute-only release may omit master config.
cat >"${tmp}/node-only.yaml" <<'YAML'
volumePlugins:
  extra:
    - name: my-fs
      node:
        socketPath: /data/cube-shared/run/my-fs/node.sock
YAML
render -f "${tmp}/node-only.yaml" --set controlPlane.enabled=false \
  --set externalControlPlane.enabled=true \
  --set-string externalControlPlane.masterEndpoint=http://master.example:8089 \
  --set-string externalControlPlane.opsEndpoint=http://ops.example:3010 \
  --set-string externalControlPlane.apiEndpoint=http://api.example:3000 \
  -s templates/volume-plugins-extra-config.yaml \
  -s templates/node-operator.yaml >"${tmp}/node"
grep -Fq 'CUBE_EXTRA_VOLUME_PLUGINS_FILE' "${tmp}/node"
grep -Fq 'socket_path: "/data/cube-shared/run/my-fs/node.sock"' "${tmp}/node"

# 6. Validation failure cases.
expect_failure() {
  local message="$1"
  shift
  if render "$@" >"${tmp}/bad" 2>&1; then
    printf 'expected Helm validation failure for %s\n' "$*" >&2
    exit 1
  fi
  if ! grep -Fq "${message}" "${tmp}/bad"; then
    printf 'expected error containing %q, got:\n' "${message}" >&2
    cat "${tmp}/bad" >&2
    exit 1
  fi
}

expect_failure 'volumePlugins must be a map' --set-string volumePlugins=bad
expect_failure 'volumePlugins.extra must be a list' --set volumePlugins.extra.name=bad
expect_failure 'volumePlugins.extra[0].name must match' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].name=bad.name'
for reserved in s3 cos juicefs; do
  expect_failure 'uses a reserved volume plugin name' -f "${tmp}/extras.yaml" \
    --set-string "volumePlugins.extra[0].name=${reserved}"
done
expect_failure 'uses a duplicate volume plugin name' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[1].name=my-fs'
expect_failure '.type is not supported' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].type=rpc'
expect_failure '.unknown is not a supported field' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].unknown=x'
expect_failure '.master is required when controlPlane.master is enabled' -f "${tmp}/node-only.yaml"
expect_failure '.node is required when cubeNode is enabled' -f "${tmp}/master-only.yaml"
expect_failure '.master cannot set both socketPath and binaryPath' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].master.binaryPath=/bin/x'
cat >"${tmp}/empty-role.yaml" <<'YAML'
volumePlugins:
  extra:
    - name: empty_role
      master:
        socketPath: ctrl:9200
      node: {}
YAML
expect_failure '.node must set either socketPath or binaryPath' -f "${tmp}/empty-role.yaml"
expect_failure '.master.extra is not a supported field' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].master.extra.k=v'
expect_failure '.node.extra is not a supported field' -f "${tmp}/extras.yaml" \
  --set-string 'volumePlugins.extra[0].node.extra.k=v'
expect_failure '.node.socketPath must include an address after the scheme' \
  --set-string 'volumePlugins.extra[0].name=bare_scheme' \
  --set-string 'volumePlugins.extra[0].master.socketPath=ctrl:9200' \
  --set-string 'volumePlugins.extra[0].node.socketPath=unix://'
# Disabled role config is still validated if provided.
expect_failure '.node cannot set both socketPath and binaryPath' -f "${tmp}/extras.yaml" \
  --set cubeNode.enabled=false \
  --set-string 'volumePlugins.extra[0].node.socketPath=/data/cube-shared/a.sock'
expect_failure 'cubeNode.env must not override CUBE_EXTRA_VOLUME_PLUGINS_FILE' \
  --set-string 'cubeNode.env[0].name=CUBE_EXTRA_VOLUME_PLUGINS_FILE,cubeNode.env[0].value=/tmp/x.yaml'

for path in '"/bad\ntruncated"' '"/bad\r"' '"/bad\t"' '" /bad"' '"/bad "'; do
  cat >"${tmp}/invalid-path.yaml" <<YAML
volumePlugins:
  extra:
    - name: invalid_path
      master:
        socketPath: controller:9200
      node:
        socketPath: ${path}
YAML
  expect_failure '.node.socketPath must be a nonempty string' -f "${tmp}/invalid-path.yaml"
done

echo 'extra volume plugin chart checks passed'
