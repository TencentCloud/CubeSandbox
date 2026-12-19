#!/usr/bin/env bash
# CubeProxy resolver entrypoint regression tests.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CUBE_PROXY_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
CUBE_PROXY_START_SH="${CUBE_PROXY_DIR}/start.sh"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

assert_contains() {
  grep -Fq -- "$2" "$1" || fail "expected $1 to contain: $2"
}

run_prepare_resolver() {
  env \
    CUBE_PROXY_START_SH="${CUBE_PROXY_START_SH}" \
    "$@" \
    bash -c '
      set -euo pipefail
      source "${CUBE_PROXY_START_SH}"
      prepare_resolver_include
    '
}

test_cube_proxy_start_discover_resolver_addresses() {
  local resolv_conf="${TMP_DIR}/cube-proxy-resolver.conf"
  local output=""

  cat > "${resolv_conf}" <<'EOF'
nameserver 127.0.0.53
nameserver 100.100.2.136
nameserver 100.100.2.136
nameserver 999.999.999.999
nameserver 0377.0377.0377.0377
nameserver 169.254.254.53
nameserver 2001:db8::1
nameserver 2001:db8::1
nameserver 2001:db8::zz
EOF

  output="$(
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        discover_resolver_addresses
      '
  )"

  grep -Fxq "127.0.0.53" <<<"${output}" \
    || fail "discover_resolver_addresses should keep container-local loopback resolvers"
  grep -Fxq "100.100.2.136" <<<"${output}" \
    || fail "discover_resolver_addresses should include upstream nameservers"
  grep -Fxq "169.254.254.53" <<<"${output}" \
    || fail "discover_resolver_addresses should include link-local IPv4 nameservers"
  if grep -Fxq "999.999.999.999" <<<"${output}" || grep -Fxq "0377.0377.0377.0377" <<<"${output}"; then
    fail "discover_resolver_addresses should skip invalid IPv4 nameservers"
  fi
  grep -Fxq "[2001:db8::1]" <<<"${output}" \
    || fail "discover_resolver_addresses should include IPv6 nameservers"
  if grep -Fxq "2001:db8::zz" <<<"${output}"; then
    fail "discover_resolver_addresses should skip invalid IPv6 nameservers"
  fi
  if [[ "$(grep -Fxc "100.100.2.136" <<<"${output}")" != "1" ]]; then
    fail "discover_resolver_addresses should dedupe identical nameservers"
  fi
}

test_cube_proxy_start_build_resolver_include() {
  local output=""

  output="$(
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      build_cube_proxy_resolver_include "169.254.254.53 100.100.2.136"
    '
  )"
  [[ "${output}" == $'resolver 169.254.254.53 100.100.2.136 ipv6=off valid=30s;\nresolver_timeout 5s;' ]] \
    || fail "build_cube_proxy_resolver_include should render the exact nginx include body (got: ${output})"

  output="$(
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      build_cube_proxy_resolver_include ""
    '
  )"
  [[ "${output}" == "# no usable nginx resolver discovered" ]] \
    || fail "build_cube_proxy_resolver_include should render an explicit no-op marker for empty resolver lists"

  output="$(
    CUBE_PROXY_RESOLVER_VALID=300s \
    CUBE_PROXY_RESOLVER_TIMEOUT=10s \
    CUBE_PROXY_RESOLVER_IPV6=on \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        build_cube_proxy_resolver_include "169.254.254.53"
      '
  )"
  [[ "${output}" == $'resolver 169.254.254.53 ipv6=on valid=300s;\nresolver_timeout 10s;' ]] \
    || fail "build_cube_proxy_resolver_include should honor existing resolver tuning env vars"

  if CUBE_PROXY_RESOLVER_VALID='bad;' bash -c '
    set -euo pipefail
    source "'"${CUBE_PROXY_START_SH}"'"
    build_cube_proxy_resolver_include "169.254.254.53"
  ' >/dev/null 2>&1; then
    fail "build_cube_proxy_resolver_include should reject invalid resolver tuning"
  fi
}

test_cube_proxy_start_prepare_resolver_include_for_hostname() {
  local resolv_conf="${TMP_DIR}/cube-proxy-hostname-resolv.conf"
  local global_conf="${TMP_DIR}/cube-proxy-global.conf"
  local resolver_inc="${TMP_DIR}/resolver.inc"

  cat > "${resolv_conf}" <<'EOF'
nameserver 169.254.254.53
nameserver 100.100.2.136
EOF

  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com";
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>&1; then
    fail "prepare_resolver_include should succeed for hostname Redis targets when resolvers are available"
  fi

  assert_contains "${resolver_inc}" "resolver 169.254.254.53 100.100.2.136 ipv6=off valid=30s;"
  assert_contains "${resolver_inc}" "resolver_timeout 5s;"
}

test_cube_proxy_start_prepare_resolver_include_for_hostname_with_space_before_semicolon() {
  local resolv_conf="${TMP_DIR}/cube-proxy-hostname-space-resolv.conf"
  local global_conf="${TMP_DIR}/cube-proxy-global-space.conf"
  local resolver_inc="${TMP_DIR}/resolver-space.inc"

  cat > "${resolv_conf}" <<'EOF'
nameserver 169.254.254.53
EOF

  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com" ;
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>&1; then
    fail "prepare_resolver_include should accept global.conf redis_ip entries with whitespace before the semicolon"
  fi

  assert_contains "${resolver_inc}" "resolver 169.254.254.53 ipv6=off valid=30s;"
  assert_contains "${resolver_inc}" "resolver_timeout 5s;"
}

