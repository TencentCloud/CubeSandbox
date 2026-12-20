#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
OBS_INSTALLER="${ONE_CLICK_DIR}/observability/install.sh"
OTEL_INSTALLER="${ONE_CLICK_DIR}/observability/otelcol/install.sh"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

help_output="$(bash "${OBS_INSTALLER}" --help 2>&1)"
if grep -Eq '^[[:space:]]+terraform([[:space:]]|$)' <<<"${help_output}"; then
  fail "Terraform must not be listed as an observability installer command"
fi
if bash "${OBS_INSTALLER}" terraform >"${TMP_DIR}/terraform.out" 2>&1; then
  fail "Terraform observability command must be rejected"
fi
grep -Fq 'unknown command: terraform' "${TMP_DIR}/terraform.out" || \
  fail "Terraform observability command did not report unsupported command"

echo "OK observability install scope excludes Terraform"

# Observability ships exactly two install paths: one-click/systemd and Helm.
REPO_ROOT="$(cd "${ONE_CLICK_DIR}/../.." && pwd)"
if [[ -e "${REPO_ROOT}/deploy/kubernetes/observability" ]]; then
  fail "deploy/kubernetes/observability must stay removed; Helm is the Kubernetes install path"
fi
scan_roots=(
  "${REPO_ROOT}/docs"
  "${REPO_ROOT}/deploy"
  "${REPO_ROOT}/CubeObservability"
)
# CI workflows live in a nested checkout; include them so stale references to the
# removed installer cannot survive here while breaking the pipeline.
for workflow_dir in "${REPO_ROOT}/.github" "${REPO_ROOT}/CubeSandbox/.github"; do
  [[ -d "${workflow_dir}" ]] && scan_roots+=("${workflow_dir}")
done
if grep -rln --exclude="$(basename "${BASH_SOURCE[0]}")" 'deploy/kubernetes/observability' \
  "${scan_roots[@]}" 2>/dev/null; then
  fail "the standalone Kubernetes observability installer is still referenced"
fi
echo "OK observability install paths are one-click/systemd and Helm only"

grafana_output="${TMP_DIR}/grafana-config"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${grafana_output}" \
  bash "${ONE_CLICK_DIR}/observability/grafana/install.sh" render \
  >"${TMP_DIR}/grafana-default.out" 2>&1 || \
  fail "Grafana render must auto-generate an admin password when unset"
[[ -s "${grafana_output}/admin_password" && $(wc -c < "${grafana_output}/admin_password") -ge 32 ]] || \
  fail "auto-generated Grafana admin password must be at least 32 characters"
if grep -Eq 'type: (loki|elasticsearch)' "${grafana_output}/provisioning/datasources/cubesandbox.yaml"; then
  fail "logs datasource must be omitted by default when logs are disabled"
fi
if [[ -e "${grafana_output}/dashboards/cubesandbox-logs.json" ]]; then
  fail "logs dashboard must be omitted by default when logs are disabled"
fi
grep -Fq 'timeInterval: "15s"' "${grafana_output}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Prometheus datasource timeInterval must match 15s scrape cadence"

if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD=short \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${grafana_output}" \
  bash "${ONE_CLICK_DIR}/observability/grafana/install.sh" render \
  >"${TMP_DIR}/grafana-short.out" 2>&1; then
  fail "Grafana render must reject short admin passwords"
fi

if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_LOGS_ENABLED=1 \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${grafana_output}" \
  bash "${ONE_CLICK_DIR}/observability/grafana/install.sh" render \
  >"${TMP_DIR}/grafana-strong.out" 2>&1; then
  :
else
  fail "Grafana render rejected a 16+ character password"
fi
grep -Fq 'type: loki' "${grafana_output}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Loki datasource must be provisioned when CUBE_LOGS_ENABLED=1"
[[ -s "${grafana_output}/dashboards/cubesandbox-logs.json" ]] || \
  fail "logs dashboard must be provisioned when CUBE_LOGS_ENABLED=1"
if mode="$(stat -c '%a' "${grafana_output}/grafana.ini" 2>/dev/null)"; then
  :
else
  mode="$(stat -f '%Lp' "${grafana_output}/grafana.ini")"
fi
[[ "${mode}" == "600" ]] || fail "rendered Grafana config mode is ${mode}, expected 600"
echo "OK Grafana auto-generates strong password, rejects weak ones, and makes logs opt-in"
for dashboard in cubesandbox-cluster cubesandbox-node cubesandbox-sandbox cubesandbox-components cubesandbox-network; do
  [[ -s "${grafana_output}/dashboards/${dashboard}.json" ]] || fail "missing provisioned ${dashboard}"
done
[[ ! -e "${grafana_output}/dashboards/cubesandbox-host-sandbox.json" ]] || fail "legacy metrics dashboard was retained"
echo "OK cluster, node, sandbox, component, and network metrics dashboards are provisioned"

