#!/bin/sh
# Cubestor is on by default, and off when cubeNode or cubeCubestor is disabled.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

COMMON_SETS="--set-string mysql.password=test --set-string mysql.rootPassword=test --set-string redis.password=test --set hostMount.enabled=false"

expect_fail() {
  name="$1"
  needle="$2"
  shift 2
  if helm template "$name" "$CHART_DIR" $COMMON_SETS "$@" >/dev/null 2>"$TMP_DIR/$name.err"; then
    echo "expected fail: $name" >&2
    exit 1
  fi
  grep -qi "$needle" "$TMP_DIR/$name.err" || {
    echo "unexpected error for $name (wanted /$needle/):" >&2
    cat "$TMP_DIR/$name.err" >&2
    exit 1
  }
}

helm template cs-default "$CHART_DIR" $COMMON_SETS > "$TMP_DIR/default.yaml"
grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/default.yaml" \
  || { echo "default render must include Cubestor resources" >&2; exit 1; }
grep -q 'cubestor-enabled: "true"' "$TMP_DIR/default.yaml" \
  || { echo "default render must record cubestor-enabled=true" >&2; exit 1; }

helm template cs-off "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=false > "$TMP_DIR/off.yaml"
if grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/off.yaml"; then
  echo "cubeCubestor.enabled=false must not include Cubestor resources" >&2
  exit 1
fi
if grep -q 'name: CUBE_CUBESTOR_ENABLED' "$TMP_DIR/off.yaml"; then
  echo "cubeCubestor.enabled=false must not enable Cubelet Cubestor" >&2
  exit 1
fi
grep -q 'cubestor-enabled: "false"' "$TMP_DIR/off.yaml" \
  || { echo "disabled render must record cubestor-enabled=false" >&2; exit 1; }

helm template cs-control-only "$CHART_DIR" $COMMON_SETS \
  --set cubeNode.enabled=false \
  --set cubeCubestor.metadata.redis.service.type=NodePort \
  --set cubeCubestor.metadata.redis.service.nodePort=30638 > "$TMP_DIR/control-only.yaml"
grep -q 'app.kubernetes.io/component: cube-cubestor-redis' "$TMP_DIR/control-only.yaml" \
  || { echo "control-plane-only must deploy the Cubestor metadata Redis" >&2; exit 1; }
grep -q 'name: cs-control-only-cube-cubestor-redis-external' "$TMP_DIR/control-only.yaml" \
  || { echo "control-plane-only must render optional external Redis Service" >&2; exit 1; }
grep -q 'nodePort: 30638' "$TMP_DIR/control-only.yaml" \
  || { echo "control-plane-only Redis Service must apply configured nodePort" >&2; exit 1; }
grep -q 'app.kubernetes.io/component: cube-cubestor-format' "$TMP_DIR/control-only.yaml" \
  || { echo "control-plane-only must format the shared Cubestor volume" >&2; exit 1; }
if grep -q 'template-cube-cubestor.yaml: |' "$TMP_DIR/control-only.yaml"; then
  echo "control-plane-only must not deploy per-node cubestord" >&2
  exit 1
fi

# Hybrid control-plane-only without bundled MinIO or an explicit Cubestor bucket skips Cubestor.
helm template cs-hybrid-no-minio "$CHART_DIR" $COMMON_SETS \
  --set cubeNode.enabled=false \
  --set minio.enabled=false \
  --set controlPlane.artifactStore.s3Backed=false \
  --set controlPlane.artifactStore.backend=fs \
  --set controlPlane.master.persistence.enabled=true \
  --set cubeOps.store.backend=fs \
  --set cubeOps.store.fs.publicURL=http://10.0.0.10:3010 \
  --set controlPlane.master.replicas=1 \
  --set controlPlane.templateCenter.replicas=1 \
  --set cubeOps.replicas=1 > "$TMP_DIR/hybrid-no-minio.yaml"
if grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/hybrid-no-minio.yaml"; then
  echo "control-plane-only without MinIO or external bucket must skip Cubestor" >&2
  exit 1
fi
helm template cs-hybrid-ext-s3 "$CHART_DIR" $COMMON_SETS \
  --set cubeNode.enabled=false \
  --set minio.enabled=false \
  --set controlPlane.artifactStore.s3Backed=true \
  --set volumeS3.endpoint=https://s3.example.com \
  --set volumeS3.accessKeyId=ak \
  --set volumeS3.secretAccessKey=sk \
  --set volumeS3.bucket=cube-volumes > "$TMP_DIR/hybrid-ext-s3.yaml"
if grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/hybrid-ext-s3.yaml"; then
  echo "control-plane-only with external S3 but no Cubestor bucket must skip Cubestor" >&2
  exit 1
fi

# Custom hostPaths.dataCubelet derives Cubestor local/share/cache directories automatically.
helm template cs-custom-data "$CHART_DIR" $COMMON_SETS \
  --set hostPaths.dataCubelet=/srv/cubelet > "$TMP_DIR/custom-data.yaml"
grep -q 'local-dir = /srv/cubelet/storage/cubestor/local' "$TMP_DIR/custom-data.yaml" \
  || { echo "custom hostPaths.dataCubelet must derive localDir" >&2; exit 1; }
grep -q 'shared-dir = /srv/cubelet/storage/cubestor/share' "$TMP_DIR/custom-data.yaml" \
  || { echo "custom hostPaths.dataCubelet must derive shareDir" >&2; exit 1; }
grep -q '/srv/cubelet/cubestor-jfs-cache' "$TMP_DIR/custom-data.yaml" \
  || { echo "custom hostPaths.dataCubelet must derive cacheDir" >&2; exit 1; }

expect_fail cs-bad-redis-svc-type "service.type" \
  --set cubeCubestor.metadata.redis.service.type=ExternalName
expect_fail cs-bad-redis-nodeport "30000-32767" \
  --set cubeCubestor.metadata.redis.service.type=NodePort \
  --set cubeCubestor.metadata.redis.service.nodePort=29999
expect_fail cs-bad-redis-nodeport-clusterip "NodePort or LoadBalancer" \
  --set cubeCubestor.metadata.redis.service.type=ClusterIP \
  --set cubeCubestor.metadata.redis.service.nodePort=30638