test_cube_proxy_start_always_writes_discovered_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-always-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-global-ip.conf"
  local resolver_inc="${TMP_DIR}/resolver-ip.inc"

  cat > "${resolv_conf}" <<'EOF'
nameserver 169.254.254.53
EOF

  cat > "${global_conf}" <<'EOF'
set $redis_ip "127.0.0.1";
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>&1; then
    fail "prepare_resolver_include should succeed when a resolver is available"
  fi

  assert_contains "${resolver_inc}" "resolver 169.254.254.53 ipv6=off valid=30s;"
}

test_cube_proxy_start_registry_hostname_fails_without_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-registry-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-registry-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-registry-none.inc"
  local err="${TMP_DIR}/cube-proxy-registry-no-resolver.err"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "127.0.0.1";
EOF

  if run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_PROXY_REGISTRY_ENABLE=1 \
    CUBE_PROXY_REGISTRY_REDIS_HOST=registry.redis.example.com >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should fail when registry Redis needs DNS but no resolver is available"
  fi

  assert_contains "${err}" "CUBE_PROXY_REGISTRY_REDIS_HOST 'registry.redis.example.com' is not an IP literal"
}

test_cube_proxy_start_registry_hostname_uses_explicit_resolver_override() {
  local resolv_conf="${TMP_DIR}/cube-proxy-registry-explicit-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-registry-explicit-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-registry-explicit.inc"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "127.0.0.1";
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_PROXY_RESOLVER_ADDRS="172.18.0.10:5353 [2001:db8::53]:5353" \
    CUBE_PROXY_RESOLVER_VALID=300s \
    CUBE_PROXY_RESOLVER_TIMEOUT=10s \
    CUBE_PROXY_REGISTRY_ENABLE=1 \
    CUBE_PROXY_REGISTRY_REDIS_HOST=registry.redis.example.com >/dev/null 2>&1; then
    fail "prepare_resolver_include should honor the Helm resolver override for registry Redis"
  fi

  assert_contains "${resolver_inc}" "resolver 172.18.0.10:5353 [2001:db8::53]:5353 ipv6=off valid=300s;"
  assert_contains "${resolver_inc}" "resolver_timeout 10s;"
}

test_cube_proxy_start_hostname_uses_ipv6_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-ipv6-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-ipv6-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-ipv6.inc"

  cat > "${resolv_conf}" <<'EOF'
nameserver 2001:db8::53
EOF
  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com";
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>&1; then
    fail "prepare_resolver_include should support an IPv6-only resolver"
  fi

  assert_contains "${resolver_inc}" "resolver [2001:db8::53] ipv6=off valid=30s;"
}

test_cube_proxy_start_trailing_comment_hostname_fails_without_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-comment-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-comment-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-comment-none.inc"
  local err="${TMP_DIR}/cube-proxy-comment-no-resolver.err"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com"; # primary redis
EOF

  if run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should not ignore a hostname followed by a trailing comment"
  fi

  assert_contains "${err}" "global.conf: \$redis_ip 'redis.example.com' is not an IP literal"
}

test_cube_proxy_start_uses_global_conf_over_unconsumed_env() {
  local resolv_conf="${TMP_DIR}/cube-proxy-env-mismatch-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-env-mismatch-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-env-mismatch-none.inc"
  local err="${TMP_DIR}/cube-proxy-env-mismatch-no-resolver.err"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com";
EOF

  if run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_PROXY_REDIS_IP=127.0.0.1 >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should use the Redis host nginx reads from global.conf"
  fi

  assert_contains "${err}" "global.conf: \$redis_ip 'redis.example.com' is not an IP literal"
}

test_cube_proxy_start_ip_targets_succeed_without_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-ip-targets-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-ip-targets-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-ip-targets-none.inc"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "127.0.0.1";
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_PROXY_REGISTRY_ENABLE=1 \
    CUBE_PROXY_REGISTRY_REDIS_HOST=10.0.0.12 >/dev/null 2>&1; then
    fail "prepare_resolver_include should allow IP-only Redis targets without a resolver"
  fi

  assert_contains "${resolver_inc}" "# no usable nginx resolver discovered"
}

test_cube_proxy_trace_hostname_without_resolver() {
  local resolv_conf="${TMP_DIR}/trace-no-resolver.conf"
  local global_conf="${TMP_DIR}/trace-global.conf"
  local resolver_inc="${TMP_DIR}/trace-resolver.inc"
  local err="${TMP_DIR}/trace-no-resolver.err"
  : > "${resolv_conf}"
  printf '%s\n' 'set $redis_ip "127.0.0.1";' > "${global_conf}"

  local endpoint
  for endpoint in 'http://collector.example:4318/v1/traces' 'http://[::1]:4318/v1/traces'; do
    CUBE_PROXY_START_SH="${CUBE_PROXY_START_SH}" \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_PROXY_OTEL_ENDPOINT="${endpoint}" bash -c '
      set -euo pipefail
      source "${CUBE_PROXY_START_SH}"
      prepare_resolver_include
      case "$1" in
        http://collector.example:*) [[ -z "${CUBE_PROXY_OTEL_ENDPOINT+x}" ]] ;;
        *) [[ "${CUBE_PROXY_OTEL_ENDPOINT}" == "$1" ]] ;;
      esac
    ' bash "${endpoint}" 2>> "${err}" || fail "unexpected OTLP resolver handling: ${endpoint}"
  done
  assert_contains "${err}" "CUBE_PROXY_OTEL_ENDPOINT needs an nginx resolver"
}

test_cube_proxy_start_unparseable_redis_host_fails_without_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-unparseable-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-unparseable-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-unparseable-none.inc"
  local err="${TMP_DIR}/cube-proxy-unparseable-no-resolver.err"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip redis.example.com;
