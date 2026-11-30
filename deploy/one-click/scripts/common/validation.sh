# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Shared validation helpers for one-click installer/runtime scripts.
# This file is sourced by callers that already define die().

if [[ "${ONE_CLICK_VALIDATION_LIB_LOADED:-0}" == "1" ]]; then
  return 0
fi
ONE_CLICK_VALIDATION_LIB_LOADED=1

if ! type die >/dev/null 2>&1; then
  die() {
    echo "[validation] ERROR: $*" >&2
    exit 1
  }
fi

normalize_s3_addressing_style() {
  local value="$1"
  local LC_ALL=C
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "${value,,}"
}

is_ipv4_literal() {
  local value="${1:-}"
  local a b c d octet
  [[ "${value}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  IFS=. read -r a b c d <<< "${value}"
  for octet in "${a}" "${b}" "${c}" "${d}"; do
    [[ "${octet}" =~ ^[0-9]{1,3}$ ]] || return 1
    (( 10#${octet} >= 0 && 10#${octet} <= 255 )) || return 1
  done
  return 0
}

validate_ipv4_literal() {
  local value="$1"
  local name="${2:-IPv4 address}"
  is_ipv4_literal "${value}" \
    || die "invalid ${name}: ${value} (expected IPv4 address)"
}

# True when the value is an IPv4/IPv6 endpoint literal.
is_ip_endpoint() {
  local value="${1:-}" host
  local LC_ALL=C
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  value="${value,,}"
  value="${value#*://}"
  value="${value%%[/?#]*}"
  value="${value##*@}"
  if [[ "${value}" == \[*\]* ]]; then
    host="${value#[}"
    host="${host%%]*}"
  elif [[ "${value}" == *:*:* ]]; then
    host="${value}"
  elif [[ "${value}" == *:* ]]; then
    host="${value%:*}"
  else
    host="${value}"
  fi
  host="${host%.}"
  is_ipv4_literal "${host}" && return 0
  [[ "${host}" == *:* ]] && return 0
  return 1
}

validate_host_port() {
  local value="$1"
  local name="${2:-host:port}"
  local host port
  [[ -n "${value}" ]] || die "${name} must not be empty"
  # This value is written into env files and later into YAML/TOML snippets.
  # Keep it intentionally narrow: hostnames/IPv4 plus :port, no quotes,
  # whitespace, slash, comments, or control characters.
  [[ "${value}" =~ ^[A-Za-z0-9.-]+:[0-9]+$ ]] \
    || die "invalid ${name}: ${value} (expected host:port)"
  host="${value%:*}"
  port="${value##*:}"
  [[ -n "${host}" && -n "${port}" ]] || die "invalid ${name}: ${value}"
  (( 10#${port} >= 1 && 10#${port} <= 65535 )) \
    || die "invalid ${name}: ${value} (port out of range)"
}

normalize_redis_db() {
  local value="$1"
  local name="${2:-Redis DB}"
  # systemd EnvironmentFile and shell `source` strip quotes / trailing
  # comments; read_env_key returns the raw text. Tolerate the same forms
  # before the strict 0-15 check so a previously working install can upgrade.
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  if [[ "${#value}" -ge 2 ]]; then
    case "${value}" in
      \"*\") value="${value:1:$((${#value} - 2))}" ;;
      \'*\') value="${value:1:$((${#value} - 2))}" ;;
    esac
  fi
  value="${value%%#*}"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  [[ "${value}" =~ ^[0-9]+$ ]] \
    || die "${name} must be an integer in 0-15, got: ${value}"
  while [[ "${#value}" -gt 1 && "${value:0:1}" == "0" ]]; do
    value="${value:1}"
  done
  case "${value}" in
    [0-9]|1[0-5]) ;;
    *) die "${name} must be an integer in 0-15, got: ${value}" ;;
  esac
  printf '%s' "${value}"
}
