#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Install a central Prometheus server for CVM deployments. Compute-node
# collectors push metrics into this server via OTLP/HTTP (/api/v1/otlp/v1/metrics)
# or Prometheus Remote Write (/api/v1/write); this script does not scrape
# Cubelet endpoints directly.
set -euo pipefail

PROM_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "${PROM_SCRIPT_DIR}/../common.sh"

PROMETHEUS_VERSION="3.13.4"
PROMETHEUS_USER="cube-prometheus"
PROMETHEUS_GROUP="cube-prometheus"
# /etc/cube-sandbox is shared by every observability component, each running
# as its own service user. Keep it 0755 root:root and tighten only the
# per-component subdirectory, otherwise later services cannot reach theirs.
SHARED_CONFIG_ROOT="/etc/cube-sandbox"
CONFIG_DIR="${SHARED_CONFIG_ROOT}/prometheus"
CONFIG_PATH="${CONFIG_DIR}/prometheus.yml"
RULES_DIR="${CONFIG_DIR}/rules"
MANAGED_RULES_PATH="${RULES_DIR}/cubesandbox-alerts.yml"
WEB_CONFIG_PATH="${CONFIG_DIR}/prometheus-web.yml"
LEGACY_CONFIG_PATHS=("${SHARED_CONFIG_ROOT}/prometheus.yml" "${SHARED_CONFIG_ROOT}/prometheus-web.yml")
STATE_DIR="/var/lib/cube-sandbox/prometheus"
BIN_PATH="/usr/local/bin/prometheus"
PROMTOOL_PATH="/usr/local/bin/promtool"
UNIT_NAME="cube-sandbox-prometheus.service"
UNIT_PATH="/etc/systemd/system/${UNIT_NAME}"
TOOLBOX_ROOT="/usr/local/services/cubetoolbox"
ONE_CLICK_ENV_FILE="${ONE_CLICK_RUNTIME_ENV_FILE:-${TOOLBOX_ROOT}/.one-click.env}"

log() { echo "[cube-prometheus] $*" >&2; }
die() { echo "[cube-prometheus] ERROR: $*" >&2; exit 1; }

require_root() {
  [[ "$(id -u)" -eq 0 ]] || die "run as root"
}

require_single_line() {
  local name="$1"
  local value="$2"
  [[ "${value}" != *$'\n'* && "${value}" != *$'\r'* ]] || die "${name} must be a single line"
}

yaml_dquote() {
  local value="$1"
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  printf '"%s"' "${value}"
}

require_safe_label() {
  local name="$1"
  local value="$2"
  [[ "${value}" =~ ^[A-Za-z0-9_.:@/-]+$ ]] || die "${name} contains characters that cannot be written into the scrape config"
}

load_one_click_env() {
  if [[ -f "${ONE_CLICK_ENV_FILE}" ]]; then
    local -a caller_keys=() caller_values=()
    local key i had_nounset=0 had_allexport=0
    while IFS= read -r key; do
      caller_keys+=("${key}")
      caller_values+=("${!key}")
    done < <(compgen -A variable CUBE_; compgen -A variable ONE_CLICK_)
    # shellcheck disable=SC1090
    [[ $- == *u* ]] && had_nounset=1
    [[ $- == *a* ]] && had_allexport=1
    set +u
    set -a
    source "${ONE_CLICK_ENV_FILE}"
    if [[ "${had_allexport}" == "0" ]]; then
      set +a
    fi
    if [[ "${had_nounset}" == "1" ]]; then
      set -u
    fi
    for i in "${!caller_keys[@]}"; do
      printf -v "${caller_keys[$i]}" '%s' "${caller_values[$i]}"
      export "${caller_keys[$i]}"
    done
    log "loaded ${ONE_CLICK_ENV_FILE}"
  fi
}

node_ip() {
  if [[ -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
    printf '%s\n' "${CUBE_SANDBOX_NODE_IP}"
    return
  fi
  ip -4 route get 1.1.1.1 2>/dev/null | awk '{
    for (i = 1; i <= NF; i++) if ($i == "src") { print $(i + 1); exit }
  }'
}

listen_address() {
  obs_prometheus_listen_address
}

listen_host() {
  local address
  address="$(listen_address)"
  printf '%s' "${address%:*}"
}

listen_port() {
  local address
  address="$(listen_address)"
  printf '%s' "${address##*:}"
}

health_url() {
  if [[ -n "${CUBE_PROMETHEUS_HEALTH_URL:-}" ]]; then
    printf '%s' "${CUBE_PROMETHEUS_HEALTH_URL%/}"
    return
  fi
  local host
  host="$(listen_host)"
  case "${host}" in
    0.0.0.0) host="127.0.0.1" ;;
  esac
  printf 'http://%s:%s' "${host}" "$(listen_port)"
}

