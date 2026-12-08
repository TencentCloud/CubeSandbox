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

render > "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-components' "$TMP_DIR/default.yaml"
grep -Fq 'metrics/components:' "$TMP_DIR/default.yaml"
if grep -Fq 'filelog/component_' "$TMP_DIR/default.yaml"; then
  echo "component logs must be disabled by default" >&2
  exit 1
fi
grep -Fq 'scrape_configs: []' "$TMP_DIR/default.yaml"
render --set observability.metrics.components.enabled=false > "$TMP_DIR/no-components.yaml"
if grep -Fq 'component-otelcol' "$TMP_DIR/no-components.yaml"; then
  echo "component Collector must not render with both component switches off" >&2
  exit 1
fi
grep -Fq 'path: /-/ready' "$TMP_DIR/default.yaml"
grep -Fq 'prom/prometheus:v3.13.4' "$TMP_DIR/default.yaml"
grep -Fq 'created-timestamp-zero-ingestion' "$TMP_DIR/default.yaml"
grep -Fq 'path: /-/healthy' "$TMP_DIR/default.yaml"
grep -Fq 'path: /api/health' "$TMP_DIR/default.yaml"
grep -Fq 'path: /ready' "$TMP_DIR/default.yaml"
grep -Fq 'app.kubernetes.io/component: grafana-admin' "$TMP_DIR/default.yaml"
grep -Fq 'key: "admin-password"' "$TMP_DIR/default.yaml"
grep -Fq 'checksum/grafana-admin-secret:' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-resource' "$TMP_DIR/default.yaml"
grep -Fq 'job_name: cubesandbox-network' "$TMP_DIR/default.yaml"
grep -Fq 'metrics_path: /v1/metrics/network' "$TMP_DIR/default.yaml"
echo "OK default probes, generated Grafana secret, component-log opt-in, and network-metrics scrape"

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
[ "$(grep -Fc 'targets: ["10.0.0.5:9998"]' "$TMP_DIR/static-target.yaml")" -eq 2 ] || {
  echo "static cubeletMetricsTarget must apply to both resource and network jobs" >&2; exit 1; }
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

render --set observability.logs.components.enabled=true \
  --set cubeNode.hostNetwork=false > "$TMP_DIR/components.yaml"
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
grep -Fq 'logs/component_cubelet:' "$TMP_DIR/components.yaml"
echo "OK component log allowlist, read-only mount, security context, and placement"

render --set observability.logs.components.enabled=true \
  --set observability.logs.backend=elasticsearch > "$TMP_DIR/elasticsearch.yaml"
grep -Fq 'elasticsearch/logs:' "$TMP_DIR/elasticsearch.yaml"
grep -Fq 'transform/es_flat:' "$TMP_DIR/elasticsearch.yaml"
grep -Fq 'path: /_cluster/health?wait_for_status=yellow&timeout=1s' "$TMP_DIR/elasticsearch.yaml"
echo "OK Elasticsearch component log export and health probes"

if render --set observability.logs.components.enabled=true \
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
    /^---/ { if (doc ~ needle) printf "%s", doc; doc = ""; next }
    { doc = doc $0 "\n" }
    END { if (doc ~ needle) printf "%s", doc }
  ' "$1"
}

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
[ "$(grep -Fc 'kubernetes_sd_configs:' "$TMP_DIR/node-cm.yaml")" -eq 2 ] || {
  echo "both resource and network jobs must discover the same-node Cubelet Pod" >&2; exit 1; }
grep -Fq 'label: "app.kubernetes.io/instance=obs,app.kubernetes.io/component=cube-node"' "$TMP_DIR/node-cm.yaml"
grep -Fq 'field: "spec.nodeName=${env:CUBE_NODE_NAME}"' "$TMP_DIR/node-cm.yaml"
grep -Fq 'regex: "cubelet;cubelet-http;true"' "$TMP_DIR/node-cm.yaml"
grep -Fq 'name: obs-cube-node-otelcol-pods' "$TMP_DIR/components.yaml"
helm template obs "$CHART_DIR" -n cube-system \
  --set-string mysql.password=render-only --set-string mysql.rootPassword=render-only --set-string redis.password=render-only \
  --set cubeNode.enabled=false --set observability.enabled=true --set observability.logs.components.enabled=true \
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
grep -Fq 'filelog/component_file_cubelet:' "$TMP_DIR/node-cm.yaml"
if grep -Fq 'component_cubelet' "$TMP_DIR/component-cm.yaml" ||
   grep -Fq 'component_file_cubelet' "$TMP_DIR/component-cm.yaml"; then
  echo "cubelet component logs belong in node-otelcol, not component-otelcol" >&2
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

