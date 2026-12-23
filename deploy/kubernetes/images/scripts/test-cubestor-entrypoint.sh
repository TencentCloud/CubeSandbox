#!/usr/bin/env bash
# Unit tests for Cubestor Cubelet opt-in patching and cubestorcli wrapper in
# component-entrypoint.sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPONENT_ENTRYPOINT="${SCRIPT_DIR}/component-entrypoint.sh"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

fn="${tmp_dir}/cubestor-fns.sh"
sed -n '/^install_cubestorcli_wrapper() {/,/^detect_primary_interface() {/p' \
  "${COMPONENT_ENTRYPOINT}" | sed '$d' > "${fn}"
[[ -s "${fn}" ]] || fail "could not extract Cubestor helpers from ${COMPONENT_ENTRYPOINT}"

# 1. install_cubestorcli_wrapper: Pod-network vs host-network wrapper.
real_bin="${tmp_dir}/real-cubestorcli"
printf '#!/bin/sh\necho ok\n' > "${real_bin}"
chmod 0755 "${real_bin}"

wrap_hostnet="${tmp_dir}/wrap-hostnet"
bash -c '
  set -euo pipefail
  fail() { printf "%s\n" "$*" >&2; exit 1; }
  log() { :; }
  source "$1"
  install_cubestorcli_wrapper "$2" "$3" "1"
' _ "${fn}" "${real_bin}" "${wrap_hostnet}"
[[ -x "${wrap_hostnet}" ]] || fail "wrapper must be executable"
grep -Fq 'exec nsenter --target 1 --net --' "${wrap_hostnet}" \
  || fail "host_netns=1 wrapper must enter host PID 1 netns"
grep -Fq "${real_bin}" "${wrap_hostnet}" \
  || fail "host_netns=1 wrapper must invoke real binary"

wrap_direct="${tmp_dir}/wrap-direct"
bash -c '
  set -euo pipefail
  fail() { printf "%s\n" "$*" >&2; exit 1; }
  log() { :; }
  source "$1"
  install_cubestorcli_wrapper "$2" "$3" "0"
' _ "${fn}" "${real_bin}" "${wrap_direct}"
[[ -x "${wrap_direct}" ]] || fail "direct wrapper must be executable"
if grep -Fq 'nsenter' "${wrap_direct}"; then
  fail "host_netns=0 wrapper must not call nsenter"
fi
grep -Fq "exec \"${real_bin}\"" "${wrap_direct}" \
  || fail "host_netns=0 wrapper must exec real binary directly"

# 2. patch_cow_cubestor_opt_in: existing section updated in place.
cfg="${tmp_dir}/config.toml"
cat > "${cfg}" <<'EOF'
    [plugins."io.cubelet.internal.v1.storage"]
    storage_backend = "cubecow"
    [plugins."io.cubelet.internal.v1.storage".cow.cubestor]
    enable = false
    config_path = "/old/cubestor.conf"
    cubestorcli_path = "/old/cubestorcli"
    memory_device_idle_ttl = 60
    socket_path = "/old/cubestord.ctl"
    local_dir = "/old/local"
    shared_dir = "/old/share"
    command_timeout_ms = 1000
    sync_timeout_ms = 2000
    verify_crc = false
    [plugins."io.cubelet.internal.v1.images"]
    foo = "bar"
EOF

bash -c '
  set -euo pipefail
  fail() { printf "%s\n" "$*" >&2; exit 1; }
  log() { :; }
  source "$1"
  patch_cow_cubestor_opt_in "$2" \
    "/etc/cubestor/cubestor.conf" \
    "/usr/local/bin/cubestorcli" \
    "/run/cubestor/cubestord.ctl" \
    "/data/cubelet/storage/cubestor/local" \
    "/data/cubelet/storage/cubestor/share" \
    "30000" "300000" "true" "0180"
' _ "${fn}" "${cfg}"

grep -Fq '[plugins."io.cubelet.internal.v1.storage".cow.cubestor]' "${cfg}" \
  || fail "must retain cow.cubestor table"