EOF

  if run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should fail when it cannot classify the configured Redis target"
  fi

  assert_contains "${err}" "unable to parse global.conf: \$redis_ip"
}

test_cube_proxy_start_prepare_resolver_include_fails_without_resolver() {
  local resolv_conf="${TMP_DIR}/cube-proxy-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-global-no-resolver.conf"
  local resolver_inc="${TMP_DIR}/resolver-none.inc"
  local err="${TMP_DIR}/cube-proxy-no-resolver.err"

  cat > "${resolv_conf}" <<'EOF'
nameserver 2001:db8::zz
nameserver 999.999.999.999
EOF

  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com";
EOF

  if run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should fail fast when Redis is a hostname and no valid resolver is available"
  fi

  assert_contains "${err}" "global.conf: \$redis_ip 'redis.example.com' is not an IP literal"
  assert_contains "${err}" "Ensure the container resolv.conf has at least one valid IPv4 or IPv6 nameserver."
}

test_cube_proxy_start_rejects_unspecified_ipv6_resolver() {
  local global_conf="${TMP_DIR}/cube-proxy-unspecified-ipv6-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-unspecified-ipv6.inc"
  local err="${TMP_DIR}/cube-proxy-unspecified-ipv6.err"

  cat > "${global_conf}" <<'EOF'
set $redis_ip "127.0.0.1";
EOF

  if run_prepare_resolver \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_PROXY_RESOLVER_ADDRS="::" >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should reject the unspecified IPv6 resolver address"
  fi

  assert_contains "${err}" "invalid nameserver in CUBE_PROXY_RESOLVER_ADDRS: ::"
}

test_cube_proxy_start_uses_last_global_conf_redis_host() {
  local resolv_conf="${TMP_DIR}/cube-proxy-multiple-redis-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-multiple-redis-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-multiple-redis.inc"
  local err="${TMP_DIR}/cube-proxy-multiple-redis.err"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "127.0.0.1";
set $redis_ip "redis.example.com";
EOF

  if run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should classify the last global.conf redis_ip value"
  fi

  assert_contains "${err}" "global.conf: \$redis_ip 'redis.example.com' is not an IP literal"
}

test_cube_proxy_start_ignores_overridden_unparseable_redis_host() {
  local resolv_conf="${TMP_DIR}/cube-proxy-overridden-redis-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-overridden-redis-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-overridden-redis.inc"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip redis.ignored.example.com;
set $redis_ip "127.0.0.1";
EOF

  if ! run_prepare_resolver \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" >/dev/null 2>&1; then
    fail "prepare_resolver_include should classify only the last global.conf redis_ip declaration"
  fi

  assert_contains "${resolver_inc}" "# no usable nginx resolver discovered"
}

test_cube_proxy_start_main_exits_when_resolver_preparation_fails() {
  local resolv_conf="${TMP_DIR}/cube-proxy-main-no-resolver.conf"
  local global_conf="${TMP_DIR}/cube-proxy-main-global.conf"
  local resolver_inc="${TMP_DIR}/resolver-main-none.inc"
  local err="${TMP_DIR}/cube-proxy-main-no-resolver.err"

  : > "${resolv_conf}"
  cat > "${global_conf}" <<'EOF'
set $redis_ip "redis.example.com";
EOF

  if env \
    CUBE_PROXY_START_SH="${CUBE_PROXY_START_SH}" \
    CUBE_PROXY_RESOLV_CONF="${resolv_conf}" \
    CUBE_PROXY_GLOBAL_CONF_PATH="${global_conf}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    CUBE_IDLE_MASTER_ADDR=127.0.0.1:9080 \
    bash -c '
      set -euo pipefail
      source "${CUBE_PROXY_START_SH}"
      main
    ' >/dev/null 2>"${err}"; then
    fail "main should exit non-zero when resolver preparation fails"
  fi

  assert_contains "${err}" "global.conf: \$redis_ip 'redis.example.com' is not an IP literal"
  [[ ! -e "${resolver_inc}" ]] \
    || fail "main should not render a resolver include after preparation fails"
}

test_cube_proxy_start_discover_resolver_addresses_empty_and_missing() {
  local empty_resolv_conf="${TMP_DIR}/cube-proxy-empty-resolv.conf"
  local missing_resolv_conf="${TMP_DIR}/cube-proxy-missing-resolv.conf"
  local output=""

  : > "${empty_resolv_conf}"
  output="$(
    CUBE_PROXY_RESOLV_CONF="${empty_resolv_conf}" \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        discover_resolver_addresses
      '
  )"
  [[ -z "${output}" ]] \
    || fail "discover_resolver_addresses should return no addresses for an empty resolv.conf"

  output="$(
    CUBE_PROXY_RESOLV_CONF="${missing_resolv_conf}" \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        discover_resolver_addresses
      '
  )"
  [[ -z "${output}" ]] \
    || fail "discover_resolver_addresses should return no addresses for a missing resolv.conf"
}

test_cube_proxy_start_propagates_resolver_discovery_failure() {
  local resolver_inc="${TMP_DIR}/resolver-discovery-failure.inc"
  local err="${TMP_DIR}/resolver-discovery-failure.err"

  if env \
    CUBE_PROXY_START_SH="${CUBE_PROXY_START_SH}" \
    CUBE_PROXY_RESOLVER_INCLUDE_PATH="${resolver_inc}" \
    bash -c '
      set -euo pipefail
      source "${CUBE_PROXY_START_SH}"
      discover_resolver_addresses() {
        echo "simulated resolver discovery failure" >&2
        return 42
      }
      prepare_resolver_include
    ' >/dev/null 2>"${err}"; then
    fail "prepare_resolver_include should propagate resolver discovery failures"
  fi

  assert_contains "${err}" "simulated resolver discovery failure"
  [[ ! -e "${resolver_inc}" ]] \
    || fail "prepare_resolver_include should not render an include after resolver discovery fails"
}

