#!/bin/bash
# CubeProxy container entrypoint.
#
# Layout:
#   - Foreground: openresty/nginx (PID 1's main duty after exec)
#   - Background: crond, log rotation

set -u

GLOBAL_CONF_PATH="${CUBE_PROXY_GLOBAL_CONF_PATH:-/usr/local/openresty/nginx/conf/global/global.conf}"
RESOLVER_INCLUDE_PATH="${CUBE_PROXY_RESOLVER_INCLUDE_PATH:-/usr/local/openresty/nginx/conf/includes/resolver.inc}"
METRICS_INCLUDE_PATH="${CUBE_PROXY_METRICS_INCLUDE_PATH:-/usr/local/openresty/nginx/conf/includes/metrics_server.inc}"
LOG_MAIN_INCLUDE_PATH="${CUBE_PROXY_LOG_MAIN_INCLUDE_PATH:-/usr/local/openresty/nginx/conf/includes/log_main.inc}"
LOG_HTTP_INCLUDE_PATH="${CUBE_PROXY_LOG_HTTP_INCLUDE_PATH:-/usr/local/openresty/nginx/conf/includes/log_http.inc}"

die() {
  echo "$(date -Iseconds) FATAL: $*" >&2
  return 1
}

ipv4_literal_is_valid() {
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

ipv6_literal_is_valid() {
  local value="${1:-}"
  [[ -n "${value}" ]] || return 1
  value="${value#\[}"
  value="${value%\]}"
  [[ "${value}" == *:* ]] || return 1
  [[ "${value}" =~ ^[0-9A-Fa-f:.]+$ ]] || return 1
  [[ "${value}" != *:::* ]] || return 1
  [[ "${value}" != :* || "${value}" == ::* ]] || return 1
  [[ "${value}" != *: || "${value}" == *:: ]] || return 1

  local compressed=0
  if [[ "${value}" == *::* ]]; then
    compressed=1
    [[ "${value#*::}" != *::* ]] || return 1
  fi

  local -a parts=()
  IFS=: read -r -a parts <<< "${value}"
  local groups=0 index part
  for index in "${!parts[@]}"; do
    part="${parts[${index}]}"
    [[ -n "${part}" ]] || continue
    if [[ "${part}" == *.* ]]; then
      [[ "${index}" -eq $((${#parts[@]} - 1)) ]] || return 1
      ipv4_literal_is_valid "${part}" || return 1
      groups=$((groups + 2))
      continue
    fi
    [[ "${part}" =~ ^[0-9A-Fa-f]{1,4}$ ]] || return 1
    groups=$((groups + 1))
  done

  if [[ "${compressed}" == "1" ]]; then
    (( groups < 8 ))
  else
    (( groups == 8 ))
  fi
}

metrics_enabled() {
  # Opt-in (truthy: 1/on/true/yes). Keep in sync with metrics.lua's _M.enabled().
  local raw="${CUBE_PROXY_METRICS_ENABLE:-}"
  case "$(printf '%s' "${raw}" | tr '[:upper:]' '[:lower:]')" in
    1|on|true|yes) return 0 ;;
    *) return 1 ;;
  esac
}

console_logs_enabled() {
  # Opt-in console mode (truthy: 1/on/true/yes). Kept in sync with the Helm
  # value controlPlane.logs.console.enabled.
  local raw="${CUBE_PROXY_LOG_CONSOLE:-}"
  case "$(printf '%s' "${raw}" | tr '[:upper:]' '[:lower:]')" in
    1|on|true|yes) return 0 ;;
    *) return 1 ;;
  esac
}

write_log_include() {
  local path="$1"
  local content="$2"
  local tmp="${path}.tmp.$$"
  mkdir -p "$(dirname "${path}")" || return 1
  printf '%s\n' "${content}" > "${tmp}" || return 1
  mv -f "${tmp}" "${path}"
}

render_log_includes() {
  local error_target="/data/log/cube-proxy/error.log"
  local access_target="/data/log/cube-proxy/access.log"
  if console_logs_enabled; then
    error_target="/dev/stderr"
    access_target="/dev/stdout"
  fi

  write_log_include "${LOG_MAIN_INCLUDE_PATH}" "error_log ${error_target} notice;" || return 1
  write_log_include "${LOG_HTTP_INCLUDE_PATH}" "access_log ${access_target} access;" || return 1
}

build_cube_proxy_metrics_include() {
  if ! metrics_enabled; then
    printf '# cube_proxy metrics disabled (CUBE_PROXY_METRICS_ENABLE)\n'
    return 0
  fi

  local listen="${CUBE_PROXY_METRICS_LISTEN:-127.0.0.1:18082}"
  validate_metrics_listen "${listen}" || return 1

  cat <<EOF
server {
    listen ${listen};
    server_name _;

    location = /metrics {
        content_by_lua_block {
            local metrics = require "metrics"
            ngx.status = ngx.HTTP_OK
            ngx.header["Content-Type"] = "text/plain; version=0.0.4; charset=utf-8"
            ngx.print(metrics.render_prometheus())
            return ngx.exit(ngx.HTTP_OK)
        }
    }

    location / {
        return 404;
    }
}
EOF
}

validate_metrics_listen() {
  local listen="${1:-}"
  local host port

  if [[ -z "${listen}" || "${listen}" =~ [[:space:]] || "${listen}" == *[\;\{\}\$\`\"\\]* ]]; then
    die "invalid CUBE_PROXY_METRICS_LISTEN: ${listen}"
    return 1
  fi

  if [[ "${listen}" =~ ^\[([^][]+)\]:([0-9]+)$ ]]; then
    host="${BASH_REMATCH[1]}"
    port="${BASH_REMATCH[2]}"
    ipv6_literal_is_valid "${host}" || {
      die "invalid CUBE_PROXY_METRICS_LISTEN: ${listen}"
      return 1
    }
  elif [[ "${listen}" =~ ^([^:]+):([0-9]+)$ ]]; then
    host="${BASH_REMATCH[1]}"
    port="${BASH_REMATCH[2]}"
    if ! ipv4_literal_is_valid "${host}" && [[ ! "${host}" =~ ^[A-Za-z0-9.-]+$ ]]; then
      die "invalid CUBE_PROXY_METRICS_LISTEN: ${listen}"
      return 1
    fi
  else
    die "invalid CUBE_PROXY_METRICS_LISTEN: ${listen}"
    return 1
  fi

  (( 10#${port} >= 1 && 10#${port} <= 65535 )) || {
    die "invalid CUBE_PROXY_METRICS_LISTEN: ${listen}"
    return 1
  }
}

render_metrics_include() {
  local tmp="${METRICS_INCLUDE_PATH}.tmp"

  mkdir -p "$(dirname "${METRICS_INCLUDE_PATH}")" || {
    die "failed to create metrics include directory: $(dirname "${METRICS_INCLUDE_PATH}")"
    return 1
  }
  if ! build_cube_proxy_metrics_include > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to render metrics include: ${METRICS_INCLUDE_PATH}"
    return 1
  fi
  mv -f "${tmp}" "${METRICS_INCLUDE_PATH}" || {
    rm -f "${tmp}"
    die "failed to install metrics include: ${METRICS_INCLUDE_PATH}"
    return 1
  }
}

is_ip_literal() {
  local value="${1:-}"
  ipv4_literal_is_valid "${value}" || ipv6_literal_is_valid "${value}"
}

normalize_resolver_address() {
  local value="${1:-}"
  if ipv4_literal_is_valid "${value}"; then
    printf '%s\n' "${value}"
    return 0
  fi
  if ipv6_literal_is_valid "${value}"; then
    value="${value#\[}"
    value="${value%\]}"
    [[ "${value}" != "::" ]] || return 1
    printf '[%s]\n' "${value}"
    return 0
  fi

  [[ "${value}" =~ ^(.+):([0-9]+)$ ]] || return 1
  local host="${BASH_REMATCH[1]}"
  local port="${BASH_REMATCH[2]}"
  (( 10#${port} >= 1 && 10#${port} <= 65535 )) || return 1
  if ipv4_literal_is_valid "${host}"; then
    printf '%s:%s\n' "${host}" "${port}"
    return 0
  fi
  if [[ "${host}" == \[*\] ]] && ipv6_literal_is_valid "${host}"; then
    host="${host#\[}"
    host="${host%\]}"
    [[ "${host}" != "::" ]] || return 1
    printf '[%s]:%s\n' "${host}" "${port}"
    return 0
  fi
  return 1
}

discover_resolver_addresses() {
  local path="${1:-${CUBE_PROXY_RESOLV_CONF:-/etc/resolv.conf}}"
  [[ -f "${path}" ]] || return 0

  local line keyword nameserver resolver_address
  declare -A seen_addresses=()
  while IFS= read -r line || [[ -n "${line}" ]]; do
    read -r keyword nameserver _ <<< "${line}"
    [[ "${keyword:-}" == "nameserver" ]] || continue
    [[ -n "${nameserver}" ]] || continue
    resolver_address="$(normalize_resolver_address "${nameserver}")" || continue
    [[ -n "${seen_addresses[${resolver_address}]:-}" ]] && continue
    seen_addresses["${resolver_address}"]=1
    printf '%s\n' "${resolver_address}"
  done < "${path}"
}

read_redis_host_from_global_conf() {
  local path="${1:-${GLOBAL_CONF_PATH}}"
  [[ -f "${path}" ]] || return 0

  local line redis_line=""
  while IFS= read -r line || [[ -n "${line}" ]]; do
    [[ "${line}" =~ ^[[:space:]]*set[[:space:]]+\$redis_ip[[:space:]]+ ]] || continue
    # nginx executes rewrite-module set directives in order, so the last assignment wins.
    redis_line="${line}"
  done < "${path}"

  [[ -n "${redis_line}" ]] || return 0
  if [[ "${redis_line}" =~ ^[[:space:]]*set[[:space:]]+\$redis_ip[[:space:]]+\"([^\"]*)\"[[:space:]]*\;[[:space:]]*(#.*)?$ ]]; then
    printf '%s\n' "${BASH_REMATCH[1]}"
    return 0
  fi

  die "unable to parse global.conf: \$redis_ip from ${path}; expected a quoted static value"
  return 1
}

build_cube_proxy_resolver_include() {
  local resolver_list="${1:-}"
  if [[ -z "${resolver_list}" ]]; then
    printf '%s\n' "# no usable nginx resolver discovered"
    return 0
  fi

  local valid="${CUBE_PROXY_RESOLVER_VALID:-30s}"
  local timeout="${CUBE_PROXY_RESOLVER_TIMEOUT:-5s}"
  local ipv6="${CUBE_PROXY_RESOLVER_IPV6:-off}"
  [[ "${valid}" =~ ^[0-9]+(ms|s|m|h|d|w|M|y)?$ ]] \
    || { die "invalid CUBE_PROXY_RESOLVER_VALID: ${valid}"; return 1; }
  [[ "${timeout}" =~ ^[0-9]+(ms|s|m|h|d|w|M|y)?$ ]] \
    || { die "invalid CUBE_PROXY_RESOLVER_TIMEOUT: ${timeout}"; return 1; }
  [[ "${ipv6}" == "on" || "${ipv6}" == "off" ]] \
    || { die "invalid CUBE_PROXY_RESOLVER_IPV6: ${ipv6} (expected on or off)"; return 1; }

  printf 'resolver %s ipv6=%s valid=%s;\nresolver_timeout %s;\n' \
    "${resolver_list}" "${ipv6}" "${valid}" "${timeout}"
}

ensure_hostname_target_has_resolver() {
  local target="${1:-}"
  local resolver_list="${2:-}"
  local target_var="${3:-target}"

  if ! is_ip_literal "${target}" && [[ -z "${resolver_list}" ]]; then
    die "${target_var} '${target}' is not an IP literal, but no nginx resolver nameserver could be discovered from ${CUBE_PROXY_RESOLV_CONF:-/etc/resolv.conf}. Ensure the container resolv.conf has at least one valid IPv4 or IPv6 nameserver."
    return 1
  fi
}

render_resolver_include() {
  local resolver_list="${1:-}"
  local tmp="${RESOLVER_INCLUDE_PATH}.tmp"

  mkdir -p "$(dirname "${RESOLVER_INCLUDE_PATH}")"
  if ! build_cube_proxy_resolver_include "${resolver_list}" > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to render resolver include: ${RESOLVER_INCLUDE_PATH}" || return 1
  fi
  mv -f "${tmp}" "${RESOLVER_INCLUDE_PATH}"
}

prepare_resolver_include() {
  local resolver_list=""
  local -a resolver_addresses=()
  if [[ -n "${CUBE_PROXY_RESOLVER_ADDRS:-}" ]]; then
    local -a configured_addresses=()
    read -r -a configured_addresses <<< "${CUBE_PROXY_RESOLVER_ADDRS}"
    local configured_address resolver_address
    for configured_address in "${configured_addresses[@]}"; do
      resolver_address="$(normalize_resolver_address "${configured_address}")" \
        || { die "invalid nameserver in CUBE_PROXY_RESOLVER_ADDRS: ${configured_address}"; return 1; }
      resolver_addresses+=("${resolver_address}")
    done
  else
    local discovered_addresses=""
    discovered_addresses="$(discover_resolver_addresses)" || return 1
    if [[ -n "${discovered_addresses}" ]]; then
      mapfile -t resolver_addresses <<< "${discovered_addresses}"
    fi
  fi
  if [[ "${#resolver_addresses[@]}" -gt 0 ]]; then
    resolver_list="${resolver_addresses[*]}"
  fi

  if [[ -z "${resolver_list}" ]]; then
    local redis_host=""
    redis_host="$(read_redis_host_from_global_conf)" || return 1
    if [[ -n "${redis_host}" ]]; then
      ensure_hostname_target_has_resolver \
        "${redis_host}" "${resolver_list}" 'global.conf: $redis_ip' || return 1
    fi

    if [[ "${CUBE_PROXY_REGISTRY_ENABLE:-}" == "1" && -n "${CUBE_PROXY_REGISTRY_REDIS_HOST:-}" ]]; then
      ensure_hostname_target_has_resolver \
        "${CUBE_PROXY_REGISTRY_REDIS_HOST}" "${resolver_list}" \
        "CUBE_PROXY_REGISTRY_REDIS_HOST" || return 1
    fi
    local trace_endpoint="${CUBE_PROXY_OTEL_ENDPOINT:-}"
    local trace_host=""
    local trace_url_pattern='^[[:space:]]*http://(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]+)?(/|[[:space:]]*$)'
    if [[ "${trace_endpoint}" =~ ${trace_url_pattern} ]]; then
      trace_host="${BASH_REMATCH[1]}"
      trace_host="${trace_host#[}"
      trace_host="${trace_host%]}"
      if ! is_ip_literal "${trace_host}"; then
        printf '%s\n' 'WARN: CUBE_PROXY_OTEL_ENDPOINT needs an nginx resolver; CubeProxy tracing disabled' >&2
        unset CUBE_PROXY_OTEL_ENDPOINT
      fi
    fi
  fi

  render_resolver_include "${resolver_list}" || return 1
}

validate_master_wake_env() {
  local addr="${CUBE_IDLE_MASTER_ADDR:-}"
  local endpoint_re='^([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\]):([0-9]{1,5})$'
  [[ "$addr" =~ $endpoint_re ]] && (( 10#${BASH_REMATCH[2]} > 0 && 10#${BASH_REMATCH[2]} <= 65535 )) || {
    die 'CUBE_IDLE_MASTER_ADDR must be host:port'; return 1;
  }
}

# CUBE_PROXY_WORKER_AFFINITY defaults to auto (use the original config).
# off inherits the container CPU set. group partitions it at startup and
# resolves worker_processes auto to the number of allowed logical CPUs.
# Restart after changing the CPU set or the source config in either opt-in mode.
# The shipped config may be a read-only mount. Keep the runtime copy beside
# it so relative includes (notably mime.types) resolve exactly as before.
# The CPU list of the container, as seen by this process.
container_cpu_list() {
  awk '$1 == "Cpus_allowed_list:" {print $2}' /proc/self/status
}

render_worker_affinity() {
  local conf="$1" mode="$2" allowed="" tmp
  case "$mode" in
    off) ;;
    group)
      allowed="$(container_cpu_list)" || {
        die "cannot read Cpus_allowed_list from /proc/self/status"
        return 1
      }
      [[ -n "$allowed" ]] || { die "Cpus_allowed_list is empty in /proc/self/status"; return 1; }
      ;;
    *) die 'CUBE_PROXY_WORKER_AFFINITY must be auto, off or group'; return 1 ;;
  esac
  [[ ! -d "$conf.runtime" ]] || { die "$conf.runtime is a directory"; return 1; }
  tmp="$(mktemp "$conf.XXXXXX")" || {
    die "cannot configure worker affinity: the directory of $conf must be writable"
    return 1
  }
  if ! build_worker_config "$mode" "$allowed" < "$conf" > "$tmp"; then
    rm -f "$tmp"
    die "cannot configure worker affinity in $conf (expected the stock worker directives, an ascending list of CPU IDs 0-127 and at most 1024 workers)"
    return 1
  fi
  if ! mv -f "$tmp" "$conf.runtime"; then
    rm -f "$tmp"
    die "cannot configure worker affinity: the directory of $conf must be writable"
    return 1
  fi
}

build_worker_config() {
  local mode="$1" allowed="$2"
  awk -v mode="$mode" -v allowed="$allowed" '
    BEGIN {
      if (mode == "group") {
        # Linux lists the allowed logical CPUs in ascending order, with gaps.
        if (allowed !~ /^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$/) exit 1
        ranges = split(allowed, part, ",")
        for (i = 1; i <= ranges; i++) {
          k = split(part[i], ends, "-")
          lo = ends[1] + 0
          hi = ends[k] + 0
          # The shipped OpenResty image runs on musl, whose CPU set holds
          # 128 bits: nginx refuses any mask with a bit for CPU 128 or above.
          if (lo > hi || hi >= 128 || (n && lo <= cpu[n-1])) exit 1
          for (j = lo; j <= hi; j++) cpu[n++] = j
        }
      }
    }
    $1 == "worker_processes" && mode == "group" {
      if (++counts != 1 || $0 !~ /^[[:space:]]*worker_processes[[:space:]]+(auto|[1-9][0-9]*);[[:space:]]*(#.*)?$/) exit 1
      workers = ($2 ~ /^auto;/ ? n : $2 + 0)
      if (workers < 1 || workers > 1024) exit 1
      print "worker_processes " workers ";"
      next
    }
    $1 == "worker_cpu_affinity" {
      if (++directives != 1 || $0 !~ /^[[:space:]]*worker_cpu_affinity[[:space:]]+auto;[[:space:]]*(#.*)?$/) exit 1
      if (mode == "off") next
      if (!workers) exit 1
      # Aim for four CPUs per group. Balance the remainder and use every
      # allowed CPU even when there are fewer workers than groups.
      groups = int((n + 3) / 4)
      if (groups > workers) groups = workers
      for (i = 0; i < n; i++) group[cpu[i]] = int(i * groups / n)
      for (g = 0; g < groups; g++) {
        for (i = cpu[n-1]; i >= 0; i--)
          mask[g] = mask[g] ((i in group && group[i] == g) ? "1" : "0")
      }
      print "worker_cpu_affinity"
      for (i = 0; i < workers; i++) print "    " mask[int(i * groups / workers)]
      print ";"
      next
    }
    { print }
    END { if (directives != 1) exit 1 }
  '
}

# prepare_nginx_args sets NGINX_ARGS for the main configuration file: nothing
# by default, or -c with the rendered copy when a policy is selected.
prepare_nginx_args() {
  local conf="$1" mode="${CUBE_PROXY_WORKER_AFFINITY:-auto}"
  NGINX_ARGS=()
  [[ "$mode" != auto ]] || return 0
  render_worker_affinity "$conf" "$mode" || return 1
  NGINX_ARGS=(-c "$conf.runtime")
}

main() {
  validate_master_wake_env || exit 1
  prepare_resolver_include || exit 1
  render_metrics_include || exit 1
  render_log_includes || exit 1

  prepare_nginx_args /usr/local/openresty/nginx/conf/nginx.conf || exit 1

  /usr/sbin/crond
  exec /usr/local/openresty/nginx/sbin/nginx ${NGINX_ARGS[@]+"${NGINX_ARGS[@]}"}
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
