#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Upgrade preserves the pre-switch effective host-mount value in
# CubeMaster/conf.yaml: legacy configs without the key stay enabled; an
# explicit true/false wins.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_contains() { grep -Fq -- "$2" "$1" || fail "expected $1 to contain: $2"; }
assert_eq() { [[ "$1" == "$2" ]] || fail "expected '$2', got '$1'"; }

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

run_upgrade_case() {
  local name="$1" old_conf="$2" want="$3"
  local prefix="${TMP_DIR}/${name}"
  local backup="${prefix}/.backup/upgrade-test"
  mkdir -p "${prefix}/CubeMaster" "${backup}/CubeMaster"
  printf '%s\n' "${old_conf}" > "${backup}/CubeMaster/conf.yaml"
  cat > "${prefix}/CubeMaster/conf.yaml" <<'YAML'
extra_conf:
  enable_host_mount: false
  allowed_host_mount_prefixes:
    - "/data/shared/"
YAML
  restore_host_mount_config_from_upgrade_backup "${prefix}" upgrade "${backup}"
  local got
  got="$(awk '/^[[:space:]]*enable_host_mount:/ { gsub(/^.*:[[:space:]]*/, ""); print; exit }' "${prefix}/CubeMaster/conf.yaml")"
  assert_eq "${got}" "${want}"
}

# Legacy config without the switch key was always enabled -> backfill true.
run_upgrade_case legacy $'common:\n  http_port: 8089\nextra_conf:\n  allowed_host_mount_prefixes:\n    - "/data/shared/"' true
# Explicit values win.
run_upgrade_case explicit_false $'extra_conf:\n  enable_host_mount: false' false
run_upgrade_case explicit_true $'extra_conf:\n  enable_host_mount: true' true

# Fresh install must keep the packaged default (false).
prefix="${TMP_DIR}/fresh"
backup="${TMP_DIR}/fresh-backup"
mkdir -p "${prefix}/CubeMaster" "${backup}/CubeMaster"
printf 'extra_conf:\n  enable_host_mount: true\n' > "${backup}/CubeMaster/conf.yaml"
printf 'extra_conf:\n  enable_host_mount: false\n' > "${prefix}/CubeMaster/conf.yaml"
restore_host_mount_config_from_upgrade_backup "${prefix}" install "${backup}"
assert_contains "${prefix}/CubeMaster/conf.yaml" 'enable_host_mount: false'

# install.sh must invoke the restore helper.
assert_contains "${ONE_CLICK_DIR}/install.sh" 'restore_host_mount_config_from_upgrade_backup'

echo "OK host-mount upgrade backfill"