test_cube_proxy_start_build_metrics_include() {
  local output=""

  # Enabled: emit the whole metrics server block with the configured listener,
  # the /metrics location and a catch-all 404.
  output="$(
    CUBE_PROXY_METRICS_ENABLE='1' \
    CUBE_PROXY_METRICS_LISTEN='127.0.0.1:18082' \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        build_cube_proxy_metrics_include
      '
  )"
  grep -Fq 'server {' <<<"${output}" \
    || fail "enabled metrics should render a server block (got: ${output})"
  grep -Fq 'listen 127.0.0.1:18082;' <<<"${output}" \
    || fail "enabled metrics should render the configured listener (got: ${output})"
  grep -Fq 'location = /metrics' <<<"${output}" \
    || fail "enabled metrics should expose /metrics (got: ${output})"
  grep -Fq 'return 404;' <<<"${output}" \
    || fail "enabled metrics should 404 other paths (got: ${output})"

  # Bracketed IPv6 listener is rendered verbatim.
  output="$(
    CUBE_PROXY_METRICS_ENABLE='1' \
    CUBE_PROXY_METRICS_LISTEN='[2001:db8::1]:18082' \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        build_cube_proxy_metrics_include
      '
  )"
  grep -Fq 'listen [2001:db8::1]:18082;' <<<"${output}" \
    || fail "enabled metrics should render bracketed IPv6 listeners (got: ${output})"
}

test_cube_proxy_start_metrics_disabled_emits_no_server_block() {
  local output=""

  for value in '' 0 off false no 2 enable; do
    output="$(
      CUBE_PROXY_METRICS_ENABLE="${value}" \
      CUBE_PROXY_METRICS_LISTEN='0.0.0.0:18082' \
        bash -c '
          set -euo pipefail
          source "'"${CUBE_PROXY_START_SH}"'"
          build_cube_proxy_metrics_include
        '
    )"
    if grep -Eq 'server \{|listen ' <<<"${output}"; then
      fail "disabled metrics (value='${value}') must emit no server block (got: ${output})"
    fi
  done

  # Unset variable also defaults to disabled -> no server block.
  output="$(
    CUBE_PROXY_METRICS_LISTEN='0.0.0.0:18082' \
      bash -c '
        set -euo pipefail
        unset CUBE_PROXY_METRICS_ENABLE
        source "'"${CUBE_PROXY_START_SH}"'"
        build_cube_proxy_metrics_include
      '
  )"
  if grep -Eq 'server \{|listen ' <<<"${output}"; then
    fail "unset metrics toggle must emit no server block (got: ${output})"
  fi
}

test_cube_proxy_start_render_metrics_include_replaces_previous_value() {
  local metrics_inc="${TMP_DIR}/metrics_server.inc"

  # Enabled with one listener, then re-rendered with another: the include must
  # reflect the latest value and not retain the previous one.
  CUBE_PROXY_METRICS_INCLUDE_PATH="${metrics_inc}" \
  CUBE_PROXY_METRICS_ENABLE='1' \
  CUBE_PROXY_METRICS_LISTEN='127.0.0.1:18082' \
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      render_metrics_include
    '
  assert_contains "${metrics_inc}" "listen 127.0.0.1:18082;"

  CUBE_PROXY_METRICS_INCLUDE_PATH="${metrics_inc}" \
  CUBE_PROXY_METRICS_ENABLE='1' \
  CUBE_PROXY_METRICS_LISTEN='0.0.0.0:18082' \
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      render_metrics_include
    '
  assert_contains "${metrics_inc}" "listen 0.0.0.0:18082;"
  if grep -Fq '127.0.0.1:18082' "${metrics_inc}"; then
    fail "render_metrics_include should replace the previous listener value"
  fi

  # Re-rendering with metrics disabled must clear the server block entirely.
  CUBE_PROXY_METRICS_INCLUDE_PATH="${metrics_inc}" \
  CUBE_PROXY_METRICS_ENABLE='0' \
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      render_metrics_include
    '
  if grep -Eq 'server \{|listen ' "${metrics_inc}"; then
    fail "disabling metrics should clear the rendered server block"
  fi
}

test_cube_proxy_start_rejects_invalid_metrics_listen() {
  local metrics_inc="${TMP_DIR}/invalid-metrics.inc"
  local err="${TMP_DIR}/invalid-metrics.err"

  if CUBE_PROXY_METRICS_INCLUDE_PATH="${metrics_inc}" \
    CUBE_PROXY_METRICS_ENABLE='1' \
    CUBE_PROXY_METRICS_LISTEN='0.0.0.0:18082; worker_processes 1;' \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        render_metrics_include
      ' >/dev/null 2>"${err}"; then
    fail "render_metrics_include should reject nginx directive injection"
  fi
  assert_contains "${err}" "invalid CUBE_PROXY_METRICS_LISTEN"
  [[ ! -e "${metrics_inc}" ]] \
    || fail "render_metrics_include should not leave an include after validation fails"

  if CUBE_PROXY_METRICS_INCLUDE_PATH="${metrics_inc}" \
    CUBE_PROXY_METRICS_ENABLE='1' \
    CUBE_PROXY_METRICS_LISTEN='127.0.0.1:0' \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        render_metrics_include
      ' >/dev/null 2>"${err}"; then
    fail "render_metrics_include should reject port zero"
  fi
  assert_contains "${err}" "invalid CUBE_PROXY_METRICS_LISTEN"
}

