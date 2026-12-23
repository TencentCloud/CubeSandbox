#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

render() {
  helm template obs "$CHART_DIR" -n cube-system \
    --set-string mysql.password=render-only \
    --set-string mysql.rootPassword=render-only \
    --set-string redis.password=render-only \
    --set observability.enabled=true \
    -s templates/observability.yaml -s templates/node-operator.yaml "$@"
}

helm template obs-off "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only > "$TMP_DIR/disabled.yaml"
if grep -Fq 'app.kubernetes.io/component: prometheus' "$TMP_DIR/disabled.yaml"; then
  echo "observability must remain disabled by default" >&2
  exit 1
fi

render > "$TMP_DIR/default.yaml"
if grep -Fq -- '--web.enable-lifecycle' "$TMP_DIR/default.yaml"; then
  echo "Prometheus must not enable --web.enable-lifecycle" >&2
  exit 1
fi
if grep -Eq 'mountPath: /hostfs$' "$TMP_DIR/default.yaml"; then
  echo "node-otelcol must not mount host root / at /hostfs" >&2
  exit 1
fi
grep -Fq 'mountPath: /hostfs/proc' "$TMP_DIR/default.yaml"
grep -Fq 'mountPath: /hostfs/sys' "$TMP_DIR/default.yaml"
grep -Fq 'mountPath: /hostfs/data' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-components' "$TMP_DIR/default.yaml"
grep -Fq 'metrics/components:' "$TMP_DIR/default.yaml"
grep -Fq 'cube-proxy;admin' "$TMP_DIR/default.yaml"
if grep -Fq 'filelog/' "$TMP_DIR/default.yaml"; then
  echo "sandbox and component logs must be disabled by default" >&2
  exit 1
fi
if grep -Fq 'app.kubernetes.io/component: loki' "$TMP_DIR/default.yaml"; then
  echo "Loki must not deploy when observability.logs.enabled=false" >&2
  exit 1
fi
grep -Fq 'scrape_configs: []' "$TMP_DIR/default.yaml"
render --set observability.metrics.components.enabled=false > "$TMP_DIR/no-components.yaml"
if grep -Fq 'component-otelcol' "$TMP_DIR/no-components.yaml"; then
  echo "component Collector must not render with both component switches off" >&2
  exit 1
fi
if grep -Fq 'job_name: cubesandbox-cube-egress' "$TMP_DIR/no-components.yaml"; then
  echo "CubeEgress discovery must not render when component metrics are disabled" >&2
  exit 1
fi
grep -Fq 'path: /-/ready' "$TMP_DIR/default.yaml"
grep -Fq 'prom/prometheus:v3.13.4' "$TMP_DIR/default.yaml"
grep -Fq 'created-timestamp-zero-ingestion' "$TMP_DIR/default.yaml"
grep -Fq 'path: /-/healthy' "$TMP_DIR/default.yaml"
grep -Fq 'path: /api/health' "$TMP_DIR/default.yaml"
grep -Fq 'app.kubernetes.io/component: grafana-admin' "$TMP_DIR/default.yaml"
grep -Fq 'key: "admin-password"' "$TMP_DIR/default.yaml"
grep -Fq 'checksum/grafana-admin-secret:' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-resource' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-network' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-cubelet' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-otelcol' "$TMP_DIR/default.yaml"
if grep -Fq 'component: "cube-egress"' "$TMP_DIR/default.yaml"; then
  echo "cube-egress loopback scrape must stay off when cubeNode.hostNetwork=false" >&2
  exit 1
fi
# Pod-network mode exposes a dedicated Pod-IP metrics port and discovers it into cubesandbox-components.
grep -Fq 'job_name: cubesandbox-cube-egress' "$TMP_DIR/default.yaml"
grep -Fq 'regex: "cube-egress;egress-metrics;true"' "$TMP_DIR/default.yaml"
grep -Fq 'target_label: job' "$TMP_DIR/default.yaml"
grep -Fq 'replacement: "cubesandbox-components"' "$TMP_DIR/default.yaml"
grep -Fq 'name: CUBE_EGRESS_POD_IP' "$TMP_DIR/default.yaml"
grep -Fq 'name: CUBE_EGRESS_METRICS_LISTEN' "$TMP_DIR/default.yaml"
grep -Fq 'value: "$(CUBE_EGRESS_POD_IP):19091"' "$TMP_DIR/default.yaml"
grep -Fq 'name: egress-metrics' "$TMP_DIR/default.yaml"
if grep -Fq 'targets: ["127.0.0.1:9091"]' "$TMP_DIR/default.yaml"; then
  echo "Pod-network CubeEgress scrape must not target node loopback" >&2
  exit 1
fi
render --set cubeNode.hostNetwork=true > "$TMP_DIR/hostnet.yaml"
grep -Fq 'component: "cube-egress"' "$TMP_DIR/hostnet.yaml"
grep -Fq '127.0.0.1:9091' "$TMP_DIR/hostnet.yaml"
if grep -Fq 'job_name: cubesandbox-cube-egress' "$TMP_DIR/hostnet.yaml"; then
  echo "host-network CubeEgress scrape must stay on the loopback target" >&2
  exit 1
fi
if grep -Fq 'CUBE_EGRESS_METRICS_LISTEN' "$TMP_DIR/hostnet.yaml"; then
  echo "host-network CubeEgress must not enable the dedicated Pod-IP metrics listener" >&2
  exit 1
fi
if helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only --set-string mysql.rootPassword=render-only --set-string redis.password=render-only \
  --set cubeEgress.metricsPort=9091 > "$TMP_DIR/egress-port-conflict.yaml" 2> "$TMP_DIR/egress-port-conflict.err"; then
  echo "cubeEgress.metricsPort equal to adminPort must fail Helm rendering" >&2
  exit 1
fi
grep -Fq 'cubeEgress.metricsPort must differ from cubeEgress.adminPort' "$TMP_DIR/egress-port-conflict.err"
# Set explicitly so the off case does not depend on the chart default.
render --set cubeCubestor.enabled=false > "$TMP_DIR/cubestor-off.yaml"
if grep -Fq 'component: "cubestor"' "$TMP_DIR/cubestor-off.yaml"; then
  echo "cubestor scrape target must stay off when cubeCubestor.enabled=false" >&2
  exit 1
