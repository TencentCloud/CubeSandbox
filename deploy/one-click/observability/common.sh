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
         -n "${CUBE_LOGS_ELASTICSEARCH_ENDPOINT:-}" ]]
      ;;
    *)
      die "CUBE_LOGS_ENABLED must be 0 or 1 (got: '${CUBE_LOGS_ENABLED}')"
      ;;
  esac
}

obs_is_private_ipv4() {
  local ip="${1:-}" o1 o2 o3 o4 o
  [[ "${ip}" =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || return 1
  o1="${BASH_REMATCH[1]}"
  o2="${BASH_REMATCH[2]}"
  o3="${BASH_REMATCH[3]}"
  o4="${BASH_REMATCH[4]}"
  for o in "${o1}" "${o2}" "${o3}" "${o4}"; do
    [[ "${o}" == "0" || "${o}" != 0* ]] || return 1
  done
  (( 10#${o1} <= 255 && 10#${o2} <= 255 && 10#${o3} <= 255 && 10#${o4} <= 255 )) || return 1
  if (( 10#${o1} == 10 )); then
    return 0
  fi
  if (( 10#${o1} == 172 && 10#${o2} >= 16 && 10#${o2} <= 31 )); then
    return 0
  fi
  if (( 10#${o1} == 192 && 10#${o2} == 168 )); then
    return 0
  fi
  if (( 10#${o1} == 100 && 10#${o2} >= 64 && 10#${o2} <= 127 )); then
    return 0
  fi
  return 1
}

obs_traces_enabled() {
  case "${CUBE_TRACES_ENABLED:-0}" in
    1|true) return 0 ;;
    0|false|"") return 1 ;;
    *)
      die "CUBE_TRACES_ENABLED must be 0 or 1 (got: '${CUBE_TRACES_ENABLED}')"
      ;;
  esac
}

obs_bundled_tempo() {
  obs_traces_enabled && [[ -z "${CUBE_TRACES_OTLP_ENDPOINT:-}" ]]
}

obs_tempo_otlp_listen_address() {
  if [[ -n "${CUBE_TEMPO_OTLP_LISTEN_ADDRESS:-}" ]]; then
    printf '%s' "${CUBE_TEMPO_OTLP_LISTEN_ADDRESS}"
    return
  fi
  if obs_is_private_ipv4 "${CUBE_SANDBOX_NODE_IP:-}"; then
    printf '%s:4417' "${CUBE_SANDBOX_NODE_IP}"
    return
  fi
  printf '127.0.0.1:4417'
}

obs_tempo_otlp_port() {
  local addr
  addr="$(obs_tempo_otlp_listen_address)"
  printf '%s' "${addr##*:}"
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
  if obs_is_private_ipv4 "${CUBE_SANDBOX_NODE_IP:-}"; then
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
