#!/usr/bin/env bash
set -euo pipefail

TOOLBOX_ROOT="${TOOLBOX_ROOT:-/usr/local/services/cubetoolbox}"
CUBELET_BIN="${TOOLBOX_ROOT}/Cubelet/bin/cubelet"
CUBELET_CONFIG="${TOOLBOX_ROOT}/Cubelet/config/config.toml"
CUBELET_DYNAMICCONF="${CUBELET_DYNAMICCONF:-${TOOLBOX_ROOT}/Cubelet/dynamicconf/conf.yaml}"
CUBE_KERNEL_DIR="${TOOLBOX_ROOT}/cube-kernel-scf"
if [[ -z "${CUBE_MASTER_HTTP_ADDR:-}" ]]; then
  # Do not fall back to a hardcoded namespace like cube-system: when this env
  # var is missing it means the DaemonSet template did not inject the endpoint
  # for the current release/namespace, and silently defaulting would target
  # the wrong control plane. Fail fast so the operator notices.
  printf '[cube-node-entrypoint] FATAL: CUBE_MASTER_HTTP_ADDR is empty. The chart must inject it from cube.masterEndpoint helper.\n' >&2
  exit 1
fi
CUBE_PVM_ENABLE="${CUBE_PVM_ENABLE:-1}"
CUBE_SANDBOX_AUTO_DETECT_ETH="${CUBE_SANDBOX_AUTO_DETECT_ETH:-true}"
STATE_DIR="${STATE_DIR:-/var/lib/cube-node-bootstrap}"

log() { printf '[cube-node-entrypoint] %s\n' "$*"; }
fail() { printf '[cube-node-entrypoint] ERROR: %s\n' "$*" >&2; exit 1; }

apply_effective_pvm_from_state() {
  local path="${STATE_DIR}/effective-pvm"
  local val
  [[ -f "${path}" ]] || return 0
  val="$(tr -d '[:space:]' < "${path}" 2>/dev/null || true)"
  case "${val}" in
    0|1)
      CUBE_PVM_ENABLE="${val}"
      export CUBE_PVM_ENABLE
      log "CUBE_PVM_ENABLE overridden from ${path}=${val}"
      ;;
  esac
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || fail "missing command in cube-node image: $1"
}

select_guest_kernel() {
  local target="vmlinux-bm"
  case "${CUBE_PVM_ENABLE}" in
    1|true|TRUE|yes|YES) target="vmlinux-pvm" ;;
    0|false|FALSE|no|NO) target="vmlinux-bm" ;;
    *) fail "unsupported CUBE_PVM_ENABLE=${CUBE_PVM_ENABLE}; expected true/false" ;;
  esac
  [[ -f "${CUBE_KERNEL_DIR}/${target}" && -s "${CUBE_KERNEL_DIR}/${target}" ]] || fail "missing or empty guest kernel: ${CUBE_KERNEL_DIR}/${target}"
  ln -sfn "${target}" "${CUBE_KERNEL_DIR}/vmlinux"
  log "selected guest kernel: ${CUBE_KERNEL_DIR}/vmlinux -> ${target}"
}

detect_primary_interface() {
  ip route get 1.1.1.1 2>/dev/null | awk '
    {
      for (i = 1; i <= NF; i++) {
        if ($i == "dev" && (i + 1) <= NF) {
          print $(i + 1)
          exit
        }
      }
    }'
}

validate_runtime_commands() {
  for cmd in mkfs.ext4 mount umount losetup cube-runtime containerd-shim-cube-rs cubecli cubevsmapdump; do
    require_cmd "${cmd}"
  done
}