fi
render --set cubeCubestor.enabled=true --set cubeCubestor.lifecycleChangeAck=true > "$TMP_DIR/cubestor-on.yaml"
grep -Fq 'component: "cubestor"' "$TMP_DIR/cubestor-on.yaml"
grep -Fq '127.0.0.1:19092' "$TMP_DIR/cubestor-on.yaml"
grep -Fq 'hostmetrics:' "$TMP_DIR/default.yaml"
grep -Fq 'metrics_path: /v1/metrics/network' "$TMP_DIR/default.yaml"
grep -Fq 'metrics_path: /v1/metrics' "$TMP_DIR/default.yaml"
echo "OK default metrics-on, logs-off, CubeProxy scrape, and generated Grafana secret"

job_cadence() {
  awk -v job="$2" '
    $0 ~ "job_name: " { in_job = ($NF == job) }
    in_job && $1 == "scrape_interval:" { interval = $2 }
    in_job && $1 == "scrape_timeout:" { print interval, $2; exit }
  ' "$1"
}
[ "$(job_cadence "$TMP_DIR/default.yaml" cubesandbox-resource)" = '"15s" "10s"' ] || {
  echo "resource job must keep observability.otelCollector.scrapeInterval" >&2; exit 1; }
[ "$(job_cadence "$TMP_DIR/default.yaml" cubesandbox-network)" = '"30s" "10s"' ] || {
  echo "network job must use its fixed 30s/10s cadence" >&2; exit 1; }
render --set-string observability.otelCollector.scrapeInterval=1m > "$TMP_DIR/resource-cadence.yaml"
[ "$(job_cadence "$TMP_DIR/resource-cadence.yaml" cubesandbox-resource)" = '"1m" "10s"' ] || {
  echo "scrapeInterval must reach the resource job" >&2; exit 1; }
[ "$(job_cadence "$TMP_DIR/resource-cadence.yaml" cubesandbox-network)" = '"30s" "10s"' ] || {
  echo "scrapeInterval must not alter the network job" >&2; exit 1; }
render --set-string observability.otelCollector.cubeletMetricsTarget=10.0.0.5:9998 > "$TMP_DIR/static-target.yaml"
[ "$(grep -Fc 'targets: ["10.0.0.5:9998"]' "$TMP_DIR/static-target.yaml")" -eq 3 ] || {
  echo "static cubeletMetricsTarget must apply to resource, network, and cubelet jobs" >&2; exit 1; }
grep -Fq 'job_name: cubesandbox-cube-egress' "$TMP_DIR/static-target.yaml"
grep -Fq 'name: obs-cube-node-otelcol-pods' "$TMP_DIR/static-target.yaml"
echo "OK network job keeps a fixed cadence and shares Cubelet targets"

if render --set-string observability.backend.grafana.adminPassword=short \
  > "$TMP_DIR/short-grafana-password.yaml" 2> "$TMP_DIR/short-grafana-password.err"; then
  echo "short Grafana admin passwords must fail Helm rendering" >&2
  exit 1
fi
grep -Fq 'adminPassword must contain at least 16 characters' "$TMP_DIR/short-grafana-password.err"
echo "OK weak inline Grafana passwords rejected"

render --set observability.backend.grafana.existingSecret=external-grafana \
  > "$TMP_DIR/external-grafana-secret.yaml"
grep -Fq 'name: "external-grafana"' "$TMP_DIR/external-grafana-secret.yaml"
if grep -Fq 'app.kubernetes.io/component: grafana-admin' "$TMP_DIR/external-grafana-secret.yaml"; then
  echo "chart must not create a Grafana admin Secret when existingSecret is configured" >&2
  exit 1
fi
echo "OK external Grafana admin Secret supported"

# CubeProxy hostPath file collection is gated on console mode: enable it here
# by disabling console logs so the file-log checks below exercise that path.
render --set observability.logs.enabled=true --set observability.logs.components.enabled=true \
  --set controlPlane.logs.console.enabled=false \
  --set cubeNode.hostNetwork=false > "$TMP_DIR/components.yaml"
grep -Fq 'path: /ready' "$TMP_DIR/components.yaml"
for container in cube-master cube-api cube-ops cube-templatecenter cubelet cube-proxy; do
  grep -Fq "/var/log/pods/cube-system_*_*/${container}/*.log" "$TMP_DIR/components.yaml"
  grep -Fq "value: \"cubesandbox-${container}\"" "$TMP_DIR/components.yaml"
done
grep -Fq 'name: obs-cube-component-otelcol' "$TMP_DIR/components.yaml"
grep -Fq 'mountPath: "/var/log/pods"' "$TMP_DIR/components.yaml"
grep -Fq 'readOnly: true' "$TMP_DIR/components.yaml"
grep -Fq 'allowPrivilegeEscalation: false' "$TMP_DIR/components.yaml"
grep -Fq 'drop: ["ALL"]' "$TMP_DIR/components.yaml"
grep -Fq '"/data/log/Cubelet/*.log"' "$TMP_DIR/components.yaml"
grep -Fq '"/data/log/cube-proxy/*.log"' "$TMP_DIR/components.yaml"
grep -Fq 'logs/component_files:' "$TMP_DIR/components.yaml"
grep -Fq 'logs/component_node:' "$TMP_DIR/components.yaml"
grep -Fq '/var/log/pods/cube-system_*_*/cube-egress/*.log' "$TMP_DIR/components.yaml"
grep -Fq '/var/log/pods/cube-system_*_*/cubestord/*.log' "$TMP_DIR/components.yaml"
echo "OK component log allowlist, read-only mount, security context, and placement"

render --set observability.logs.enabled=true --set observability.logs.components.enabled=true \
  --set observability.logs.backend=elasticsearch > "$TMP_DIR/elasticsearch.yaml"