test_cube_proxy_start_metrics_include_does_not_modify_nginx_conf() {
  local nginx_conf="${TMP_DIR}/nginx.conf"
  local metrics_inc="${TMP_DIR}/metrics_server.inc"

  printf 'include metrics_server.inc;\n' > "${nginx_conf}"
  CUBE_PROXY_METRICS_INCLUDE_PATH="${metrics_inc}" \
  CUBE_PROXY_METRICS_ENABLE='1' \
  CUBE_PROXY_METRICS_LISTEN='127.0.0.1:18082' \
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      render_metrics_include
    '
  assert_contains "${nginx_conf}" 'include metrics_server.inc;'
}

test_worker_affinity() (
  source "$CUBE_PROXY_START_SH"
  local conf="$TMP_DIR/affinity.conf" cpus
  printf 'worker_processes auto;\nworker_cpu_affinity auto;\ninclude mime.types;\n' > "$conf"
  render_worker_affinity "$conf" off
  [[ "$(cat "$conf.runtime")" == $'worker_processes auto;\ninclude mime.types;' ]] || fail "off should omit binding"
  assert_contains "$conf" 'worker_cpu_affinity auto;'

  # A sparse cpuset with five CPUs must not leave a single-CPU tail.
  build_worker_config group '0-1,4,6-7' < "$conf" > "$TMP_DIR/group"
  local expected
  expected="$(cat <<'EOF'
worker_processes 5;
worker_cpu_affinity
    00010011
    00010011
    00010011
    11000000
    11000000
;
include mime.types;
EOF
)"
  [[ "$(cat "$TMP_DIR/group")" == "$expected" ]] || fail "unexpected sparse masks"

  printf 'worker_processes 1;\nworker_cpu_affinity auto;\n' > "$conf"
  build_worker_config group '0-9' < "$conf" > "$TMP_DIR/one"
  assert_contains "$TMP_DIR/one" '1111111111'
  build_worker_config group '64' < "$conf" > "$TMP_DIR/high"
  grep -Eq '^    10{64}$' "$TMP_DIR/high" || fail "truncated CPU 64"
  # The shipped nginx accepts masks of up to 128 bits.
  printf 'worker_processes 2;\nworker_cpu_affinity auto;\n' > "$conf"
  build_worker_config group '127' < "$conf" > "$TMP_DIR/edge"
  grep -Eq '^    10{127}$' "$TMP_DIR/edge" || fail "truncated CPU 127"
  for cpus in '128' '0-127,200' '1,1024'; do
    if build_worker_config group "$cpus" < "$conf" >/dev/null; then fail "accepted CPU list beyond the 128-bit mask: $cpus"; fi
  done
  printf 'worker_processes 1025;\nworker_cpu_affinity auto;\n' > "$conf"
  if build_worker_config group '0-3' < "$conf" >/dev/null; then fail "accepted too many workers"; fi
  printf 'worker_processes 2;\nworker_cpu_affinity auto;\n' > "$conf"
  for cpus in '' '1-' '7-3' '0,0' '0-4,3' '1;2'; do
    if build_worker_config group "$cpus" < "$conf" >/dev/null; then fail "accepted bad CPU list $cpus"; fi
  done
  if render_worker_affinity "$conf" 'auto; other' 2>/dev/null; then fail "accepted invalid mode"; fi
  printf 'worker_cpu_affinity 01 10;\n' > "$conf"
  if render_worker_affinity "$conf" off 2>/dev/null; then fail "overrode custom affinity"; fi
  printf 'worker_cpu_affinity auto;\nworker_cpu_affinity auto;\n' > "$conf"
  if render_worker_affinity "$conf" off 2>/dev/null; then fail "accepted duplicate affinity"; fi
  : > "$conf"
  if render_worker_affinity "$conf" off 2>/dev/null; then fail "accepted missing affinity"; fi
  assert_contains "$conf.runtime" 'include mime.types;'
  # An unwritable configuration directory is reported, not returned silently.
  local message
  message="$(render_worker_affinity "$TMP_DIR/missing/nginx.conf" off 2>&1)" && fail "accepted an unwritable directory"
  grep -Fq 'must be writable' <<<"$message" || fail "unwritable directory was not reported: $message"
)
test_worker_affinity

# Check every bit for both the one-click template and the image default.
test_worker_affinity_full_masks() (
  source "$CUBE_PROXY_START_SH"
  local spec workers width per_group
  for spec in auto 12; do
    if [[ "$spec" == auto ]]; then
      workers=96 width=4 per_group=4
    else
      workers=12 width=8 per_group=1
    fi
    printf 'worker_processes %s;\nworker_cpu_affinity auto;\n' "$spec" |
      build_worker_config group '0-95' > "$TMP_DIR/full-masks"
    awk -v workers="$workers" -v width="$width" -v per_group="$per_group" '
      NR == 1 { if ($0 != "worker_processes " workers ";") exit 1; next }
      NR == 2 { if ($0 != "worker_cpu_affinity") exit 1; next }
      NR == workers + 3 { if ($0 != ";") exit 1; next }
      {
        if (NF != 1 || length($1) != 96) exit 1
        first = int((NR - 3) / per_group) * width
        for (cpu = 0; cpu < 96; cpu++) {
          bit = (cpu >= first && cpu < first + width) ? "1" : "0"
          if (substr($1, 96 - cpu, 1) != bit) exit 1
        }
      }
      END { if (NR != workers + 3) exit 1 }
    ' "$TMP_DIR/full-masks" || fail "incorrect 96-CPU affinity masks for $spec"
  done
)
test_worker_affinity_full_masks