require_config() {
  local address host port retention_time retention_size
  address="$(listen_address)"
  [[ -n "${address}" ]] || die "set CUBE_PROMETHEUS_LISTEN_ADDRESS to an explicit private IPv4 address and port, for example 10.0.0.10:9092"
  require_single_line "CUBE_PROMETHEUS_LISTEN_ADDRESS" "${address}"
  [[ "${address}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}:[0-9]+$ ]] || \
    die "CUBE_PROMETHEUS_LISTEN_ADDRESS must be an IPv4 address and port"
  host="${address%:*}"
  port="${address##*:}"
  [[ "${port}" -ge 1 && "${port}" -le 65535 ]] || die "Prometheus listen port must be between 1 and 65535"
  [[ "${port}" != "9090" ]] || die "port 9090 is reserved by cube-proxy; use port 9092"
  if [[ "${host}" == "0.0.0.0" ]]; then
    log "WARNING: Prometheus will listen on all interfaces; restrict access with a firewall and web authentication"
  elif [[ -z "${CUBE_PROMETHEUS_LISTEN_ADDRESS:-}" && -z "${CUBE_PROMETHEUS_LISTEN_ADDR:-}" && -n "${CUBE_SANDBOX_NODE_IP:-}" ]] && ! obs_is_private_ipv4 "${CUBE_SANDBOX_NODE_IP}"; then
    log "CUBE_SANDBOX_NODE_IP (${CUBE_SANDBOX_NODE_IP}) is not a private IPv4 address; binding Prometheus to 127.0.0.1:9092 (set CUBE_PROMETHEUS_LISTEN_ADDRESS explicitly for multi-node)"
  fi

  retention_time="${CUBE_PROMETHEUS_RETENTION_TIME:-15d}"
  retention_size="${CUBE_PROMETHEUS_RETENTION_SIZE:-40GB}"
  require_single_line "CUBE_PROMETHEUS_RETENTION_TIME" "${retention_time}"
  require_single_line "CUBE_PROMETHEUS_RETENTION_SIZE" "${retention_size}"
  [[ "${retention_time}" =~ ^[0-9]+(ms|s|m|h|d|w|y)$ ]] || die "invalid CUBE_PROMETHEUS_RETENTION_TIME"
  [[ "${retention_size}" =~ ^[0-9]+(B|KB|MB|GB|TB|KiB|MiB|GiB|TiB)$ ]] || die "invalid CUBE_PROMETHEUS_RETENTION_SIZE"

  require_single_line "CUBE_PROMETHEUS_HEALTH_URL" "${CUBE_PROMETHEUS_HEALTH_URL:-}"
  require_single_line "CUBE_PROMETHEUS_HEALTH_AUTHORIZATION" "${CUBE_PROMETHEUS_HEALTH_AUTHORIZATION:-}"
  if [[ -n "${CUBE_PROMETHEUS_WEB_CONFIG_FILE:-}" ]]; then
    [[ -f "${CUBE_PROMETHEUS_WEB_CONFIG_FILE}" ]] || die "web config not found: ${CUBE_PROMETHEUS_WEB_CONFIG_FILE}"
  fi

  case "${CUBE_ALERTS_ENABLED:-1}" in
    1|true|TRUE|yes|YES|on|ON|0|false|FALSE|no|NO|off|OFF) ;;
    *) die "invalid CUBE_ALERTS_ENABLED: ${CUBE_ALERTS_ENABLED} (expected 1/0 or true/false)" ;;
  esac

  require_single_line "CUBE_ALERTMANAGER_URL" "${CUBE_ALERTMANAGER_URL:-}"
  if [[ -n "${CUBE_ALERTMANAGER_URL:-}" ]]; then
    [[ "${CUBE_ALERTMANAGER_URL}" =~ ^https?://[^[:space:]/]+(/[^[:space:]]*)?$ ]] || \
      die "CUBE_ALERTMANAGER_URL must be an http:// or https:// URL"
  fi
}

alerts_enabled() {
  case "${CUBE_ALERTS_ENABLED:-1}" in
    1|true|TRUE|yes|YES|on|ON) return 0 ;;
    *) return 1 ;;
  esac
}

