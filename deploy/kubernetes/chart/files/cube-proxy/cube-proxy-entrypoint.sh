#!/bin/sh
# Cube Proxy entrypoint script.
#
# Extracted from the chart-embedded shell in templates/proxy.yaml so
# that it can be linted (`shellcheck`), unit-tested, and reviewed as a
# proper source file rather than an inline command list.
#
# Contract:
# Reads the following env vars (populated by the Chart in the Pod spec):
#   CUBE_PROXY_HTTP_LISTEN_PORT   - digits only, target HTTP listen port
#   CUBE_PROXY_HTTPS_LISTEN_PORT  - digits only, target HTTPS listen port
#   CUBE_PROXY_GRPC_LISTEN_PORT   - digits only, target plaintext gRPC listen port
#   CUBE_PROXY_ADMIN_LISTEN       - admin server listen address (default 0.0.0.0)
#   CUBE_PROXY_ADMIN_PORT         - admin server port (default 8082)
#   CUBE_PROXY_ADMIN_TOKEN        - required env-only secret for /admin/*
#   CUBE_PROXY_RESOLVER_ADDRS     - space-separated nameservers; empty means
#                                   read from /etc/resolv.conf
#   CUBE_PROXY_RESOLVER_VALID     - nginx `valid=` duration
#   CUBE_PROXY_RESOLVER_TIMEOUT   - nginx `resolver_timeout` value
#   CUBE_PROXY_RESOLVER_IPV6      - on/off
#   REDIS_HOST, REDIS_PORT, REDIS_PASSWORD, REDIS_DB
#   REDIS_MASTER_NAME, REDIS_SENTINEL_NODES, REDIS_SENTINEL_PASSWORD
#   TIMEOUT_MIN, TIMEOUT_MAX
#   NODE_IP; start.sh uses CUBE_IDLE_MASTER_ADDR and CUBE_IDLE_PROXY_TOKEN for wake
# Rewrites nginx.conf listen ports / admin bind in-place, then generates
# /usr/local/openresty/nginx/conf/global/global.conf and execs start.sh.

set -eu

mkdir -p /usr/local/openresty/nginx/conf/global /data /data/log/cube-proxy /cache

CUBE_PROXY_GRPC_LISTEN_PORT="${CUBE_PROXY_GRPC_LISTEN_PORT:-9090}"

case "${CUBE_PROXY_HTTP_LISTEN_PORT}:${CUBE_PROXY_HTTPS_LISTEN_PORT}:${CUBE_PROXY_GRPC_LISTEN_PORT}" in
  *[!0-9:]*|:*|*:|::*|*::*)
    echo "invalid CubeProxy listen ports: http=${CUBE_PROXY_HTTP_LISTEN_PORT} https=${CUBE_PROXY_HTTPS_LISTEN_PORT} grpc=${CUBE_PROXY_GRPC_LISTEN_PORT}" >&2
    exit 1
    ;;
esac

admin_listen="${CUBE_PROXY_ADMIN_LISTEN:-0.0.0.0}"
admin_port="${CUBE_PROXY_ADMIN_PORT:-8082}"
case "${admin_port}" in
  *[!0-9]*|"")
    echo "invalid CubeProxy admin port: ${admin_port}" >&2
    exit 1
    ;;
esac
case "${admin_listen}" in
  *[\;\{\}\$\`\"\\]*)
    echo "invalid CubeProxy admin listen address: ${admin_listen}" >&2
    exit 1
    ;;
esac

sed -i \
  -e "s/listen 8081 reuseport;/listen ${CUBE_PROXY_HTTP_LISTEN_PORT} reuseport;/g" \
  -e "s/listen 8080 ssl reuseport;/listen ${CUBE_PROXY_HTTPS_LISTEN_PORT} ssl reuseport;/g" \
  -e "s/listen 9090 http2 reuseport;/listen ${CUBE_PROXY_GRPC_LISTEN_PORT} http2 reuseport;/g" \
  -e "s/set \\\$host_proxy_port 8081;/set \\\$host_proxy_port ${CUBE_PROXY_HTTP_LISTEN_PORT};/g" \
  -e "s/set \\\$host_proxy_port 8080;/set \\\$host_proxy_port ${CUBE_PROXY_HTTPS_LISTEN_PORT};/g" \
  -e "s/listen 127\\.0\\.0\\.1:8082;/listen ${admin_listen}:${admin_port};/g" \
  /usr/local/openresty/nginx/conf/nginx.conf

escape_nginx_value() {
  printf '%s' "$1" | sed 's/[\\"]/\\&/g'
}

: "${CUBE_PROXY_ADMIN_TOKEN:?CubeProxy admin listener requires its release Secret credential}"

resolver_addrs="${CUBE_PROXY_RESOLVER_ADDRS:-}"
if [ -z "${resolver_addrs}" ]; then
  resolver_addrs="$(awk '/^nameserver[[:space:]]+/ { printf "%s ", $2 }' /etc/resolv.conf | sed 's/[[:space:]]*$//')"
fi
[ -n "${resolver_addrs}" ] || {
  echo "unable to determine nginx DNS resolver for CubeProxy Redis lookups" >&2
  exit 1
}
case "${resolver_addrs}${CUBE_PROXY_RESOLVER_VALID}${CUBE_PROXY_RESOLVER_TIMEOUT}${CUBE_PROXY_RESOLVER_IPV6}" in
  *[\;\{\}\$\`]*)
    echo "invalid CubeProxy resolver configuration" >&2
    exit 1
    ;;
esac

cat > /usr/local/openresty/nginx/conf/global/global.conf <<EOF
resolver ${resolver_addrs} valid=${CUBE_PROXY_RESOLVER_VALID} ipv6=${CUBE_PROXY_RESOLVER_IPV6};
resolver_timeout ${CUBE_PROXY_RESOLVER_TIMEOUT};
set \$redis_ip "$(escape_nginx_value "${REDIS_HOST:-}")";
set \$redis_port "$(escape_nginx_value "${REDIS_PORT:-6379}")";
set \$redis_pd "$(escape_nginx_value "${REDIS_PASSWORD:-}")";
set \$redis_cluster_nodes "$(escape_nginx_value "${REDIS_CLUSTER_NODES:-}")";
set \$redis_master_name "$(escape_nginx_value "${REDIS_MASTER_NAME:-}")";
set \$redis_sentinel_nodes "$(escape_nginx_value "${REDIS_SENTINEL_NODES:-}")";
set \$redis_sentinel_pd "$(escape_nginx_value "${REDIS_SENTINEL_PASSWORD:-}")";
set \$redis_index "$(escape_nginx_value "${REDIS_DB:-0}")";
set \$timeout_min "$(escape_nginx_value "${TIMEOUT_MIN}")";
set \$timeout_max "$(escape_nginx_value "${TIMEOUT_MAX}")";
set \$cube_proxy_host_ip "$(escape_nginx_value "${NODE_IP}")";
EOF

exec /usr/local/openresty/nginx/sbin/start.sh