# Expand a Cpus_allowed_list value such as "0", "4" or "0-1,4,6-7" into sorted CPU IDs.
expand_cpu_list() {
  local range out=""
  for range in ${1//,/ }; do
    if [[ "$range" == *-* ]]; then out+=" $(seq "${range%-*}" "${range#*-}")"; else out+=" $range"; fi
  done
  printf '%s\n' $out | sort -n | tr '\n' ' '
}

test_expand_cpu_list() (
  local pair
  for pair in '0:0 ' '4:4 ' '0-1,4,6-7:0 1 4 6 7 '; do
    [[ "$(expand_cpu_list "${pair%%:*}")" == "${pair#*:}" ]] ||
      fail "expand_cpu_list ${pair%%:*} -> [$(expand_cpu_list "${pair%%:*}")], want [${pair#*:}]"
  done
)
test_expand_cpu_list

# The CPUs covered by the masks passed in, and the width of the masks, as "<cpu> ... width <n> ".
covered_cpus() {
  awk '
    { n = length($1); if (n > widest) widest = n; for (i = 1; i <= n; i++) if (substr($1, i, 1) == "1") seen[n - i] = 1 }
    END { for (c = 0; c < widest; c++) if (c in seen) printf "%d ", c; printf "width %d\n", widest }' | tr '\n' ' '
}

# $1: the configuration file nginx is started with.
assert_nginx_args() {
  [[ "${#NGINX_ARGS[@]}" == 2 && "${NGINX_ARGS[0]-}" == -c && "${NGINX_ARGS[1]-}" == "$1" ]] ||
    fail "nginx arguments are [${NGINX_ARGS[*]-}], want two elements: -c $1"
}

# $1: the runtime copy; $2: the configuration it was rendered from.
# With affinity off, nginx starts workers without the stock directive and nothing else changes.
assert_off_file() {
  cmp -s <(grep -v '^[[:space:]]*worker_cpu_affinity[[:space:]]\+auto;' "$2") "$1" ||
    fail "the off configuration differs from the source without the affinity line: $(cat "$1")"
  if grep -q '^[[:space:]]*worker_cpu_affinity' "$1"; then fail "the off configuration still sets worker affinity"; fi
}

# $1: the runtime copy; $2: the CPU list it must group, expanded and ending with a space;
# $3: the configuration it was rendered from.
assert_group_file() {
  local file="$1" want="$2" source="$3" highest masks workers
  highest="${want% }"; highest="${highest##* }"
  workers="$(wc -w <<<"$want")"
  [[ "$(sed -n 1p "$file")" == "worker_processes $workers;" ]] ||
    fail "worker_processes is [$(sed -n 1p "$file")], want [worker_processes $workers;]"
  masks="$(sed -n '3,$p' "$file" | sed '/^;$/,$d')"
  [[ "$(sed -n 2p "$file")" == "worker_cpu_affinity" && "$(sed -n "$((3 + $(wc -l <<<"$masks")))p" "$file")" == ";" ]] ||
    fail "the group configuration does not list masks between worker_cpu_affinity and ;"
  [[ "$(wc -l <<<"$masks")" == "$workers" ]] || fail "the group configuration has $(wc -l <<<"$masks") masks for $workers workers"
  # Everything after the directive is kept as it is in the source.
  cmp -s <(sed -n "$((4 + $(wc -l <<<"$masks"))),\$p" "$file") <(sed -n '3,$p' "$source") ||
    fail "the group configuration changed lines other than the two worker directives"
  [[ "$(covered_cpus <<<"$masks")" == "${want}width $((highest + 1)) " ]] ||
    fail "group masks cover [$(covered_cpus <<<"$masks")], want [${want}width $((highest + 1)) ]"
}

# What the entrypoint does for the CPU list $2, or for the CPU list of this process when $2 is
# empty: for each policy, the arguments nginx receives and, with a policy selected, the content
# of the runtime copy. $3 is "render" when group must be rendered and "refuse" when it must be rejected.
# $4 is the CPU list the runtime copy must represent, when it is not $2 itself.
check_launcher_cpu_list() (
  local conf="$1" cpus="$2" outcome="$3" want="" mode rc=0
  local expected="${4-$2}"
  source "$CUBE_PROXY_START_SH"
  # An empty CPU list leaves the reader of the entrypoint in place, for the list of this process.
  if [[ -n "$cpus" ]]; then container_cpu_list() { printf '%s\n' "$cpus"; }; fi
  printf 'worker_processes auto;\nworker_cpu_affinity auto;\nevents {}\n' > "$conf"
  [[ "$outcome" != render ]] || want="$(expand_cpu_list "$expected")"
  for mode in auto off group; do
    rm -f "$conf.runtime"
    rc=0
    CUBE_PROXY_WORKER_AFFINITY="$mode" prepare_nginx_args "$conf" 2>"$TMP_DIR/e2e.err" || rc=$?
    case "$mode:$outcome" in
      auto:render | auto:refuse)
        [[ "$rc" == 0 && "${#NGINX_ARGS[@]}" == 0 && ! -e "$conf.runtime" ]] ||
          fail "auto gave arguments [${NGINX_ARGS[*]-}] or a runtime copy for CPU list [$cpus]"
        ;;
      off:render | off:refuse)
        [[ "$rc" == 0 ]] || fail "off failed for CPU list [$cpus]: $(cat "$TMP_DIR/e2e.err")"
        assert_nginx_args "$conf.runtime"
        assert_off_file "$conf.runtime" "$conf"
        ;;
      group:render)
        [[ "$rc" == 0 ]] || fail "group failed for CPU list [$cpus]: $(cat "$TMP_DIR/e2e.err")"
        assert_nginx_args "$conf.runtime"
        assert_group_file "$conf.runtime" "$want" "$conf"
        ;;
      group:refuse)
        # A CPU list that cannot be grouped is an error, not a reason to fall back to another policy.
        [[ "$rc" != 0 && "${#NGINX_ARGS[@]}" == 0 ]] ||
          fail "group was not refused for CPU list [$cpus]: arguments [${NGINX_ARGS[*]-}]"
        [[ ! -e "$conf.runtime" && -z "$(ls "$conf".* 2>/dev/null)" ]] ||
          fail "group left files behind after refusing CPU list [$cpus]"
        grep -Fq 'CPU IDs 0-127' "$TMP_DIR/e2e.err" || fail "no reason given for refusing CPU list [$cpus]"
        ;;
    esac
  done
  rm -f "$conf.runtime"
)