grep -Fq 'elasticsearch/logs:' "$TMP_DIR/elasticsearch.yaml"
grep -Fq 'transform/es_flat:' "$TMP_DIR/elasticsearch.yaml"
grep -Fq 'path: /_cluster/health?wait_for_status=yellow&timeout=1s' "$TMP_DIR/elasticsearch.yaml"
echo "OK Elasticsearch component log export and health probes"

if render --set observability.logs.enabled=true --set observability.logs.components.enabled=true \
  --set-string 'observability.logs.components.containers[0]=bad/name' \
  > "$TMP_DIR/invalid.yaml" 2> "$TMP_DIR/invalid.err"; then
  echo "invalid component container names must fail Helm rendering" >&2
  exit 1
fi
grep -Fq 'invalid observability.logs.components.containers entry' "$TMP_DIR/invalid.err"
echo "OK invalid component names rejected"

# Print the rendered document (split on ---) that contains "$2".
yaml_doc() {
  awk -v needle="$2" '
    /^---/ { if (doc ~ needle) printf "---\n%s", doc; doc = ""; next }
    { doc = doc $0 "\n" }
    END { if (doc ~ needle) printf "---\n%s", doc }
  ' "$1"
}

yaml_doc "$TMP_DIR/components.yaml" 'kind: PersistentVolumeClaim' | yaml_doc /dev/stdin 'app.kubernetes.io/component: loki' | grep -Fq '"helm.sh/resource-policy": keep'
yaml_doc "$TMP_DIR/elasticsearch.yaml" 'kind: PersistentVolumeClaim' | yaml_doc /dev/stdin 'app.kubernetes.io/component: elasticsearch' | grep -Fq '"helm.sh/resource-policy": keep'
echo "OK Loki and Elasticsearch PVCs carry helm.sh/resource-policy: keep"

# kubelet probes must reach the address health_check listens on: loopback
# for the hostNetwork node Collector, the Pod IP for the component Collector.
yaml_doc "$TMP_DIR/components.yaml" 'config-node-otelcol.yaml: [|]' > "$TMP_DIR/node-template.yaml"
sed -n '/^  config-node-otelcol.yaml: |/,$p' "$TMP_DIR/node-template.yaml" > "$TMP_DIR/node-cm.yaml"
sed -n '/^  template-node-otelcol.yaml: |/,/^  config-node-otelcol.yaml: |/p' "$TMP_DIR/node-template.yaml" > "$TMP_DIR/node-ds.yaml"
yaml_doc "$TMP_DIR/components.yaml" 'name: obs-cube-component-otelcol-config' > "$TMP_DIR/component-cm.yaml"
yaml_doc "$TMP_DIR/components.yaml" 'app.kubernetes.io/component: component-otelcol' \
  | yaml_doc /dev/stdin 'kind: DaemonSet' > "$TMP_DIR/component-ds.yaml"
for f in node-cm node-ds component-cm component-ds; do
  [ -s "$TMP_DIR/$f.yaml" ] || { echo "could not locate rendered $f document" >&2; exit 1; }
done
grep -Fq 'endpoint: 127.0.0.1:13133' "$TMP_DIR/node-cm.yaml"
[ "$(grep -Fc 'kubernetes_sd_configs:' "$TMP_DIR/node-cm.yaml")" -eq 4 ] || {
  echo "resource, network, cubelet, and cube-egress jobs must discover same-node Pods" >&2; exit 1; }
grep -Fq 'label: "app.kubernetes.io/instance=obs,app.kubernetes.io/component=cube-node"' "$TMP_DIR/node-cm.yaml"
grep -Fq 'field: "spec.nodeName=${env:CUBE_NODE_NAME}"' "$TMP_DIR/node-cm.yaml"
grep -Fq 'regex: "cubelet;cubelet-http;true"' "$TMP_DIR/node-cm.yaml"
grep -Fq 'name: obs-cube-node-otelcol-pods' "$TMP_DIR/components.yaml"
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only --set-string mysql.rootPassword=render-only --set-string redis.password=render-only \
  --set cubeNode.enabled=false --set cubeCubestor.enabled=false --set observability.enabled=true --set observability.logs.enabled=true --set observability.logs.components.enabled=true \
  -s templates/observability.yaml > "$TMP_DIR/hybrid.yaml"
grep -Fq 'app.kubernetes.io/component: component-otelcol' "$TMP_DIR/hybrid.yaml"
if grep -Fq 'name: obs-cube-node-otelcol-pods' "$TMP_DIR/hybrid.yaml"; then
  echo "hybrid deployments must not grant pod discovery access for the node Collector" >&2
  exit 1
fi
grep -Fq 'hostNetwork: true' "$TMP_DIR/node-ds.yaml"
[ "$(grep -c 'host: 127.0.0.1' "$TMP_DIR/node-ds.yaml")" -eq 2 ] || {
  echo "node Collector readiness/liveness probes must target 127.0.0.1" >&2
  exit 1
}
grep -Fq 'endpoint: ${env:POD_IP}:13133' "$TMP_DIR/component-cm.yaml"
grep -Fq 'fieldPath: status.podIP' "$TMP_DIR/component-ds.yaml"
if grep -Fq 'hostNetwork: true' "$TMP_DIR/component-ds.yaml" ||
   grep -Eq '^[[:space:]]+host:' "$TMP_DIR/component-ds.yaml"; then
  echo "component Collector runs on the Pod network; probes must target the Pod IP" >&2
  exit 1
fi
grep -Fq 'cube.tencent.com/cube-control: "true"' "$TMP_DIR/component-ds.yaml"
if grep -Fq 'cube-node' "$TMP_DIR/component-ds.yaml"; then
  echo "component Collector must run only on control-plane nodes by default" >&2
  exit 1
fi
grep -Fq 'filelog/component_cubelet:' "$TMP_DIR/node-cm.yaml"
grep -Fq 'filelog/component_cube_egress:' "$TMP_DIR/node-cm.yaml"
grep -Fq 'filelog/component_cubestord:' "$TMP_DIR/node-cm.yaml"
for id in cubelet cube_shim cube_vmm cube_egress cubestor cubecow rcow template; do
  grep -Fq "filelog/component_file_${id}:" "$TMP_DIR/node-cm.yaml"