alert_rules_source() {
  if [[ -n "${CUBE_OBSERVABILITY_ALERT_RULES_FILE:-}" ]]; then
    [[ -f "${CUBE_OBSERVABILITY_ALERT_RULES_FILE}" ]] || die "alert rules file not found: ${CUBE_OBSERVABILITY_ALERT_RULES_FILE}"
    printf '%s\n' "${CUBE_OBSERVABILITY_ALERT_RULES_FILE}"
  elif [[ -f "${PROM_SCRIPT_DIR}/../../CubeObservability/prometheus/alerts.yml" ]]; then
    printf '%s\n' "${PROM_SCRIPT_DIR}/../../CubeObservability/prometheus/alerts.yml"
  elif [[ -f "${PROM_SCRIPT_DIR}/../../../../CubeObservability/prometheus/alerts.yml" ]]; then
    printf '%s\n' "${PROM_SCRIPT_DIR}/../../../../CubeObservability/prometheus/alerts.yml"
  else
    die "CubeObservability Prometheus alert rules file (alerts.yml) was not found"
  fi
}

arch_name() {
  case "$(uname -m)" in
    x86_64|amd64) printf 'amd64\n' ;;
    aarch64|arm64) printf 'arm64\n' ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
}

install_binaries() {
  if [[ -n "${CUBE_PROMETHEUS_BIN:-}" || -n "${CUBE_PROMTOOL_BIN:-}" ]]; then
    [[ -n "${CUBE_PROMETHEUS_BIN:-}" && -x "${CUBE_PROMETHEUS_BIN}" ]] || \
      die "CUBE_PROMETHEUS_BIN must identify an executable when custom binaries are used"
    [[ -n "${CUBE_PROMTOOL_BIN:-}" && -x "${CUBE_PROMTOOL_BIN}" ]] || \
      die "CUBE_PROMTOOL_BIN must identify an executable when custom binaries are used"
    install -m 0755 "${CUBE_PROMETHEUS_BIN}" "${BIN_PATH}"
    install -m 0755 "${CUBE_PROMTOOL_BIN}" "${PROMTOOL_PATH}"
    return
  fi

  if [[ -x "${BIN_PATH}" && -x "${PROMTOOL_PATH}" ]] &&
    "${BIN_PATH}" --version 2>&1 | grep -Eq "version ${PROMETHEUS_VERSION}([[:space:]]|$)"; then
    log "Prometheus ${PROMETHEUS_VERSION} already installed"
    return
  fi

  local arch asset base tmp expected actual
  arch="$(arch_name)"
  asset="prometheus-${PROMETHEUS_VERSION}.linux-${arch}.tar.gz"
  base="https://github.com/prometheus/prometheus/releases/download/v${PROMETHEUS_VERSION}"
  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp:-}"' RETURN

  log "downloading ${base}/${asset}"
  curl -fsSL "${base}/sha256sums.txt" -o "${tmp}/sha256sums.txt"
  curl -fsSL "${base}/${asset}" -o "${tmp}/${asset}"
  expected="$(awk -v asset="${asset}" '$2 == asset { print $1; exit }' "${tmp}/sha256sums.txt")"
  [[ -n "${expected}" ]] || die "checksum for ${asset} is missing from the release manifest"
  actual="$(sha256sum "${tmp}/${asset}" | awk '{print $1}')"
  [[ "${actual}" == "${expected}" ]] || die "checksum mismatch for ${asset}"

  tar -C "${tmp}" -xzf "${tmp}/${asset}"
  install -m 0755 "${tmp}/prometheus-${PROMETHEUS_VERSION}.linux-${arch}/prometheus" "${BIN_PATH}"
  install -m 0755 "${tmp}/prometheus-${PROMETHEUS_VERSION}.linux-${arch}/promtool" "${PROMTOOL_PATH}"
  rm -rf "${tmp}"
  trap - RETURN
}

ensure_user() {
  if ! getent group "${PROMETHEUS_GROUP}" >/dev/null; then
    groupadd --system "${PROMETHEUS_GROUP}"
  fi
  if ! id -u "${PROMETHEUS_USER}" >/dev/null 2>&1; then
    useradd --system --gid "${PROMETHEUS_GROUP}" --home-dir "${STATE_DIR}" \
      --shell /sbin/nologin "${PROMETHEUS_USER}"
  fi
}