test_worker_affinity_end_to_end() (
  local conf="$TMP_DIR/e2e.conf" case highest
  # The CPU list of the container, and whether group must be rendered from it or refused.
  for case in '0:render' '4:render' '0-1,4,6-7:render' '0-127:render' \
              '128:refuse' '0-127,128:refuse' '0,128:refuse' '100-200:refuse'; do
    check_launcher_cpu_list "$conf" "${case%%:*}" "${case#*:}"
  done

  # With the CPU list of the test process, read by the entrypoint itself.
  # Refusing needs a CPU ID above 127, which only some machines allow.
  local own
  own="$(awk '$1 == "Cpus_allowed_list:" {print $2}' /proc/self/status)"
  highest="$(expand_cpu_list "$own")"
  highest="${highest% }"; highest="${highest##* }"
  if [[ "$highest" -lt 128 ]]; then
    check_launcher_cpu_list "$conf" '' render "$own"
  else
    check_launcher_cpu_list "$conf" '' refuse "$own"
  fi

  source "$CUBE_PROXY_START_SH"
  printf 'worker_processes auto;\nworker_cpu_affinity auto;\n' > "$conf"
  if CUBE_PROXY_WORKER_AFFINITY=side-ways prepare_nginx_args "$conf" 2>/dev/null; then
    fail "an invalid policy produced nginx arguments"
  fi
  [[ "${#NGINX_ARGS[@]}" == 0 ]] || fail "an invalid policy left nginx arguments behind"
  [[ ! -e "$conf.runtime" ]] || fail "an invalid policy wrote a runtime copy"
)
test_worker_affinity_end_to_end

test_worker_affinity_cpu_list_unreadable() (
  source "$CUBE_PROXY_START_SH"
  local conf="$TMP_DIR/unreadable.conf" mode
  printf 'worker_processes auto;\nworker_cpu_affinity auto;\n' > "$conf"
  # $1: the CPU list the entrypoint sees when the read fails, or nothing when it is empty.
  assert_group_needs_cpu_list() {
    rm -f "$conf.runtime"
    if CUBE_PROXY_WORKER_AFFINITY=group prepare_nginx_args "$conf" 2>"$TMP_DIR/e2e.err"; then
      fail "group succeeded although the CPU list was $1"
    fi
    grep -Fq 'Cpus_allowed_list' "$TMP_DIR/e2e.err" || fail "no reason given when the CPU list was $1"
    [[ "${#NGINX_ARGS[@]}" == 0 && ! -e "$conf.runtime" && -z "$(ls "$conf".* 2>/dev/null)" ]] ||
      fail "group left arguments or files behind when the CPU list was $1"
  }
  container_cpu_list() { return 1; }
  assert_group_needs_cpu_list "not read"
  container_cpu_list() { return 0; }
  assert_group_needs_cpu_list "empty"
  # The other policies do not need the CPU list.
  container_cpu_list() { return 1; }
  for mode in auto off; do
    rm -f "$conf.runtime"
    CUBE_PROXY_WORKER_AFFINITY="$mode" prepare_nginx_args "$conf" || fail "$mode failed although it does not need the CPU list"
    [[ "$mode" != off ]] || assert_nginx_args "$conf.runtime"
  done
)
test_worker_affinity_cpu_list_unreadable

test_master_wake_env() (
  source "$CUBE_PROXY_START_SH"
  local CUBE_IDLE_MASTER_ADDR=master.example:9080
  validate_master_wake_env || fail 'valid Master wake configuration'
  local addr
  for addr in '' master.example '127.0.0.1:0' 'host:65536' 'http://host:80/path'; do
    if CUBE_IDLE_MASTER_ADDR="$addr" validate_master_wake_env 2>/dev/null; then fail 'accepted invalid Master wake address'; fi
  done
)
test_master_wake_env

# Exercise exact argv, idempotence, counter parsing, and stale-rule handling;
# these shell functions replace both firewall binaries, including for failures.

test_cube_proxy_start_console_logs_renders_stdout_targets() {
  local main_inc="${TMP_DIR}/log_main.inc"
  local http_inc="${TMP_DIR}/log_http.inc"

  CUBE_PROXY_LOG_MAIN_INCLUDE_PATH="${main_inc}" \
  CUBE_PROXY_LOG_HTTP_INCLUDE_PATH="${http_inc}" \
  CUBE_PROXY_LOG_CONSOLE='true' \
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      render_log_includes
    '

  assert_contains "${main_inc}" 'error_log /dev/stderr notice;'
  assert_contains "${http_inc}" 'access_log /dev/stdout access;'
}