grep -Fq 'enable = true' "${cfg}" || fail "must set enable = true"
grep -Fq 'config_path = "/etc/cubestor/cubestor.conf"' "${cfg}" || fail "must patch config_path"
grep -Fq 'cubestorcli_path = "/usr/local/bin/cubestorcli"' "${cfg}" || fail "must patch cubestorcli_path"
grep -Fq 'socket_path = "/run/cubestor/cubestord.ctl"' "${cfg}" || fail "must patch socket_path"
grep -Fq 'local_dir = "/data/cubelet/storage/cubestor/local"' "${cfg}" || fail "must patch local_dir"
grep -Fq 'shared_dir = "/data/cubelet/storage/cubestor/share"' "${cfg}" || fail "must patch shared_dir"
grep -Fq 'command_timeout_ms = 30000' "${cfg}" || fail "must patch command_timeout_ms"
grep -Fq 'sync_timeout_ms = 300000' "${cfg}" || fail "must patch sync_timeout_ms"
grep -Fq 'verify_crc = true' "${cfg}" || fail "must patch verify_crc"
grep -Fq 'memory_device_idle_ttl = 180' "${cfg}" || fail "must patch and normalize memory_device_idle_ttl"
[[ "$(grep -Ec '^[[:space:]]*memory_device_idle_ttl[[:space:]]*=' "${cfg}")" -eq 1 ]] \
  || fail "must not duplicate memory_device_idle_ttl"
grep -Fq '[plugins."io.cubelet.internal.v1.images"]' "${cfg}" || fail "must keep following sections"

# Empty memory_device_idle_ttl preserves existing value; 0 is written explicitly.
bash -c '
  set -euo pipefail
  fail() { printf "%s\n" "$*" >&2; exit 1; }
  log() { :; }
  source "$1"
  patch_cow_cubestor_opt_in "$2" \
    "/etc/cubestor/cubestor.conf" \
    "/usr/local/bin/cubestorcli" \
    "/run/cubestor/cubestord.ctl" \
    "/data/cubelet/storage/cubestor/local" \
    "/data/cubelet/storage/cubestor/share"
' _ "${fn}" "${cfg}"
grep -Fq 'memory_device_idle_ttl = 180' "${cfg}" || fail "empty arg must preserve memory_device_idle_ttl"

# 3. Missing section appended cleanly (including memory_device_idle_ttl).
cat > "${cfg}" <<'EOF'
    [plugins."io.cubelet.internal.v1.storage"]
    storage_backend = "cubecow"
EOF

bash -c '
  set -euo pipefail
  fail() { printf "%s\n" "$*" >&2; exit 1; }
  log() { :; }
  source "$1"
  patch_cow_cubestor_opt_in "$2" \
    "/etc/cubestor/cubestor.conf" \
    "/usr/local/bin/cubestorcli" \
    "/run/cubestor/cubestord.ctl" \
    "/data/cubelet/storage/cubestor/local" \
    "/data/cubelet/storage/cubestor/share" \
    "" "" "" "0"
' _ "${fn}" "${cfg}"

[[ "$(grep -Ec '^[[:space:]]*\[plugins\."io\.cubelet\.internal\.v1\.storage"\.cow\.cubestor\]' "${cfg}")" -eq 1 ]] \
  || fail "must append exactly one cow.cubestor table"
grep -Fq 'enable = true' "${cfg}" || fail "append path must set enable = true"
grep -Fq 'config_path = "/etc/cubestor/cubestor.conf"' "${cfg}" || fail "append path must set config_path"
grep -Fq 'memory_device_idle_ttl = 0' "${cfg}" || fail "append path must set memory_device_idle_ttl"

# 4. Boundary valid values (leading zeros and uint32 max) and invalid values.
for pair in "0000000060:60" "4294967295:4294967295" "04294967295:4294967295"; do
  raw="${pair%%:*}"
  want="${pair##*:}"
  bash -c '
    set -euo pipefail
    fail() { printf "%s\n" "$*" >&2; exit 1; }
    log() { :; }
    source "$1"
    patch_cow_cubestor_opt_in "$2" \
      "/etc/cubestor/cubestor.conf" \
      "/usr/local/bin/cubestorcli" \
      "/run/cubestor/cubestord.ctl" \
      "/data/cubelet/storage/cubestor/local" \
      "/data/cubelet/storage/cubestor/share" \
      "" "" "" "$3"
  ' _ "${fn}" "${cfg}" "${raw}"
  grep -Fq "memory_device_idle_ttl = ${want}" "${cfg}" \
    || fail "memory_device_idle_ttl '${raw}' must normalize to ${want}"
done

for bad in -1 abc 4294967296 04294967296 05000000000 999999999999999999999999999 1.5; do
  if bash -c '
    set -euo pipefail
    fail() { printf "%s\n" "$*" >&2; exit 1; }
    log() { :; }
    source "$1"
    patch_cow_cubestor_opt_in "$2" \
      "/etc/cubestor/cubestor.conf" \
      "/usr/local/bin/cubestorcli" \
      "/run/cubestor/cubestord.ctl" \
      "/data/cubelet/storage/cubestor/local" \
      "/data/cubelet/storage/cubestor/share" \
      "" "" "" "$3"
  ' _ "${fn}" "${cfg}" "${bad}" 2>/dev/null; then
    fail "invalid CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL '${bad}' must fail"
  fi
done

echo "cubestor entrypoint helper tests passed"