# INI treats unquoted '#'/';' as inline comments; an emptied admin_password
# silently falls back to Grafana's default "admin". The password must reach
# Grafana byte-for-byte through $__file{} and never appear in grafana.ini.
for password in '#leading-hash-password-123' ';leading-semicolon-pass-123' \
  'middle#hash;semicolon-pass' 'quote"single'"'"'back\slash$HOME${X}'; do
  out="${TMP_DIR}/grafana-special"
  rm -rf "${out}"
  env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
    CUBE_GRAFANA_ADMIN_PASSWORD="${password}" \
    CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${out}" \
    bash "${ONE_CLICK_DIR}/observability/grafana/install.sh" render >/dev/null 2>&1 || \
    fail "Grafana render rejected a valid password containing special characters"
  if grep -Fq -- "${password}" "${out}/grafana.ini"; then
    fail "Grafana admin password must not be written into grafana.ini"
  fi
  grep -Fxq "admin_password = \$__file{${out}/admin_password}" "${out}/grafana.ini" || \
    fail "grafana.ini must read the admin password through \$__file{}"
  [[ "$(cat "${out}/admin_password"; printf x)" == "${password}x" ]] || \
    fail "Grafana admin password file does not match the configured password byte-for-byte"
  if mode="$(stat -c '%a' "${out}/admin_password" 2>/dev/null)"; then :; else
    mode="$(stat -f '%Lp' "${out}/admin_password")"
  fi
  [[ "${mode}" == "600" ]] || fail "Grafana admin password file mode is ${mode}, expected 600"
done
if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD=' padded-password-12345 ' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${TMP_DIR}/grafana-padded" \
  bash "${ONE_CLICK_DIR}/observability/grafana/install.sh" render >/dev/null 2>&1; then
  fail "Grafana render must reject passwords with surrounding whitespace (\$__file{} trims them)"
fi
echo "OK Grafana admin passwords with INI-special characters are preserved"

# /etc/cube-sandbox is shared by services running as different users. No
# installer may use it as its own (restricted) config dir, and any installer
# that touches it must keep it 0755.
for installer in "${ONE_CLICK_DIR}"/observability/*/install.sh; do
  if grep -Eq '^CONFIG_DIR="/etc/cube-sandbox/?"$' "${installer}"; then
    fail "${installer#"${ONE_CLICK_DIR}/"} must keep its config under /etc/cube-sandbox/<component>"
  fi
  if grep -E 'install -d|chmod|chown' "${installer}" |
     grep -E 'SHARED_CONFIG_ROOT|dirname "\$\{CONFIG_DIR\}"' |
     grep -Ev 'install -d -m 0755 -o root -g root'; then
    fail "${installer#"${ONE_CLICK_DIR}/"} must keep /etc/cube-sandbox at 0755 root:root"
  fi
done
echo "OK shared /etc/cube-sandbox stays traversable for every service user"

rw_dir="${TMP_DIR}/remote-write-only"
mkdir -p "${rw_dir}"
(
  cd "${rw_dir}"
  env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
    CUBE_SANDBOX_NODE_IP=127.0.0.1 \
    CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
    CUBE_METRICS_REMOTE_WRITE_URL=http://127.0.0.1:9092/api/v1/write \
    bash "${OBS_INSTALLER}" render all >"${TMP_DIR}/remote-write.out" 2>&1
) || fail "render all with only CUBE_METRICS_REMOTE_WRITE_URL must not report mutually exclusive endpoints"
grep -Fq 'prometheus_remote_write:' "${rw_dir}/cubesandbox-otelcol.yaml" || \
  fail "remote-write-only render did not configure the Remote Write exporter"
if grep -Fq 'otlp_http/metrics' "${rw_dir}/cubesandbox-otelcol.yaml"; then
  fail "remote-write-only render must not also add the default OTLP metrics exporter"
fi
echo "OK remote-write-only metrics do not inherit the default OTLP endpoint"

output="${TMP_DIR}/otel config.yaml"
printf 'previous config\n' > "${output}"
chmod 0644 "${output}"
env -i \
  PATH="${PATH}" \
  HOME="${HOME:-/tmp}" \
  CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_OTEL_CONFIG_OUTPUT="${output}" \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
  CUBE_METRICS_AUTHORIZATION='Bearer test-secret' \
  CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:3100/otlp \
  bash "${OTEL_INSTALLER}" render >/dev/null 2>&1

if mode="$(stat -c '%a' "${output}" 2>/dev/null)"; then
  :
else
  mode="$(stat -f '%Lp' "${output}")"
fi
[[ "${mode}" == "600" ]] || fail "rendered Collector config mode is ${mode}, expected 600"
grep -Fq 'Bearer test-secret' "${output}" || fail "rendered config omitted test auth header"
echo "OK rendered Collector credentials are written with mode 0600"

render_components() {
  env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
    ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
    CUBE_SANDBOX_NODE_IP=127.0.0.1 \
    CUBE_SYSTEMD_UNIT_DIR="${units}" \
    CUBE_OTEL_CONFIG_OUTPUT="$1" \
    CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
    CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:3100/otlp \
    "${@:2}" bash "${OTEL_INSTALLER}" render >/dev/null 2>&1
}
units="${TMP_DIR}/units"
mkdir -p "${units}"
touch "${units}/cube-sandbox-cubemaster.service" "${units}/cube-sandbox-cube-proxy.service"
default_out="${TMP_DIR}/components-default.yaml"
render_components "${default_out}" || fail "default component render failed"
grep -Fq 'job_name: cubesandbox-components' "${default_out}" || fail "component metrics must be on by default"
grep -Fq '"127.0.0.1:8089"' "${default_out}" || fail "installed CubeMaster is not scraped"
if grep -Fq '"127.0.0.1:8090"' "${default_out}"; then
  fail "CubeTemplateCenter without a unit on this node must not be scraped"
fi
grep -Fq '"127.0.0.1:18082"' "${default_out}" || \
  fail "CubeProxy metrics must be scraped by default when its unit exists"
if grep -Fq 'filelog/component_' "${default_out}"; then
  fail "component logs must be opt-in"
fi
render_components "${TMP_DIR}/proxy-off.yaml" CUBE_PROXY_METRICS_ENABLE=0 || fail "proxy-off render failed"
if grep -Fq '18082' "${TMP_DIR}/proxy-off.yaml"; then
  fail "CubeProxy must not be scraped when CUBE_PROXY_METRICS_ENABLE=0"
fi
render_components "${TMP_DIR}/components-on.yaml" \
  CUBE_LOGS_COMPONENTS_ENABLED=1 || fail "component logs render failed"
grep -Fq '"127.0.0.1:18082"' "${TMP_DIR}/components-on.yaml" || fail "enabled CubeProxy metrics are not scraped"
for path in \
  '/data/log/CubeMaster/*.log' \
  '/data/log/CubeTemplateCenter/*.log' \
  '/data/log/Cubelet/*.log' \
  '/data/log/CubeAPI/*.log' \
  '/data/log/CubeOps/*.log' \
  '/data/log/cube-proxy/*.log' \
  '/data/log/CubeShim/*.log' \
  '/data/log/CubeVmm/*.log' \
  '/data/log/cube-egress/access.jsonl' \
  '/data/log/cubestor/*.log' \
  '/data/log/cubecow/*.log' \
  '/data/log/rcow/*.log' \
  '/data/log/template/*/stdout'; do
  grep -Fq "${path}" "${TMP_DIR}/components-on.yaml" || fail "component logs missing ${path}"