test_cube_proxy_start_console_logs_disabled_renders_file_targets() {
  local main_inc="${TMP_DIR}/log_main-file.inc"
  local http_inc="${TMP_DIR}/log_http-file.inc"

  CUBE_PROXY_LOG_MAIN_INCLUDE_PATH="${main_inc}" \
  CUBE_PROXY_LOG_HTTP_INCLUDE_PATH="${http_inc}" \
  CUBE_PROXY_LOG_CONSOLE='false' \
    bash -c '
      set -euo pipefail
      source "'"${CUBE_PROXY_START_SH}"'"
      render_log_includes
    '

  assert_contains "${main_inc}" 'error_log /data/log/cube-proxy/error.log notice;'
  assert_contains "${http_inc}" 'access_log /data/log/cube-proxy/access.log access;'
}

test_cube_proxy_start_console_logs_idempotent_and_toggle_back() {
  local main_inc="${TMP_DIR}/log_main-toggle.inc"
  local http_inc="${TMP_DIR}/log_http-toggle.inc"
  local run

  run() {
    CUBE_PROXY_LOG_MAIN_INCLUDE_PATH="${main_inc}" \
    CUBE_PROXY_LOG_HTTP_INCLUDE_PATH="${http_inc}" \
    CUBE_PROXY_LOG_CONSOLE="$1" \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        render_log_includes
      '
  }

  run 'true'
  run 'true'
  assert_contains "${main_inc}" 'error_log /dev/stderr notice;'
  assert_contains "${http_inc}" 'access_log /dev/stdout access;'

  run 'false'
  assert_contains "${main_inc}" 'error_log /data/log/cube-proxy/error.log notice;'
  assert_contains "${http_inc}" 'access_log /data/log/cube-proxy/access.log access;'
}

test_cube_proxy_start_console_logs_truthy_values() {
  local value
  for value in 1 on TRUE Yes; do
    local main_inc="${TMP_DIR}/log_main-${value}.inc"
    local http_inc="${TMP_DIR}/log_http-${value}.inc"
    CUBE_PROXY_LOG_MAIN_INCLUDE_PATH="${main_inc}" \
    CUBE_PROXY_LOG_HTTP_INCLUDE_PATH="${http_inc}" \
    CUBE_PROXY_LOG_CONSOLE="${value}" \
      bash -c '
        set -euo pipefail
        source "'"${CUBE_PROXY_START_SH}"'"
        render_log_includes
      '
    assert_contains "${main_inc}" 'error_log /dev/stderr notice;'
    assert_contains "${http_inc}" 'access_log /dev/stdout access;'
  done
}

test_cube_proxy_start_rotate_script_skips_console_mode() {
  local log_dir="${TMP_DIR}/rotate-console"
  local stub_bin="${TMP_DIR}/rotate-stub-bin"
  local kill_marker="${TMP_DIR}/rotate-kill-called"

  mkdir -p "${log_dir}" "${stub_bin}"
  printf 'x\n' > "${log_dir}/access.log"
  printf 'x\n' > "${log_dir}/error.log"

  cat > "${stub_bin}/du" <<'EOF'
#!/bin/sh
echo 600000
EOF
  cat > "${stub_bin}/kill" <<EOF
#!/bin/sh
touch "${kill_marker}"
EOF
  chmod +x "${stub_bin}/du" "${stub_bin}/kill"

  PATH="${stub_bin}:${PATH}" \
  CUBE_PROXY_LOG_DIR="${log_dir}" \
  CUBE_PROXY_LOG_CONSOLE='true' \
    bash "${CUBE_PROXY_DIR}/rotate_nginx_log.sh"

  [[ -f "${log_dir}/access.log" && ! -e "${log_dir}/access.log."* ]] \
    || fail "console mode should not rotate nginx log files"
  [[ ! -e "${kill_marker}" ]] \
    || fail "console mode should not signal nginx for log rotation"
}

test_cube_proxy_start_discover_resolver_addresses
test_cube_proxy_start_build_resolver_include
test_cube_proxy_start_prepare_resolver_include_for_hostname
test_cube_proxy_start_prepare_resolver_include_for_hostname_with_space_before_semicolon
test_cube_proxy_start_always_writes_discovered_resolver
test_cube_proxy_start_registry_hostname_fails_without_resolver
test_cube_proxy_start_registry_hostname_uses_explicit_resolver_override
test_cube_proxy_start_hostname_uses_ipv6_resolver
test_cube_proxy_start_trailing_comment_hostname_fails_without_resolver
test_cube_proxy_start_uses_global_conf_over_unconsumed_env
test_cube_proxy_start_ip_targets_succeed_without_resolver
test_cube_proxy_trace_hostname_without_resolver
test_cube_proxy_start_unparseable_redis_host_fails_without_resolver
test_cube_proxy_start_prepare_resolver_include_fails_without_resolver
test_cube_proxy_start_rejects_unspecified_ipv6_resolver
test_cube_proxy_start_uses_last_global_conf_redis_host
test_cube_proxy_start_ignores_overridden_unparseable_redis_host
test_cube_proxy_start_main_exits_when_resolver_preparation_fails
test_cube_proxy_start_discover_resolver_addresses_empty_and_missing
test_cube_proxy_start_propagates_resolver_discovery_failure
test_cube_proxy_start_build_metrics_include
test_cube_proxy_start_metrics_disabled_emits_no_server_block
test_cube_proxy_start_render_metrics_include_replaces_previous_value
test_cube_proxy_start_rejects_invalid_metrics_listen
test_cube_proxy_start_metrics_include_does_not_modify_nginx_conf
test_cube_proxy_start_console_logs_renders_stdout_targets
test_cube_proxy_start_console_logs_disabled_renders_file_targets
test_cube_proxy_start_console_logs_idempotent_and_toggle_back
test_cube_proxy_start_console_logs_truthy_values
test_cube_proxy_start_rotate_script_skips_console_mode

echo "CubeProxy start.sh tests OK"