if render --set observability.logs.components.enabled=true \
  --set-string observability.logs.components.hostPath=// \
  > "$TMP_DIR/unsafe-path.yaml" 2> "$TMP_DIR/unsafe-path.err"; then
  echo "host root must not be mounted for component logs" >&2
  exit 1
fi
grep -Fq 'hostPath must not be the host root' "$TMP_DIR/unsafe-path.err"
echo "OK unsafe component log host path rejected"

render --set cubeProxy.metrics.enabled=true > "$TMP_DIR/proxy-loopback.yaml"
if grep -Fq 'cube-proxy;admin' "$TMP_DIR/proxy-loopback.yaml"; then
  echo "loopback cubeProxy.metrics.listen must not be scraped across Pods" >&2
  exit 1
fi
render --set cubeProxy.metrics.enabled=true \
  --set-string cubeProxy.metrics.listen=0.0.0.0:18082 > "$TMP_DIR/proxy-reachable.yaml"
yaml_doc "$TMP_DIR/proxy-reachable.yaml" '  otelcol[.]yaml: [|]' > "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'app.kubernetes.io/component in (master,templatecenter,cube-proxy)' "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'cube-proxy;admin' "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'replacement: "$$1:18082"' "$TMP_DIR/proxy-cm.yaml"
grep -Fq 'regex: "(?:cube-)?(.+)"' "$TMP_DIR/proxy-cm.yaml"
render --set cubeProxy.metrics.enabled=true \
  --set-string cubeProxy.metrics.listen=:18082 > "$TMP_DIR/proxy-bare-port.yaml"
yaml_doc "$TMP_DIR/proxy-bare-port.yaml" '  otelcol[.]yaml: [|]' > "$TMP_DIR/proxy-bare-cm.yaml"
grep -Fq 'app.kubernetes.io/component in (master,templatecenter,cube-proxy)' "$TMP_DIR/proxy-bare-cm.yaml"
grep -Fq 'replacement: "$$1:18082"' "$TMP_DIR/proxy-bare-cm.yaml"
if command -v otelcol-contrib >/dev/null 2>&1; then
  awk '/^  otelcol\.yaml: \|/{flag=1;next} flag{sub(/^    /,""); print}' "$TMP_DIR/proxy-cm.yaml" > "$TMP_DIR/proxy-otel.yaml"
  POD_IP=127.0.0.1 CUBE_NODE_NAME=node-1 otelcol-contrib validate --config="file:$TMP_DIR/proxy-otel.yaml"
fi
echo "OK CubeProxy metrics scraped only when non-loopback listen is enabled"

render \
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
if grep -Eq 'OTEL_EXPORTER_OTLP_TRACES_ENDPOINT|CUBE_GUEST_TRACE|otlp/traces|name: obs-cube-tempo' "$TMP_DIR/traces-off.yaml"; then
  echo "tracing must stay off by default" >&2
  exit 1
fi
render_components --set observability.traces.enabled=true > "$TMP_DIR/traces-on.yaml"
[ "$(grep -c 'value: "http://obs-cube-component-otelcol:4317"' "$TMP_DIR/traces-on.yaml")" -eq 3 ] || {
  echo "CubeAPI, CubeMaster, and CubeTemplateCenter must export traces to component-otelcol" >&2
  exit 1
}
grep -Fq 'value: "http://$(CUBE_TRACES_HOST_IP):4317"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'endpoint: "${env:CUBE_HOST_IP}:4317"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'endpoint: "http://obs-cube-tempo:4317"' "$TMP_DIR/traces-on.yaml"
grep -A4 'otlp/traces:' "$TMP_DIR/traces-on.yaml" | grep -Fq 'insecure: true'
grep -Fq 'name: obs-cube-tempo' "$TMP_DIR/traces-on.yaml"
grep -Fq 'url: "http://obs-cube-tempo:3200"' "$TMP_DIR/traces-on.yaml"
grep -Fq 'cubesandbox-traces.json: |-' "$TMP_DIR/traces-on.yaml"
if grep -Fq 'CUBE_GUEST_TRACE' "$TMP_DIR/traces-on.yaml"; then
  echo "guest tracing must be a separate opt-in" >&2
  exit 1
fi
render_components --set observability.traces.enabled=true --set observability.traces.guest.enabled=true \
  --set 'controlPlane.api.env[0].name=OTEL_EXPORTER_OTLP_ENDPOINT' \
  --set 'controlPlane.api.env[0].value=http://direct.example:4317' > "$TMP_DIR/traces-guest.yaml"
grep -Fq 'name: CUBE_GUEST_TRACE' "$TMP_DIR/traces-guest.yaml"
[ "$(grep -c 'value: "http://obs-cube-component-otelcol:4317"' "$TMP_DIR/traces-guest.yaml")" -eq 2 ] || {
  echo "a component env that sets an OTLP endpoint must keep its direct export" >&2
  exit 1
}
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
