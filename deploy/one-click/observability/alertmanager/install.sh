#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Install a lightweight Prometheus Alertmanager for CVM deployments.
set -euo pipefail

ALERTMANAGER_VERSION="0.28.1"
ALERTMANAGER_USER="cube-alertmanager"
ALERTMANAGER_GROUP="cube-alertmanager"
SHARED_CONFIG_ROOT="/etc/cube-sandbox"
CONFIG_DIR="${SHARED_CONFIG_ROOT}/alertmanager"
CONFIG_PATH="${CONFIG_DIR}/alertmanager.yml"
STATE_DIR="/var/lib/cube-sandbox/alertmanager"
BIN_PATH="/usr/local/bin/alertmanager"
AMTOOL_PATH="/usr/local/bin/amtool"
UNIT_NAME="cube-sandbox-alertmanager.service"
UNIT_PATH="/etc/systemd/system/${UNIT_NAME}"
TOOLBOX_ROOT="/usr/local/services/cubetoolbox"
ONE_CLICK_ENV_FILE="${ONE_CLICK_RUNTIME_ENV_FILE:-${TOOLBOX_ROOT}/.one-click.env}"

log() { echo "[cube-alertmanager] $*" >&2; }
die() { echo "[cube-alertmanager] ERROR: $*" >&2; exit 1; }

require_root() {
  [[ "$(id -u)" -eq 0 ]] || die "run as root"
}

require_single_line() {
  local name="$1" value="$2"
  [[ "${value}" != *$'\n'* && "${value}" != *$'\r'* ]] || die "${name} must be a single line"
}

yaml_dquote() {
  local value="$1"
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  printf '"%s"' "${value}"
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
    [[ "${had_allexport}" == "0" ]] && set +a
    [[ "${had_nounset}" == "1" ]] && set -u
    for i in "${!caller_keys[@]}"; do
      printf -v "${caller_keys[$i]}" '%s' "${caller_values[$i]}"
      export "${caller_keys[$i]}"
    done
    log "loaded ${ONE_CLICK_ENV_FILE}"
  fi
}

listen_address() {
  printf '%s' "${CUBE_ALERTMANAGER_LISTEN_ADDRESS:-127.0.0.1:9093}"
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
  local host
  host="$(listen_host)"
  [[ "${host}" == "0.0.0.0" ]] && host="127.0.0.1"
  printf 'http://%s:%s' "${host}" "$(listen_port)"
}

