#!/usr/bin/env bash
# CubeSandbox transparent proxy — phase 1 entrypoint.
#
# Responsibilities (in order):
#   1. Assert CA cert+key exist, are readable, and match each other
#   2. Warn if CA expires within 30 days; fail if already expired
#   3. Assert placeholder cert/key exist (host pre-generates them)
#   4. Assert audit log dir is writable as cube-egress
#   5. nginx -t (config validity)
#   5b. Optional: write cube-egress/version.json for inventory (best-effort)
#   6. exec openresty as PID 1

set -euo pipefail

CA_DIR="/etc/cube/ca"
CA_CERT="${CA_DIR}/cube-root-ca.crt"
CA_KEY="${CA_DIR}/cube-root-ca.key"
PLACEHOLDER_CERT="${CA_DIR}/placeholder.crt"
PLACEHOLDER_KEY="${CA_DIR}/placeholder.key"
AUDIT_DIR="/data/log/cube-egress"
NGINX_BIN="/usr/local/openresty/nginx/sbin/nginx"
NGINX_CONF="${CUBE_EGRESS_NGINX_CONF:-/usr/local/openresty/nginx/conf/nginx.conf}"
METRICS_INCLUDE_PATH="${CUBE_EGRESS_METRICS_INCLUDE_PATH:-/usr/local/openresty/nginx/conf/includes/metrics_server.inc}"

log()   { printf '[entrypoint] %s\n' "$*" >&2; }
fatal() { log "FATAL: $*"; exit 1; }