patch_common_yaml_list() {
  local key="$1"
  local raw_values="$2"
  [[ -n "${raw_values//[[:space:],;]/}" ]] || return 0

  local tmp_file
  tmp_file="$(mktemp "${CUBELET_DYNAMICCONF}.XXXXXX")"
  if ! awk -v key="${key}" -v raw_values="${raw_values}" '
    BEGIN {
      trimmed = raw_values
      gsub(/^[[:space:]]+|[[:space:]]+$/, "", trimmed)
      if (trimmed == "[]") {
        explicit_empty = 1
      } else {
        gsub(/[,;]/, " ", trimmed)
        count = split(trimmed, raw, /[[:space:]]+/)
        for (i = 1; i <= count; i++) {
          if (raw[i] != "") {
            values[++value_count] = raw[i]
          }
        }
      }
    }
    function emit(indent,    i, item) {
      if (explicit_empty || value_count == 0) {
        print indent key ": []"
        emitted = 1
        return
      }
      print indent key ":"
      for (i = 1; i <= value_count; i++) {
        item = values[i]
        gsub(/"/, "\\\"", item)
        print indent "  - \"" item "\""
      }
      emitted = 1
    }
    function flush_pending(    i) {
      for (i = 1; i <= pending_count; i++) {
        print pending[i]
      }
      pending_count = 0
    }
    skipping {
      if ($0 ~ /^[[:space:]]*(#.*)?$/) {
        pending[++pending_count] = $0
        next
      }
      line_indent = match($0, /[^[:space:]]/) - 1
      if (line_indent > key_indent || (line_indent == key_indent && $0 ~ /^[[:space:]]*(-([[:space:]]|$)|\])/)) {
        pending_count = 0
        next
      }
      skipping = 0
      flush_pending()
    }
    /^common:[[:space:]]*((\{\}|null|~)[[:space:]]*)?(#.*)?$/ {
      in_common = 1
      common_indent = ""
      if ($0 ~ /^common:[[:space:]]*(\{\}|null|~)/) {
        print "common:"
      } else {
        print
      }
      next
    }
    in_common && /^[^[:space:]#][^:]*:/ {
      if (!emitted) {
        emit(common_indent != "" ? common_indent : "  ")
      }
      in_common = 0
    }
    in_common && $0 !~ /^[[:space:]]*(#.*)?$/ {
      line_indent = match($0, /[^[:space:]]/) - 1
      if (common_indent == "" && line_indent > 0) {
        common_indent = substr($0, 1, line_indent)
      }
      if (common_indent != "" && substr($0, 1, line_indent) == common_indent && $0 ~ "^[[:space:]]*" key ":[[:space:]]*.*$") {
        emit(common_indent)
        key_indent = line_indent
        skipping = 1
        pending_count = 0
        next
      }
    }
    {
      print
    }
    END {
      if (skipping) {
        skipping = 0
        flush_pending()
      }
      if (in_common && !emitted) {
        emit(common_indent != "" ? common_indent : "  ")
      }
    }
  ' "${CUBELET_DYNAMICCONF}" > "${tmp_file}"; then
    rm -f "${tmp_file}"
    return 1
  fi
  chmod --reference="${CUBELET_DYNAMICCONF}" "${tmp_file}" 2>/dev/null || chmod 0644 "${tmp_file}"
  if ! mv -f "${tmp_file}" "${CUBELET_DYNAMICCONF}" 2>/dev/null; then
    cat "${tmp_file}" > "${CUBELET_DYNAMICCONF}"
    rm -f "${tmp_file}"
  fi
  log "patched ${key} in ${CUBELET_DYNAMICCONF}"
}

