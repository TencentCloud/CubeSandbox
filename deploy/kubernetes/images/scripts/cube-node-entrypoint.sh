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
  [[ -f "${CUBE_KERNEL_DIR}/${target}" ]] || fail "missing guest kernel: ${CUBE_KERNEL_DIR}/${target}"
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
  tmp_file="$(mktemp)"
  awk -v key="${key}" -v raw_values="${raw_values}" '
    BEGIN {
      gsub(/[,;]/, " ", raw_values)
      count = split(raw_values, raw, /[[:space:]]+/)
      for (i = 1; i <= count; i++) {
        if (raw[i] != "") {
          values[++value_count] = raw[i]
        }
      }
    }
    function emit(indent,    i, item) {
      print indent key ":"
      for (i = 1; i <= value_count; i++) {
        item = values[i]
        gsub(/"/, "\\\"", item)
        print indent "  - \"" item "\""
      }
      emitted = 1
    }
    /^common:[[:space:]]*$/ {
      in_common = 1
      print
      next
    }
    in_common && /^[^[:space:]][^:]*:/ {
      if (!emitted) {
        emit("  ")
      }
      in_common = 0
    }
    in_common && $0 ~ "^[[:space:]]*" key ":[[:space:]]*.*$" {
      indent = substr($0, 1, match($0, /[^[:space:]]/) - 1)
      emit(indent)
      skipping = 1
      next
    }
    skipping {
      if ($0 ~ /^[[:space:]]*-[[:space:]]/) {
        next
      }
      skipping = 0
    }
    {
      print
    }
    END {
      if (in_common && !emitted) {
        emit("  ")
      }
    }
  ' "${CUBELET_DYNAMICCONF}" > "${tmp_file}"
  cat "${tmp_file}" > "${CUBELET_DYNAMICCONF}"
  rm -f "${tmp_file}"
  log "patched ${key} in ${CUBELET_DYNAMICCONF}"
}