done
grep -Fq 'logs/components:' "${TMP_DIR}/components-on.yaml" || fail "component logs pipeline missing"
render_components "${TMP_DIR}/components-on-compat.yaml" \
  CUBE_LOGS_COMPONENTS_ENABLED=true || fail "legacy true value for component logs failed"
grep -Fq 'logs/components:' "${TMP_DIR}/components-on-compat.yaml" || fail "legacy true value did not enable component logs"
render_components "${TMP_DIR}/components-off.yaml" CUBE_METRICS_COMPONENTS_ENABLED=0 || fail "metrics-off render failed"
if grep -Fq 'cubesandbox-components' "${TMP_DIR}/components-off.yaml"; then
  fail "CUBE_METRICS_COMPONENTS_ENABLED=0 still scrapes components"
fi
render_components "${TMP_DIR}/components-off-compat.yaml" CUBE_METRICS_COMPONENTS_ENABLED=false || fail "legacy false value failed"
if grep -Fq 'cubesandbox-components' "${TMP_DIR}/components-off-compat.yaml"; then
  fail "CUBE_METRICS_COMPONENTS_ENABLED=false still scrapes components"
fi
if render_components "${TMP_DIR}/bad.yaml" CUBE_LOGS_COMPONENTS_ENABLED=yes; then
  fail "non-boolean component switches must be rejected"
fi
full_units="${TMP_DIR}/full-units"
mkdir -p "${full_units}"
touch \
  "${full_units}/cube-sandbox-cubemaster.service" \
  "${full_units}/cube-sandbox-cube-templatecenter.service" \
  "${full_units}/cube-sandbox-cube-proxy.service" \
  "${full_units}/cube-sandbox-cubelet.service" \
  "${full_units}/cube-sandbox-cube-api.service" \
  "${full_units}/cube-sandbox-cubeops.service" \
  "${full_units}/cube-sandbox-cube-egress.service" \
  "${full_units}/cube-sandbox-cubestor.service"
control_full_out="${TMP_DIR}/components-control-full.yaml"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=control \
  ONE_CLICK_ENABLE_CUBESTOR=1 \
  CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_SYSTEMD_UNIT_DIR="${full_units}" \
  CUBE_OTEL_CONFIG_OUTPUT="${control_full_out}" \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
  bash "${OTEL_INSTALLER}" render >/dev/null 2>&1 || fail "control full component render failed"
for target in '"127.0.0.1:8089"' '"127.0.0.1:8090"' '"127.0.0.1:13000"' '"127.0.0.1:3010"' '"127.0.0.1:18082"' '"127.0.0.1:9091"' '"127.0.0.1:19092"'; do
  grep -Fq "${target}" "${control_full_out}" || fail "control full render missing ${target}"
done
compute_out="${TMP_DIR}/components-compute.yaml"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=compute \
  CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_SYSTEMD_UNIT_DIR="${full_units}" \
  CUBE_OTEL_CONFIG_OUTPUT="${compute_out}" \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
  CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:3100/otlp \
  CUBE_PROXY_METRICS_ENABLE=1 \
  bash "${OTEL_INSTALLER}" render >/dev/null 2>&1 || fail "compute-node component render failed"
for ctrl_port in ':8089' ':8090' ':13000' ':3010' ':18082' ':19092'; do
  if grep -Fq "${ctrl_port}" "${compute_out}"; then
    fail "compute node must not scrape ${ctrl_port} when control-only or cubestor disabled"
  fi
done
grep -Fq '"127.0.0.1:9091"' "${compute_out}" || fail "compute node must scrape cube-egress loopback metrics"

# Explicit CUBE_LOGS_ENABLED=0 must suppress log pipelines even when an external
# endpoint is still present in .one-click.env.
logs_off_env="${TMP_DIR}/logs-off.env"
cat > "${logs_off_env}" <<'EOF'
CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://10.0.0.10:3100/otlp
EOF
logs_off_out="${TMP_DIR}/otel-logs-off.yaml"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${logs_off_env}" \
  CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_SYSTEMD_UNIT_DIR="${TMP_DIR}/no-units" \
  CUBE_OTEL_CONFIG_OUTPUT="${logs_off_out}" \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://127.0.0.1:9092/api/v1/otlp \
  CUBE_LOGS_ENABLED=0 \
  bash "${OTEL_INSTALLER}" render >/dev/null 2>&1 || fail "logs-off render failed"
