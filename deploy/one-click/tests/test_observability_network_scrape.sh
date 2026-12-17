#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# The bundled observability stack must collect Cubelet network metrics
# (/v1/metrics/network) alongside sandbox resource metrics: the
# bring-your-own-Prometheus job pair and the node Collector's scrape config.
# The network job uses a slower cadence (30s/10s) than the resource job (5s/3s).
# Config generation never touches the system. Probe cases use a fake curl.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
PROM_INSTALLER="${ONE_CLICK_DIR}/observability/prometheus/install.sh"
OTEL_INSTALLER="${ONE_CLICK_DIR}/observability/otelcol/install.sh"
OBS_INSTALLER="${ONE_CLICK_DIR}/observability/install.sh"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# Start every installer run from an empty environment and an empty one-click
# runtime file so host .one-click.env or caller env cannot leak across cases.
EMPTY_ENV_FILE="${TMP_DIR}/empty.one-click.env"
: > "${EMPTY_ENV_FILE}"
run_installer() {
  env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
    ONE_CLICK_RUNTIME_ENV_FILE="${EMPTY_ENV_FILE}" \
    CUBE_PROMETHEUS_LISTEN_ADDRESS="10.0.0.10:9092" \
    "$@"
}

job_field() {
  awk -v job="$2" -v field="$3" '
    $0 ~ "job_name: " { in_job = ($NF == job) }
    in_job && $1 == field":" { print $2; exit }
  ' "$1"
}

expect_cadence() {
  local file="$1" job="$2" interval="$3" timeout="$4" got
  got="$(job_field "${file}" "${job}" scrape_interval)"
  [[ "${got}" == "${interval}" ]] || fail "${file##*/}: ${job} scrape_interval=${got:-missing}, want ${interval}"
  got="$(job_field "${file}" "${job}" scrape_timeout)"
  [[ "${got}" == "${timeout}" ]] || fail "${file##*/}: ${job} scrape_timeout=${got:-missing}, want ${timeout}"
}

expect_valid_yaml() {
  if python3 -c 'import yaml' 2>/dev/null; then
    python3 -c 'import sys, yaml; yaml.safe_load(open(sys.argv[1]))' "$1" || fail "$1 is not valid YAML"
  fi
}

# Node-list path: both jobs, every listed node, comments skipped.
node_list="${TMP_DIR}/nodes.txt"
printf '192.0.2.10\n# a comment\n192.0.2.12\n' > "${node_list}"
run_installer CUBE_METRICS_NODE_LIST="${node_list}" \
  CUBE_METRICS_PROM_CONFIG="${TMP_DIR}/scrape-nodes.yml" \
  bash "${PROM_INSTALLER}" scrape-job >"${TMP_DIR}/scrape-nodes.out" 2>&1 || {
  cat "${TMP_DIR}/scrape-nodes.out" >&2; fail "node-list scrape-job failed"; }

for job in cubesandbox-resource cubesandbox-network cubesandbox-cubelet; do
  grep -Fq "job_name: ${job}" "${TMP_DIR}/scrape-nodes.yml" || fail "node-list scrape job file missing ${job}"