configure_sandbox_dns() {
  if [[ -z "${CUBE_SANDBOX_DNS_SERVERS:-}" && "${CUBE_SANDBOX_DNS_FOLLOW_NODE:-false}" == "true" ]]; then
    CUBE_SANDBOX_DNS_SERVERS="$(
      awk '
        /^nameserver[[:space:]]+/ {
          ip=$2
          if (ip ~ /^127\./) next
          if (ip ~ /^169\.254\./) next
          if (ip == "::1") next
          if (seen[ip]++) next
          if (n++) printf ","
          printf "%s", ip
        }
      ' /etc/resolv.conf || true
    )"
    if [[ -z "${CUBE_SANDBOX_DNS_SERVERS}" ]]; then
      log "WARNING: no usable node DNS found; verify guest DNS configuration manually"
    else
      log "sandbox DNS follow-node nameservers: ${CUBE_SANDBOX_DNS_SERVERS}"
    fi
    if [[ -z "${CUBE_SANDBOX_DNS_SEARCHES:-}" ]]; then
      CUBE_SANDBOX_DNS_SEARCHES="$(
        awk '
          /^[[:space:]]*#/ { next }
          /^search[[:space:]]+/ {
            for (i = 2; i <= NF; i++) {
              if ($i ~ /^[#;]/) break
              if (seen[$i]++) continue
              if (n++) printf ","
              printf "%s", $i
            }
          }
        ' /etc/resolv.conf || true
      )"
      log "sandbox DNS follow-node searches: ${CUBE_SANDBOX_DNS_SEARCHES:-<empty>}"
    fi
    if [[ -z "${CUBE_SANDBOX_DNS_OPTIONS:-}" ]]; then
      CUBE_SANDBOX_DNS_OPTIONS="$(
        awk '
          /^[[:space:]]*#/ { next }
          /^options[[:space:]]+/ {
            for (i = 2; i <= NF; i++) {
              if ($i ~ /^[#;]/) break
              if (seen[$i]++) continue
              if (n++) printf ","
              printf "%s", $i
            }
          }
        ' /etc/resolv.conf || true
      )"
      log "sandbox DNS follow-node options: ${CUBE_SANDBOX_DNS_OPTIONS:-<empty>}"
    fi
  fi
  if [[ -v CUBE_SANDBOX_OPERATOR_ALLOW_OUT ]]; then
    if [[ -z "${CUBE_SANDBOX_OPERATOR_ALLOW_OUT//[[:space:],;]/}" ]]; then
      patch_common_yaml_list operator_allow_out "[]"
    else
      patch_common_yaml_list operator_allow_out "${CUBE_SANDBOX_OPERATOR_ALLOW_OUT}"
    fi
  fi
  patch_common_yaml_list default_dns_servers "${CUBE_SANDBOX_DNS_SERVERS:-}"
  patch_common_yaml_list default_dns_searches "${CUBE_SANDBOX_DNS_SEARCHES:-}"
  patch_common_yaml_list default_dns_options "${CUBE_SANDBOX_DNS_OPTIONS:-}"
}

[[ -x "${CUBELET_BIN}" ]] || fail "missing executable: ${CUBELET_BIN}"
[[ -f "${CUBELET_CONFIG}" ]] || fail "missing config: ${CUBELET_CONFIG}"
[[ -f "${CUBELET_DYNAMICCONF}" ]] || fail "missing dynamic config: ${CUBELET_DYNAMICCONF}"
[[ -n "${CUBE_SANDBOX_NODE_ID:-}${CUBE_SANDBOX_NODE_IP:-}" ]] || fail "CUBE_SANDBOX_NODE_ID or CUBE_SANDBOX_NODE_IP is required"

validate_runtime_commands
apply_effective_pvm_from_state
select_guest_kernel

# Escape backslashes, ampersands, and forward slashes so they cannot terminate
# or reinterpret the sed replacement expression when the input comes from
# operator-supplied env vars (endpoint URLs, interface names, CIDRs, etc.).
sed_escape_replacement() {
  printf '%s' "$1" | sed -e 's/[\\&|]/\\&/g' -e 's/[/]/\\\//g'
}

# normalize_uint <value>
# Prints <value> without leading zeros ("0300" -> "300"); TOML integers may not have any.
normalize_uint() {
  local normalized
  normalized="$(printf '%s' "$1" | sed 's/^0*//')"
  printf '%s\n' "${normalized:-0}"
}

# patch_int_key_in_section <cfg> <section> <key> <int-value>
#
# Sets <key> = <value> in one TOML table, replacing a live or commented line or
# appending the key if absent. Fails unless the table appears exactly once.
patch_int_key_in_section() {
  local cfg="$1"
  local section="$2"
  local key="$3"
  local value="$4"
  local header="[plugins.\"${section}\"]"
  local tmp
  local section_count
  local key_count
  local counts

  tmp="$(mktemp "${cfg}.XXXXXX")"
  awk -v header="${header}" -v key="${key}" -v value="${value}" '
    function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
    function flush() {
      if (in_section && !written) {
        print "    " key " = " value
        written = 1
      }
    }
    {
      t = trim($0)
      if (t == header) {
        in_section = 1
        written = 0
        print
        next
      }
      if (in_section && substr(t, 1, 1) == "[") {
        flush()
        in_section = 0
      }
      if (in_section) {
        candidate = t
        sub(/^#[[:space:]]*/, "", candidate)
        if (candidate ~ ("^" key "[[:space:]]*=")) {
          if (!written) {
            print "    " key " = " value
            written = 1
          }
          next
        }
      }
      print
    }
    END { flush() }
  ' "${cfg}" > "${tmp}"

  # Count the target table and its key/value line; keys in other tables are irrelevant.
  counts="$(awk -v header="${header}" -v key="${key}" -v value="${value}" '
    function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
    {
      t = trim($0)
      if (t == header) {
        section_count++
        in_section = 1
        next
      }
      if (in_section && substr(t, 1, 1) == "[") {
        in_section = 0
      }
      if (in_section && t !~ /^#/) {
        eq = index(t, "=")
        if (eq > 0 && trim(substr(t, 1, eq - 1)) == key && trim(substr(t, eq + 1)) == value) {
          key_count++
        }
      }
    }
    END { printf "%d %d\n", section_count + 0, key_count + 0 }
  ' "${tmp}")"
  section_count="${counts%% *}"
  key_count="${counts##* }"
  if [[ "${section_count}" -ne 1 || "${key_count}" -ne 1 ]]; then
    rm -f "${tmp}"
    fail "cannot set ${key} in ${header}: section_count=${section_count} key_count=${key_count}"
  fi
  cat "${tmp}" > "${cfg}"
  rm -f "${tmp}"
}

[[ -n "${CUBE_OPS_ENDPOINT:-}" ]] || fail "CUBE_OPS_ENDPOINT is required"
[[ -n "${CUBE_MASTER_HTTP_ADDR:-}" ]] || fail "CUBE_MASTER_HTTP_ADDR is required"
CUBE_OPS_ESC="$(sed_escape_replacement "${CUBE_OPS_ENDPOINT}")"
CUBE_MASTER_HTTP_ESC="$(sed_escape_replacement "${CUBE_MASTER_HTTP_ADDR}")"
sed -i -e "s#^\([[:space:]]*meta_server_endpoint:[[:space:]]*\).*#\1\"${CUBE_OPS_ESC}\"#" "${CUBELET_DYNAMICCONF}"
sed -i -e "s#^\([[:space:]]*cubemaster_http_addr:[[:space:]]*\).*#\1\"${CUBE_MASTER_HTTP_ESC}\"#" "${CUBELET_DYNAMICCONF}"
# Warehouse downloads use the same CubeOps as node register/heartbeat.
# CUBE_OPS_ADDR overrides; otherwise http(s):// is added to CUBE_OPS_ENDPOINT.
CUBELET_CUBEOPS_ADDR="${CUBE_OPS_ADDR:-${CUBE_OPS_ENDPOINT}}"
if [[ "${CUBELET_CUBEOPS_ADDR}" != http://* && "${CUBELET_CUBEOPS_ADDR}" != https://* ]]; then
  CUBELET_CUBEOPS_ADDR="http://${CUBELET_CUBEOPS_ADDR}"
fi
CUBE_OPS_ADDR_ESC="$(sed_escape_replacement "${CUBELET_CUBEOPS_ADDR}")"
if grep -Eq '^[[:space:]]*cubeops_addr[[:space:]]*=' "${CUBELET_CONFIG}"; then
  sed -i -e "s#^[[:space:]]*cubeops_addr[[:space:]]*=.*#    cubeops_addr = \"${CUBE_OPS_ADDR_ESC}\"#" "${CUBELET_CONFIG}"
else
  sed -i -e "/node_status_update_frequency/a\\    cubeops_addr = \"${CUBE_OPS_ADDR_ESC}\"" "${CUBELET_CONFIG}"
fi
configure_sandbox_dns

if [[ -z "${CUBE_SANDBOX_ETH_NAME:-}" && "${CUBE_SANDBOX_AUTO_DETECT_ETH}" == "true" ]]; then
  CUBE_SANDBOX_ETH_NAME="$(detect_primary_interface || true)"
  if [[ -n "${CUBE_SANDBOX_ETH_NAME}" ]]; then
    log "auto detected primary interface: ${CUBE_SANDBOX_ETH_NAME}"
  else
    log "primary interface auto detection failed; keeping packaged Cubelet eth_name"
  fi
fi
if [[ -n "${CUBE_SANDBOX_ETH_NAME:-}" ]]; then
  ETH_ESC="$(sed_escape_replacement "${CUBE_SANDBOX_ETH_NAME}")"
  sed -i "s/eth_name = \"[^\"]*\"/eth_name = \"${ETH_ESC}\"/" "${CUBELET_CONFIG}"
fi
if [[ -n "${CUBE_SANDBOX_NETWORK_CIDR:-}" ]]; then
  CIDR_ESC="$(sed_escape_replacement "${CUBE_SANDBOX_NETWORK_CIDR}")"
  sed -i "s|cidr = \"[^\"]*\"|cidr = \"${CIDR_ESC}\"|" "${CUBELET_CONFIG}"
fi
if [[ -n "${CUBE_EGRESS_ADMIN_PORT:-}" ]]; then
  [[ "${CUBE_EGRESS_ADMIN_PORT}" =~ ^[0-9]+$ ]] || fail "CUBE_EGRESS_ADMIN_PORT must be a positive integer"
  EGRESS_ADMIN_URL="http://127.0.0.1:${CUBE_EGRESS_ADMIN_PORT}"
  EGRESS_ADMIN_URL_ESC="$(sed_escape_replacement "${EGRESS_ADMIN_URL}")"
  sed -i "s|cube_egress_admin_url = \"[^\"]*\"|cube_egress_admin_url = \"${EGRESS_ADMIN_URL_ESC}\"|" "${CUBELET_CONFIG}"
fi
if [[ -n "${CUBE_TAP_INIT_NUM:-}" ]]; then
  # Reject anything that is not an integer so operators cannot inject
  # replacement content via numeric-looking env variables.
  [[ "${CUBE_TAP_INIT_NUM}" =~ ^[0-9]+$ ]] || fail "CUBE_TAP_INIT_NUM must be a non-negative integer"
  patch_int_key_in_section "${CUBELET_CONFIG}" "io.cubelet.internal.v1.network" "tap_init_num" \
    "$(normalize_uint "${CUBE_TAP_INIT_NUM}")"
fi
if [[ -n "${CUBE_CGROUP_POOL_SIZE:-}" ]]; then
  [[ "${CUBE_CGROUP_POOL_SIZE}" =~ ^[0-9]+$ ]] || fail "CUBE_CGROUP_POOL_SIZE must be a non-negative integer"
  patch_int_key_in_section "${CUBELET_CONFIG}" "io.cubelet.internal.v1.cgroup" "pool_size" \
    "$(normalize_uint "${CUBE_CGROUP_POOL_SIZE}")"
fi
if [[ -n "${CUBE_WORKFLOW_CONCURRENT:-}" ]]; then
  [[ "${CUBE_WORKFLOW_CONCURRENT}" =~ ^[0-9]+$ ]] || fail "CUBE_WORKFLOW_CONCURRENT must be a non-negative integer"
  sed -i "s/concurrent = [0-9]\+/concurrent = ${CUBE_WORKFLOW_CONCURRENT}/g" "${CUBELET_CONFIG}"
fi

mkdir -p \
  "${TOOLBOX_ROOT}/cube-vs/network" \
  "${TOOLBOX_ROOT}/cube-snapshot" \
  /tmp/cube \
  /data/log/Cubelet \
  /data/log/CubeShim \
  /data/log/CubeVmm \
  /data/cube-shim/disks \
  /data/snapshot_pack/disks \
  /data/cubelet/state

# Keep shim bundle metadata on the dataCubelet hostPath across Pod rebuilds.
# cubelet mountTmpfsDir() skips when state is already mounted; without this,
# a 1Gi tmpfs in cubelet's private mount NS holds bootstrap.json/address and
# is discarded when the Pod (and that mount NS) goes away, breaking
# LoadExistingShims even if shim processes and /run/containerd sockets survive.
if ! findmnt --mountpoint /data/cubelet/state >/dev/null 2>&1; then
  mount --bind /data/cubelet/state /data/cubelet/state
  log "bound /data/cubelet/state to hostPath (skip state tmpfs)"
fi



# stop_stale_processes intentionally matches ONLY cubelet.
# Never broaden this pattern to containerd-shim-cube-rs, cube-runtime, or
# VMM processes: those must survive Pod rebuilds so existing sandboxes keep
# running across image upgrades (one-click KillMode=process equivalent).
# Also never call InitHost / cubecli unsafe init from this entrypoint — that
# path destroys every sandbox on the node.
stop_stale_processes() {
  local name="$1"
  local pattern="$2"
  local pids

  pids="$(pgrep -f "${pattern}" || true)"
  [[ -n "${pids}" ]] || return 0

  log "stopping stale ${name} process(es): ${pids//$'\n'/ }"
  kill ${pids} 2>/dev/null || true
  for _ in $(seq 1 10); do
    if ! pgrep -f "${pattern}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  pgrep -f "${pattern}" | xargs -r kill -9 2>/dev/null || true
}

stop_stale_processes cubelet "${CUBELET_BIN}"

cleanup() {
  # TERM/INT/HUP/EXIT: stop only the control processes we started. Do not
  # pkill shim/runtime — Pod deletion must leave microVMs alive for recover.
  if [[ -n "${CUBELET_PID:-}" ]]; then
    kill "${CUBELET_PID}" 2>/dev/null || true
  fi
}
trap cleanup TERM INT HUP EXIT



log "starting cubelet for node ${CUBE_SANDBOX_NODE_ID:-${CUBE_SANDBOX_NODE_IP:-unknown}}"
"${CUBELET_BIN}" --config "${CUBELET_CONFIG}" --dynamic-conf-path "${CUBELET_DYNAMICCONF}" &
CUBELET_LAUNCH_PID=$!

for i in $(seq 1 60); do
  real_pid="$(pidof cubelet 2>/dev/null | awk '{print $1}' || true)"
  if [[ -n "${real_pid}" ]] && kill -0 "${real_pid}" >/dev/null 2>&1 && ss -lntp 2>/dev/null | grep -q ':9999'; then
    CUBELET_PID="${real_pid}"
    log "cubelet ready, pid=${CUBELET_PID}"
    break
  fi
  if ! kill -0 "${CUBELET_LAUNCH_PID}" >/dev/null 2>&1 && [[ -z "${real_pid}" ]]; then
    fail "cubelet exited before listening on 9999"
  fi
  [[ "${i}" -lt 60 ]] || fail "cubelet did not become ready"
  sleep 1
done

while true; do
  if ! kill -0 "${CUBELET_PID}" >/dev/null 2>&1; then
    fail "cubelet exited"
  fi
  sleep 10
done
