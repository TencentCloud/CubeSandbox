#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Tests for the timeout keys write_cubelet_cubestor_config manages in
# [cow.cubestor].
#
# Cubelet bounds metadata commands (command_timeout_ms, 30s) and `sync`
# (sync_timeout_ms, 5min) separately: sharing one value either aborts healthy
# publishes to the shared image or hides a wedged cubestord behind a long wait.
# An empty argument must leave the existing keys untouched, and repeated calls
# must not duplicate lines -- the one-click path re-applies this on every start.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

# shellcheck source=../scripts/common/cubelet_config.sh
source "${ONE_CLICK_DIR}/scripts/common/cubelet_config.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

log() { :; }
die() { echo "die: $*" >&2; exit 1; }

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

HEADER='[plugins."io.cubelet.internal.v1.storage".cow.cubestor]'
JFS_HEADER='[plugins."io.cubelet.internal.v1.storage".cow.jfs]'

seed_config() {
  cat > "$1" <<EOF
${HEADER}
    enable = false
    config_path = "/old/cubestor.conf"
    cubestorcli_path = "cubestorcli"
    socket_path = "/run/cubestord.ctl"
    local_dir = "/old/local"
    shared_dir = ""
    command_timeout_ms = 120000

${JFS_HEADER}
    enable = false
EOF
}

# The default cubelet config.toml ships both keys; that is what an installed
# node looks like before .one-click.env has ever been applied.
seed_shipped_config() {
  cat > "$1" <<EOF
${HEADER}
    enable = false
    config_path = "/old/cubestor.conf"
    cubestorcli_path = "cubestorcli"
    socket_path = "/run/cubestord.ctl"
    local_dir = "/old/local"
    shared_dir = ""
    command_timeout_ms = 30000
    sync_timeout_ms = 300000

${JFS_HEADER}
    enable = false
EOF
}

count_key() { grep -c "^[[:space:]]*$1[[:space:]]*=" "$2" || true; }

value_of() {
  sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" "$2" | head -1
}

apply() {
  # args: CONFIG_PATH CMD_TIMEOUT SYNC_TIMEOUT [VERIFY_CRC] [MEM_IDLE_TTL]
  write_cubelet_cubestor_config "$1" /new/local /new/share \
    /usr/local/bin/cubestorcli /run/cubestord.ctl 1 /new/cubestor.conf "$2" "$3" "${4:-}" "${5:-}"
}

echo "== explicit timeouts are written, sync right after command"
cfg="${TMP_DIR}/explicit.toml"
seed_config "${cfg}"
apply "${cfg}" 30000 300000
[[ "$(value_of command_timeout_ms "${cfg}")" == "30000" ]] \
  || fail "command_timeout_ms not rewritten (got '$(value_of command_timeout_ms "${cfg}")')"
[[ "$(value_of sync_timeout_ms "${cfg}")" == "300000" ]] \
  || fail "sync_timeout_ms not inserted (got '$(value_of sync_timeout_ms "${cfg}")')"
[[ "$(count_key command_timeout_ms "${cfg}")" == "1" ]] || fail "command_timeout_ms duplicated"
[[ "$(count_key sync_timeout_ms "${cfg}")" == "1" ]] || fail "sync_timeout_ms duplicated"
# The inserted key must not land after the blank line that separates the block
# from the next table, or TOML would attribute it to the wrong table.
awk '/sync_timeout_ms/ {found=NR} /cow.jfs/ {jfs=NR} END {exit !(found && jfs && found < jfs)}' "${cfg}" \
  || fail "sync_timeout_ms appears after the next table"

echo "== empty timeouts preserve the existing lines"
cfg="${TMP_DIR}/preserve.toml"
seed_config "${cfg}"
apply "${cfg}" "" ""
[[ "$(value_of command_timeout_ms "${cfg}")" == "120000" ]] \
  || fail "existing command_timeout_ms clobbered (got '$(value_of command_timeout_ms "${cfg}")')"
[[ "$(count_key sync_timeout_ms "${cfg}")" == "0" ]] \
  || fail "sync_timeout_ms invented when no value was given"

echo "== shipped config is left intact"
cfg="${TMP_DIR}/shipped.toml"
seed_shipped_config "${cfg}"
apply "${cfg}" "" ""
[[ "$(value_of command_timeout_ms "${cfg}")" == "30000" ]] || fail "shipped command timeout changed"
[[ "$(value_of sync_timeout_ms "${cfg}")" == "300000" ]] || fail "shipped sync timeout changed"
[[ "$(count_key sync_timeout_ms "${cfg}")" == "1" ]] || fail "shipped sync timeout duplicated"