wait_for_l3_fallback_ready() {
    local ready="${CUBE_EGRESS_L3_FALLBACK_READY:-/data/log/cube-egress/.l3-fallback-ready}"
    local timeout_s="${CUBE_EGRESS_L3_FALLBACK_WAIT_SECONDS:-60}"
    local waited_ms=0
    local timeout_ms

    case "${timeout_s}" in
        *[!0-9]*|"")
            fatal "invalid CUBE_EGRESS_L3_FALLBACK_WAIT_SECONDS: ${timeout_s}"
            ;;
    esac
    timeout_ms=$((10#${timeout_s} * 1000))

    while [[ ! -e "${ready}" ]]; do
        if (( waited_ms >= timeout_ms )); then
            fatal "L3 fallback sockopt not ready after ${timeout_s}s: ${ready}"
        fi
        if (( waited_ms == 0 )); then
            log "waiting for L3 fallback sockopt: ${ready}"
        fi
        sleep 0.2
        waited_ms=$((waited_ms + 200))
    done
    log "L3 fallback sockopt ready: ${ready}"
}

validate_ipv4_literal() {
    local value="$1"
    local name="${2:-IPv4 address}"
    local a b c d octet

    [[ "${value}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] \
        || fatal "invalid ${name}: ${value}"
    IFS=. read -r a b c d <<< "${value}"
    for octet in "${a}" "${b}" "${c}" "${d}"; do
        [[ "${octet}" =~ ^[0-9]{1,3}$ ]] || fatal "invalid ${name}: ${value}"
        (( 10#${octet} >= 0 && 10#${octet} <= 255 )) || fatal "invalid ${name}: ${value}"
    done
}

sandbox_gateway_ip_from_cidr() {
    local cidr="$1"
    local ip="${cidr%/*}"
    local mask="${cidr#*/}"
    local a b c d ip_int host_bits mask_int network_int

    [[ "${cidr}" == */* && "${ip}" != "${cidr}" && "${mask}" =~ ^[0-9]+$ ]] \
        || fatal "invalid CUBE_SANDBOX_NETWORK_CIDR: ${cidr}"
    validate_ipv4_literal "${ip}" "CUBE_SANDBOX_NETWORK_CIDR address"
    IFS=. read -r a b c d <<< "${ip}"

    host_bits=$(( 32 - 10#${mask} ))
    (( host_bits >= 1 && host_bits <= 31 )) || fatal "invalid CUBE_SANDBOX_NETWORK_CIDR mask: ${cidr}"
    ip_int=$(( (10#${a} << 24) + (10#${b} << 16) + (10#${c} << 8) + 10#${d} ))
    mask_int=$(( (0xFFFFFFFF << host_bits) & 0xFFFFFFFF ))
    network_int=$(( ip_int & mask_int ))

    printf '%s.%s.%s.%s\n' \
        "$(( ((network_int + 1) >> 24) & 255 ))" \
        "$(( ((network_int + 1) >> 16) & 255 ))" \
        "$(( ((network_int + 1) >> 8) & 255 ))" \
        "$(( (network_int + 1) & 255 ))"
}

configure_listen_ip() {
    local sandbox_network_cidr="${CUBE_SANDBOX_NETWORK_CIDR:-192.168.0.0/18}"
    local listen_ip
    listen_ip="$(sandbox_gateway_ip_from_cidr "${sandbox_network_cidr}")"
    validate_ipv4_literal "${listen_ip}" "CubeEgress listen IP"

    [[ -f "${NGINX_CONF}" ]] || fatal "nginx config missing: ${NGINX_CONF}"
    sed -i -E \
        -e "s/listen [0-9]+\.[0-9]+\.[0-9]+\.[0-9]+:8080 transparent reuseport;/listen ${listen_ip}:8080 transparent reuseport;/" \
        -e "s/listen [0-9]+\.[0-9]+\.[0-9]+\.[0-9]+:8443 ssl transparent reuseport;/listen ${listen_ip}:8443 ssl transparent reuseport;/" \
        "${NGINX_CONF}"
    grep -Fq "listen ${listen_ip}:8080 transparent reuseport;" "${NGINX_CONF}" \
        || fatal "failed to render HTTP listen IP in ${NGINX_CONF}"
    grep -Fq "listen ${listen_ip}:8443 ssl transparent reuseport;" "${NGINX_CONF}" \
        || fatal "failed to render HTTPS listen IP in ${NGINX_CONF}"
    log "nginx transparent listen IP: ${listen_ip}"
}

configure_admin_port() {
    # Loopback admin API for Cubelet policy push. Default 9091 avoids
    # colliding with CubeProxy plaintext gRPC on :9090 (all-in-one).
    local admin_port="${CUBE_EGRESS_ADMIN_PORT:-9091}"

    case "${admin_port}" in
        *[!0-9]*|"")
            fatal "invalid CUBE_EGRESS_ADMIN_PORT: ${admin_port}"
            ;;
    esac
    (( 10#${admin_port} >= 1 && 10#${admin_port} <= 65535 )) \
        || fatal "CUBE_EGRESS_ADMIN_PORT out of range: ${admin_port}"

    [[ -f "${NGINX_CONF}" ]] || fatal "nginx config missing: ${NGINX_CONF}"
    sed -i -E \
        -e "s/listen 127\\.0\\.0\\.1:[0-9]+;/listen 127.0.0.1:${admin_port};/" \
        "${NGINX_CONF}"
    grep -Fq "listen 127.0.0.1:${admin_port};" "${NGINX_CONF}" \
        || fatal "failed to render admin listen port in ${NGINX_CONF}"
    log "nginx admin listen: 127.0.0.1:${admin_port}"
}

configure_metrics_listener() {
    # Optional dedicated metrics-only listener (e.g. <podIP>:19091 in K8s
    # Pod-network mode). Empty disables the extra listener so one-click and
    # host-network deployments keep only the loopback admin socket.
    local listen="${CUBE_EGRESS_METRICS_LISTEN:-}"
    local admin_port="${CUBE_EGRESS_ADMIN_PORT:-9091}"
    local include_dir host port tmp

    include_dir="$(dirname "${METRICS_INCLUDE_PATH}")"
    mkdir -p "${include_dir}" \
        || fatal "cannot create metrics include dir: ${include_dir}"

    if [[ -z "${listen}" ]]; then
        printf '# cube-egress dedicated metrics listener disabled\n' > "${METRICS_INCLUDE_PATH}"
        return 0
    fi

    if [[ "${listen}" =~ [[:space:]] || "${listen}" == *[\;\{\}\$\`\"\\]* ]]; then
        fatal "invalid CUBE_EGRESS_METRICS_LISTEN: ${listen}"
    fi
    if [[ "${listen}" != *:* ]]; then
        fatal "CUBE_EGRESS_METRICS_LISTEN must be <ipv4>:<port>: ${listen}"
    fi

    host="${listen%:*}"
    port="${listen##*:}"
    validate_ipv4_literal "${host}" "CUBE_EGRESS_METRICS_LISTEN host"
    case "${port}" in
        *[!0-9]*|"")
            fatal "invalid CUBE_EGRESS_METRICS_LISTEN port: ${port}"
            ;;
    esac
    (( 10#${port} >= 1 && 10#${port} <= 65535 )) \
        || fatal "CUBE_EGRESS_METRICS_LISTEN port out of range: ${port}"
    (( 10#${port} != 10#${admin_port} )) \
        || fatal "CUBE_EGRESS_METRICS_LISTEN port ${port} must differ from CUBE_EGRESS_ADMIN_PORT ${admin_port}"

    tmp="${METRICS_INCLUDE_PATH}.tmp.$$"
    cat > "${tmp}" <<EOF
server {
    listen ${host}:${port};
    server_name _;
    keepalive_timeout 5s;
    client_header_timeout 5s;
    client_body_timeout 5s;
    access_log off;
    location = /metrics {
        content_by_lua_block {
            ngx.header["Content-Type"] = "text/plain; version=0.0.4; charset=utf-8"
            ngx.print(require("metrics").render_prometheus())
        }
    }
    location / {
        return 404;
    }
}
EOF
    mv -f "${tmp}" "${METRICS_INCLUDE_PATH}"
    log "nginx metrics listen: ${host}:${port}"
}

main() {
# -------- 0. Must run as root --------
# Several downstream steps require uid 0:
#   - chown the bind-mounted audit dir (CAP_CHOWN)
#   - nginx master chown'ing temp dirs; workers drop to cube-egress
# A `USER` directive in the base image can silently leak through and
# make this container a non-root one; catch that here rather than
# failing later with confusing "Operation not permitted" lines from
# nginx master's mkdir/chown.
my_uid="$(id -u)"
if [[ "${my_uid}" != "0" ]]; then
    fatal "entrypoint must run as root (uid 0), got uid ${my_uid}; \
check Dockerfile USER directive and \`docker run --user\` flag"
fi

# Diagnostic: capability set we actually ended up with. Surfaces missing
# CAP_CHOWN / CAP_SETUID / CAP_SETGID early instead of failing inside
# nginx master with a confusing "Operation not permitted".
if command -v capsh >/dev/null 2>&1; then
    log "caps: $(capsh --print | sed -n 's/^Current: //p')"
elif [[ -r /proc/self/status ]]; then
    log "caps (raw): $(awk '/^Cap(Inh|Prm|Eff|Bnd):/' /proc/self/status | tr '\n' ' ')"
fi

# -------- 1. CA presence --------
[[ -f "${CA_CERT}" ]] || fatal "CA cert missing: ${CA_CERT} (bind-mount ${CA_DIR}?)"
[[ -f "${CA_KEY}"  ]] || fatal "CA key missing:  ${CA_KEY}"
[[ -r "${CA_CERT}" ]] || fatal "CA cert not readable: ${CA_CERT}"
[[ -r "${CA_KEY}"  ]] || fatal "CA key not readable:  ${CA_KEY}"

# -------- 2. CA validity & cert/key match --------
cert_pubhash="$(openssl x509 -in "${CA_CERT}" -noout -pubkey 2>/dev/null \
                  | openssl pkey -pubin -outform DER 2>/dev/null \
                  | openssl dgst -sha256 \
                  || true)"
key_pubhash="$(openssl pkey -in "${CA_KEY}" -pubout -outform DER 2>/dev/null \
                 | openssl dgst -sha256 \
                 || true)"
[[ -n "${cert_pubhash}" ]] || fatal "CA cert unparseable: ${CA_CERT}"
[[ -n "${key_pubhash}"  ]] || fatal "CA key unparseable:  ${CA_KEY}"
[[ "${cert_pubhash}" == "${key_pubhash}" ]] \
    || fatal "CA cert and key do not match"

ca_not_after="$(openssl x509 -in "${CA_CERT}" -noout -enddate | sed 's/^notAfter=//')"
# Use openssl -checkend rather than `date -d` parsing — alpine's busybox
# `date` does not understand the openssl notAfter free-form text
# ("Mon DD HH:MM:SS YYYY GMT") and would silently bypass the expiry check.
if ! openssl x509 -in "${CA_CERT}" -noout -checkend 0 >/dev/null 2>&1; then
    fatal "CA already expired at ${ca_not_after}"
elif ! openssl x509 -in "${CA_CERT}" -noout -checkend $((30 * 86400)) >/dev/null 2>&1; then
    log "WARN: CA expires within 30 days (${ca_not_after}); plan rotation"
else
    log "CA valid until ${ca_not_after}"
fi

# -------- 3. Placeholder cert (must be pre-generated on host) --------
# CA dir is bind-mounted :ro, so generation in-container is not viable.
# nginx parses ssl_certificate at config load and requires a real cert; this
# placeholder is replaced at every TLS handshake by ssl_certificate_by_lua_block.
[[ -f "${PLACEHOLDER_CERT}" ]] || fatal "placeholder cert missing: ${PLACEHOLDER_CERT}; \
pre-generate on host: openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
-days 36500 -nodes -batch -subj /CN=cube-egress-placeholder -keyout placeholder.key -out placeholder.crt"
[[ -f "${PLACEHOLDER_KEY}"  ]] || fatal "placeholder key missing: ${PLACEHOLDER_KEY}"

# Drop a leftover ready file before waiting for the current attach.
# The audit dir may already be owned by cube-egress from a previous
# start, and this container has CAP_CHOWN without CAP_DAC_OVERRIDE.
if [[ -d "${AUDIT_DIR}" ]]; then
    chown 0:0 "${AUDIT_DIR}" \
        || fatal "chown ${AUDIT_DIR} to root failed: need --cap-add=CHOWN"
fi
rm -f "${CUBE_EGRESS_L3_FALLBACK_READY:-/data/log/cube-egress/.l3-fallback-ready}"

# -------- 4. Audit dir writable as cube-egress --------
# Parent /data/log is typically bind-mounted from the host. Create the
# cube-egress subdirectory if node init has not already done so (K8s path
# only mkdir's /data/log). Workers run as cube-egress (uid 8049) and write
# access.jsonl in init_worker_by_lua (audit.lua: open with O_APPEND|O_CREAT).
if [[ ! -d "${AUDIT_DIR}" ]]; then
    log "audit dir missing: ${AUDIT_DIR}; creating"
    mkdir -p "${AUDIT_DIR}" \
        || fatal "cannot create audit dir: ${AUDIT_DIR} (is /data/log mounted writable?)"
fi

audit_uid="$(stat -c '%u' "${AUDIT_DIR}")"
if [[ "${audit_uid}" != "8049" ]]; then
    log "audit dir owner is uid ${audit_uid}, expected 8049; chowning"
    chown 8049:8049 "${AUDIT_DIR}" \
        || fatal "chown ${AUDIT_DIR} failed: need --cap-add=CHOWN, or chown 8049:8049 on host"
fi

# Confirm owner has write+exec via mode bits (stat %a → octal like 755 or
# 1755 if sticky/setuid bits set, hence %10 to isolate the owner triad).
audit_mode="$(stat -c '%a' "${AUDIT_DIR}")"
owner_bits=$(( 10#${audit_mode} / 100 % 10 ))
if (( (owner_bits & 3) != 3 )); then
    fatal "audit dir mode ${audit_mode} lacks owner rwx bits: ${AUDIT_DIR}"
fi

# -------- 5. Render listener IP / admin port and validate nginx config --------
configure_listen_ip
configure_admin_port
configure_metrics_listener
log "Running nginx -t"
"${NGINX_BIN}" -t

# Cubelet attaches the GETSOCKOPT program to this container's cgroup
# while start.sh is still PID 1. Wait for that attach before nginx
# starts; a missing hook after the timeout is fatal because unnamed L7
# identities would otherwise have no live L3 fallback verdict.
wait_for_l3_fallback_ready

# -------- 5b. Version marker for inventory (optional) --------
# Write TOOLBOX/cube-egress/version.json when toolbox is mounted and writable.
# Skip when toolbox is absent (e.g. one-click without that mount).
json_string_field() {
    sed -n "s/.*\"${1}\"[[:space:]]*:[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p" "${2}" | head -n1
}

publish_version_json() {
    local src="${CUBE_EGRESS_VERSION_JSON:-/etc/cube/version.json}"
    local dst="${CUBE_EGRESS_VERSION_PATH:-/usr/local/services/cubetoolbox/cube-egress/version.json}"
    local dst_dir toolbox_root ver commit built tmp

    dst_dir="$(dirname "${dst}")"
    toolbox_root="$(dirname "${dst_dir}")"
    if [[ ! -d "${dst_dir}" ]]; then
        if [[ -d "${toolbox_root}" && -w "${toolbox_root}" ]]; then
            mkdir -p "${dst_dir}" || {
                log "version.json skipped: cannot mkdir ${dst_dir}"
                return 0
            }
        else
            log "version.json skipped: ${dst_dir} not present"
            return 0
        fi
    fi
    [[ -w "${dst_dir}" ]] || {
        log "version.json skipped: ${dst_dir} not writable"
        return 0
    }
    [[ -f "${src}" ]] || {
        log "version.json skipped: missing ${src}"
        return 0
    }

    ver="$(json_string_field version "${src}")"
    commit="$(json_string_field commit "${src}")"
    built="$(json_string_field build_time "${src}")"
    [[ -n "${ver}" ]] || {
        log "version.json skipped: empty version in ${src}"
        return 0
    }
    case "${ver}${commit}${built}" in
        *\"*|*$'\n'*|*\\*) log "version.json skipped: unsafe token in ${src}"; return 0 ;;
    esac

    tmp="${dst}.tmp.$$"
    printf '%s\n' "{\"schema_version\":1,\"components\":{\"cube-egress\":{\"version\":\"${ver}\",\"commit\":\"${commit}\",\"build_time\":\"${built}\"}}}" > "${tmp}"
    mv -f "${tmp}" "${dst}"
    log "wrote ${dst} (version=${ver})"
}
publish_version_json

# -------- 6. exec openresty (becomes PID 1) --------
log "Starting openresty (PID 1)"
exec "${NGINX_BIN}" -g "daemon off;"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
