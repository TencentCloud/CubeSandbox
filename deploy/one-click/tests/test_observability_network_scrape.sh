#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# The bundled observability stack must collect Cubelet network metrics
# (/v1/metrics/network) alongside the sandbox resource metrics: the
# bring-your-own-Prometheus job pair, and the node Collector's scrape config.
# The network job keeps its own, slower cadence (default 30s/10s) because the
# endpoint is higher-cardinality and serves at most two concurrent scrapes.
# These subcommands are pure config generation and never touch the system.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
PROM_INSTALLER="${ONE_CLICK_DIR}/observability/prometheus/install.sh"
OTEL_INSTALLER="${ONE_CLICK_DIR}/observability/otelcol/install.sh"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# Every installer run starts from an empty environment and an empty one-click
# runtime file, so values from the host's .one-click.env or the caller's shell
# cannot leak into (or between) the cases below.
EMPTY_ENV_FILE="${TMP_DIR}/empty.one-click.env"
: > "${EMPTY_ENV_FILE}"
run_installer() {
  env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
    ONE_CLICK_RUNTIME_ENV_FILE="${EMPTY_ENV_FILE}" \
    CUBE_PROMETHEUS_LISTEN_ADDRESS="10.0.0.10:9092" \
    "$@"
}

# job_field FILE JOB FIELD prints FIELD of the scrape job named JOB.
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

for job in cubesandbox-resource cubesandbox-network; do
  grep -Fq "job_name: ${job}" "${TMP_DIR}/scrape-nodes.yml" || fail "node-list scrape job file missing ${job}"