done
grep -Fq 'metrics_path: /v1/metrics/network' "${TMP_DIR}/scrape-nodes.yml" || fail "node-list scrape job file missing the network metrics path"
for node in 192.0.2.10 192.0.2.12; do
  [[ "$(grep -Fc "targets: [\"${node}:9998\"]" "${TMP_DIR}/scrape-nodes.yml")" -eq 3 ]] || fail "node ${node} must be scraped by resource, network, and cubelet jobs"
done
if grep -Fq 'a comment' "${TMP_DIR}/scrape-nodes.yml"; then
  fail "node-list comments leaked into the scrape config"
fi
expect_cadence "${TMP_DIR}/scrape-nodes.yml" cubesandbox-resource 15s 10s
expect_cadence "${TMP_DIR}/scrape-nodes.yml" cubesandbox-network 30s 10s
expect_cadence "${TMP_DIR}/scrape-nodes.yml" cubesandbox-cubelet 15s 5s
expect_valid_yaml "${TMP_DIR}/scrape-nodes.yml"
echo "OK bring-your-own-Prometheus node list scrapes resource, network, and cubelet endpoints"

# Single-node path (one-click env flow): Cubelet jobs plus control-plane components.
run_installer CUBE_SANDBOX_NODE_IP="192.0.2.11" \
  CUBE_METRICS_PROM_CONFIG="${TMP_DIR}/scrape-node.yml" \
  bash "${PROM_INSTALLER}" scrape-job >"${TMP_DIR}/scrape-node.out" 2>&1 || {
  cat "${TMP_DIR}/scrape-node.out" >&2; fail "single-node scrape-job failed"; }
grep -Fq 'metrics_path: /v1/metrics/network' "${TMP_DIR}/scrape-node.yml" || fail "single-node scrape job file missing the network metrics path"
grep -Fq 'job_name: cubesandbox-cubelet' "${TMP_DIR}/scrape-node.yml" || fail "single-node scrape job file missing cubesandbox-cubelet"
grep -Fq 'job_name: cubesandbox-components' "${TMP_DIR}/scrape-node.yml" || fail "single-node scrape job file missing cubesandbox-components"
grep -Fq 'targets: ["127.0.0.1:13000"]' "${TMP_DIR}/scrape-node.yml" || fail "loopback CubeAPI bind must emit 127.0.0.1:13000"
grep -Fq 'targets: ["127.0.0.1:18082"]' "${TMP_DIR}/scrape-node.yml" || fail "loopback CubeProxy bind must emit 127.0.0.1:18082"
grep -Fq 'targets: ["192.0.2.11:3010"]' "${TMP_DIR}/scrape-node.yml" || fail "wildcard CubeOps bind must emit node IP target"
[[ "$(grep -c 'job_name:' "${TMP_DIR}/scrape-node.yml")" -eq 4 ]] || fail "single-node scrape job file must contain resource, network, cubelet, and components jobs"
expect_cadence "${TMP_DIR}/scrape-node.yml" cubesandbox-resource 15s 10s
expect_cadence "${TMP_DIR}/scrape-node.yml" cubesandbox-network 30s 10s
expect_cadence "${TMP_DIR}/scrape-node.yml" cubesandbox-cubelet 15s 5s
expect_cadence "${TMP_DIR}/scrape-node.yml" cubesandbox-components 15s 5s
expect_valid_yaml "${TMP_DIR}/scrape-node.yml"
echo "OK bring-your-own-Prometheus single-node scrape covers Cubelet and control-plane components"

# The output file is installer-owned: a re-run regenerates the two built-in jobs
# and drops hand-added jobs (custom jobs belong in a separate file).
cp "${TMP_DIR}/scrape-node.yml" "${TMP_DIR}/scrape-node.expected.yml"
cat >> "${TMP_DIR}/scrape-node.yml" <<'EOF'
  - job_name: hand-added
    static_configs:
      - targets: ["192.0.2.99:9100"]
EOF
run_installer CUBE_SANDBOX_NODE_IP="192.0.2.11" \
  CUBE_METRICS_PROM_CONFIG="${TMP_DIR}/scrape-node.yml" \
  bash "${PROM_INSTALLER}" scrape-job >"${TMP_DIR}/scrape-node-rerun.out" 2>&1
diff -q "${TMP_DIR}/scrape-node.expected.yml" "${TMP_DIR}/scrape-node.yml" >/dev/null || \
  fail "scrape-job re-render must regenerate exactly the built-in jobs"
grep -Fq 'regenerated on every run' "${TMP_DIR}/scrape-node-rerun.out" || \
  fail "scrape-job must tell operators the file is regenerated"
echo "OK scrape-job output is installer-owned: built-in jobs regenerate, hand edits do not persist"

# Node Collector: the rendered config scrapes both endpoints with the same split.
run_installer CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
  CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/otelcol.yaml" \
  bash "${OTEL_INSTALLER}" render >"${TMP_DIR}/otelcol.out" 2>&1 || {
  cat "${TMP_DIR}/otelcol.out" >&2; fail "Collector render failed"; }
grep -Fq 'metrics_path: /v1/metrics/resource' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing the resource metrics path"
grep -Fq 'metrics_path: /v1/metrics/network' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing the network metrics path"
grep -Fq 'job_name: cubesandbox-cubelet' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing cubesandbox-cubelet"
grep -Fq 'job_name: cubesandbox-otelcol' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing cubesandbox-otelcol"
grep -Fq 'hostmetrics:' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing hostmetrics receiver"
expect_cadence "${TMP_DIR}/otelcol.yaml" cubesandbox-resource 15s 10s
expect_cadence "${TMP_DIR}/otelcol.yaml" cubesandbox-network 30s 10s
expect_cadence "${TMP_DIR}/otelcol.yaml" cubesandbox-cubelet 15s 5s
expect_cadence "${TMP_DIR}/otelcol.yaml" cubesandbox-otelcol 30s 5s
expect_valid_yaml "${TMP_DIR}/otelcol.yaml"
echo "OK node Collector scrapes resource, network, cubelet, otelcol, and hostmetrics"

# Network probes warn and continue. A fake curl keeps the host Cubelet out of the test.
probe_bin="${TMP_DIR}/bin"
mkdir -p "${probe_bin}"
cat > "${probe_bin}/curl" <<'EOF'
#!/usr/bin/env bash
out=""
url=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    --max-time|-w) shift 2 ;;
    http://*|https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