# patch_yaml_scalar_path <conf> <dot-path> <yaml-scalar-text>
#
# Text-anchored edit of the dynamicconf YAML, same philosophy as the OpsAgent
# quota writer: anchor the dot path level by level by indentation, rewrite only
# the leaf value line (keeping its indent and any trailing comment), and leave
# every other line byte-for-byte unchanged. Fails when any path segment does
# not resolve — a typo'd key must not degrade into a silently-skipped override.
# Idempotent: re-running yields byte-identical output.
#
# Anchoring requires each segment to be a DIRECT child: after a match, the
# depth of the next level is locked to the first key line deeper than the
# matched one, so a skipped level ("host.mem_limit" for host.quota.mem_limit)
# fails instead of silently patching a different key.
#
# <yaml-scalar-text> comes pre-rendered (and pre-escaped) by the chart. It is
# passed through the environment, not awk -v, because POSIX awk interprets
# backslash escapes in -v assignments and would mangle quoted values.
patch_yaml_scalar_path() {
  local conf="$1"
  local key="$2"
  local value="$3"
  local tmp
  tmp="$(mktemp "${conf}.XXXXXX")"
  if ! KEY="${key}" VALUE="${value}" awk '
    BEGIN { n = split(ENVIRON["KEY"], seg, "."); idx = 0; cur = -1; child = -1; line_no = 0; line_text = "" }
    function indent_of(s) { match(s, /[^[:space:]]/); return RSTART - 1 }
    function is_key(s) { return s ~ /^[[:space:]]*[^#[:space:]][^:]*:/ }
    # A " #" starts a trailing comment only when it sits outside double
    # quotes. Backslash-escaped quotes are skipped (not counted in the
    # parity), so a value like "x \" #y" cannot grow a fake comment on every
    # replay; quote parity makes the decision identical for the quoted value
    # written by the previous run, so replay stays byte-identical.
    function trailing_comment(line,    i, q, c) {
      q = 0
      for (i = 2; i <= length(line); i++) {
        c = substr(line, i, 1)
        if (c == "\\") { i++ }
        else if (c == "\"") q = 1 - q
        else if (c == "#" && substr(line, i - 1, 1) == " " && q == 0) return substr(line, i - 1)
      }
      return ""
    }
    {
      # Normalize the line to LF: a stray CR (a hand-edited or template-
      # generated CRLF file) would survive into the rewritten leaf line and
      # make yaml.v3 reject the whole file.
      sub(/\r$/, "")
      lines[NR] = $0
      if (idx >= n) next
      ind = indent_of($0)
      # The enclosing section ended before the next segment appeared.
      if (is_key($0) && ind <= cur) exit 3
      # Intermediate segments must be bare section headers ("quota:"), the
      # leaf must carry a value ("paused_resource_release_ratio: 0.0") — a
      # bare header has no scalar to anchor onto and rewriting it would
      # destroy the section.
      if (idx < n - 1) {
        pat = "^[[:space:]]*" seg[idx + 1] "[[:space:]]*:[[:space:]]*$"
      } else {
        pat = "^[[:space:]]*" seg[idx + 1] "[[:space:]]*:[[:space:]]*[^[:space:]#]"
      }
      if (ind > cur && is_key($0)) {
        # Lock the next level to the FIRST key line deeper than the matched
        # segment; a deeper key cannot be the next segment (skipped level).
        # Comments and list items never lock the level: a deeper-indented
        # banner comment or a commented-out block must not shadow real keys.
        if (child == -1) child = ind
        if (ind == child && $0 ~ pat) {
          cur = ind
          child = -1
          line_no = NR
          line_text = $0
          idx++
        }
      }
    }
    END {
      if (idx < n) exit 3
      # Flow-style containers ("default_dns_searches: []") carry a value, so
      # they match the leaf pattern, but a scalar override would silently
      # change the type of that key — refuse them like the render side
      # refuses list/map values.
      value = substr(line_text, index(line_text, ":") + 1)
      sub(/^[[:space:]]+/, "", value)
      if (value ~ /^[\[{]/) exit 3
      comment = trailing_comment(line_text)
      indent = substr(line_text, 1, match(line_text, /[^[:space:]]/) - 1)
      lines[line_no] = indent seg[n] ": " ENVIRON["VALUE"] comment
      for (i = 1; i <= NR; i++) print lines[i]
    }
  ' "${conf}" > "${tmp}"; then
    rm -f "${tmp}"
    fail "dynamicconf override '${key}' does not resolve in ${conf}"
  fi
  # Write in place, not mv/sed -i: the file must never be rename-replaced, so
  # a stray bind mount over it cannot turn staging into an EBUSY crashloop.
  cat "${tmp}" > "${conf}"
  rm -f "${tmp}"
  log "patched dynamicconf ${key}"
}

# apply_dynamicconf_overrides <conf>
#
# Replays cubeNode.dynamicconf.overrides into the staged dynamicconf after
# every staging, so values survive Pod recreation (helm upgrade, drain,
# eviction). CUBE_DYNAMICCONF_OVERRIDES carries newline-separated
# "key=value" records rendered by the chart; the value is split at the FIRST
# "=" and is safe YAML text by construction (strings arrive JSON-quoted).
#
# Concurrency note: ops-agent (same Pod) rewrites the quota domain with an
# unlocked read-merge-rename cycle. If its read lands before and its rename
# lands after the in-place write below, that rename installs a buffer without
# these overrides; the loss is bounded to the startup window (this runs once)
# and, on managed nodes, quota keys re-heal on the next reconcile — but a lost
# non-quota override stays lost until the next Pod restart. Cross-process
# locking lives in ops-agent's Go writer and is out of scope here.
apply_dynamicconf_overrides() {
  local conf="$1"
  local record key value
  [[ -n "${CUBE_DYNAMICCONF_OVERRIDES:-}" ]] || return 0
  while IFS= read -r record; do
    [[ -n "${record//[[:space:]]/}" ]] || continue
    key="${record%%=*}"
    value="${record#*=}"
    patch_yaml_scalar_path "${conf}" "${key}" "${value}"
  done <<< "${CUBE_DYNAMICCONF_OVERRIDES}"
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
      log "WARNING: no usable node DNS found; verify guest DNS and add DNS allow_out entries manually"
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
apply_dynamicconf_overrides "${CUBELET_DYNAMICCONF}"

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
