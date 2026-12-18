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

jfs_on="--set volumeJuicefs.enabled=true --set-string volumeJuicefs.metaURL=redis://metadata:6379/0 --set volumeJuicefs.metaPasswordSecretName=meta-pass-secret"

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
contains "${controller}" 'image: "cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-volume-juicefs-controller:v0.9.0"'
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

# ── NetworkPolicy: only CubeMaster Pods may reach port 9100 ─────────────────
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

echo "volume-juicefs chart tests passed"