done
if grep -Fq 'component_cubelet' "$TMP_DIR/component-cm.yaml" ||
   grep -Fq 'component_file_cubelet' "$TMP_DIR/component-cm.yaml" ||
   grep -Fq 'component_cube_egress' "$TMP_DIR/component-cm.yaml" ||
   grep -Fq 'component_cubestord' "$TMP_DIR/component-cm.yaml"; then
  echo "node-side component logs belong in node-otelcol, not component-otelcol" >&2
  exit 1
fi
echo "OK Collector probes, plane separation, and health_check listen addresses"

render --set-string observability.metrics.remoteWriteUrl=http://prom.example:9090/api/v1/write \
  > "$TMP_DIR/remote-write.yaml"
grep -Fq 'prometheus_remote_write:' "$TMP_DIR/remote-write.yaml"
if grep -Fq 'otlp_http/metrics:' "$TMP_DIR/remote-write.yaml"; then
  echo "remoteWriteUrl alone must not also enable the default OTLP metrics exporter" >&2
  exit 1
fi
echo "OK remoteWriteUrl alone renders without the default OTLP endpoint"

if render --set observability.logs.enabled=true --set observability.logs.components.enabled=true \
  --set-string observability.logs.components.hostPath=// \
  > "$TMP_DIR/unsafe-path.yaml" 2> "$TMP_DIR/unsafe-path.err"; then
  echo "host root must not be mounted for component logs" >&2
  exit 1
fi
grep -Fq 'hostPath must not be the host root' "$TMP_DIR/unsafe-path.err"
echo "OK unsafe component log host path rejected"

render --set-string cubeProxy.metrics.listen=127.0.0.1:18082 > "$TMP_DIR/proxy-loopback.yaml"
if grep -Fq 'cube-proxy;admin' "$TMP_DIR/proxy-loopback.yaml"; then
  echo "loopback cubeProxy.metrics.listen must not be scraped across Pods" >&2
  exit 1
fi
render > "$TMP_DIR/proxy-reachable.yaml"
yaml_doc "$TMP_DIR/proxy-reachable.yaml" '  otelcol[.]yaml: [|]' > "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'app.kubernetes.io/component in (master,templatecenter,api,ops,cube-proxy)' "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'cube-proxy;admin' "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'replacement: "$$1:18082"' "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'regex: "(?:cube-)?(.+)"' "$TMP_DIR/proxy-cm.yaml"
render --set-string cubeProxy.metrics.listen=:18082 > "$TMP_DIR/proxy-bare-port.yaml"
yaml_doc "$TMP_DIR/proxy-bare-port.yaml" '  otelcol[.]yaml: [|]' > "$TMP_DIR/proxy-bare-cm.yaml"
grep -Fq 'app.kubernetes.io/component in (master,templatecenter,api,ops,cube-proxy)' "$TMP_DIR/proxy-bare-cm.yaml"
grep -Fq 'replacement: "$$1:18082"' "$TMP_DIR/proxy-bare-cm.yaml"
if command -v otelcol-contrib >/dev/null 2>&1; then
  awk '/^  otelcol\.yaml: \|/{flag=1;next} flag{sub(/^    /,""); print}' "$TMP_DIR/proxy-cm.yaml" > "$TMP_DIR/proxy-otel.yaml"
  POD_IP=127.0.0.1 CUBE_NODE_NAME=node-1 otelcol-contrib validate --config="file:$TMP_DIR/proxy-otel.yaml"
fi
echo "OK CubeProxy metrics scraped by default and skipped when loopback"

render --set cubeProxy.metrics.enabled=false \
  --set 'observability.metrics.components.targets[0].component=master' \
  --set 'observability.metrics.components.targets[0].portName=cubemaster' \
  --set 'observability.metrics.components.targets[1].component=custom-svc' \
  --set 'observability.metrics.components.targets[1].portName=metrics' \
  > "$TMP_DIR/custom-targets.yaml"
yaml_doc "$TMP_DIR/custom-targets.yaml" '  otelcol[.]yaml: [|]' > "$TMP_DIR/custom-targets-cm.yaml"
grep -Fq 'app.kubernetes.io/component in (master,custom-svc)' "$TMP_DIR/custom-targets-cm.yaml"
grep -Fq 'regex: "(master;cubemaster|custom-svc;metrics);true"' "$TMP_DIR/custom-targets-cm.yaml"
if render --set 'observability.metrics.components.targets[0].component=bad/name' \
  --set 'observability.metrics.components.targets[0].portName=metrics' \
  > "$TMP_DIR/bad-target.yaml" 2> "$TMP_DIR/bad-target.err"; then
  echo "invalid component metrics target must fail Helm rendering" >&2
  exit 1
fi
grep -Fq 'invalid observability.metrics.components.targets component' "$TMP_DIR/bad-target.err"
echo "OK configurable component metrics targets validated and rendered"

# With component logs disabled, node-otelcol resource/common must not inject
# cubesandbox.cluster.id into sandbox metrics.
yaml_doc "$TMP_DIR/default.yaml" 'config-node-otelcol.yaml: [|]' > "$TMP_DIR/default-node-template.yaml"
sed -n '/^  config-node-otelcol.yaml: |/,$p' "$TMP_DIR/default-node-template.yaml" > "$TMP_DIR/default-node-cm.yaml"
if awk '/resource\/common:/,/batch:/' "$TMP_DIR/default-node-cm.yaml" | grep -Fq 'cubesandbox.cluster.id'; then
  echo "node-otelcol resource/common must not add cubesandbox.cluster.id to sandbox metrics" >&2
  exit 1
fi
echo "OK node-otelcol sandbox metrics keep original resource attributes"