require_config() {
  local address port
  address="$(listen_address)"
  require_single_line "CUBE_ALERTMANAGER_LISTEN_ADDRESS" "${address}"
  [[ "${address}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}:[0-9]+$ ]] || \
    die "CUBE_ALERTMANAGER_LISTEN_ADDRESS must be an IPv4 address and port"
  port="${address##*:}"
  [[ "${port}" -ge 1 && "${port}" -le 65535 ]] || die "Alertmanager listen port must be between 1 and 65535"

  require_single_line "CUBE_ALERT_WEBHOOK_URL" "${CUBE_ALERT_WEBHOOK_URL:-}"
  if [[ -n "${CUBE_ALERT_WEBHOOK_URL:-}" ]]; then
    [[ "${CUBE_ALERT_WEBHOOK_URL}" =~ ^https?://[^[:space:]/]+(/[^[:space:]]*)?$ ]] || \
      die "CUBE_ALERT_WEBHOOK_URL must be an http:// or https:// URL"
  fi
  if [[ -n "${CUBE_ALERTMANAGER_CONFIG_FILE:-}" ]]; then
    [[ -f "${CUBE_ALERTMANAGER_CONFIG_FILE}" ]] || \
      die "CUBE_ALERTMANAGER_CONFIG_FILE does not exist: ${CUBE_ALERTMANAGER_CONFIG_FILE}"
  fi
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
}

expected_sha256() {
  if [[ -n "${CUBE_ALERTMANAGER_TARBALL_SHA256:-}" ]]; then
    printf '%s\n' "${CUBE_ALERTMANAGER_TARBALL_SHA256}"
    return
  fi
  case "$1" in
    amd64) echo "5ac7ab5e4b8ee5ce4d8fb0988f9cb275efcc3f181b4b408179fafee121693311" ;;
    arm64) echo "d8832540e5b9f613d2fd759e31d603173b9c61cc7bb5e3bc7ae2f12038b1ce4f" ;;
    *) die "no pinned Alertmanager checksum for arch $1" ;;
  esac
}

install_binaries() {
  if [[ -n "${CUBE_ALERTMANAGER_BIN:-}" || -n "${CUBE_AMTOOL_BIN:-}" ]]; then
    [[ -n "${CUBE_ALERTMANAGER_BIN:-}" && -x "${CUBE_ALERTMANAGER_BIN}" ]] || \
      die "CUBE_ALERTMANAGER_BIN must identify an executable when custom binaries are used"
    [[ -n "${CUBE_AMTOOL_BIN:-}" && -x "${CUBE_AMTOOL_BIN}" ]] || \
      die "CUBE_AMTOOL_BIN must identify an executable when custom binaries are used"
    install -m 0755 "${CUBE_ALERTMANAGER_BIN}" "${BIN_PATH}"
    install -m 0755 "${CUBE_AMTOOL_BIN}" "${AMTOOL_PATH}"
    return
  fi

  if [[ -x "${BIN_PATH}" && -x "${AMTOOL_PATH}" ]] && \
    "${BIN_PATH}" --version 2>&1 | grep -Eq "version ${ALERTMANAGER_VERSION}([[:space:]]|$)"; then
    log "Alertmanager ${ALERTMANAGER_VERSION} already installed"
    return
  fi
  local arch asset url sha tmp
  arch="$(detect_arch)"
  asset="alertmanager-${ALERTMANAGER_VERSION}.linux-${arch}.tar.gz"
  url="${CUBE_ALERTMANAGER_TARBALL_URL:-https://github.com/prometheus/alertmanager/releases/download/v${ALERTMANAGER_VERSION}/${asset}}"
  sha="$(expected_sha256 "${arch}")"
  tmp="$(mktemp -d)"

  log "downloading Alertmanager ${ALERTMANAGER_VERSION} (${arch})"
  curl -fsSL --retry 3 --retry-delay 2 -o "${tmp}/${asset}" "${url}"
  echo "${sha}  ${tmp}/${asset}" | sha256sum -c - >/dev/null
  tar -xzf "${tmp}/${asset}" -C "${tmp}"
  install -m 0755 "${tmp}/alertmanager-${ALERTMANAGER_VERSION}.linux-${arch}/alertmanager" "${BIN_PATH}"
  install -m 0755 "${tmp}/alertmanager-${ALERTMANAGER_VERSION}.linux-${arch}/amtool" "${AMTOOL_PATH}"
  rm -rf "${tmp}"
}

ensure_user() {
  if ! getent group "${ALERTMANAGER_GROUP}" >/dev/null 2>&1; then
    groupadd --system "${ALERTMANAGER_GROUP}"
  fi
  if ! id -u "${ALERTMANAGER_USER}" >/dev/null 2>&1; then
    useradd --system --gid "${ALERTMANAGER_GROUP}" --home-dir "${STATE_DIR}" \
      --shell /sbin/nologin "${ALERTMANAGER_USER}"
  fi
}

write_alertmanager_config() {
  local destination="$1"
  mkdir -p "$(dirname "${destination}")"
  if [[ -n "${CUBE_ALERTMANAGER_CONFIG_FILE:-}" ]]; then
    cp "${CUBE_ALERTMANAGER_CONFIG_FILE}" "${destination}"
    return
  fi
  cat > "${destination}" <<'EOF'
route:
  group_by: ['alertname', 'cluster', 'node']
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h
  receiver: 'default'

receivers:
  - name: 'default'
EOF
  if [[ -n "${CUBE_ALERT_WEBHOOK_URL:-}" ]]; then
    cat >> "${destination}" <<EOF
    webhook_configs:
      - url: $(yaml_dquote "${CUBE_ALERT_WEBHOOK_URL}")
        send_resolved: true
EOF
  fi
}

write_unit() {
  local destination="$1"
  cat > "${destination}" <<EOF
[Unit]
Description=CubeSandbox Alertmanager
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${ALERTMANAGER_USER}
Group=${ALERTMANAGER_GROUP}
ExecStart=${BIN_PATH} \\
  --config.file=${CONFIG_PATH} \\
  --storage.path=${STATE_DIR} \\
  --web.listen-address=$(listen_address) \\
  --cluster.listen-address=
ExecReload=/bin/kill -HUP \$MAINPID
Restart=on-failure
RestartSec=5s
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
  install -d -m 0750 -o root -g "${ALERTMANAGER_GROUP}" "${CONFIG_DIR}"
  install -d -m 0700 -o "${ALERTMANAGER_USER}" -g "${ALERTMANAGER_GROUP}" "${STATE_DIR}"

  local config_tmp unit_tmp
  config_tmp="$(mktemp)"
  unit_tmp="$(mktemp)"
  write_alertmanager_config "${config_tmp}"
  install -m 0640 -o root -g "${ALERTMANAGER_GROUP}" "${config_tmp}" "${CONFIG_PATH}"
  rm -f "${config_tmp}"
  "${AMTOOL_PATH}" check-config "${CONFIG_PATH}"

  write_unit "${unit_tmp}"
  install -m 0644 "${unit_tmp}" "${UNIT_PATH}"
  rm -f "${unit_tmp}"
  systemctl daemon-reload
  systemctl enable "${UNIT_NAME}"
  systemctl restart "${UNIT_NAME}"
  sleep 2
  systemctl is-active --quiet "${UNIT_NAME}" || \
    die "Alertmanager failed to start; inspect journalctl -u ${UNIT_NAME}"

  curl -fsS --max-time 5 "$(health_url)/-/ready" >/dev/null
  log "Alertmanager is ready at $(health_url)"
}

render_config() {
  load_one_click_env
  require_config
  local output="${CUBE_ALERTMANAGER_CONFIG_OUTPUT:-${PWD}/cubesandbox-alertmanager.yml}"
  write_alertmanager_config "${output}.tmp"
  mv "${output}.tmp" "${output}"
  log "wrote ${output}"
}

uninstall_service() {
  require_root
  systemctl disable --now "${UNIT_NAME}" 2>/dev/null || true
  rm -f "${UNIT_PATH}" "${CONFIG_PATH}"
  systemctl daemon-reload
  log "removed ${UNIT_NAME}; retained ${BIN_PATH}, ${AMTOOL_PATH}, and ${STATE_DIR}"
}

case "${1:-install}" in
  install) install_service ;;
  render) render_config ;;
  uninstall) uninstall_service ;;
  *) die "unknown command: ${1:-} (expected install|render|uninstall)" ;;
esac
