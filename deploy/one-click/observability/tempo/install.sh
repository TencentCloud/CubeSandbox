#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Install and manage a single-binary Tempo service for CubeSandbox traces.
# Node Collectors forward spans to Tempo's OTLP/gRPC receiver; Grafana queries
# Tempo over HTTP on the same host.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "${SCRIPT_DIR}/../common.sh"

TEMPO_VERSION="${CUBE_TEMPO_VERSION:-2.10.10}"
TEMPO_USER="cube-tempo"
TEMPO_GROUP="cube-tempo"
BIN_PATH="/usr/local/bin/tempo"
CONFIG_DIR="/etc/cube-sandbox/tempo"
CONFIG_PATH="${CONFIG_DIR}/tempo.yaml"
STATE_DIR="${CUBE_TEMPO_DATA_DIR:-/var/lib/cube-sandbox/tempo}"
UNIT_NAME="cube-sandbox-tempo.service"
UNIT_PATH="/etc/systemd/system/${UNIT_NAME}"
# Grafana runs on the same host. The OTLP receiver uses 4417 so it does not
# collide with the node Collector's 127.0.0.1:4317 on all-in-one hosts.
HTTP_ADDRESS="127.0.0.1:3200"

log() { echo "[cube-tempo] $*" >&2; }
die() { echo "[cube-tempo] ERROR: $*" >&2; exit 1; }

otlp_listen_address() {
  obs_tempo_otlp_listen_address
}

require_root() {
  [[ "$(id -u)" -eq 0 ]] || die "run as root"
}

# Tempo takes Go durations, so 15d becomes 360h.
retention_hours() {
  local retention="${CUBE_TEMPO_RETENTION_PERIOD:-15d}"
  [[ "${retention}" =~ ^([0-9]+)(h|d|w)$ ]] || \
    die "CUBE_TEMPO_RETENTION_PERIOD must look like 24h, 15d, or 4w"
  local amount="${BASH_REMATCH[1]}"
  [[ "${amount}" -ge 1 ]] || die "CUBE_TEMPO_RETENTION_PERIOD must be greater than zero"
  case "${BASH_REMATCH[2]}" in
    h) printf '%sh' "${amount}" ;;
    d) printf '%sh' "$((amount * 24))" ;;
    w) printf '%sh' "$((amount * 24 * 7))" ;;
  esac
}

require_config() {
  local otlp_addr port
  otlp_addr="$(otlp_listen_address)"
  [[ "${otlp_addr}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}:[0-9]+$ ]] || \
    die "CUBE_TEMPO_OTLP_LISTEN_ADDRESS must be an IPv4 address and port (e.g. 127.0.0.1:4417)"
  port="${otlp_addr##*:}"
  [[ "${port}" -ge 1 && "${port}" -le 65535 ]] || die "Tempo OTLP port must be between 1 and 65535"
  retention_hours >/dev/null
  [[ "${STATE_DIR}" =~ ^/[A-Za-z0-9._/-]+$ ]] || \
    die "CUBE_TEMPO_DATA_DIR must be an absolute path containing only letters, digits, '.', '_', '-', and '/'"
}

arch_name() {
  case "$(uname -m)" in
    x86_64|amd64) printf 'amd64\n' ;;
    aarch64|arm64) printf 'arm64\n' ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
}

install_binary() {
  if [[ -n "${CUBE_TEMPO_BIN:-}" ]]; then
    [[ -x "${CUBE_TEMPO_BIN}" ]] || die "CUBE_TEMPO_BIN must identify an executable"
    install -m 0755 "${CUBE_TEMPO_BIN}" "${BIN_PATH}"
    return
  fi
  if [[ -x "${BIN_PATH}" ]] &&
    "${BIN_PATH}" --version 2>&1 | grep -Eq "version ${TEMPO_VERSION}([[:space:]]|$)"; then
    log "Tempo ${TEMPO_VERSION} already installed"
    return
  fi

  local arch asset base tmp expected actual
  arch="$(arch_name)"
  asset="tempo_${TEMPO_VERSION}_linux_${arch}.tar.gz"
  base="https://github.com/grafana/tempo/releases/download/v${TEMPO_VERSION}"
  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp:-}"' RETURN

  if [[ -n "${CUBE_TEMPO_TARBALL:-}" ]]; then
    [[ -f "${CUBE_TEMPO_TARBALL}" ]] || die "CUBE_TEMPO_TARBALL not found: ${CUBE_TEMPO_TARBALL}"
    cp -f "${CUBE_TEMPO_TARBALL}" "${tmp}/${asset}"
  else
    log "downloading ${base}/${asset}"
    curl -fsSL "${base}/${asset}" -o "${tmp}/${asset}"
    curl -fsSL "${base}/SHA256SUMS" -o "${tmp}/SHA256SUMS"
    expected="$(awk -v asset="${asset}" '$2 == asset || $2 == "*" asset { print $1; exit }' "${tmp}/SHA256SUMS")"
    [[ -n "${expected}" ]] || die "checksum for ${asset} is missing from SHA256SUMS"
    actual="$(sha256sum "${tmp}/${asset}" | awk '{print $1}')"
    [[ "${actual}" == "${expected}" ]] || die "checksum mismatch for ${asset}"
  fi

  tar -C "${tmp}" -xzf "${tmp}/${asset}" tempo
  install -m 0755 "${tmp}/tempo" "${BIN_PATH}"
  rm -rf "${tmp}"
  trap - RETURN
  log "installed Tempo ${TEMPO_VERSION} to ${BIN_PATH}"
}