render --set observability.clusterId=cluster-a > "$TMP_DIR/cluster-a.yaml"
render --set observability.clusterId=cluster-b > "$TMP_DIR/cluster-b.yaml"
hash_a="$(yaml_doc "$TMP_DIR/cluster-a.yaml" 'kind: DaemonSet' | grep 'checksum/config:' | awk '{print $2}')"
hash_b="$(yaml_doc "$TMP_DIR/cluster-b.yaml" 'kind: DaemonSet' | grep 'checksum/config:' | awk '{print $2}')"
if [ -z "$hash_a" ] || [ "$hash_a" = "$hash_b" ]; then
  echo "component-otelcol checksum/config must change when clusterId changes" >&2
  exit 1
fi
echo "OK component-otelcol checksum/config tracks Collector config inputs"

render_components() {
  helm template obs "$CHART_DIR" -n cube-system \
    --set-string mysql.password=render-only \
    --set-string mysql.rootPassword=render-only \
    --set-string redis.password=render-only \
    --set observability.enabled=true "$@"
}
render_components > "$TMP_DIR/traces-off.yaml"
if grep -Eq 'OTEL_EXPORTER_OTLP_TRACES_ENDPOINT|CUBE_PROXY_OTEL_ENDPOINT|CUBE_GUEST_TRACE|otlp/traces|name: obs-cube-tempo' "$TMP_DIR/traces-off.yaml"; then
  echo "tracing must stay off by default" >&2
  exit 1
fi
render_components --set observability.traces.enabled=true > "$TMP_DIR/traces-on.yaml"
[ "$(grep -c 'value: "http://obs-cube-component-otelcol:4317"' "$TMP_DIR/traces-on.yaml")" -eq 3 ] || {
  echo "CubeAPI, CubeMaster, and CubeTemplateCenter must export traces to component-otelcol" >&2
  exit 1
}
grep -Fq 'value: "http://obs-cube-component-otelcol.cube-system.svc.cluster.local:4318/v1/traces"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'port: 4318' "$TMP_DIR/traces-on.yaml"
grep -Fq 'containerPort: 4318' "$TMP_DIR/traces-on.yaml"
grep -Fq 'value: "http://$(CUBE_TRACES_HOST_IP):4317"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'endpoint: "${env:CUBE_HOST_IP}:4317"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'endpoint: "http://obs-cube-tempo:4317"' "$TMP_DIR/traces-on.yaml"
grep -A4 'otlp/traces:' "$TMP_DIR/traces-on.yaml" | grep -Fq 'insecure: true'
grep -Fq 'name: obs-cube-tempo' "$TMP_DIR/traces-on.yaml"
grep -Fq 'url: "http://obs-cube-tempo:3200"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'cubesandbox-traces.json: |-' "$TMP_DIR/traces-on.yaml"
# Tempo PVC must retain data on traces toggle-off / external switch.
yaml_doc "$TMP_DIR/traces-on.yaml" 'name: obs-cube-tempo-data' | grep -Fq 'helm.sh/resource-policy: keep'
# Node Collector traces pipeline must attach cubesandbox.cluster.id via resource/traces.
awk '/^  config-node-otelcol.yaml: \|/{flag=1;next} flag && /^(  [^ ]|---)/{flag=0} flag{print}' "$TMP_DIR/traces-on.yaml" > "$TMP_DIR/traces-node-cm.yaml"
awk '/resource\/traces:/,/batch:/' "$TMP_DIR/traces-node-cm.yaml" | grep -Fq 'cubesandbox.cluster.id'
if grep -Fq 'CUBE_GUEST_TRACE' "$TMP_DIR/traces-on.yaml"; then
  echo "guest tracing must be a separate opt-in" >&2
  exit 1
fi
render_components --set observability.traces.enabled=true --set observability.traces.guest.enabled=true \
  --set 'controlPlane.api.env[0].name=OTEL_EXPORTER_OTLP_ENDPOINT' \
  --set 'controlPlane.api.env[0].value=http://direct.example:4317' \
  --set 'cubeProxy.tracing.endpoint=http://proxy-direct.example:4318/v1/traces' > "$TMP_DIR/traces-guest.yaml"
grep -Fq 'name: CUBE_GUEST_TRACE' "$TMP_DIR/traces-guest.yaml"
grep -Fq 'value: "http://proxy-direct.example:4318/v1/traces"' "$TMP_DIR/traces-guest.yaml"
if grep -Fq 'value: "http://obs-cube-component-otelcol.cube-system.svc.cluster.local:4318/v1/traces"' "$TMP_DIR/traces-guest.yaml"; then
  echo "explicit cubeProxy.tracing.endpoint must override component-otelcol default" >&2
  exit 1
fi
[ "$(grep -c 'value: "http://obs-cube-component-otelcol:4317"' "$TMP_DIR/traces-guest.yaml")" -eq 2 ] || {
  echo "a component env that sets an OTLP endpoint must keep its direct export" >&2
  exit 1
}
# External trace receiver with bundled backend must skip Tempo AND skip the
# Tempo-dependent traces dashboard so Grafana never shows a broken datasource.
render --set observability.traces.enabled=true \
  --set observability.traces.otlpEndpoint=http://tempo.example:4317 > "$TMP_DIR/traces-ext-bundled-backend.yaml"
if grep -Fq 'name: obs-cube-tempo' "$TMP_DIR/traces-ext-bundled-backend.yaml" ||
   grep -Fq 'cubesandbox-traces.json: |-' "$TMP_DIR/traces-ext-bundled-backend.yaml"; then
  echo "external trace receiver must not deploy Tempo or ship traces dashboard without a Tempo datasource" >&2
  exit 1
fi
# Validation guards: bare endpoint, non-Go retention, guest without traces.
if render --set observability.traces.enabled=true --set observability.traces.otlpEndpoint=10.0.0.5:4317 \
  > "$TMP_DIR/traces-bad-ep.yaml" 2> "$TMP_DIR/traces-bad-ep.err"; then
  echo "bare otlpEndpoint without http:// or https:// must fail" >&2
  exit 1
fi
grep -Fq 'must start with http:// or https://' "$TMP_DIR/traces-bad-ep.err"
if render --set observability.traces.enabled=true --set observability.backend.tempo.retention=15d \
  > "$TMP_DIR/traces-bad-ret.yaml" 2> "$TMP_DIR/traces-bad-ret.err"; then
  echo "day-suffixed tempo.retention must fail" >&2
  exit 1