COMPUTE_ONLY="--set controlPlane.enabled=false --set externalControlPlane.enabled=true --set externalControlPlane.masterEndpoint=http://external:8089 --set externalControlPlane.opsEndpoint=http://external:3010"
helm template cs-compute-only "$CHART_DIR" $COMMON_SETS \
  $COMPUTE_ONLY > "$TMP_DIR/compute-only.yaml"
if grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/compute-only.yaml"; then
  echo "compute-only without an external bucket must skip Cubestor" >&2
  exit 1
fi
expect_fail cs-compute-url-no-bucket "storage.bucket" \
  $COMPUTE_ONLY \
  --set cubeCubestor.metadata.url=redis://redis.example:6379/0 \
  --set cubeCubestor.metadata.password=secret
helm template cs-compute-bucket "$CHART_DIR" $COMMON_SETS \
  $COMPUTE_ONLY \
  --set cubeCubestor.storage.bucket=https://s3.example.com/cubestor \
  --set cubeCubestor.storage.accessKey=ak \
  --set cubeCubestor.storage.secretKey=sk \
  --set cubeCubestor.metadata.url=redis://redis.example:6379/0 \
  --set cubeCubestor.metadata.password=secret > "$TMP_DIR/compute-bucket.yaml"
grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/compute-bucket.yaml" \
  || { echo "compute-only with an external bucket must render Cubestor" >&2; exit 1; }

helm template cs-on "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true > "$TMP_DIR/on.yaml"

grep -q 'app.kubernetes.io/component: cube-cubestor-format' "$TMP_DIR/on.yaml" \
  || { echo "enabled render must include the format Job" >&2; exit 1; }
grep -q 'app.kubernetes.io/component: cube-cubestor-redis' "$TMP_DIR/on.yaml" \
  || { echo "enabled render must include a dedicated Cubestor Redis" >&2; exit 1; }
grep -q 'app.kubernetes.io/component: cube-cubestor' "$TMP_DIR/on.yaml" \
  || { echo "enabled render must include Cubestor resources" >&2; exit 1; }
grep -q 'cubestor-enabled: "true"' "$TMP_DIR/on.yaml" \
  || { echo "enabled render must record cubestor-enabled=true" >&2; exit 1; }
grep -q 'template-cube-cubestor.yaml: |' "$TMP_DIR/on.yaml" \
  || { echo "enabled render must include template-cube-cubestor.yaml" >&2; exit 1; }

