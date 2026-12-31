#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Tests installer wiring for host-mount upgrade preservation.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_contains() { grep -Fq -- "$2" "$1" || fail "expected $1 to contain: $2"; }

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

make_stub() {
  local prefix="$1" log="$2"
  mkdir -p "${prefix}/CubeMaster/bin"
  cat > "${prefix}/CubeMaster/bin/cubemastercli" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${STUB_LOG}"
if [[ "${STUB_FAIL:-0}" == "1" ]]; then
  echo "stub stage failure" >&2
  exit 1
fi
STUB
  chmod +x "${prefix}/CubeMaster/bin/cubemastercli"
  : > "${log}"
}

write_staged() {
  cat > "$1" <<'YAML'
extra_conf:
  enable_host_mount: false
  allowed_host_mount_prefixes:
    - "/data/shared/"
YAML
}

# Upgrade without saved baseline: delegates to cubemastercli config stage without --baseline.
prefix="${TMP_DIR}/upgrade"
backup="${prefix}/.backup/upgrade-test"
log="${TMP_DIR}/upgrade.log"
make_stub "${prefix}" "${log}"
mkdir -p "${backup}/CubeMaster"
write_staged "${prefix}/CubeMaster/conf.yaml"
printf 'extra_conf:\n  enable_host_mount: false  # keep host binds off\n' > "${backup}/CubeMaster/conf.yaml"
STUB_LOG="${log}" restore_host_mount_config_from_upgrade_backup "${prefix}" upgrade "${backup}"
assert_contains "${log}" "config stage --staged=${prefix}/CubeMaster/conf.yaml --installed=${backup}/CubeMaster/conf.yaml"
if grep -Fq -- "--baseline=" "${log}"; then
  fail "upgrade without saved baseline must not pass --baseline"
fi

# Upgrade with saved baseline: backup_before_upgrade snapshots .config-baseline and staging forwards --baseline.
prefix="${TMP_DIR}/upgrade-baseline"
log="${TMP_DIR}/upgrade-baseline.log"
make_stub "${prefix}" "${log}"
mkdir -p "${prefix}/CubeMaster" "${prefix}/.config-baseline/CubeMaster"
printf 'common:\n  http_port: 8089\n' > "${prefix}/CubeMaster/conf.yaml"
printf 'extra_conf:\n  enable_host_mount: false\n' > "${prefix}/.config-baseline/CubeMaster/conf.yaml"
backup="$(backup_before_upgrade "${prefix}" 2>/dev/null)"
[[ -f "${backup}/.config-baseline/CubeMaster/conf.yaml" ]] || fail "backup_before_upgrade must snapshot CubeMaster config baseline"
write_staged "${prefix}/CubeMaster/conf.yaml"
STUB_LOG="${log}" restore_host_mount_config_from_upgrade_backup "${prefix}" upgrade "${backup}"
assert_contains "${log}" "config stage --staged=${prefix}/CubeMaster/conf.yaml --installed=${backup}/CubeMaster/conf.yaml --baseline=${backup}/.config-baseline/CubeMaster/conf.yaml"

# Fresh install: must not touch the packaged config or invoke the helper.
prefix="${TMP_DIR}/fresh"
backup="${prefix}/.backup/upgrade-test"
log="${TMP_DIR}/fresh.log"
make_stub "${prefix}" "${log}"
mkdir -p "${backup}/CubeMaster"
write_staged "${prefix}/CubeMaster/conf.yaml"
printf 'extra_conf:\n  enable_host_mount: true\n' > "${backup}/CubeMaster/conf.yaml"
STUB_LOG="${log}" restore_host_mount_config_from_upgrade_backup "${prefix}" install "${backup}"
[[ ! -s "${log}" ]] || fail "fresh install invoked cubemastercli"

# Compute node (no CubeMaster config): no-op.
prefix="${TMP_DIR}/compute"
backup="${prefix}/.backup/upgrade-test"
log="${TMP_DIR}/compute.log"
make_stub "${prefix}" "${log}"
mkdir -p "${prefix}" "${backup}/CubeMaster"
printf 'extra_conf:\n  enable_host_mount: false\n' > "${backup}/CubeMaster/conf.yaml"
STUB_LOG="${log}" restore_host_mount_config_from_upgrade_backup "${prefix}" upgrade "${backup}"
[[ ! -s "${log}" ]] || fail "compute-role upgrade invoked cubemastercli"
[[ ! -e "${prefix}/CubeMaster/conf.yaml" ]] || fail "compute-role upgrade created CubeMaster/conf.yaml"

# Missing backup file: warn and keep the packaged config untouched.
prefix="${TMP_DIR}/nobackup"
backup="${prefix}/.backup/upgrade-test"
log="${TMP_DIR}/nobackup.log"
make_stub "${prefix}" "${log}"
mkdir -p "${backup}"
write_staged "${prefix}/CubeMaster/conf.yaml"
before="$(cat "${prefix}/CubeMaster/conf.yaml")"
stderr="$(STUB_LOG="${log}" restore_host_mount_config_from_upgrade_backup "${prefix}" upgrade "${backup}" 2>&1 >/dev/null)"
grep -Fq "no backed-up CubeMaster/conf.yaml" <<< "${stderr}" || fail "missing backup warning not logged: ${stderr}"
[[ "$(cat "${prefix}/CubeMaster/conf.yaml")" == "${before}" ]] || fail "missing backup modified staged config"
[[ ! -s "${log}" ]] || fail "missing backup invoked cubemastercli"

# Staging failure aborts the upgrade.
prefix="${TMP_DIR}/stagefail"
backup="${prefix}/.backup/upgrade-test"
log="${TMP_DIR}/stagefail.log"
make_stub "${prefix}" "${log}"
mkdir -p "${backup}/CubeMaster"
write_staged "${prefix}/CubeMaster/conf.yaml"
printf 'extra_conf:\n  enable_host_mount: "false"\n' > "${backup}/CubeMaster/conf.yaml"
if (STUB_LOG="${log}" STUB_FAIL=1 restore_host_mount_config_from_upgrade_backup "${prefix}" upgrade "${backup}" 2>/dev/null); then
  fail "staging failure must abort the upgrade"
fi

# install.sh must invoke the restore helper.
assert_contains "${ONE_CLICK_DIR}/install.sh" 'restore_host_mount_config_from_upgrade_backup'

echo "OK host-mount upgrade staging wiring"
