#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# volumeJuicefs chart wiring: off by default; when enabled it renders the
# unprivileged RPC controller Deployment/Service/NetworkPolicy, a non-secret
# ConfigMap for the plugin conf, injects META_PASSWORD from an existing Secret
# (key meta-password), and registers juicefs via rpc on CubeMaster while the
# master Pod stays unprivileged.
set -eu

chart=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)

render() {
  helm template volume-jfs "$chart" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test "$@"
}

fail() { echo "FAIL: $*" >&2; exit 1; }
contains() { printf '%s\n' "$1" | grep -Fq -- "$2" || fail "expected output to contain: $2"; }
absent() { if printf '%s\n' "$1" | grep -Fq -- "$2"; then fail "unexpected output: $2"; fi }

controller_tag=$(awk '
  /^  volumeJuicefsController:[[:space:]]*$/ { in_block=1; next }
  in_block && /^[[:space:]]+tag:[[:space:]]+/ { print $2; exit }
  in_block && /^  [A-Za-z0-9_-]+:/ { exit }
' "$chart/values.yaml")
[ -n "${controller_tag}" ] || fail "could not read images.volumeJuicefsController.tag from values.yaml"

jfs_on_common="--set volumeJuicefs.enabled=true --set volumeJuicefs.metaPasswordSecretName=meta-pass-secret"
jfs_on="${jfs_on_common} --set-string volumeJuicefs.metaURL=redis://metadata:6379/0"

# ── disabled: no controller objects, no juicefs in CubeMaster conf ───────────
full_off=$(render)
absent "${full_off}" 'volume-juicefs.conf'
absent "${full_off}" 'volume-juicefs-controller'
absent "${full_off}" 'volume-juicefs-config'
absent "${full_off}" 'kind: NetworkPolicy'

master_conf_off=$(render -s templates/master-config-secret.yaml)
contains "${master_conf_off}" 'name: s3'
absent "${master_conf_off}" 'name: juicefs'
absent "${master_conf_off}" 'socket_path'

# ── master Pod stays unprivileged with the plugin enabled ───────────────────
master_off=$(render -s templates/master.yaml)
master_on=$(render -s templates/master.yaml $jfs_on)
for out in "${master_off}" "${master_on}"; do
  absent "${out}" 'volume-juicefs'
  absent "${out}" '/dev/fuse'
  absent "${out}" 'SYS_ADMIN'
  absent "${out}" 'checksum/volume-juicefs'
  absent "${out}" 'privileged: true'
done

# ── CubeMaster registers juicefs as an rpc plugin pointed at the Service ────
master_conf_on=$(render -s templates/master-config-secret.yaml $jfs_on)
contains "${master_conf_on}" 'name: juicefs'
contains "${master_conf_on}" 'type: rpc'
contains "${master_conf_on}" 'socket_path: "volume-jfs-cube-volume-juicefs-controller.default.svc.cluster.local:9100"'

# ── ConfigMap: non-secret conf only (never the password) ────────────────────
cm=$(render -s templates/volume-juicefs-config.yaml $jfs_on)
contains "${cm}" 'kind: ConfigMap'
contains "${cm}" 'name: volume-jfs-cube-volume-juicefs-config'
contains "${cm}" "META_URL='redis://metadata:6379/0'"
contains "${cm}" "CACHE_DIR='/data/cubelet/jfs-volume-cache'"
contains "${cm}" "CACHE_SIZE='102400'"
absent "${cm}" 'META_PASSWORD'
absent "${cm}" 'metaPassword'
absent "${cm}" 'meta-pass-secret'

sq="'\"'\"'"
cm_tuned=$(render -s templates/volume-juicefs-config.yaml $jfs_on \
  --set hostPaths.dataCubelet=/srv/cubelet \
  --set volumeJuicefs.cacheSizeMB=2048 \
  --set-string 'volumeJuicefs.mountOpts=--writeback --readahead=16')
contains "${cm_tuned}" "CACHE_DIR='/srv/cubelet/jfs-volume-cache'"
contains "${cm_tuned}" "CACHE_SIZE='2048'"
contains "${cm_tuned}" "MOUNT_OPTS='--writeback --readahead=16'"

quoted=$(render -s templates/volume-juicefs-config.yaml $jfs_on \
  --set-string "volumeJuicefs.metaURL=redis://h:6379/0?x=1&y='z'")
contains "${quoted}" "META_URL='redis://h:6379/0?x=1&y=${sq}z${sq}'"

# ── controller Deployment + Service ─────────────────────────────────────────
controller=$(render -s templates/volume-juicefs-controller.yaml $jfs_on)
contains "${controller}" 'replicas: 2'
contains "${controller}" 'name: volume-jfs-cube-volume-juicefs-controller'
contains "${controller}" "image: \"cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-volume-juicefs-controller:${controller_tag}\""
contains "${controller}" 'checksum/volume-juicefs:'
contains "${controller}" 'privileged: false'
contains "${controller}" 'allowPrivilegeEscalation: false'
contains "${controller}" 'readOnlyRootFilesystem: true'
contains "${controller}" 'drop:'
contains "${controller}" 'runAsUser: 0'
contains "${controller}" 'maxUnavailable: 0'
contains "${controller}" 'CUBE_JUICEFS_CONFIG'
contains "${controller}" 'name: "meta-pass-secret"'
contains "${controller}" 'key: meta-password'
contains "${controller}" 'name: META_PASSWORD'
contains "${controller}" 'configMap:'
contains "${controller}" 'name: volume-jfs-cube-volume-juicefs-config'
contains "${controller}" 'mountPath: /etc/cube/volume-juicefs/volume-juicefs.conf'
contains "${controller}" 'containerPort: 9100'
contains "${controller}" 'kind: Service'
absent "${controller}" 'secretName:'
absent "${controller}" '/dev/fuse'
absent "${controller}" 'hostPath'
absent "${controller}" 'SYS_ADMIN'

contains "$(render -s templates/volume-juicefs-controller.yaml $jfs_on --set volumeJuicefs.controller.replicas=3)" 'replicas: 3'

# Registry-rewrite defaults: values-cn rewrites the controller image to CN.
controller_cn=$(render -f "$chart/values-cn.yaml" -s templates/volume-juicefs-controller.yaml $jfs_on)
contains "${controller_cn}" "image: \"cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cube-volume-juicefs-controller:${controller_tag}\""

# ── NetworkPolicy: only CubeMaster and CubeOps Pods may reach port 9100 ────
np=$(render -s templates/volume-juicefs-networkpolicy.yaml $jfs_on)
contains "${np}" 'kind: NetworkPolicy'
contains "${np}" 'app.kubernetes.io/component: volume-juicefs-controller'
contains "${np}" 'app.kubernetes.io/component: master'
contains "${np}" 'app.kubernetes.io/component: ops'
contains "${np}" 'port: 9100'
contains "${np}" 'policyTypes:'
contains "${np}" '- Ingress'
absent "${np}" 'Egress'
absent "$(render $jfs_on --set volumeJuicefs.controller.networkPolicy.enabled=false)" 'volume-juicefs-networkpolicy.yaml'

# ── node Pod: ConfigMap mount, META_PASSWORD env, host-backed lock/log ──────
nodes=$(render -s templates/node-operator.yaml $jfs_on)
contains "${nodes}" 'CUBE_JUICEFS_LOCK_DIR'
contains "${nodes}" '"/data/cubelet/run/volume-juicefs"'
contains "${nodes}" 'CUBE_JUICEFS_LOG_DIR'
contains "${nodes}" '"/data/log/Cubelet/volume-juicefs"'
contains "${nodes}" 'name: META_PASSWORD'
contains "${nodes}" 'name: "meta-pass-secret"'
contains "${nodes}" 'key: meta-password'
contains "${nodes}" 'checksum/volume-juicefs:'
contains "${nodes}" 'name: volume-jfs-cube-volume-juicefs-config'
contains "${nodes}" 'mountPath: /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf'

custom="--set hostPaths.dataCubelet=/srv/cubelet $jfs_on"
nodes_custom=$(render -s templates/node-operator.yaml $custom)
contains "${nodes_custom}" '"/srv/cubelet/run/volume-juicefs"'

# ── validation ──────────────────────────────────────────────────────────────
if output=$(render -s templates/master.yaml --set volumeJuicefs.enabled=true 2>&1); then
  fail "enabled without metaURL must fail"
fi
printf '%s\n' "$output" | grep -Fq 'volumeJuicefs.enabled=true requires volumeJuicefs.metaURL' \
  || fail "missing the metaURL validation message"

if output=$(render -s templates/master.yaml --set volumeJuicefs.enabled=true --set-string volumeJuicefs.metaURL=redis://m:6379/0 2>&1); then
  fail "enabled without metaPasswordSecretName must fail"
fi
printf '%s\n' "$output" | grep -Fq 'volumeJuicefs.enabled=true requires volumeJuicefs.metaPasswordSecretName' \
  || fail "missing the metaPasswordSecretName validation message"

for bad_url in \
  'redis://:s3cret@metadata:6379/0' \
  'postgres://juicefs:s3cret@10.0.0.5:5432/juicefs?sslmode=disable' \
  'postgres://juicefs@10.0.0.5:5432/juicefs?password=s3cret'; do
  if output=$(render -s templates/master.yaml $jfs_on_common --set-string "volumeJuicefs.metaURL=${bad_url}" 2>&1); then
    fail "metaURL with embedded password must fail: ${bad_url}"
  fi
  printf '%s\n' "$output" | grep -Fq 'volumeJuicefs.metaURL must not embed a password' \
    || fail "missing embedded-password validation message for ${bad_url}"
done

# A username without a password is a valid metadata URL, and surrounding
# whitespace is trimmed consistently between validation and ConfigMap render.
good_url="postgres://juicefs@10.0.0.5:5432/juicefs?sslmode=disable"
good_cm=$(render -s templates/volume-juicefs-config.yaml $jfs_on_common --set-string "volumeJuicefs.metaURL=  ${good_url}  ")
contains "${good_cm}" "META_URL='${good_url}'"

# ── compute-only: node ConfigMap stays, controller and NetworkPolicy do not ─
compute_only=$(render $jfs_on \
  --set controlPlane.enabled=false \
  --set externalControlPlane.enabled=true \
  --set externalControlPlane.masterEndpoint=http://master.example:8089 \
  --set externalControlPlane.opsEndpoint=http://ops.example:3010 \
  --set externalControlPlane.apiEndpoint=http://api.example:3000 \
  --set cubeNode.enabled=true)
contains "${compute_only}" 'name: volume-jfs-cube-volume-juicefs-config'
contains "${compute_only}" 'mountPath: /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf'
absent "${compute_only}" 'name: volume-jfs-cube-volume-juicefs-controller'
absent "${compute_only}" 'kind: NetworkPolicy'

echo "volume-juicefs chart tests passed"