write_prometheus_config() {
  local destination="$1"
  mkdir -p "$(dirname "${destination}")"
  cat > "${destination}" <<'EOF'
global:
  scrape_interval: 15s
  evaluation_interval: 15s

storage:
  tsdb:
    out_of_order_time_window: 30m

otlp:
  translation_strategy: UnderscoreEscapingWithSuffixes
  promote_resource_attributes:
    - cluster
    - node
    - cubesandbox.cluster.id
    - host.name
    - service.name
    - service.instance.id

# Compute-node collectors push metrics to /api/v1/otlp/v1/metrics (OTLP/HTTP)
# or /api/v1/write (Prometheus Remote Write). Cubelet targets are not scraped
# here, which prevents duplicate ingestion of the same series.
scrape_configs: []
EOF
  cat >> "${destination}" <<EOF

rule_files:
  - ${RULES_DIR}/*.yml
EOF
  if [[ -n "${CUBE_ALERTMANAGER_URL:-}" ]]; then
    local am_scheme am_rest am_target am_path=""
    am_scheme="${CUBE_ALERTMANAGER_URL%%://*}"
    am_rest="${CUBE_ALERTMANAGER_URL#*://}"
    am_target="${am_rest%%/*}"
    if [[ "${am_rest}" == */* ]]; then
      am_path="/${am_rest#*/}"
      am_path="${am_path%/}"
    fi
    {
      printf '\nalerting:\n  alertmanagers:\n    - scheme: %s\n' "${am_scheme}"
      if [[ -n "${am_path}" ]]; then
        printf '      path_prefix: %s\n' "$(yaml_dquote "${am_path}")"
      fi
      printf '      static_configs:\n        - targets:\n            - %s\n' "$(yaml_dquote "${am_target}")"
    } >> "${destination}"
  fi
}

write_unit() {
  local destination="$1"
  local web_config_arg=""
  if [[ -f "${WEB_CONFIG_PATH}" ]]; then
    web_config_arg=" \\
  --web.config.file=${WEB_CONFIG_PATH}"
  fi
  # created-timestamp-zero-ingestion gives new OTLP counters (span metrics) a 0
  # at their start time, so rate() also counts their first flush.
  cat > "${destination}" <<EOF
[Unit]
Description=CubeSandbox central Prometheus
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${PROMETHEUS_USER}
Group=${PROMETHEUS_GROUP}
ExecStart=${BIN_PATH} \\
  --config.file=${CONFIG_PATH} \\
  --storage.tsdb.path=${STATE_DIR} \\
  --storage.tsdb.retention.time=${CUBE_PROMETHEUS_RETENTION_TIME:-15d} \\
  --storage.tsdb.retention.size=${CUBE_PROMETHEUS_RETENTION_SIZE:-40GB} \\
  --web.listen-address=$(listen_address) \\
  --web.enable-otlp-receiver \\
  --web.enable-remote-write-receiver \\
  --enable-feature=created-timestamp-zero-ingestion${web_config_arg}
ExecReload=/bin/kill -HUP \$MAINPID
Restart=on-failure
RestartSec=5s
LimitNOFILE=1048576
NoNewPrivileges=true
PrivateTmp=true
ProtectHome=true
ProtectSystem=strict
ReadWritePaths=${STATE_DIR}

[Install]
WantedBy=multi-user.target
EOF
}

check_port_available() {
  local port
  port="$(listen_port)"
  if systemctl is-active --quiet "${UNIT_NAME}" 2>/dev/null; then
    return
  fi
  if ss -H -lnt 2>/dev/null | awk -v port=":${port}" '$4 ~ port "$" { found=1 } END { exit !found }'; then
    die "TCP port ${port} is already in use"
  fi
}

