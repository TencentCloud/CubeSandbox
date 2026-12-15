#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Shared helpers for one-click observability installers.

obs_logs_enabled() {
  case "${CUBE_LOGS_ENABLED:-}" in
    1|true) return 0 ;;
    0|false) return 1 ;;
    "")
      [[ -n "${CUBE_LOGS_OTLP_HTTP_ENDPOINT:-}" || \
         -n "${CUBE_LOGS_ES_ENDPOINT:-}" || \
         -n "${CUBE_LOGS_ELASTICSEARCH_ENDPOINT:-}" || \
         -n "${CUBE_GRAFANA_LOKI_URL:-}" || \
         -n "${CUBE_GRAFANA_ES_URL:-}" ]]
      ;;
    *)
      die "CUBE_LOGS_ENABLED must be 0 or 1 (got: '${CUBE_LOGS_ENABLED}')"
      ;;
  esac
}

obs_prometheus_listen_address() {
  if [[ -n "${CUBE_PROMETHEUS_LISTEN_ADDRESS:-}" ]]; then
    printf '%s' "${CUBE_PROMETHEUS_LISTEN_ADDRESS}"
    return
  fi
  if [[ -n "${CUBE_PROMETHEUS_LISTEN_ADDR:-}" ]]; then
    printf '%s' "${CUBE_PROMETHEUS_LISTEN_ADDR}"
    return
  fi
  if [[ "${ONE_CLICK_OBSERVABILITY_ROLE:-}" == "backend" && -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
    printf '%s:9092' "${CUBE_SANDBOX_NODE_IP}"
    return
  fi
  printf '127.0.0.1:9092'
}

# Resolve a component bind address into a scrape target.
# Wildcard binds (0.0.0.0, [::], ::, empty) resolve to default_host:port;
# loopback binds stay on 127.0.0.1:port so BYO Prometheus never emits an
# unreachable node-IP target for a loopback-only listener.
obs_scrape_target() {
  local addr="$1"
  local default_host="${2:-127.0.0.1}"
  local port="${addr##*:}"
  local host="${addr%:"${port}"}"
  case "${host,,}" in
    ""|"0.0.0.0"|"[::]"|"::") printf '%s:%s\n' "${default_host}" "${port}" ;;
    "localhost"|"127.0.0.1"|"[::1]") printf '127.0.0.1:%s\n' "${port}" ;;
    *) printf '%s\n' "${addr}" ;;
  esac
}