if grep -Fq 'otlp_http/logs' "${logs_off_out}" || grep -Fq 'filelog/' "${logs_off_out}"; then
  fail "CUBE_LOGS_ENABLED=0 must disable log pipelines even with persisted endpoints"
fi

# Prometheus default listen address binds private CUBE_SANDBOX_NODE_IP:9092
# (so multi-node control installs work under role=auto) and falls back to
# 127.0.0.1:9092 when CUBE_SANDBOX_NODE_IP is unset or a public IP.
OBS_COMMON="${REPO_ROOT}/deploy/one-click/observability/common.sh"
PROM_INSTALLER="${REPO_ROOT}/deploy/one-click/observability/prometheus/install.sh"
assert_prom_listen() {
  local expected="$1"
  shift
  local actual
  actual="$(env -i PATH="${PATH}" "$@" bash -c 'source "$1"; obs_prometheus_listen_address' _ "${OBS_COMMON}")"
  [[ "${actual}" == "${expected}" ]] || fail "expected prometheus listen ${expected}, got ${actual} (env: $*)"
}
assert_prom_listen "10.0.0.10:9092" ONE_CLICK_OBSERVABILITY_ROLE=auto CUBE_SANDBOX_NODE_IP=10.0.0.10
assert_prom_listen "172.16.5.4:9092" CUBE_SANDBOX_NODE_IP=172.16.5.4
assert_prom_listen "192.168.1.20:9092" CUBE_SANDBOX_NODE_IP=192.168.1.20
assert_prom_listen "100.64.0.10:9092" CUBE_SANDBOX_NODE_IP=100.64.0.10
assert_prom_listen "127.0.0.1:9092" CUBE_SANDBOX_NODE_IP=198.51.100.10
assert_prom_listen "127.0.0.1:9092" CUBE_SANDBOX_NODE_IP=172.32.0.1
assert_prom_listen "127.0.0.1:9092" CUBE_SANDBOX_NODE_IP=010.008.0.1
assert_prom_listen "127.0.0.1:9092"
assert_prom_listen "127.0.0.1:19092" CUBE_SANDBOX_NODE_IP=10.0.0.10 CUBE_PROMETHEUS_LISTEN_ADDRESS=127.0.0.1:19092

prom_env_file="${TMP_DIR}/prom-public.env"
cat > "${prom_env_file}" <<'EOF'
CUBE_SANDBOX_NODE_IP=198.51.100.10
CUBE_PROMETHEUS_CONFIG_OUTPUT=/tmp/should-not-win.yml
EOF
prom_render_log="${TMP_DIR}/prom-render.log"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_PROMETHEUS_CONFIG_OUTPUT="${TMP_DIR}/prom.yml" \
  bash "${PROM_INSTALLER}" render 2>"${prom_render_log}" || fail "prometheus render with public node IP failed"
[[ -f "${TMP_DIR}/prom.yml" ]] || fail "caller CUBE_PROMETHEUS_CONFIG_OUTPUT must win over .one-click.env"
grep -Fq 'binding Prometheus to 127.0.0.1:9092' "${prom_render_log}" || \
  fail "prometheus render must note loopback fallback for non-private CUBE_SANDBOX_NODE_IP"
grep -Fq 'rule_files:' "${TMP_DIR}/prom.yml" || \
  fail "prometheus render must include rule_files by default"
grep -Fq '/etc/cube-sandbox/prometheus/rules/*.yml' "${TMP_DIR}/prom.yml" || \
  fail "prometheus render must point rule_files to /etc/cube-sandbox/prometheus/rules/*.yml"
if grep -Fq 'alerting:' "${TMP_DIR}/prom.yml"; then
  fail "prometheus render must omit alerting when CUBE_ALERTMANAGER_URL is unset"
fi

env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_ALERTS_ENABLED=0 \
  CUBE_PROMETHEUS_CONFIG_OUTPUT="${TMP_DIR}/prom-no-alerts.yml" \
  bash "${PROM_INSTALLER}" render 2>/dev/null || fail "prometheus render with CUBE_ALERTS_ENABLED=0 failed"
grep -Fq 'rule_files:' "${TMP_DIR}/prom-no-alerts.yml" || \
  fail "prometheus render must retain rule_files for custom rules when CUBE_ALERTS_ENABLED=0"

env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_ALERTMANAGER_URL="https://am.example.com:9093/alertmanager/" \
  CUBE_PROMETHEUS_CONFIG_OUTPUT="${TMP_DIR}/prom-am.yml" \
  bash "${PROM_INSTALLER}" render 2>/dev/null || fail "prometheus render with CUBE_ALERTMANAGER_URL failed"
grep -Fq 'scheme: https' "${TMP_DIR}/prom-am.yml" || fail "alertmanager scheme missing"
grep -Fq 'path_prefix: "/alertmanager"' "${TMP_DIR}/prom-am.yml" || fail "alertmanager path_prefix missing"
grep -Fq -- '- "am.example.com:9093"' "${TMP_DIR}/prom-am.yml" || fail "alertmanager target missing"

if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_ALERTMANAGER_URL="ftp://invalid:9093" \
  CUBE_PROMETHEUS_CONFIG_OUTPUT="${TMP_DIR}/prom-bad-am.yml" \
  bash "${PROM_INSTALLER}" render 2>/dev/null; then
  fail "prometheus render must reject non-http(s) CUBE_ALERTMANAGER_URL"