install_service() {
  require_root
  load_one_click_env
  require_config
  install_binaries
  ensure_user
  check_port_available

  install -d -m 0755 -o root -g root "${SHARED_CONFIG_ROOT}"
  install -d -m 0750 -o root -g "${PROMETHEUS_GROUP}" "${CONFIG_DIR}" "${RULES_DIR}"
  install -d -m 0700 -o "${PROMETHEUS_USER}" -g "${PROMETHEUS_GROUP}" "${STATE_DIR}"
  rm -f "${LEGACY_CONFIG_PATHS[@]}"

  if alerts_enabled; then
    local rules_src
    rules_src="$(alert_rules_source)"
    install -m 0640 -o root -g "${PROMETHEUS_GROUP}" "${rules_src}" "${MANAGED_RULES_PATH}"
    "${PROMTOOL_PATH}" check rules "${MANAGED_RULES_PATH}"
  else
    rm -f "${MANAGED_RULES_PATH}"
  fi

  local config_tmp unit_tmp
  config_tmp="$(mktemp)"
  unit_tmp="$(mktemp)"
  write_prometheus_config "${config_tmp}"
  install -m 0640 -o root -g "${PROMETHEUS_GROUP}" "${config_tmp}" "${CONFIG_PATH}"
  rm -f "${config_tmp}"
  "${PROMTOOL_PATH}" check config "${CONFIG_PATH}"

  rm -f "${WEB_CONFIG_PATH}"
  if [[ -n "${CUBE_PROMETHEUS_WEB_CONFIG_FILE:-}" ]]; then
    install -m 0640 -o root -g "${PROMETHEUS_GROUP}" \
      "${CUBE_PROMETHEUS_WEB_CONFIG_FILE}" "${WEB_CONFIG_PATH}"
    "${PROMTOOL_PATH}" check web-config "${WEB_CONFIG_PATH}"
  fi

  write_unit "${unit_tmp}"
  install -m 0644 "${unit_tmp}" "${UNIT_PATH}"
  rm -f "${unit_tmp}"
  systemctl daemon-reload
  systemctl enable "${UNIT_NAME}"
  systemctl restart "${UNIT_NAME}"
  sleep 2
  systemctl is-active --quiet "${UNIT_NAME}" || \
    die "Prometheus failed to start; inspect journalctl -u ${UNIT_NAME}"

  local -a headers=()
  if [[ -n "${CUBE_PROMETHEUS_HEALTH_AUTHORIZATION:-}" ]]; then
    headers=(-H "Authorization: ${CUBE_PROMETHEUS_HEALTH_AUTHORIZATION}")
  fi
  curl -fsS --max-time 5 "${headers[@]}" "$(health_url)/-/ready" >/dev/null
  log "Prometheus is ready at $(health_url)"
  log "OTLP/HTTP metrics endpoint: $(health_url)/api/v1/otlp/v1/metrics (collector base endpoint: $(health_url)/api/v1/otlp)"
  log "remote write endpoint: $(health_url)/api/v1/write"
}

render_config() {
  load_one_click_env
  require_config
  local output="${CUBE_PROMETHEUS_CONFIG_OUTPUT:-${CUBE_PROMETHEUS_CONFIG:-${PWD}/cubesandbox-prometheus.yml}}"
  write_prometheus_config "${output}.tmp"
  mv "${output}.tmp" "${output}"
  log "wrote ${output}"
}

uninstall_service() {
  require_root
  systemctl disable --now "${UNIT_NAME}" 2>/dev/null || true
  rm -f "${UNIT_PATH}" "${CONFIG_PATH}" "${MANAGED_RULES_PATH}" "${WEB_CONFIG_PATH}" "${LEGACY_CONFIG_PATHS[@]}"
  systemctl daemon-reload
  log "removed ${UNIT_NAME}; retained ${BIN_PATH}, ${PROMTOOL_PATH}, and ${STATE_DIR}"
}

# Emit a scrape job for an already running, externally managed Prometheus that
# pulls Cubelet /v1/metrics/resource and /v1/metrics/network directly. This
# installs nothing: it is the "bring your own Prometheus" path, as opposed to
# 'render', which renders the configuration of the Prometheus server installed
# by this script.
emit_job_header() {
  local path="$1" job_name interval="15s" timeout="10s"
  case "${path}" in
    /v1/metrics/network)
      job_name="cubesandbox-network"
      interval="30s"
      timeout="10s"
      ;;
    /v1/metrics)
      job_name="cubesandbox-cubelet"
      interval="15s"
      timeout="5s"
      ;;
    *)
      job_name="cubesandbox-${path##*/metrics/}"
      ;;
  esac
  cat <<EOF
  - job_name: ${job_name}
    scrape_interval: ${interval}
    scrape_timeout: ${timeout}
    metrics_path: ${path}
    static_configs:
EOF
}

