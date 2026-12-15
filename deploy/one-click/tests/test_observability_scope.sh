#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
OBS_INSTALLER="${ONE_CLICK_DIR}/observability/install.sh"
OTEL_INSTALLER="${ONE_CLICK_DIR}/observability/otelcol/install.sh"
TF_DIR="${ONE_CLICK_DIR}/terraform/tencentcloud"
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

for file in "${TF_DIR}/create.sh" "${TF_DIR}/env.example"; do
  if grep -Eq 'TENCENTCLOUD_ENABLE_OBSERVABILITY|CUBE_TERRAFORM_INSTALL_BACKEND|CUBE_TERRAFORM_DIR' "${file}"; then
    fail "Terraform deployment still configures observability in ${file}"
  fi
done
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
echo "OK component metrics follow deploy role and installed units, and component logs are opt-in"