cubestor_template=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/on.yaml")
printf '%s\n' "$cubestor_template" | grep -q 'hostNetwork: true' \
  || { echo "cube-cubestor must use hostNetwork: true for loopback nvme-tcp/nbd" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'dnsPolicy: ClusterFirstWithHostNet' \
  || { echo "cube-cubestor must set dnsPolicy: ClusterFirstWithHostNet" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'hostPID: true' \
  || { echo "cube-cubestor must set hostPID: true" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'terminationGracePeriodSeconds: 1300$' \
  || { echo "cube-cubestor terminationGracePeriodSeconds must cover pause, upload, and unmount" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'name: prepare-cubestor' \
  || { echo "cube-cubestor must run prepare-cubestor initContainer" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'mountPropagation: Bidirectional' \
  || { echo "cube-cubestor juicefs container must propagate through data-cubelet" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'mountPropagation: HostToContainer' \
  || { echo "cube-cubestor cubestord container must use HostToContainer mountPropagation" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q -- '--writeback=false' \
  || { echo "cube-cubestor juicefs container must keep --writeback=false" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'juicefs umount "' \
  || { echo "cube-cubestor juicefs preStop must unmount shareDir" >&2; exit 1; }
cubestord_readiness=$(printf '%s\n' "$cubestor_template" | awk '
  /- name: cubestord$/ {container=1}
  container && /^[[:space:]]+readinessProbe:$/ {probe=1}
  probe {print}
  probe && /^[[:space:]]+livenessProbe:$/ {exit}
')
printf '%s\n' "$cubestord_readiness" | grep -q 'stat "/data/cubelet/storage/cubestor/share"' \
  || { echo "cubestord readinessProbe must stat the share mount" >&2; exit 1; }
cubestor_prestop=$(printf '%s\n' "$cubestor_template" | awk '
  /preStop:/ {stop=1}
  stop {print}
  stop && /WARNING: failed to unmount Cubestor JuiceFS/ {exit}
')
printf '%s\n' "$cubestor_prestop" | grep -q 'WARNING: cubestord did not exit before unmounting Cubestor JuiceFS' \
  || { echo "cube-cubestor preStop must warn when cubestord is still running" >&2; exit 1; }
printf '%s\n' "$cubestor_prestop" | grep -q 'WARNING: failed to unmount Cubestor JuiceFS' \
  || { echo "cube-cubestor preStop must warn when unmount fails" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'path: /dev/fuse' \
  || { echo "cube-cubestor must expose /dev/fuse" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'command: \["/usr/bin/flock", "--no-fork", .*"/bin/sh", "-ec"\]' \
  || { echo "cube-cubestor must run JuiceFS under its host mount lock" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'fusermount -uz' \
  || { echo "cube-cubestor juicefs start must clear a stale FUSE mount" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q 'livenessProbe:' \
  || { echo "cubestord must have a livenessProbe that notices a dead share mount" >&2; exit 1; }
printf '%s\n' "$cubestor_template" | grep -q '.cubestord.lock' \
  || { echo "cube-cubestor must run cubestord under its host lock" >&2; exit 1; }
if printf '%s\n' "$cubestor_template" | grep -q 'memory: 2Gi'; then
  echo "cube-cubestor juicefs container must not hardcode a 2Gi memory limit" >&2
  exit 1
fi

# Operator settings.json must register cube-cubestor with storageBackend=cubestor before cube-node.
sed -n '/^  settings.json: |/{n;p;}' "$TMP_DIR/on.yaml" | jq -e '
  (.workloads[] | select(.name == "cube-cubestor") | .storageBackend == "cubestor") and
  ((.workloads | map(.name) | index("cube-cubestor")) < (.workloads | map(.name) | index("cube-node")))
' >/dev/null

# Cubelet receives Cubestor env, config mount, runDir mount, and host-netns wrapper flag under Pod network.
node_template=$(sed -n '/^  template-cube-node.yaml: |/,$p' "$TMP_DIR/on.yaml")
printf '%s\n' "$node_template" | grep -q 'name: CUBE_CUBESTOR_ENABLED' \
  || { echo "enabled render must set CUBE_CUBESTOR_ENABLED on cubelet" >&2; exit 1; }
printf '%s\n' "$node_template" | grep -A1 'name: CUBE_CUBESTOR_CLI_HOST_NETNS' | grep -q 'value: "1"' \
  || { echo "Pod-network cube-node must enable CUBE_CUBESTOR_CLI_HOST_NETNS=1" >&2; exit 1; }
printf '%s\n' "$node_template" | grep -q 'mountPath: /etc/cubestor' \
  || { echo "cubelet must mount cubestor.conf ConfigMap" >&2; exit 1; }
printf '%s\n' "$node_template" | grep -q 'mountPath: /run/cubestor' \
  || { echo "cubelet must mount Cubestor runDir" >&2; exit 1; }

# Under hostNetwork=true, CUBE_CUBESTOR_CLI_HOST_NETNS should be "0".
helm template cs-hostnet "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeNode.hostNetwork=true > "$TMP_DIR/hostnet.yaml"
sed -n '/^  template-cube-node.yaml: |/,$p' "$TMP_DIR/hostnet.yaml" \
  | grep -A1 'name: CUBE_CUBESTOR_CLI_HOST_NETNS' | grep -q 'value: "0"' \
  || { echo "hostNetwork cube-node must set CUBE_CUBESTOR_CLI_HOST_NETNS=0" >&2; exit 1; }

# Generated cubestor.conf checks.
grep -q 'type = nvme' "$TMP_DIR/on.yaml" \
  || { echo "default cubestor.conf must select nvme frontend" >&2; exit 1; }
grep -q 'listen = 127.0.0.1:4420' "$TMP_DIR/on.yaml" \
  || { echo "default cubestor.conf must listen on 127.0.0.1:4420" >&2; exit 1; }
grep -q 'control-socket = /run/cubestor/cubestord.ctl' "$TMP_DIR/on.yaml" \
  || { echo "default cubestor.conf must set control-socket" >&2; exit 1; }
grep -q 'redis://cs-on-cube-cubestor-redis.default.svc.cluster.local:6379/0' "$TMP_DIR/on.yaml" \
  || { echo "default metadata URL must use dedicated Cubestor Redis" >&2; exit 1; }
grep -q 'http://cs-on-cube-minio.default.svc.cluster.local:9000/cubestor' "$TMP_DIR/on.yaml" \
  || { echo "default bucket must use chart MinIO cubestor bucket" >&2; exit 1; }
grep -q 'juicefs format --no-update' "$TMP_DIR/on.yaml" \
  || { echo "format Job must initialize JuiceFS idempotently" >&2; exit 1; }
grep -q -- '--block-size 1M' "$TMP_DIR/on.yaml" \
  || { echo "format Job must pin 1M block size" >&2; exit 1; }
grep -q -- '--compress lz4' "$TMP_DIR/on.yaml" \
  || { echo "format Job must pin lz4 compression" >&2; exit 1; }

# NBD mode defaults port to 10809 and unified io-queues = 4.
helm template cs-nbd "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=nbd > "$TMP_DIR/nbd.yaml"
grep -q 'type = nbd' "$TMP_DIR/nbd.yaml" \
  || { echo "nbd mode must write type = nbd" >&2; exit 1; }
grep -q 'listen = 127.0.0.1:10809' "$TMP_DIR/nbd.yaml" \
  || { echo "nbd mode must default to port 10809" >&2; exit 1; }
grep -q 'io-queues = 4' "$TMP_DIR/nbd.yaml" \
  || { echo "nbd mode must default io-queues = 4" >&2; exit 1; }
helm template cs-nbd-tuned "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=nbd \
  --set cubeCubestor.frontend.ioQueues=8 > "$TMP_DIR/nbd-tuned.yaml"
grep -q 'io-queues = 8' "$TMP_DIR/nbd-tuned.yaml" \
  || { echo "nbd mode with explicit ioQueues must write io-queues = 8" >&2; exit 1; }

# External metadata and object storage.
helm template cs-external "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.metadata.url=redis://redis.example:6379/0 \
  --set-string cubeCubestor.metadata.existingSecret=cs-meta \
  --set-string cubeCubestor.storage.bucket=https://bucket.example/cubestor \
  --set-string cubeCubestor.storage.existingSecret=cs-object \
  > "$TMP_DIR/external.yaml"
grep -q 'name: cs-meta' "$TMP_DIR/external.yaml" \
  || { echo "external metadata Secret must be referenced" >&2; exit 1; }
grep -q 'name: cs-object' "$TMP_DIR/external.yaml" \
  || { echo "external object Secret must be referenced" >&2; exit 1; }
if grep -q 'app.kubernetes.io/component: cube-cubestor-redis' "$TMP_DIR/external.yaml"; then
  echo "external metadata URL must skip dedicated Cubestor Redis" >&2
  exit 1
fi

# secretRevision changes the config hash.
helm template cs-external "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.metadata.url=redis://redis.example:6379/0 \
  --set-string cubeCubestor.metadata.existingSecret=cs-meta \
  --set-string cubeCubestor.metadata.secretRevision=rotation-2 \
  --set-string cubeCubestor.storage.bucket=https://bucket.example/cubestor \
  --set-string cubeCubestor.storage.existingSecret=cs-object \
  > "$TMP_DIR/external-revision.yaml"
base_hash="$(awk '/cube.tencent.com\/cubestor-config-hash:/ {print $2; exit}' "$TMP_DIR/external.yaml")"
revision_hash="$(awk '/cube.tencent.com\/cubestor-config-hash:/ {print $2; exit}' "$TMP_DIR/external-revision.yaml")"
if [ -z "$base_hash" ] || [ "$base_hash" = "$revision_hash" ]; then
  echo "metadata.secretRevision must change the Cubestor lifecycle hash" >&2
  exit 1
fi

# CN and mirror image rewrites.
helm template cs-mirror "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string global.imageRegistry=mirror.example.com > "$TMP_DIR/mirror.yaml"
grep -q 'mirror.example.com/cube-sandbox/cubestord:' "$TMP_DIR/mirror.yaml" \
  || { echo "global.imageRegistry must rewrite cubestord image" >&2; exit 1; }
grep -q 'mirror.example.com/cube-sandbox/juicefs:ce-v1.4.2' "$TMP_DIR/mirror.yaml" \
  || { echo "global.imageRegistry must rewrite juicefs image" >&2; exit 1; }

helm template cs-cn "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  -f "$CHART_DIR/values-cn.yaml" > "$TMP_DIR/cn.yaml"
grep -q 'cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cubestord:' "$TMP_DIR/cn.yaml" \
  || { echo "values-cn must rewrite cubestord image to CN" >&2; exit 1; }
grep -q 'cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/redis:7-alpine' "$TMP_DIR/cn.yaml" \
  || { echo "values-cn must rewrite Cubestor metadata Redis to CN" >&2; exit 1; }

# TKE values pin Cubestor Redis persistence StorageClass.
helm template cs-tke "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  -f "$CHART_DIR/values-tke.yaml" \
  --set-string 'cubeProxy.service.annotations.service\.cloud\.tencent\.com/security-groups=' \
  > "$TMP_DIR/tke.yaml"
grep -q 'storageClassName: "cube-cbs-wffc"' "$TMP_DIR/tke.yaml" \
  || { echo "values-tke must pin Cubestor Redis persistence to cube-cbs-wffc" >&2; exit 1; }

# Format Job name changes when immutable Pod spec changes.
helm template cs-on "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string images.juicefs.pullPolicy=Always > "$TMP_DIR/changed-pod.yaml"
base_job="$(sed -n '/^kind: Job$/{n; /metadata:/!b; n; s/^  name: //p; q;}' "$TMP_DIR/on.yaml")"
changed_job="$(sed -n '/^kind: Job$/{n; /metadata:/!b; n; s/^  name: //p; q;}' "$TMP_DIR/changed-pod.yaml")"
if [ -z "$base_job" ] || [ -z "$changed_job" ] || [ "$base_job" = "$changed_job" ]; then
  echo "format Job name must change when immutable Pod spec changes" >&2
  exit 1
fi

# Both cubeJuiceFS and cubeCubestor can be enabled side by side with defaults.
helm template cs-both "$CHART_DIR" $COMMON_SETS \
  --set cubeJuiceFS.enabled=true \
  --set cubeCubestor.enabled=true > "$TMP_DIR/both.yaml"
sed -n '/^  settings.json: |/{n;p;}' "$TMP_DIR/both.yaml" | jq -e '
  [.workloads[] | select(.storageBackend != null) | {name, storageBackend}] ==
  [{"name": "cube-juicefs", "storageBackend": "jfs"}, {"name": "cube-cubestor", "storageBackend": "cubestor"}]
' >/dev/null

# Negative validations.
expect_fail cs-writeback-flag "writeback disabled" \
  --set cubeCubestor.enabled=true \
  --set 'cubeCubestor.mountOptions={--writeback}'
expect_fail cs-writeback-true "writeback disabled" \
  --set cubeCubestor.enabled=true \
  --set 'cubeCubestor.mountOptions={--writeback=true}'
expect_fail cs-bad-path "absolute child of hostPaths.dataCubelet" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.localDir=/mnt/cubestor/local
expect_fail cs-overlap "must not overlap" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.cacheDir=/data/cubelet/storage/cubestor/share/cache
expect_fail cs-jfs-overlap "must not overlap cubeJuiceFS" \
  --set cubeJuiceFS.enabled=true \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.shareDir=/data/cubelet/storage/jfs
expect_fail cs-jfs-meta-overlap "must not share the same JuiceFS metadata URL" \
  --set cubeJuiceFS.enabled=true \
  --set cubeCubestor.enabled=true \
  --set-string cubeJuiceFS.metadata.url=redis://redis.example:6379/0 \
  --set-string cubeCubestor.metadata.url=redis://redis.example:6379/0
expect_fail cs-removed-s3lvol "cubeS3lvol.enabled=true" \
  --set cubeS3lvol.enabled=true
# Old values may still carry cubeS3lvol.enabled=false (--reuse-values); that
# must render, and the acknowledgement must reach CubeMaster.
helm template cs-s3lvol-off "$CHART_DIR" $COMMON_SETS \
  --set cubeS3lvol.enabled=false > "$TMP_DIR/s3lvol-off.yaml"
helm template cs-s3lvol-ack "$CHART_DIR" $COMMON_SETS \
  --set migration.s3lvolRemovalAck=true > "$TMP_DIR/s3lvol-ack.yaml"
grep -A1 -q 'name: CUBE_CONFIRM_S3LVOL_REMOVAL' "$TMP_DIR/s3lvol-ack.yaml" \
  || { echo "migration.s3lvolRemovalAck=true must set CUBE_CONFIRM_S3LVOL_REMOVAL" >&2; exit 1; }
grep -A1 'name: CUBE_CONFIRM_S3LVOL_REMOVAL' "$TMP_DIR/s3lvol-ack.yaml" | grep -q 'value: "1"' \
  || { echo "migration.s3lvolRemovalAck=true must set CUBE_CONFIRM_S3LVOL_REMOVAL=1" >&2; exit 1; }
# The upgrade-only residue lookups must render even when no cluster is reachable.
helm template cs-upgrade "$CHART_DIR" $COMMON_SETS --is-upgrade > "$TMP_DIR/upgrade.yaml"
expect_fail cs-bad-rundir "dedicated clean absolute path" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.runDir=/run
# ublk frontend: defaults to port 10810, loads ublk_drv, and grants cubestord
# privileged/SYS_ADMIN/Unconfined + host /dev mount while nvme/nbd stay drop ALL.
helm template cs-ublk "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=ublk > "$TMP_DIR/ublk.yaml"
grep -q 'type = ublk' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode must write type = ublk" >&2; exit 1; }
grep -q 'listen = 127.0.0.1:10810' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode must default listen to 127.0.0.1:10810" >&2; exit 1; }
awk '/name: CUBE_CUBESTOR_FRONTEND_ENDPOINT/{getline; if ($0 ~ /value: "ublk:\/\/127\.0\.0\.1:10810"/) found=1} END{exit !found}' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode must set CUBE_CUBESTOR_FRONTEND_ENDPOINT=ublk://127.0.0.1:10810" >&2; exit 1; }
grep -q 'modprobe ublk_drv ublks_max="$UBLKS_MAX"' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode prepare-cubestor must modprobe ublk_drv with UBLKS_MAX" >&2; exit 1; }
if grep -q '|| modprobe ublk_drv' "$TMP_DIR/ublk.yaml"; then
  echo "ublk mode prepare-cubestor must not silently fall back to parameterless modprobe ublk_drv" >&2
  exit 1
fi
grep -q '\[ ! -c /dev/ublk-control \]' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode prepare-cubestor must fail fast when /dev/ublk-control is missing" >&2; exit 1; }
awk '/name: UBLKS_MAX/{getline; if ($0 ~ /value: "10240"/) found=1} END{exit !found}' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode prepare-cubestor must set default UBLKS_MAX=10240" >&2; exit 1; }
grep -q 'io-queues = 4' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode without explicit ioQueues must default to io-queues = 4" >&2; exit 1; }
helm template cs-ublk-tuned "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=ublk \
  --set cubeCubestor.frontend.ioQueues=16 \
  --set cubeCubestor.frontend.ublksMax=20480 > "$TMP_DIR/ublk-tuned.yaml"
grep -q 'io-queues = 16' "$TMP_DIR/ublk-tuned.yaml" \
  || { echo "ublk mode with explicit ioQueues must write io-queues = 16" >&2; exit 1; }
awk '/name: UBLKS_MAX/{getline; if ($0 ~ /value: "20480"/) found=1} END{exit !found}' "$TMP_DIR/ublk-tuned.yaml" \
  || { echo "ublk mode must honor frontend.ublksMax override" >&2; exit 1; }
awk 'BEGIN{RS="\n        - name: "} /^prepare-cubestor\n/{print; found=1} END{exit !found}' "$TMP_DIR/ublk.yaml" > "$TMP_DIR/ublk-prepare.yaml"
grep -q 'name: host-dev' "$TMP_DIR/ublk-prepare.yaml" \
  || { echo "ublk mode prepare-cubestor must mount host-dev for /dev/ublk-control check" >&2; exit 1; }
grep -q 'mountPath: /dev' "$TMP_DIR/ublk-prepare.yaml" \
  || { echo "ublk mode prepare-cubestor must mount /dev" >&2; exit 1; }
awk 'BEGIN{RS="\n        - name: "} /^cubestord\n/{print; found=1} END{exit !found}' "$TMP_DIR/ublk.yaml" > "$TMP_DIR/ublk-cubestord.yaml"
grep -q 'privileged: true' "$TMP_DIR/ublk-cubestord.yaml" \
  || { echo "ublk mode cubestord must set privileged: true" >&2; exit 1; }
grep -q 'add: \["SYS_ADMIN"\]' "$TMP_DIR/ublk-cubestord.yaml" \
  || { echo "ublk mode cubestord must add SYS_ADMIN capability" >&2; exit 1; }
grep -q 'type: Unconfined' "$TMP_DIR/ublk-cubestord.yaml" \
  || { echo "ublk mode cubestord must set Unconfined seccompProfile for io_uring" >&2; exit 1; }
grep -q 'mountPath: /dev' "$TMP_DIR/ublk-cubestord.yaml" \
  || { echo "ublk mode cubestord must mount host /dev" >&2; exit 1; }
grep -q 'name: host-dev' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode must declare host-dev hostPath volume" >&2; exit 1; }
awk '/name: ALWAYS_HOST_PORT_RESERVED_PORTS/{getline; if ($0 ~ /value: "10810"/) found=1} END{exit !found}' "$TMP_DIR/ublk.yaml" \
  || { echo "ublk mode must reserve default port 10810 in ALWAYS_HOST_PORT_RESERVED_PORTS" >&2; exit 1; }
if grep -q 'name: host-dev' "$TMP_DIR/on.yaml"; then
  echo "nvme mode must not mount host /dev" >&2
  exit 1
fi

# Changing unused ublksMax or equivalent default ioQueues ("" vs 4) must not
# churn nvme/nbd templates or cubestor-config-hash across upgrades.
helm template cs-on "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.frontend.ioQueues=4 \
  --set cubeCubestor.frontend.ublksMax=20480 > "$TMP_DIR/on-equiv.yaml"
nvme_tpl_base=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/on.yaml")
nvme_tpl_equiv=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/on-equiv.yaml")
[ "$nvme_tpl_base" = "$nvme_tpl_equiv" ] \
  || { echo "nvme template/config-hash must not change for equivalent ioQueues=4 or unused ublksMax" >&2; exit 1; }
helm template cs-nbd "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=nbd \
  --set cubeCubestor.frontend.ublksMax=20480 > "$TMP_DIR/nbd-equiv.yaml"
nbd_tpl_base=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/nbd.yaml")
nbd_tpl_equiv=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/nbd-equiv.yaml")
[ "$nbd_tpl_base" = "$nbd_tpl_equiv" ] \
  || { echo "nbd template/config-hash must not change when ublksMax changes" >&2; exit 1; }
awk 'BEGIN{RS="\n        - name: "} /^cubestord\n/{print; found=1} END{exit !found}' "$TMP_DIR/on.yaml" \
  | grep -q 'drop: \["ALL"\]' \
  || { echo "nvme mode cubestord must keep capabilities drop ALL" >&2; exit 1; }

# Only nvme, nbd, and ublk frontends are accepted; typos, whitespace, and
# newline config-injection attempts must fail at render time.
expect_fail cs-bad-frontend "must be nvme, nbd, or ublk" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=future-blk
expect_fail cs-space-frontend "must be nvme, nbd, or ublk" \
  --set cubeCubestor.enabled=true \
  --set-string "cubeCubestor.frontend.type= nbd "
expect_fail cs-newline-frontend "must be nvme, nbd, or ublk" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.frontend.type=$'nvme\n[backend]\ntype = local'
expect_fail cs-bad-io-queues-zero "cubeCubestor.frontend.ioQueues must be >= 1" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.frontend.ioQueues=0
expect_fail cs-bad-io-queues-high "cubeCubestor.frontend.ioQueues must be <= 128" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.frontend.ioQueues=129
expect_fail cs-bad-ublks-max "cubeCubestor.frontend.ublksMax must be >= 1" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.frontend.ublksMax=0
expect_fail cs-port-zero "cubeCubestor.frontend.port must be in 1..65535" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.frontend.port=0
expect_fail cs-no-minio "storage.bucket is required" \
  --set cubeCubestor.enabled=true \
  --set minio.enabled=false \
  --set controlPlane.artifactStore.s3Backed=false
expect_fail cs-external-no-creds "requires storage.existingSecret" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.storage.bucket=https://bucket.example/cubestor
expect_fail cs-db-out-of-range "must be an integer in 0..15" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.metadata.database=16
expect_fail cs-managed-existing-secret "only supported with an external metadata.url" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.metadata.existingSecret=cs-meta
expect_fail cs-url-password "must not embed a password" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.metadata.url=redis://:secret@redis.example:6379/0
expect_fail cs-redis-persistence-ambiguous "mutually exclusive" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.metadata.redis.persistence.hostPath=/data/cs-redis \
  --set-string cubeCubestor.metadata.redis.persistence.existingClaim=cs-redis

# Restoring the JuiceFS 2Gi limit must stay the default so an upgrade that does
# not enable Cubestor does not change the cube-juicefs Pod template.
juice_body=$(sed -n '/^  template-cube-juicefs.yaml: |/,/^  template-cube-cubestor.yaml: |/p' "$TMP_DIR/both.yaml")
printf '%s\n' "$juice_body" | grep -q 'memory: 2Gi' \
  || { echo "cube-juicefs default resources must keep the 2Gi memory limit" >&2; exit 1; }
cubestor_body=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/both.yaml")
if printf '%s\n' "$cubestor_body" | awk '/containers:/,0' | grep -q 'limits:'; then
  echo "cube-cubestor default juicefs/cubestord containers must not set a hard memory limit" >&2
  exit 1
fi

# Legacy fallback values must not affect reclaim validation or reach cubestor.conf.
helm template cs-zero "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.reclaim=0 \
  --set cubeCubestor.daemon.sharedFallbackHigh=4096 \
  --set cubeCubestor.daemon.sharedFallbackLow=0 \
  --set cubeCubestor.daemon.reclaimLowMB=1024 \
  --set cubeCubestor.daemon.reclaimHighMB=2048 > "$TMP_DIR/zero.yaml"
grep -q 'reclaim = 0' "$TMP_DIR/zero.yaml" \
  || { echo "reclaim=0 must be rendered in cubestor.conf" >&2; exit 1; }
if grep -q 'shared-fallback-' "$TMP_DIR/zero.yaml"; then
  echo "legacy shared fallback settings reached cubestor.conf" >&2
  exit 1
fi

expect_fail cs-reclaim-inverted "must be greater than reclaimLowMB" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.reclaimLowMB=10240 \
  --set cubeCubestor.daemon.reclaimHighMB=10240
expect_fail cs-non-numeric-reclaim-low "must be a non-negative integer" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.reclaimLowMB=abc
expect_fail cs-reclaim-out-of-range "must be <= 2" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.reclaim=3

# Cubelet pinned memory-device idle TTL (seconds) is passed to cube-node and validated.
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "60"/) found=1} END{exit !found}' "$TMP_DIR/on.yaml" \
  || { echo "default enabled render must set CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL=60 on cube-node" >&2; exit 1; }
if grep -q 'name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL' "$TMP_DIR/off.yaml"; then
  echo "cubeCubestor.enabled=false must not set CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL" >&2
  exit 1
fi
helm template cs-on "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.memoryDeviceIdleTTL=300 > "$TMP_DIR/mem-ttl.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "300"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl.yaml" \
  || { echo "custom cubeCubestor.daemon.memoryDeviceIdleTTL must update CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL" >&2; exit 1; }
mem_ttl_cubestor_tpl=$(sed -n '/^  template-cube-cubestor.yaml: |/,/^  template-cube-node.yaml: |/p' "$TMP_DIR/mem-ttl.yaml")
[ "$nvme_tpl_base" = "$mem_ttl_cubestor_tpl" ] \
  || { echo "changing Cubelet-only memoryDeviceIdleTTL must not churn cube-cubestor template" >&2; exit 1; }
helm template cs-mem-ttl-zero "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.memoryDeviceIdleTTL=0 > "$TMP_DIR/mem-ttl-zero.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "0"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl-zero.yaml" \
  || { echo "memoryDeviceIdleTTL=0 must be emitted explicitly" >&2; exit 1; }
helm template cs-mem-ttl-large "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.memoryDeviceIdleTTL=1000000 > "$TMP_DIR/mem-ttl-large.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "1000000"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl-large.yaml" \
  || { echo "large memoryDeviceIdleTTL must render as plain integer, not scientific notation" >&2; exit 1; }
helm template cs-mem-ttl-leading-zero "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.memoryDeviceIdleTTL=0000000060 > "$TMP_DIR/mem-ttl-leading-zero.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "60"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl-leading-zero.yaml" \
  || { echo "leading-zero memoryDeviceIdleTTL must be normalized to base-10 integer" >&2; exit 1; }
helm template cs-mem-ttl-max "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.memoryDeviceIdleTTL=4294967295 > "$TMP_DIR/mem-ttl-max.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "4294967295"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl-max.yaml" \
  || { echo "max uint32 memoryDeviceIdleTTL must render as 4294967295" >&2; exit 1; }
helm template cs-mem-ttl-max-lz "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.memoryDeviceIdleTTL=04294967295 > "$TMP_DIR/mem-ttl-max-lz.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "4294967295"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl-max-lz.yaml" \
  || { echo "leading-zero max uint32 memoryDeviceIdleTTL must normalize to 4294967295" >&2; exit 1; }
cat > "$TMP_DIR/mem-ttl-quoted-ok.yaml" <<'EOF'
cubeCubestor:
  enabled: true
  daemon:
    memoryDeviceIdleTTL: "0000000060"
EOF
helm template cs-mem-ttl-quoted-ok "$CHART_DIR" $COMMON_SETS \
  -f "$TMP_DIR/mem-ttl-quoted-ok.yaml" > "$TMP_DIR/mem-ttl-quoted-ok-out.yaml"
awk '/name: CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL/{getline; if ($0 ~ /value: "60"/) found=1} END{exit !found}' "$TMP_DIR/mem-ttl-quoted-ok-out.yaml" \
  || { echo "quoted values-file memoryDeviceIdleTTL must normalize to 60" >&2; exit 1; }
cat > "$TMP_DIR/mem-ttl-quoted-overflow.yaml" <<'EOF'
cubeCubestor:
  enabled: true
  daemon:
    memoryDeviceIdleTTL: "04294967296"
EOF
expect_fail cs-mem-ttl-quoted-overflow "must be <= 4294967295" \
  -f "$TMP_DIR/mem-ttl-quoted-overflow.yaml"
expect_fail cs-mem-ttl-non-numeric "must be a non-negative integer" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.memoryDeviceIdleTTL=abc
expect_fail cs-mem-ttl-negative "must be a non-negative integer" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.memoryDeviceIdleTTL=-1
expect_fail cs-mem-ttl-overflow "must be <= 4294967295" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.memoryDeviceIdleTTL=4294967296
expect_fail cs-mem-ttl-overflow-lz "must be <= 4294967295" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.memoryDeviceIdleTTL=04294967296
expect_fail cs-mem-ttl-overflow-octal "must be <= 4294967295" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.memoryDeviceIdleTTL=05000000000
expect_fail cs-mem-ttl-overflow-huge "must be <= 4294967295" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.memoryDeviceIdleTTL=999999999999999999999999999

# Default cubestord logs to stderr (no log-file); explicit logDir enables file logging.
if grep -q 'log-file =' "$TMP_DIR/on.yaml"; then
  echo "default cubestor.conf must omit log-file so cubestord logs to stderr" >&2
  exit 1
fi
helm template cs-logdir "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.logDir=/data/log/cubestor > "$TMP_DIR/logdir.yaml"
grep -q 'log-file = /data/log/cubestor/cubestord.log' "$TMP_DIR/logdir.yaml" \
  || { echo "explicit cubeCubestor.logDir must emit log-file" >&2; exit 1; }
grep -q 'name: cubestor-log' "$TMP_DIR/logdir.yaml" \
  || { echo "explicit cubeCubestor.logDir must mount cubestor-log volume" >&2; exit 1; }

# Custom host runDir still mounts /run/cubestor inside containers so cubestord/cubestorcli/Cubelet match.
helm template cs-rundir "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.runDir=/var/run/custom-cubestor > "$TMP_DIR/rundir.yaml"
grep -q 'path: /var/run/custom-cubestor' "$TMP_DIR/rundir.yaml" \
  || { echo "custom cubeCubestor.runDir must set hostPath" >&2; exit 1; }
grep -q 'control-socket = /run/cubestor/cubestord.ctl' "$TMP_DIR/rundir.yaml" \
  || { echo "cubestor.conf control-socket must stay at container /run/cubestor/cubestord.ctl" >&2; exit 1; }
grep -q 'mountPath: /run/cubestor' "$TMP_DIR/rundir.yaml" \
  || { echo "cubestor-run volume must mount at container /run/cubestor" >&2; exit 1; }

# Changing frontend.port or frontend.type updates cube-node pod template so Cubelet reconnects cleanly.
helm template cs-port "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.frontend.port=4425 > "$TMP_DIR/port.yaml"
grep -q 'value: "nvme://127.0.0.1:4420"' "$TMP_DIR/on.yaml" \
  || { echo "cube-node must include default CUBE_CUBESTOR_FRONTEND_ENDPOINT" >&2; exit 1; }
grep -q 'value: "nvme://127.0.0.1:4425"' "$TMP_DIR/port.yaml" \
  || { echo "changing cubeCubestor.frontend.port must update cube-node CUBE_CUBESTOR_FRONTEND_ENDPOINT" >&2; exit 1; }
conf_name() {
  awk '/kind: ConfigMap/{c=1} c && /app.kubernetes.io\/component: cube-cubestor$/{f=1} f && /^  name: /{print $2; exit}' "$1"
}
name_on=$(conf_name "$TMP_DIR/on.yaml")
name_port=$(conf_name "$TMP_DIR/port.yaml")
[ -n "$name_on" ] && [ "$name_on" != "$name_port" ] \
  || { echo "frontend port change must mint a new Cubestor ConfigMap (got $name_on / $name_port)" >&2; exit 1; }
grep -q "name: $name_on" "$TMP_DIR/on.yaml" \
  || { echo "cube-cubestor must mount its hashed ConfigMap" >&2; exit 1; }
grep -q 'helm.sh/resource-policy: keep' "$TMP_DIR/on.yaml" \
  || { echo "hashed Cubestor ConfigMap must be kept so the previous Pod can finish pause" >&2; exit 1; }
awk 'BEGIN{RS="\n---\n"} /kind: ConfigMap/ && /app.kubernetes.io\/component: cube-cubestor\n/ && /cubestor.conf:/ {print; found=1} END{exit !found}' "$TMP_DIR/on.yaml" \
  | grep -q 'cube.tencent.com/cubestor-config: "true"' \
  || { echo "hashed Cubestor ConfigMap must be labeled for operator GC" >&2; exit 1; }
grep -q 'value: "9998 9999 9966 4425"' "$TMP_DIR/port.yaml" \
  || { echo "cubeCubestor.frontend.port must be added to HOST_PORT_RESERVED_PORTS" >&2; exit 1; }
grep -q 'name: ALWAYS_HOST_PORT_RESERVED_PORTS' "$TMP_DIR/on.yaml" \
  || { echo "enabled Cubestor must publish ALWAYS_HOST_PORT_RESERVED_PORTS" >&2; exit 1; }
grep -q 'value: "4420"' "$TMP_DIR/on.yaml" \
  || { echo "default Cubestor frontend port must be checked on the Pod network" >&2; exit 1; }
if grep -q 'name: ALWAYS_HOST_PORT_RESERVED_PORTS' "$TMP_DIR/off.yaml"; then
  echo "Cubestor-off render must not add ALWAYS_HOST_PORT_RESERVED_PORTS" >&2
  exit 1
fi
grep -q 'always_host_ports' "$TMP_DIR/on.yaml" \
  || { echo "bootstrap must invalidate node-prep when always-on host ports change" >&2; exit 1; }

# helm test node-runtime-test verifies Cubestor mount and control socket when enabled.
grep -q '/data/cubelet/storage/cubestor/share' "$TMP_DIR/on.yaml" \
  || { echo "node-runtime-test must reference Cubestor shareDir" >&2; exit 1; }
awk '/name: cs-on-cube-node-runtime-test/,/^---$/' "$TMP_DIR/on.yaml" | grep -q 'test -S "/run/cubestor/cubestord.ctl"' \
  || { echo "node-runtime-test must check Cubestor control socket" >&2; exit 1; }

# cubestord derives worker threads automatically by default (threads commented out
# in values.yaml and omitted from cubestor.conf), while explicit positive integer
# overrides are still validated and written to cubestor.conf.
if grep -Eq '^[[:space:]]*threads[[:space:]]*=' "$TMP_DIR/on.yaml"; then
  echo "default cubestor.conf must omit threads so cubestord derives worker threads automatically" >&2
  exit 1
fi
if grep -Eq '^[[:space:]]*reclaim-(low|high)[[:space:]]*=' "$TMP_DIR/on.yaml"; then
  echo "default cubestor.conf must omit reclaim-low/high so cubestord uses its built-in defaults" >&2
  exit 1
fi
helm template cs-threads-explicit "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.threads=32 > "$TMP_DIR/threads-32.yaml"
grep -Eq '^[[:space:]]*threads = 32$' "$TMP_DIR/threads-32.yaml" \
  || { echo "explicit cubeCubestor.daemon.threads=32 must emit threads = 32 in cubestor.conf" >&2; exit 1; }
helm template cs-threads-null "$CHART_DIR" $COMMON_SETS \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.threads=null > "$TMP_DIR/threads-null.yaml"
if grep -Eq '^[[:space:]]*threads[[:space:]]*=' "$TMP_DIR/threads-null.yaml"; then
  echo "cubeCubestor.daemon.threads=null must omit threads from cubestor.conf" >&2
  exit 1
fi
expect_fail cs-threads-zero "must be >= 1" \
  --set cubeCubestor.enabled=true \
  --set cubeCubestor.daemon.threads=0
expect_fail cs-threads-non-numeric "must be a non-negative integer" \
  --set cubeCubestor.enabled=true \
  --set-string cubeCubestor.daemon.threads=abc

cp -a "$CHART_DIR" "$TMP_DIR/notes-chart"
{ printf 'notes: |\n'; sed 's/^/  /' "$TMP_DIR/notes-chart/templates/NOTES.txt"; } \
  > "$TMP_DIR/notes-chart/templates/notes-render.yaml"
render_notes() {
  helm template cs-notes "$TMP_DIR/notes-chart" $COMMON_SETS \
    --show-only templates/notes-render.yaml "$@"
}
render_notes > "$TMP_DIR/notes-install.txt"
if grep -Fq 'NOTE (Cubestor worker threads):' "$TMP_DIR/notes-install.txt"; then
  echo "fresh install NOTES.txt must not emit the upgrade threads note" >&2
  exit 1
fi
render_notes --is-upgrade > "$TMP_DIR/notes-upgrade-auto.txt"
grep -Fq 'NOTE (Cubestor worker threads):' "$TMP_DIR/notes-upgrade-auto.txt" \
  || { echo "upgrade NOTES.txt must explain auto-derived worker threads" >&2; exit 1; }
grep -Fq 'auto-derives worker threads from online CPUs' "$TMP_DIR/notes-upgrade-auto.txt" \
  || { echo "upgrade NOTES.txt must mention CPU auto-derivation" >&2; exit 1; }
if grep -Fq "NOTE (Cubestor shared write fallback)" "$TMP_DIR/notes-upgrade-auto.txt"; then
  echo "upgrade without legacy shared fallback keys must not warn about fallback" >&2
  exit 1
fi
render_notes --is-upgrade --set cubeCubestor.daemon.sharedFallbackLow=0 > "$TMP_DIR/notes-fallback.txt"
grep -Fq "NOTE (Cubestor shared write fallback)" "$TMP_DIR/notes-fallback.txt" \
  || { echo "upgrade must warn about legacy shared fallback settings" >&2; exit 1; }
render_notes --is-upgrade --set-string cubeCubestor.daemon.sharedFallbackLow= > "$TMP_DIR/notes-fallback-empty.txt"
grep -Fq "NOTE (Cubestor shared write fallback)" "$TMP_DIR/notes-fallback-empty.txt" \
  || { echo "upgrade must warn when stale empty sharedFallbackLow key remains" >&2; exit 1; }
render_notes --is-upgrade --set cubeCubestor.daemon.sharedFallbackLow=null --set cubeCubestor.daemon.sharedFallbackHigh=null > "$TMP_DIR/notes-fallback-null.txt"
if grep -Fq "NOTE (Cubestor shared write fallback)" "$TMP_DIR/notes-fallback-null.txt"; then
  echo "upgrade clearing legacy shared fallback keys with null must not warn" >&2
  exit 1
fi
render_notes --is-upgrade --set cubeCubestor.daemon.threads=16 > "$TMP_DIR/notes-upgrade-16.txt"
grep -Fq 'cubeCubestor.daemon.threads=16 (previous default) is still set' "$TMP_DIR/notes-upgrade-16.txt" \
  || { echo "upgrade NOTES.txt with legacy threads=16 must hint how to switch to auto" >&2; exit 1; }
render_notes --is-upgrade --set cubeCubestor.daemon.threads=32 > "$TMP_DIR/notes-upgrade-32.txt"
if grep -Fq 'NOTE (Cubestor worker threads):' "$TMP_DIR/notes-upgrade-32.txt"; then
  echo "custom threads=32 on upgrade must not nag about default 16 or auto-derivation" >&2
  exit 1
fi

echo "cubestor chart guard passed"