fi

AM_INSTALLER="${REPO_ROOT}/deploy/one-click/observability/alertmanager/install.sh"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_ALERTMANAGER_CONFIG_OUTPUT="${TMP_DIR}/am-default.yml" \
  bash "${AM_INSTALLER}" render 2>/dev/null || fail "alertmanager default render failed"
grep -Fq "receiver: 'default'" "${TMP_DIR}/am-default.yml" || fail "alertmanager default receiver missing"
if grep -Fq 'webhook_configs:' "${TMP_DIR}/am-default.yml"; then
  fail "alertmanager default render must omit webhook_configs when CUBE_ALERT_WEBHOOK_URL is unset"
fi

env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_ALERT_WEBHOOK_URL="https://hooks.example.com/cube" \
  CUBE_ALERTMANAGER_CONFIG_OUTPUT="${TMP_DIR}/am-webhook.yml" \
  bash "${AM_INSTALLER}" render 2>/dev/null || fail "alertmanager webhook render failed"
grep -Fq 'webhook_configs:' "${TMP_DIR}/am-webhook.yml" || fail "alertmanager webhook_configs missing"
grep -Fq '"https://hooks.example.com/cube"' "${TMP_DIR}/am-webhook.yml" || fail "alertmanager webhook url missing"

if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE="${prom_env_file}" \
  CUBE_ALERT_WEBHOOK_URL="ftp://invalid/hook" \
  CUBE_ALERTMANAGER_CONFIG_OUTPUT="${TMP_DIR}/am-bad.yml" \
  bash "${AM_INSTALLER}" render 2>/dev/null; then
  fail "alertmanager render must reject non-http(s) CUBE_ALERT_WEBHOOK_URL"
fi

env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD="StrongPassword123456" \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${TMP_DIR}/grafana-am" \
  CUBE_ALERTMANAGER_URL="http://127.0.0.1:9093" \
  bash "${ONE_CLICK_DIR}/observability/grafana/install.sh" render 2>/dev/null || fail "grafana render with Alertmanager failed"
grep -Fq 'type: alertmanager' "${TMP_DIR}/grafana-am/provisioning/datasources/cubesandbox.yaml" || \
  fail "grafana render must provision Alertmanager datasource when CUBE_ALERTMANAGER_URL is set"

grep -Fq 'cube-sandbox-alertmanager.service' "${REPO_ROOT}/deploy/one-click/down.sh" || \
  fail "down.sh must stop cube-sandbox-alertmanager.service"

# Grafana datasource URLs alone must not flip obs_logs_enabled on (so
# observability/install.sh does not deploy a log backend unexpectedly).
if env -i PATH="${PATH}" CUBE_GRAFANA_LOKI_URL=http://loki:3100 \
  bash -c 'source "$1"; obs_logs_enabled' _ "${OBS_COMMON}"; then
  fail "CUBE_GRAFANA_LOKI_URL alone must not enable obs_logs_enabled"
fi

# Grafana dashboards subcommand must fail clearly without auth rather than
# generating an unsaved random password, and must accept GRAFANA_API_KEY
# without requiring CUBE_GRAFANA_ADMIN_PASSWORD.
GRAFANA_INSTALLER="${REPO_ROOT}/deploy/one-click/observability/grafana/install.sh"
graf_dash_err="${TMP_DIR}/graf-dash.err"
if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_CONFIG_DIR="${TMP_DIR}/no-grafana-dir" \
  bash "${GRAFANA_INSTALLER}" dashboards 2>"${graf_dash_err}"; then
  fail "grafana dashboards must fail when no auth is provided"
fi
grep -Fq 'set GRAFANA_API_KEY, GRAFANA_PASSWORD_AUTH, or CUBE_GRAFANA_ADMIN_PASSWORD' "${graf_dash_err}" || \
  fail "grafana dashboards missing clear auth error"
if grep -Fq 'generated random Grafana admin password' "${graf_dash_err}"; then
  fail "grafana dashboards must not generate an unsaved random password"
fi

graf_key_err="${TMP_DIR}/graf-key.err"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_CONFIG_DIR="${TMP_DIR}/no-grafana-dir" \
  GRAFANA_API_KEY="glsa_dummy_token_for_config_check" \
  GRAFANA_URL="http://127.0.0.1:1" \
  bash "${GRAFANA_INSTALLER}" dashboards 2>"${graf_key_err}" || true
if grep -Fq 'CUBE_GRAFANA_ADMIN_PASSWORD' "${graf_key_err}"; then
  fail "grafana dashboards with GRAFANA_API_KEY must not require CUBE_GRAFANA_ADMIN_PASSWORD"
fi

echo "OK component metrics follow deploy role and installed units, and component logs are opt-in"

if grep -Fq 'otlp/traces' "${default_out}"; then
  fail "traces must be opt-in"
fi
render_components "${TMP_DIR}/traces.yaml" CUBE_TRACES_ENABLED=1 \
  CUBE_TRACES_OTLP_ENDPOINT=http://10.0.0.5:4417 || fail "traces render failed"