write_tempo_config() {
  local destination="$1"
  mkdir -p "$(dirname "${destination}")"
  cat > "${destination}" <<EOF
stream_over_http_enabled: true

server:
  http_listen_address: ${HTTP_ADDRESS%:*}
  http_listen_port: ${HTTP_ADDRESS##*:}
  grpc_listen_address: 127.0.0.1
  grpc_listen_port: 9095

distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: $(otlp_listen_address)

compactor:
  compaction:
    block_retention: $(retention_hours)

storage:
  trace:
    backend: local
    wal:
      path: ${STATE_DIR}/wal
    local:
      path: ${STATE_DIR}/blocks

usage_report:
  reporting_enabled: false
EOF
}

write_unit() {
  local destination="$1"
  cat > "${destination}" <<EOF
[Unit]
Description=CubeSandbox Tempo trace backend
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${TEMPO_USER}
Group=${TEMPO_GROUP}
WorkingDirectory=${STATE_DIR}
ExecStart=${BIN_PATH} -config.file=${CONFIG_PATH}
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
}

ensure_user() {
  if ! getent group "${TEMPO_GROUP}" >/dev/null; then
    groupadd --system "${TEMPO_GROUP}"
  fi
  if ! id -u "${TEMPO_USER}" >/dev/null 2>&1; then
    useradd --system --gid "${TEMPO_GROUP}" --home-dir "${STATE_DIR}" \
      --shell /sbin/nologin "${TEMPO_USER}"
  fi
}

install_service() {
  require_root
  require_config
  ensure_user
  install_binary

  # Shared /etc/cube-sandbox must stay traversable by every service user.
  install -d -m 0755 -o root -g root "$(dirname "${CONFIG_DIR}")"
  install -d -m 0750 -o "${TEMPO_USER}" -g "${TEMPO_GROUP}" \
    "${CONFIG_DIR}" "${STATE_DIR}" "${STATE_DIR}/wal" "${STATE_DIR}/blocks"
  write_tempo_config "${CONFIG_PATH}"
  chown "${TEMPO_USER}:${TEMPO_GROUP}" "${CONFIG_PATH}"
  "${BIN_PATH}" -config.file="${CONFIG_PATH}" -config.verify=true

  write_unit "${UNIT_PATH}"
  systemctl daemon-reload
  systemctl enable "${UNIT_NAME}"
  systemctl restart "${UNIT_NAME}"
  local otlp_addr
  otlp_addr="$(otlp_listen_address)"
  log "WARNING: Tempo has no built-in authentication; restrict OTLP port ${otlp_addr##*:} to trusted private networks"

  log "waiting for Tempo to become ready at http://${HTTP_ADDRESS} ..."
  local ready="false"
  for _ in $(seq 1 45); do
    if curl -fsS --max-time 3 "http://${HTTP_ADDRESS}/ready" >/dev/null 2>&1; then
      ready="true"
      break
    fi
    sleep 2
  done
  [[ "${ready}" == "true" ]] || die "Tempo failed to become ready; inspect journalctl -u ${UNIT_NAME}"
  log "Tempo ${TEMPO_VERSION} is ready at http://${HTTP_ADDRESS} (OTLP/gRPC receiver: $(otlp_listen_address))"
}

render_config() {
  require_config
  local output="${CUBE_TEMPO_CONFIG_OUTPUT:-${PWD}/cubesandbox-tempo.yaml}"
  write_tempo_config "${output}.tmp"
  mv "${output}.tmp" "${output}"
  log "wrote ${output}"
}

uninstall_service() {
  require_root
  systemctl disable --now "${UNIT_NAME}" 2>/dev/null || true
  rm -f "${UNIT_PATH}" "${CONFIG_PATH}"
  systemctl daemon-reload
  log "removed ${UNIT_NAME}; retained ${BIN_PATH} and ${STATE_DIR}"
}

case "${1:-install}" in
  install) install_service ;;
  render) render_config ;;
  uninstall) uninstall_service ;;
  *) die "usage: $0 [install|render|uninstall]" ;;
esac