echo "== re-applying is idempotent"
cfg="${TMP_DIR}/idempotent.toml"
seed_config "${cfg}"
for _ in 1 2 3; do apply "${cfg}" 30000 300000; done
[[ "$(count_key command_timeout_ms "${cfg}")" == "1" ]] || fail "command_timeout_ms duplicated on re-apply"
[[ "$(count_key sync_timeout_ms "${cfg}")" == "1" ]] || fail "sync_timeout_ms duplicated on re-apply"
[[ "$(value_of sync_timeout_ms "${cfg}")" == "300000" ]] || fail "sync_timeout_ms value drifted"

echo "== other cubestor keys still managed"
cfg="${TMP_DIR}/others.toml"
seed_config "${cfg}"
apply "${cfg}" 30000 300000
[[ "$(value_of local_dir "${cfg}")" == '"/new/local"' ]] || fail "local_dir not rewritten"
[[ "$(value_of shared_dir "${cfg}")" == '"/new/share"' ]] || fail "shared_dir not rewritten"
[[ "$(value_of enable "${cfg}")" == "true" ]] || fail "enable not rewritten"

echo "== blank line inside [cow.cubestor] does not duplicate trailing keys"
cfg="${TMP_DIR}/blank-inside.toml"
cat > "${cfg}" <<EOF
${HEADER}
    enable = false
    config_path = "/old/cubestor.conf"
    cubestorcli_path = "cubestorcli"
    socket_path = "/run/cubestord.ctl"
    local_dir = "/old/local"

    shared_dir = ""
    command_timeout_ms = 120000

${JFS_HEADER}
    enable = false
EOF
apply "${cfg}" 30000 300000
[[ "$(count_key shared_dir "${cfg}")" == "1" ]] || fail "shared_dir duplicated across blank line"
[[ "$(count_key command_timeout_ms "${cfg}")" == "1" ]] || fail "command_timeout_ms duplicated across blank line"
[[ "$(count_key sync_timeout_ms "${cfg}")" == "1" ]] || fail "sync_timeout_ms duplicated across blank line"
awk '/sync_timeout_ms/ {found=NR} /cow.jfs/ {jfs=NR} END {exit !(found && jfs && found < jfs)}' "${cfg}" \
  || fail "sync_timeout_ms appears after the next table (blank line case)"

echo "== memory_device_idle_ttl is inserted, rewritten, normalized, and preserved"
cfg="${TMP_DIR}/mem-ttl.toml"
seed_shipped_config "${cfg}"
apply "${cfg}" "" "" "" 180
[[ "$(value_of memory_device_idle_ttl "${cfg}")" == "180" ]] \
  || fail "memory_device_idle_ttl not inserted (got '$(value_of memory_device_idle_ttl "${cfg}")')"
[[ "$(count_key memory_device_idle_ttl "${cfg}")" == "1" ]] \
  || fail "memory_device_idle_ttl duplicated on insert"
awk '/memory_device_idle_ttl/ {found=NR} /cow.jfs/ {jfs=NR} END {exit !(found && jfs && found < jfs)}' "${cfg}" \
  || fail "memory_device_idle_ttl appears after the next table"

apply "${cfg}" "" "" "" 090
[[ "$(value_of memory_device_idle_ttl "${cfg}")" == "90" ]] \
  || fail "memory_device_idle_ttl leading zero not normalized (got '$(value_of memory_device_idle_ttl "${cfg}")')"
[[ "$(count_key memory_device_idle_ttl "${cfg}")" == "1" ]] \
  || fail "memory_device_idle_ttl duplicated on rewrite"

apply "${cfg}" "" "" "" ""
[[ "$(value_of memory_device_idle_ttl "${cfg}")" == "90" ]] \
  || fail "empty memory_device_idle_ttl clobbered existing value (got '$(value_of memory_device_idle_ttl "${cfg}")')"

apply "${cfg}" "" "" "" 0
[[ "$(value_of memory_device_idle_ttl "${cfg}")" == "0" ]] \
  || fail "zero memory_device_idle_ttl not written (got '$(value_of memory_device_idle_ttl "${cfg}")')"

for pair in "0000000060:60" "4294967295:4294967295" "04294967295:4294967295"; do
  raw="${pair%%:*}"
  want="${pair##*:}"
  apply "${cfg}" "" "" "" "${raw}"
  [[ "$(value_of memory_device_idle_ttl "${cfg}")" == "${want}" ]] \
    || fail "memory_device_idle_ttl '${raw}' did not normalize to '${want}' (got '$(value_of memory_device_idle_ttl "${cfg}")')"
done

for bad in -1 abc 4294967296 04294967296 05000000000 999999999999999999999999999 1.5; do
  if (apply "${cfg}" "" "" "" "${bad}") 2>/dev/null; then
    fail "invalid memory_device_idle_ttl '${bad}' was accepted"
  fi
done

echo
echo "cubestor config timeout tests: OK"