grep -Fq 'endpoint: 127.0.0.1:4317' "${TMP_DIR}/traces.yaml" || fail "traces gRPC receiver must listen on loopback"
grep -Fq 'endpoint: 127.0.0.1:4318' "${TMP_DIR}/traces.yaml" || fail "traces HTTP receiver must listen on loopback for CubeProxy"
grep -Fq 'endpoint: "http://10.0.0.5:4417"' "${TMP_DIR}/traces.yaml" || fail "traces exporter endpoint missing"
grep -Fq 'insecure: true' "${TMP_DIR}/traces.yaml" || fail "an http:// traces endpoint must disable TLS"
grep -Fq 'exporters: [otlp/traces, spanmetrics]' "${TMP_DIR}/traces.yaml" || fail "span metrics must feed the metrics exporter"
if render_components "${TMP_DIR}/traces-missing.yaml" CUBE_TRACES_ENABLED=1; then
  fail "traces without an endpoint must be rejected"
fi
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_TRACES_ENABLED=1 CUBE_TRACES_OTLP_ENDPOINT=http://10.0.0.5:4417 \
  CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/traces-only.yaml" \
  bash "${OTEL_INSTALLER}" render >/dev/null 2>&1 || fail "traces-only render failed"
grep -Fq 'exporters: [otlp/traces]' "${TMP_DIR}/traces-only.yaml" || fail "traces-only pipeline must omit spanmetrics"
if command -v otelcol-contrib >/dev/null 2>&1; then
  otelcol-contrib validate --config="file:${TMP_DIR}/traces.yaml" >/dev/null || fail "traces Collector config is invalid"
  otelcol-contrib validate --config="file:${TMP_DIR}/traces-only.yaml" >/dev/null || fail "traces-only Collector config is invalid"
fi

traces_all="${TMP_DIR}/traces-all"
mkdir -p "${traces_all}"
(
  cd "${traces_all}"
  env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
    ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
    CUBE_SANDBOX_NODE_IP=127.0.0.1 \
    CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
    CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${traces_all}/grafana" \
    CUBE_TRACES_ENABLED=1 CUBE_TEMPO_RETENTION_PERIOD=2d \
    bash "${OBS_INSTALLER}" render all >"${TMP_DIR}/traces-all.out" 2>&1
) || fail "render all with traces failed"
grep -Fq 'endpoint: "http://127.0.0.1:4417"' "${traces_all}/cubesandbox-otelcol.yaml" || \
  fail "all-in-one traces must default to the bundled Tempo"
grep -Fq 'block_retention: 48h' "${traces_all}/cubesandbox-tempo.yaml" || fail "Tempo retention must convert days to hours"
grep -Fq 'endpoint: 127.0.0.1:4417' "${traces_all}/cubesandbox-tempo.yaml" || fail "Tempo OTLP receiver must bind loopback by default when node IP is loopback"
grep -Fq 'type: tempo' "${traces_all}/grafana/provisioning/datasources/cubesandbox.yaml" || fail "Tempo datasource missing"
[[ -s "${traces_all}/grafana/dashboards/cubesandbox-traces.json" ]] || fail "traces dashboard missing"
if grep -Fq 'type: tempo' "${grafana_output}/provisioning/datasources/cubesandbox.yaml" ||
   [[ -e "${grafana_output}/dashboards/cubesandbox-traces.json" ]]; then
  fail "Grafana must not provision Tempo or the traces dashboard with traces off"
fi

# External trace receiver without CUBE_GRAFANA_TEMPO_URL must not provision a
# broken traces dashboard without its Tempo datasource; standalone grafana
# render with bundled Tempo must default CUBE_GRAFANA_TEMPO_URL and ship both.
graf_ext="${TMP_DIR}/grafana-traces-ext"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${graf_ext}" \
  CUBE_TRACES_ENABLED=1 \
  CUBE_TRACES_OTLP_ENDPOINT=http://10.0.0.99:4317 \
  bash "${GRAFANA_INSTALLER}" render >/dev/null 2>&1 || fail "grafana render with external trace receiver failed"
if grep -Fq 'type: tempo' "${graf_ext}/provisioning/datasources/cubesandbox.yaml" ||
   [[ -e "${graf_ext}/dashboards/cubesandbox-traces.json" ]]; then
  fail "external trace receiver without CUBE_GRAFANA_TEMPO_URL must not provision Tempo datasource or traces dashboard"
fi
graf_standalone="${TMP_DIR}/grafana-traces-standalone"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${graf_standalone}" \
  CUBE_TRACES_ENABLED=1 \
  bash "${GRAFANA_INSTALLER}" render >/dev/null 2>&1 || fail "standalone grafana render with traces failed"
grep -Fq 'type: tempo' "${graf_standalone}/provisioning/datasources/cubesandbox.yaml" || \
  fail "standalone grafana render with traces must default Tempo datasource"
[[ -s "${graf_standalone}/dashboards/cubesandbox-traces.json" ]] || \
  fail "standalone grafana render with traces must provision traces dashboard"
if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${TMP_DIR}/grafana-bad-traces" \
  CUBE_TRACES_ENABLED=yes \
  bash "${GRAFANA_INSTALLER}" render >/dev/null 2>&1; then
  fail "grafana render must reject non-boolean CUBE_TRACES_ENABLED"
fi
graf_traces_off="${TMP_DIR}/grafana-traces-off-with-url"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${graf_traces_off}" \
  CUBE_TRACES_ENABLED=0 \
  CUBE_GRAFANA_TEMPO_URL=http://10.0.0.10:3200 \
  bash "${GRAFANA_INSTALLER}" render >/dev/null 2>&1 || fail "grafana render with traces off and stale tempo URL failed"