fi
grep -Fq 'must be a Go duration' "$TMP_DIR/traces-bad-ret.err"
render --set observability.traces.enabled=true --set observability.backend.tempo.retention=1h30m \
  > "$TMP_DIR/traces-compound-ret.yaml"
grep -Fq 'block_retention: 1h30m' "$TMP_DIR/traces-compound-ret.yaml"
if render --set observability.traces.enabled=false --set observability.traces.guest.enabled=true \
  > "$TMP_DIR/traces-bad-guest.yaml" 2> "$TMP_DIR/traces-bad-guest.err"; then
  echo "guest.enabled=true without traces.enabled=true must fail" >&2
  exit 1
fi
grep -Fq 'requires observability.traces.enabled=true' "$TMP_DIR/traces-bad-guest.err"
cp -a "$CHART_DIR" "$TMP_DIR/notes-chart"
{ printf 'notes: |\n'; sed 's/^/  /' "$TMP_DIR/notes-chart/templates/NOTES.txt"; } \
  > "$TMP_DIR/notes-chart/templates/notes-render.yaml"
render_notes() {
  helm template obs "$TMP_DIR/notes-chart" -n cube-system \
    --set-string mysql.password=render-only --set-string mysql.rootPassword=render-only --set-string redis.password=render-only \
    --show-only templates/notes-render.yaml "$@"
}
render_notes --set observability.enabled=false --set observability.traces.enabled=true \
  > "$TMP_DIR/traces-parent-off-notes.txt"
grep -Fq 'WARNING (observability.traces.* ignored while observability.enabled=false):' "$TMP_DIR/traces-parent-off-notes.txt"
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only --set-string mysql.rootPassword=render-only --set-string redis.password=render-only \
  --set observability.enabled=false --set observability.traces.enabled=true \
  > "$TMP_DIR/traces-parent-off.yaml"
if grep -Fq 'name: obs-cube-tempo' "$TMP_DIR/traces-parent-off.yaml" || grep -Fq 'OTEL_EXPORTER_OTLP_ENDPOINT' "$TMP_DIR/traces-parent-off.yaml"; then
  echo "observability.enabled=false must keep tracing disabled even when traces.enabled=true" >&2
  exit 1
fi
render_notes --set observability.enabled=false --set observability.traces.guest.enabled=true \
  > "$TMP_DIR/traces-guest-parent-off-notes.txt"
grep -Fq 'WARNING (observability.traces.* ignored while observability.enabled=false):' "$TMP_DIR/traces-guest-parent-off-notes.txt"
render_notes --set observability.enabled=false \
  > "$TMP_DIR/traces-off-notes.txt"
if grep -Fq 'WARNING (observability.traces.* ignored' "$TMP_DIR/traces-off-notes.txt"; then
  echo "default observability.enabled=false must not emit the traces-ignored warning" >&2
  exit 1
fi
render --set observability.traces.enabled=true --set observability.backend.enabled=false \
  --set observability.metrics.otlpEndpoint=http://prom.example/api/v1/otlp \
  --set observability.logs.otlpEndpoint=http://loki.example/otlp \
  --set observability.traces.otlpEndpoint=http://tempo.example:4317 > "$TMP_DIR/traces-external.yaml"
grep -Fq 'endpoint: "http://tempo.example:4317"' "$TMP_DIR/traces-external.yaml"
if grep -Fq 'name: obs-cube-tempo' "$TMP_DIR/traces-external.yaml"; then
  echo "an external trace receiver must not deploy the bundled Tempo" >&2
  exit 1
fi
if render --set observability.traces.enabled=true --set observability.backend.enabled=false \
  --set observability.metrics.otlpEndpoint=http://prom.example/api/v1/otlp \
  --set observability.logs.otlpEndpoint=http://loki.example/otlp \
  > "$TMP_DIR/traces-no-endpoint.yaml" 2> "$TMP_DIR/traces-no-endpoint.err"; then
  echo "traces without a backend or endpoint must fail" >&2
  exit 1
fi
grep -Fq 'requires observability.traces.otlpEndpoint' "$TMP_DIR/traces-no-endpoint.err"
if command -v otelcol-contrib >/dev/null 2>&1; then
  for key in otelcol.yaml config-node-otelcol.yaml; do
    awk -v key="  $key: |" '$0 == key {flag=1; next} flag && /^(  [^ ]|---)/ {flag=0} flag {sub(/^    /, ""); print}' \
      "$TMP_DIR/traces-on.yaml" > "$TMP_DIR/traces-otel.yaml"
    [ -s "$TMP_DIR/traces-otel.yaml" ] || { echo "could not locate rendered $key" >&2; exit 1; }
    POD_IP=127.0.0.1 CUBE_HOST_IP=127.0.0.1 CUBE_NODE_NAME=node-1 \
      otelcol-contrib validate --config="file:$TMP_DIR/traces-otel.yaml"
  done
fi
echo "OK traces are opt-in, export through the Collectors, and bundle Tempo only without an external receiver"

# Grafana reads dashboards from the chart copy; CubeObservability owns the source.
REPO_ROOT="$(dirname "$(dirname "$(dirname "$CHART_DIR")")")"
for dashboard in cubesandbox-cluster cubesandbox-node cubesandbox-sandbox cubesandbox-components cubesandbox-network cubesandbox-traces cubesandbox-logs cubesandbox-logs-elasticsearch; do
  src="$REPO_ROOT/CubeObservability/grafana/dashboards/$dashboard.json"
  chart="$CHART_DIR/files/cube-observability/grafana/dashboards/$dashboard.json"
  if ! cmp -s "$src" "$chart"; then
    echo "dashboard drift: $src and $chart differ" >&2
    exit 1
  fi
  python3 -c "import json,sys; json.load(open(sys.argv[1]))" "$src"
done
grep -Fq '"title": "Component logs"' \
  "$CHART_DIR/files/cube-observability/grafana/dashboards/cubesandbox-logs.json"