case "${url}" in
  */v1/metrics/resource) code="${CUBELET_RESOURCE_CODE:-200}"; body="${CUBELET_RESOURCE_BODY:-cubesandbox_node_sandbox_count 1}" ;;
  */v1/metrics/network) code="${CUBELET_NETWORK_CODE:-200}"; body="${CUBELET_NETWORK_BODY:-}" ;;
  *) exit 22 ;;
esac
[[ "${code}" == "000" ]] && exit 7
[[ -n "${out}" ]] && printf '%s\n' "${body}" > "${out}"
printf '%s' "${code}"
EOF
chmod 0755 "${probe_bin}/curl"

run_probes() {
  local resource_code="$1" resource_body="$2" network_code="$3" network_body="$4"
  shift 4
  env -i PATH="${probe_bin}:${PATH}" HOME="${HOME:-/tmp}" \
    ONE_CLICK_RUNTIME_ENV_FILE="${EMPTY_ENV_FILE}" \
    CUBELET_RESOURCE_CODE="${resource_code}" \
    CUBELET_RESOURCE_BODY="${resource_body}" \
    CUBELET_NETWORK_CODE="${network_code}" \
    CUBELET_NETWORK_BODY="${network_body}" \
    "$@"
}

expect_probe() {
  local name="$1" resource_code="$2" network_code="$3" network_body="$4" status_text="$5" collector_text="$6"
  local status_out="${TMP_DIR}/status-${name}.out" collector_out="${TMP_DIR}/collector-${name}.out"
  run_probes "${resource_code}" "cubesandbox_node_sandbox_count 1" "${network_code}" "${network_body}" \
    bash "${OBS_INSTALLER}" status >"${status_out}" 2>&1 || {
    cat "${status_out}" >&2; fail "status probe ${name} exited non-zero"; }
  grep -Fq "${status_text}" "${status_out}" || {
    cat "${status_out}" >&2; fail "status probe ${name} missing: ${status_text}"; }
  run_probes "${resource_code}" "cubesandbox_node_sandbox_count 1" "${network_code}" "${network_body}" \
    bash -c 'source "$1"; check_cubelet_metrics' _ "${OTEL_INSTALLER}" >"${collector_out}" 2>&1 || {
    cat "${collector_out}" >&2; fail "collector preflight ${name} must keep going when resource metrics are up"; }
  grep -Fq "${collector_text}" "${collector_out}" || {
    cat "${collector_out}" >&2; fail "collector probe ${name} missing: ${collector_text}"; }
}

expect_probe up0 200 200 'cubesandbox_network_exporter_up{source="cubevs"} 0' \
  "cubesandbox_network_exporter_up 0" "exporter_up 0"
expect_probe ok 200 200 'cubesandbox_network_exporter_up{source="cubevs"} 1' \
  "[OK]   Cubelet Network Metrics" "cubelet network metrics endpoint returned 200"
expect_probe noseries 200 200 'other_metric 1' \
  "without cubesandbox_network_exporter_up" "without cubesandbox_network_exporter_up"
expect_probe missing 200 404 '' \
  "HTTP 404" "returned 404"
expect_probe busy 200 503 '' \
  "HTTP 503" "returned 503"
expect_probe down 200 000 '' \
  "HTTP 000" "curl-failed"
run_probes 000 '' 000 '' bash "${OBS_INSTALLER}" status >"${TMP_DIR}/status-absent.out" 2>&1 || {
  cat "${TMP_DIR}/status-absent.out" >&2; fail "status exited non-zero when Cubelet is absent"; }
grep -Fq "[SKIP] Cubelet Network Metrics" "${TMP_DIR}/status-absent.out" || {
  cat "${TMP_DIR}/status-absent.out" >&2; fail "absent Cubelet must skip the network probe, not warn"; }
echo "OK network probes warn and continue; an absent Cubelet is a skip"

echo "PASS observability network-metrics wiring"