if grep -Fq 'type: tempo' "${graf_traces_off}/provisioning/datasources/cubesandbox.yaml" ||
   [[ -e "${graf_traces_off}/dashboards/cubesandbox-traces.json" ]]; then
  fail "traces disabled must not provision Tempo datasource or traces dashboard even if CUBE_GRAFANA_TEMPO_URL is set"
fi

# Remote-write mode spanmetrics must still attach resource/metrics (cluster label).
rw_traces_out="${TMP_DIR}/traces-rw.yaml"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  CUBE_SANDBOX_NODE_IP=127.0.0.1 \
  CUBE_SYSTEMD_UNIT_DIR="${TMP_DIR}/no-units" \
  CUBE_OTEL_CONFIG_OUTPUT="${rw_traces_out}" \
  CUBE_METRICS_REMOTE_WRITE_URL=http://10.0.0.5:9092/api/v1/write \
  CUBE_TRACES_ENABLED=1 \
  CUBE_TRACES_OTLP_ENDPOINT=http://10.0.0.5:4417 \
  bash "${OTEL_INSTALLER}" render >/dev/null 2>&1 || fail "remote-write traces render failed"
grep -Fq 'resource/metrics:' "${rw_traces_out}" || fail "remote-write traces render missing resource/metrics processor"
awk '/metrics\/spanmetrics:/,/exporters:/' "${rw_traces_out}" | grep -Fq 'resource/metrics' || \
  fail "spanmetrics pipeline in remote-write mode must include resource/metrics"

# Tempo OTLP default bind follows private CUBE_SANDBOX_NODE_IP and falls back to loopback.
assert_tempo_listen() {
  local expected="$1"
  shift
  local actual
  actual="$(env -i PATH="${PATH}" "$@" bash -c 'source "$1"; obs_tempo_otlp_listen_address' _ "${OBS_COMMON}")"
  [[ "${actual}" == "${expected}" ]] || fail "expected tempo listen ${expected}, got ${actual} (env: $*)"
}
assert_tempo_listen "10.0.0.10:4417" CUBE_SANDBOX_NODE_IP=10.0.0.10
assert_tempo_listen "127.0.0.1:4417" CUBE_SANDBOX_NODE_IP=198.51.100.10
assert_tempo_listen "127.0.0.1:4417"
assert_tempo_listen "10.0.0.10:4517" CUBE_TEMPO_OTLP_LISTEN_ADDRESS=10.0.0.10:4517

# Topology guards for one-click cvm/auto when CUBE_TRACES_OTLP_ENDPOINT is empty:
# 1. Control node with external metrics backend must fail loudly.
if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=control \
  ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://10.0.0.20:9092/api/v1/otlp \
  CUBE_TRACES_ENABLED=1 \
  bash "${OBS_INSTALLER}" auto >/dev/null 2>&1; then
  fail "control node with external metrics backend and no CUBE_TRACES_OTLP_ENDPOINT must fail"
fi
# 2. Control node in explicit cvm (collector-only) mode has no local bundled Tempo and must fail.
if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=control \
  ONE_CLICK_OBSERVABILITY_ROLE=cvm \
  ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
  CUBE_TRACES_ENABLED=1 \
  CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/cvm-control-no-tempo.yaml" \
  bash "${OBS_INSTALLER}" cvm render >/dev/null 2>&1; then
  fail "control node in cvm mode without CUBE_TRACES_OTLP_ENDPOINT must fail"
fi
# 3. Compute node pointing at the control plane's bundled Prometheus still derives control-plane Tempo.
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=compute \
  ONE_CLICK_OBSERVABILITY_ROLE=cvm \
  ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://10.0.0.10:9092/api/v1/otlp \
  CUBE_TRACES_ENABLED=1 \
  CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/cvm-compute-bundled.yaml" \
  bash "${OBS_INSTALLER}" cvm render >/dev/null || \
  fail "compute node with control-plane bundled Prometheus must derive control-plane Tempo"
grep -Fq 'endpoint: "http://10.0.0.10:4417"' "${TMP_DIR}/cvm-compute-bundled.yaml" || \
  fail "compute node cvm render must derive control-plane Tempo OTLP endpoint"
# 4. Compute node pointing at a truly external metrics backend has no bundled Tempo and must fail.
if env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=compute \
  ONE_CLICK_OBSERVABILITY_ROLE=cvm \
  ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://10.0.0.20:9092/api/v1/otlp \
  CUBE_TRACES_ENABLED=1 \
  CUBE_OTEL_CONFIG_OUTPUT="${TMP_DIR}/cvm-compute-ext.yaml" \
  bash "${OBS_INSTALLER}" cvm render >/dev/null 2>&1; then
  fail "compute node with external metrics backend and no CUBE_TRACES_OTLP_ENDPOINT must fail"
fi

# Status on a compute node (no local Tempo unit) must skip Tempo rather than reporting [DOWN].
status_compute="$(env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  ONE_CLICK_RUNTIME_ENV_FILE=/nonexistent \
  ONE_CLICK_DEPLOY_ROLE=compute \
  ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
  CUBE_SYSTEMD_UNIT_DIR="${TMP_DIR}/no-units" \
  CUBE_TRACES_ENABLED=1 \
  bash "${OBS_INSTALLER}" status 2>/dev/null || true)"
grep -Fq '[SKIP] Tempo Server' <<< "${status_compute}" || \
  fail "compute-node status without local Tempo unit must skip Tempo (got: ${status_compute})"
if grep -Fq '[DOWN] Tempo Server' <<< "${status_compute}"; then
  fail "compute-node status must not report Tempo DOWN when Tempo is not installed locally"