grep -Fq '"title": "Component logs"' \
  "$CHART_DIR/files/cube-observability/grafana/dashboards/cubesandbox-logs-elasticsearch.json"
echo "OK dashboards are valid JSON, in sync, and expose the component-log row"

# Prometheus alerting rules: source/chart sync, default loading, opt-out,
# Alertmanager wiring, and PrometheusRule CRD rendering.
ALERTS_SRC="$REPO_ROOT/CubeObservability/prometheus/alerts.yml"
ALERTS_CHART="$CHART_DIR/files/cube-observability/prometheus/alerts.yml"
if ! cmp -s "$ALERTS_SRC" "$ALERTS_CHART"; then
  echo "alert rules drift: $ALERTS_SRC and $ALERTS_CHART differ" >&2
  exit 1
fi
grep -Fq '/etc/prometheus/*-alerts.yml' "$TMP_DIR/default.yaml"
grep -Fq 'cubesandbox-alerts.yml:' "$TMP_DIR/default.yaml"
grep -Fq 'CubeComponentDown' "$TMP_DIR/default.yaml"
grep -Fq 'app.kubernetes.io/component: alertmanager' "$TMP_DIR/default.yaml"
grep -Fq 'secretName:' "$TMP_DIR/default.yaml"
grep -Fq 'type: alertmanager' "$TMP_DIR/default.yaml"
grep -Fq -- '-alertmanager:9093"' "$TMP_DIR/default.yaml"
if grep -Fq 'kind: PrometheusRule' "$TMP_DIR/default.yaml"; then
  echo "PrometheusRule CRD must remain opt-in by default" >&2
  exit 1
fi
render --set 'observability.alerts.webhookUrl=https://hooks.example.com/cube' > "$TMP_DIR/alerts-webhook.yaml"
grep -Fq 'webhook_configs:' "$TMP_DIR/alerts-webhook.yaml"
grep -Fq '"https://hooks.example.com/cube"' "$TMP_DIR/alerts-webhook.yaml"
if render --set 'observability.alerts.webhookUrl=ftp://bad/hook' > "$TMP_DIR/alerts-bad-wh.yaml" 2> "$TMP_DIR/alerts-bad-wh.err"; then
  echo "invalid webhookUrl must fail Helm rendering" >&2
  exit 1
fi
grep -Fq 'observability.alerts.webhookUrl must be an http:// or https:// URL' "$TMP_DIR/alerts-bad-wh.err"
render --set observability.backend.alertmanager.enabled=false > "$TMP_DIR/am-off.yaml"
if grep -Fq 'app.kubernetes.io/component: alertmanager' "$TMP_DIR/am-off.yaml"; then
  echo "bundled Alertmanager must be skipped when backend.alertmanager.enabled=false" >&2
  exit 1
fi
render --set observability.alerts.enabled=false > "$TMP_DIR/alerts-off.yaml"
if grep -Fq 'cubesandbox-alerts.yml:' "$TMP_DIR/alerts-off.yaml"; then
  echo "built-in alert rules must not mount when observability.alerts.enabled=false" >&2
  exit 1
fi
render --set 'observability.alerts.alertmanagerUrl=https://am.example.com:9093/alertmanager/' > "$TMP_DIR/alerts-am.yaml"
grep -Fq 'scheme: https' "$TMP_DIR/alerts-am.yaml"
grep -Fq 'path_prefix: "/alertmanager"' "$TMP_DIR/alerts-am.yaml"
grep -Fq '"am.example.com:9093"' "$TMP_DIR/alerts-am.yaml"
if grep -Fq 'app.kubernetes.io/component: alertmanager' "$TMP_DIR/alerts-am.yaml"; then
  echo "bundled Alertmanager must be skipped when external alertmanagerUrl is set" >&2
  exit 1
fi
if render --set 'observability.alerts.alertmanagerUrl=ftp://bad:9093' > "$TMP_DIR/alerts-bad-am.yaml" 2> "$TMP_DIR/alerts-bad-am.err"; then
  echo "invalid alertmanagerUrl must fail Helm rendering" >&2
  exit 1
fi
grep -Fq 'observability.alerts.alertmanagerUrl must be an http:// or https:// URL' "$TMP_DIR/alerts-bad-am.err"
render \
  --set observability.backend.enabled=false \
  --set observability.metrics.otlpEndpoint=http://prom.example:9092/api/v1/otlp \
  --set observability.alerts.prometheusRule.enabled=true \
  --set observability.alerts.prometheusRule.labels.release=kube-prometheus-stack \
  > "$TMP_DIR/prom-rule.yaml"
grep -Fq 'kind: PrometheusRule' "$TMP_DIR/prom-rule.yaml"
grep -Fq 'release: kube-prometheus-stack' "$TMP_DIR/prom-rule.yaml"
grep -Fq 'CubeComponentDown' "$TMP_DIR/prom-rule.yaml"
prom_hash_default="$(grep 'checksum/prometheus-config:' "$TMP_DIR/default.yaml" | awk '{print $2}')"
prom_hash_am="$(grep 'checksum/prometheus-config:' "$TMP_DIR/alerts-am.yaml" | awk '{print $2}')"
if [ -z "$prom_hash_default" ] || [ "$prom_hash_default" = "$prom_hash_am" ]; then
  echo "Prometheus Deployment checksum/prometheus-config must change when alertmanagerUrl changes" >&2
  exit 1
fi
render \
  --set observability.alerts.enabled=false \
  --set observability.alerts.prometheusRule.enabled=true \
  > "$TMP_DIR/prom-rule-off.yaml"
if grep -Fq 'kind: PrometheusRule' "$TMP_DIR/prom-rule-off.yaml"; then
  echo "PrometheusRule must not render empty groups when alerts.enabled=false and extraRules is empty" >&2
  exit 1
fi
echo "OK Prometheus alert rules, Alertmanager URL, checksum reload, and PrometheusRule CRD verified"