done
grep -Fq 'metrics_path: /v1/metrics/network' "${TMP_DIR}/scrape-nodes.yml" || fail "node-list scrape job file missing the network metrics path"
for node in 192.0.2.10 192.0.2.12; do
  [[ "$(grep -Fc "targets: [\"${node}:9998\"]" "${TMP_DIR}/scrape-nodes.yml")" -eq 2 ]] || fail "node ${node} must be scraped by both jobs"
done
if grep -Fq 'a comment' "${TMP_DIR}/scrape-nodes.yml"; then
  fail "node-list comments leaked into the scrape config"
fi
expect_cadence "${TMP_DIR}/scrape-nodes.yml" cubesandbox-resource 5s 3s
expect_cadence "${TMP_DIR}/scrape-nodes.yml" cubesandbox-network 30s 10s
expect_valid_yaml "${TMP_DIR}/scrape-nodes.yml"
echo "OK bring-your-own-Prometheus node list scrapes both endpoints; network at 30s/10s"

# Single-node path (the one-click env flow): same job pair and cadence.
run_installer CUBE_SANDBOX_NODE_IP="192.0.2.11" \
  CUBE_METRICS_PROM_CONFIG="${TMP_DIR}/scrape-node.yml" \
  bash "${PROM_INSTALLER}" scrape-job >"${TMP_DIR}/scrape-node.out" 2>&1 || {
  cat "${TMP_DIR}/scrape-node.out" >&2; fail "single-node scrape-job failed"; }
grep -Fq 'metrics_path: /v1/metrics/network' "${TMP_DIR}/scrape-node.yml" || fail "single-node scrape job file missing the network metrics path"
[[ "$(grep -c 'job_name:' "${TMP_DIR}/scrape-node.yml")" -eq 2 ]] || fail "single-node scrape job file must contain exactly the two Cubelet jobs"
expect_cadence "${TMP_DIR}/scrape-node.yml" cubesandbox-resource 5s 3s
expect_cadence "${TMP_DIR}/scrape-node.yml" cubesandbox-network 30s 10s
expect_valid_yaml "${TMP_DIR}/scrape-node.yml"
echo "OK bring-your-own-Prometheus single-node scrape covers both endpoints"

# The output file is installer-owned: a re-run regenerates exactly the two
# built-in jobs, so a hand-added job does not survive (operators keep custom
# jobs in their own file) and the network wiring never needs re-adding.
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

# The network cadence is tunable and validated.
run_installer CUBE_SANDBOX_NODE_IP="192.0.2.11" \
  CUBE_METRICS_NETWORK_SCRAPE_INTERVAL=1m CUBE_METRICS_NETWORK_SCRAPE_TIMEOUT=20s \
  CUBE_METRICS_PROM_CONFIG="${TMP_DIR}/scrape-custom.yml" \
  bash "${PROM_INSTALLER}" scrape-job >"${TMP_DIR}/scrape-custom.out" 2>&1
expect_cadence "${TMP_DIR}/scrape-custom.yml" cubesandbox-network 1m 20s
expect_cadence "${TMP_DIR}/scrape-custom.yml" cubesandbox-resource 5s 3s
for bad in "CUBE_METRICS_NETWORK_SCRAPE_INTERVAL=30" "CUBE_METRICS_NETWORK_SCRAPE_INTERVAL=0s" \
           "CUBE_METRICS_NETWORK_SCRAPE_TIMEOUT=10s;x" "CUBE_METRICS_NETWORK_SCRAPE_INTERVAL=10s"; do
  extra=("${bad}")
  [[ "${bad}" == *INTERVAL=10s ]] && extra+=(CUBE_METRICS_NETWORK_SCRAPE_TIMEOUT=30s)
  if run_installer CUBE_SANDBOX_NODE_IP="192.0.2.11" "${extra[@]}" \
      CUBE_METRICS_PROM_CONFIG="${TMP_DIR}/scrape-bad.yml" \
      bash "${PROM_INSTALLER}" scrape-job >"${TMP_DIR}/scrape-bad.out" 2>&1; then
    fail "scrape-job accepted invalid network cadence: ${extra[*]}"
  fi
done
[[ ! -e "${TMP_DIR}/scrape-bad.yml" ]] || fail "rejected scrape-job runs must not write output"
echo "OK network cadence is configurable and invalid values are rejected"

# Node Collector: the rendered config scrapes both endpoints with the same
# cadence split, and validates the same knobs.
render_otel() {
  run_installer CUBE_SANDBOX_NODE_IP=127.0.0.1 \
    CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
    "$@" bash "${OTEL_INSTALLER}" render
}
render_otel CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/otelcol.yaml" >"${TMP_DIR}/otelcol.out" 2>&1 || {
  cat "${TMP_DIR}/otelcol.out" >&2; fail "Collector render failed"; }
grep -Fq 'metrics_path: /v1/metrics/resource' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing the resource metrics path"
grep -Fq 'metrics_path: /v1/metrics/network' "${TMP_DIR}/otelcol.yaml" || fail "Collector config missing the network metrics path"
expect_cadence "${TMP_DIR}/otelcol.yaml" cubesandbox-resource 5s 3s
expect_cadence "${TMP_DIR}/otelcol.yaml" cubesandbox-network 30s 10s
expect_valid_yaml "${TMP_DIR}/otelcol.yaml"

render_otel CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/otelcol-custom.yaml" \
  CUBE_METRICS_NETWORK_SCRAPE_INTERVAL=45s CUBE_METRICS_NETWORK_SCRAPE_TIMEOUT=15s >/dev/null 2>&1
expect_cadence "${TMP_DIR}/otelcol-custom.yaml" cubesandbox-network 45s 15s
if render_otel CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/otelcol-bad.yaml" \
    CUBE_METRICS_NETWORK_SCRAPE_INTERVAL=10s CUBE_METRICS_NETWORK_SCRAPE_TIMEOUT=30s >/dev/null 2>&1; then
  fail "Collector render accepted a network scrape timeout longer than the interval"
fi
echo "OK node Collector scrapes both endpoints; network cadence configurable and validated"

echo "PASS observability network-metrics wiring"