fi
echo "OK traces are opt-in, bundle Tempo, and provision the traces dashboard"

# External trace auth headers on otelcol and Grafana datasource correlation.
render_components "${TMP_DIR}/traces-auth.yaml" \
  CUBE_TRACES_ENABLED=1 \
  CUBE_TRACES_OTLP_ENDPOINT=https://apm.example.com:4317 \
  CUBE_TRACES_TOKEN=secret-tok \
  CUBE_TRACES_TENANT_ID=tenant-a || fail "traces auth render failed"
grep -Fq 'Authorization: "Bearer secret-tok"' "${TMP_DIR}/traces-auth.yaml" || \
  fail "traces token must render Authorization header"
grep -Fq 'X-Scope-OrgID: "tenant-a"' "${TMP_DIR}/traces-auth.yaml" || \
  fail "traces tenant must render X-Scope-OrgID header"
if command -v otelcol-contrib >/dev/null 2>&1; then
  otelcol-contrib validate --config="file:${TMP_DIR}/traces-auth.yaml" >/dev/null || \
    fail "authenticated traces Collector config is invalid"
fi
if render_components "${TMP_DIR}/traces-auth-conflict.yaml" \
  CUBE_TRACES_ENABLED=1 \
  CUBE_TRACES_OTLP_ENDPOINT=https://apm.example.com:4317 \
  CUBE_TRACES_AUTHORIZATION="Bearer a" \
  CUBE_TRACES_TOKEN="b"; then
  fail "setting both CUBE_TRACES_AUTHORIZATION and CUBE_TRACES_TOKEN must fail"
fi
if grep -Fq 'headers:' "${TMP_DIR}/traces.yaml"; then
  fail "unauthenticated traces render must not emit headers"
fi

graf_corr="${TMP_DIR}/grafana-corr"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${graf_corr}" \
  CUBE_LOGS_ENABLED=1 \
  CUBE_TRACES_ENABLED=1 \
  bash "${GRAFANA_INSTALLER}" render >/dev/null 2>&1 || fail "grafana correlation render failed"
grep -Fq 'datasourceUid: tempo' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Loki datasource must link to Tempo when both logs and traces are enabled"
grep -Fq 'url: "$${__value.raw}"' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Loki derivedFields URL must escape dollar for Grafana provisioning"
grep -Fq 'tracesToLogsV2:' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Tempo datasource must include tracesToLogsV2 when Loki is enabled"
grep -Fq 'query: '\''{cubesandbox_cluster_id=~".+"} |= "$${__trace.traceId}"'\''' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Tempo tracesToLogsV2 query must escape dollar for Grafana provisioning"
grep -Fq 'tracesToMetrics:' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Tempo datasource must include tracesToMetrics"
grep -Fq 'key: cubesandbox.cluster.id' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Tempo tracesToMetrics must map cubesandbox.cluster.id to cluster"
grep -Fq 'value: cluster' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Tempo tracesToMetrics must map cubesandbox.cluster.id to cluster"
grep -Fq 'traces_span_metrics_calls_total{$$__tags}' "${graf_corr}/provisioning/datasources/cubesandbox.yaml" || \
  fail "Tempo tracesToMetrics query must escape dollar for Grafana provisioning"
if grep -Fq 'serviceMap:' "${graf_corr}/provisioning/datasources/cubesandbox.yaml"; then
  fail "Tempo datasource must not enable serviceMap without service-graph metrics generation"
fi

graf_ext_tempo="${TMP_DIR}/grafana-ext-tempo"
env -i PATH="${PATH}" HOME="${HOME:-/tmp}" \
  CUBE_GRAFANA_ADMIN_PASSWORD='this-is-a-test-password-12345' \
  CUBE_GRAFANA_CONFIG_OUTPUT_DIR="${graf_ext_tempo}" \
  CUBE_LOGS_ENABLED=0 \
  CUBE_TRACES_ENABLED=1 \
  CUBE_TRACES_OTLP_ENDPOINT=https://apm.example.com:4317 \
  CUBE_GRAFANA_TEMPO_URL=https://tempo.example.com:3200 \
  CUBE_TRACES_AUTHORIZATION="Bearer ext-token" \
  CUBE_TRACES_TENANT_ID="tenant-b" \
  bash "${GRAFANA_INSTALLER}" render >/dev/null 2>&1 || fail "grafana external Tempo auth render failed"
grep -Fq 'httpHeaderName1: "Authorization"' "${graf_ext_tempo}/provisioning/datasources/cubesandbox.yaml" || \
  fail "external Tempo datasource must include Authorization header name"
grep -Fq 'httpHeaderValue1: "Bearer ext-token"' "${graf_ext_tempo}/provisioning/datasources/cubesandbox.yaml" || \
  fail "external Tempo datasource must include Authorization header value"
grep -Fq 'httpHeaderName2: "X-Scope-OrgID"' "${graf_ext_tempo}/provisioning/datasources/cubesandbox.yaml" || \
  fail "external Tempo datasource must include X-Scope-OrgID header name"
grep -Fq 'httpHeaderValue2: "tenant-b"' "${graf_ext_tempo}/provisioning/datasources/cubesandbox.yaml" || \
  fail "external Tempo datasource must include X-Scope-OrgID header value"
if grep -Fq 'tracesToLogsV2:' "${graf_ext_tempo}/provisioning/datasources/cubesandbox.yaml"; then
  fail "Tempo datasource must omit tracesToLogsV2 when logs are disabled"
fi
echo "OK trace auth headers and Grafana datasource correlation validated"