# External trace auth headers, sampleRatio, and Grafana datasource correlation.
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only \
  --set observability.enabled=true \
  --set observability.traces.enabled=true \
  --set observability.traces.otlpEndpoint=https://apm.example.com:4317 \
  --set observability.traces.auth.existingSecret=trace-auth \
  --set observability.traces.auth.authorizationKey=token \
  --set observability.traces.auth.tenantIdKey=tenant \
  --set observability.traces.sampleRatio=0.1 \
  --set 'controlPlane.api.env[0].name=OTEL_TRACES_SAMPLER' \
  --set 'controlPlane.api.env[0].value=always_on' \
  > "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'Authorization: "${env:CUBE_TRACES_AUTHORIZATION}"' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'X-Scope-OrgID: "${env:CUBE_TRACES_TENANT_ID}"' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'name: CUBE_TRACES_AUTHORIZATION' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'name: CUBE_TRACES_TENANT_ID' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'checksum/traces-auth-secret:' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'name: OTEL_TRACES_SAMPLER' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'value: "parentbased_traceidratio"' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'value: "0.1"' "$TMP_DIR/traces-auth-sample.yaml"
grep -Fq 'value: always_on' "$TMP_DIR/traces-auth-sample.yaml"
if command -v otelcol-contrib >/dev/null 2>&1; then
  for key in otelcol.yaml config-node-otelcol.yaml; do
    awk -v key="  $key: |" '$0 == key {flag=1; next} flag && /^(  [^ ]|---)/ {flag=0} flag {sub(/^    /, ""); print}' \
      "$TMP_DIR/traces-auth-sample.yaml" > "$TMP_DIR/traces-auth-otel.yaml"
    [ -s "$TMP_DIR/traces-auth-otel.yaml" ] || { echo "could not locate rendered $key" >&2; exit 1; }
    POD_IP=127.0.0.1 CUBE_HOST_IP=127.0.0.1 CUBE_NODE_NAME=n1 \
      CUBE_TRACES_AUTHORIZATION="Bearer test" CUBE_TRACES_TENANT_ID="t1" \
      otelcol-contrib validate --config="file:$TMP_DIR/traces-auth-otel.yaml" >/dev/null
  done
fi

# sampleRatio=0 must not be treated as empty, and out-of-range values must fail.
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only \
  --set observability.enabled=true \
  --set observability.traces.enabled=true \
  --set observability.traces.sampleRatio=0 \
  > "$TMP_DIR/traces-sample-zero.yaml"
grep -Fq 'value: "parentbased_traceidratio"' "$TMP_DIR/traces-sample-zero.yaml"
grep -Fq 'value: "0"' "$TMP_DIR/traces-sample-zero.yaml"
if grep -Fq 'CUBE_TRACES_AUTHORIZATION' "$TMP_DIR/traces-sample-zero.yaml"; then
  echo "default unauthenticated traces must not inject CUBE_TRACES_AUTHORIZATION" >&2
  exit 1
fi
for bad_ratio in 1.5 -0.1 abc; do
  if render \
    --set observability.traces.enabled=true \
    --set "observability.traces.sampleRatio=${bad_ratio}" >/dev/null 2>&1; then
    echo "invalid sampleRatio ${bad_ratio} must be rejected" >&2
    exit 1
  fi
done

# Grafana datasource correlation: Loki <-> Tempo and Tempo -> Prometheus.
render \
  --set observability.logs.enabled=true \
  --set observability.traces.enabled=true \
  > "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'datasourceUid: tempo' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'url: "$${__value.raw}"' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'tracesToLogsV2:' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'query: '\''{cubesandbox_cluster_id=~".+"} |= "$${__trace.traceId}"'\''' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'tracesToMetrics:' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'key: cubesandbox.cluster.id' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'value: cluster' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'traces_span_metrics_calls_total{$$__tags}' "$TMP_DIR/traces-logs-corr.yaml"
grep -Fq 'nodeGraph:' "$TMP_DIR/traces-logs-corr.yaml"
if grep -Fq 'serviceMap:' "$TMP_DIR/traces-logs-corr.yaml"; then
  echo "Tempo datasource must not enable serviceMap without service-graph metrics generation" >&2
  exit 1
fi

# Independent CubeProxy tracing opt-out (observability.traces.proxy.enabled=false).
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only \
  --set observability.enabled=true \
  --set observability.traces.enabled=true \
  --set observability.traces.proxy.enabled=false \
  -s templates/proxy.yaml > "$TMP_DIR/traces-proxy-optout.yaml"
if grep -Fq 'CUBE_PROXY_OTEL_ENDPOINT' "$TMP_DIR/traces-proxy-optout.yaml"; then
  echo "observability.traces.proxy.enabled=false must skip CubeProxy auto-wiring" >&2
  exit 1
fi
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only \
  --set observability.enabled=true \
  --set observability.traces.enabled=true \
  --set observability.traces.proxy.enabled=false \
  --set cubeProxy.tracing.endpoint=http://custom-otel:4318/v1/traces \
  -s templates/proxy.yaml > "$TMP_DIR/traces-proxy-explicit.yaml"
grep -Fq 'value: "http://custom-otel:4318/v1/traces"' "$TMP_DIR/traces-proxy-explicit.yaml"

render \
  --set observability.logs.enabled=false \
  --set observability.traces.enabled=true \
  > "$TMP_DIR/traces-only-corr.yaml"
grep -Fq 'tracesToMetrics:' "$TMP_DIR/traces-only-corr.yaml"
if grep -Fq 'tracesToLogsV2:' "$TMP_DIR/traces-only-corr.yaml"; then
  echo "Tempo datasource must omit tracesToLogsV2 when logs are disabled" >&2
  exit 1
fi

render \
  --set observability.logs.enabled=true \
  --set observability.traces.enabled=false \
  > "$TMP_DIR/logs-only-corr.yaml"
grep -Fq 'derivedFields: []' "$TMP_DIR/logs-only-corr.yaml"
if grep -Fq 'datasourceUid: tempo' "$TMP_DIR/logs-only-corr.yaml"; then
  echo "Loki datasource must omit Tempo derivedFields when traces are disabled" >&2
  exit 1
fi
echo "OK trace auth headers, sampleRatio, and Grafana datasource correlation validated"