emit_component_scrape_targets() {
  local node="$1"
  local api_bind="${CUBE_API_METRICS_BIND:-127.0.0.1:13000}"
  local ops_target
  ops_target="$(obs_scrape_target "${CUBE_OPS_BIND:-0.0.0.0:3010}" "${node}")"
  cat <<EOF
      - targets: ["${node}:8089"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
          component: "cube-master"
      - targets: ["${node}:8090"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
          component: "cube-templatecenter"
      - targets: ["${ops_target}"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
          component: "cube-ops"
EOF
  if [[ -n "${api_bind}" && "${api_bind,,}" != "off" ]]; then
    local api_target
    api_target="$(obs_scrape_target "${api_bind}" "${node}")"
    cat <<EOF
      - targets: ["${api_target}"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
          component: "cube-api"
EOF
  fi
  case "${CUBE_PROXY_METRICS_ENABLE:-1}" in
    1|true|on|yes)
      local proxy_target
      proxy_target="$(obs_scrape_target "${CUBE_PROXY_METRICS_LISTEN:-127.0.0.1:18082}" "${node}")"
      cat <<EOF
      - targets: ["${proxy_target}"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
          component: "cube-proxy"
EOF
      ;;
  esac
}

emit_cubelet_scrape_job() {
  local node="$1" path
  printf 'scrape_configs:\n'
  for path in /v1/metrics/resource /v1/metrics/network /v1/metrics; do
    emit_job_header "${path}"
    cat <<EOF
      - targets: ["${node}:9998"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
EOF
    if [[ "${path}" == /v1/metrics ]]; then
      printf '          component: "cubelet"\n'
    fi
  done
  if [[ "${ONE_CLICK_DEPLOY_ROLE:-control}" != "compute" ]]; then
    cat <<EOF
  - job_name: cubesandbox-components
    scrape_interval: 15s
    scrape_timeout: 5s
    static_configs:
EOF
    emit_component_scrape_targets "${node}"
  fi
}

# Same jobs for a node list read from a file (read per pass: a single
# stdin stream cannot feed multiple jobs' target lists).
emit_cubelet_scrape_jobs() {
  local list_file="$1" path node
  for path in /v1/metrics/resource /v1/metrics/network /v1/metrics; do
    emit_job_header "${path}"
    while IFS= read -r node || [[ -n "${node}" ]]; do
      [[ -z "${node}" || "${node}" == \#* ]] && continue
      require_safe_label "node" "${node}"
      cat <<EOF
      - targets: ["${node}:9998"]
        labels:
          cluster: $(yaml_dquote "${cluster}")
          node: $(yaml_dquote "${node}")
EOF
      if [[ "${path}" == /v1/metrics ]]; then
        printf '          component: "cubelet"\n'
      fi
    done < "${list_file}"
  done
}

render_scrape_job() {
  local output="${CUBE_METRICS_PROM_CONFIG:-${PWD}/cubesandbox-prometheus-scrape.yml}"
  local cluster="${CUBE_OBSERVABILITY_CLUSTER_ID:-${CUBE_METRICS_CLUSTER_ID:-cubesandbox}}"
  require_safe_label "CUBE_OBSERVABILITY_CLUSTER_ID" "${cluster}"
  if [[ -n "${CUBE_METRICS_NODE_LIST:-}" ]]; then
    # Multi-node BYO Prometheus lists compute nodes only (Cubelet jobs).
    # Run scrape-job on the control-plane host without CUBE_METRICS_NODE_LIST
    # to emit the control-plane cubesandbox-components job.
    [[ -f "${CUBE_METRICS_NODE_LIST}" ]] || die "node list not found: ${CUBE_METRICS_NODE_LIST}"
    {
      printf 'scrape_configs:\n'
      emit_cubelet_scrape_jobs "${CUBE_METRICS_NODE_LIST}"
    } > "${output}.tmp"
  else
    load_one_click_env
    local node
    node="$(node_ip)"
    [[ -n "${node}" ]] || die "set CUBE_METRICS_NODE_LIST or CUBE_SANDBOX_NODE_IP"
    require_safe_label "node" "${node}"
    emit_cubelet_scrape_job "${node}" > "${output}.tmp"
  fi
  mv "${output}.tmp" "${output}"
  log "wrote ${output} (cubesandbox-resource every 15s, cubesandbox-network every 30s)"
  log "merge these jobs into the existing Prometheus"
  log "this file is regenerated on every run; keep custom jobs in a separate scrape config file"
  log "Cubelet listens on all addresses. Allow only the Prometheus server to reach port 9998"
}

case "${1:-install}" in
  install) install_service ;;
  render) render_config ;;
  scrape-job) render_scrape_job ;;
  uninstall) uninstall_service ;;
  *) die "usage: $0 [install|render|scrape-job|uninstall]" ;;
esac
