#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for one-click component config replacement detection: baseline
# snapshots, upgrade gate, backup record/diff, and install.sh wiring.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

assert_contains() {
  grep -Fq -- "$2" "$1" || fail "expected $1 to contain: $2"
}

assert_not_contains() {
  if grep -Fq -- "$2" "$1"; then
    fail "expected $1 NOT to contain: $2"
  fi
}

make_control_prefix() {
  local prefix="$1"
  mkdir -p "${prefix}/CubeMaster" "${prefix}/CubeTemplateCenter" "${prefix}/Cubelet/config"
  cat > "${prefix}/CubeMaster/conf.yaml" <<'EOF'
cubelet_conf:
  default_timeout_insec: -1
EOF
  cat > "${prefix}/CubeTemplateCenter/conf.yaml" <<'EOF'
common:
  http_port: 8090
EOF
  cat > "${prefix}/Cubelet/config/config.toml" <<'EOF'
[plugins."io.cubelet.internal.v1.volume"]
virtiofs_xattr = false
EOF
  printf 'ONE_CLICK_DEPLOY_ROLE=control\n' > "${prefix}/.one-click.env"
}

test_save_config_baseline_permissions_and_scope() {
  local prefix="${TMP_DIR}/baseline-control"
  make_control_prefix "${prefix}"

  save_config_baseline "${prefix}" 2>/dev/null
  local base="${prefix}/.config-baseline"
  [[ -f "${base}/CubeMaster/conf.yaml" ]] || fail "baseline must include CubeMaster/conf.yaml"
  [[ -f "${base}/CubeTemplateCenter/conf.yaml" ]] || fail "baseline must include CubeTemplateCenter/conf.yaml"
  [[ -f "${base}/Cubelet/config/config.toml" ]] || fail "baseline must include Cubelet/config/config.toml"
  cmp -s "${prefix}/CubeMaster/conf.yaml" "${base}/CubeMaster/conf.yaml" \
    || fail "baseline content must match rendered config"

  [[ "$(stat -c '%a' "${base}")" == "700" ]] || fail "baseline root must be mode 700"
  [[ "$(stat -c '%a' "${base}/CubeMaster")" == "700" ]] || fail "baseline subdir must be mode 700"
  [[ "$(stat -c '%a' "${base}/CubeMaster/conf.yaml")" == "600" ]] || fail "baseline file must be mode 600"
  compgen -G "${prefix}/.config-baseline.new.*" >/dev/null \
    && fail "baseline staging directory must not be left behind"

  # A later successful install replaces the old baseline with the new render.
  printf 'cubelet_conf:\n  default_timeout_insec: 300\n' > "${prefix}/CubeMaster/conf.yaml"
  save_config_baseline "${prefix}" 2>/dev/null
  assert_contains "${base}/CubeMaster/conf.yaml" "default_timeout_insec: 300"

  # Compute-role prefixes only have Cubelet/config/config.toml.
  local compute="${TMP_DIR}/baseline-compute"
  mkdir -p "${compute}/Cubelet/config"
  printf 'cidr = "192.168.0.0/18"\n' > "${compute}/Cubelet/config/config.toml"
  save_config_baseline "${compute}" 2>/dev/null
  [[ -f "${compute}/.config-baseline/Cubelet/config/config.toml" ]] \
    || fail "compute baseline must include Cubelet/config/config.toml"
  [[ ! -e "${compute}/.config-baseline/CubeMaster" ]] \
    || fail "compute baseline must not invent absent control-plane configs"

  # Refuse to replace a symlinked baseline directory.
  local link_prefix="${TMP_DIR}/baseline-symlink"
  local outside="${TMP_DIR}/baseline-outside"
  make_control_prefix "${link_prefix}"
  mkdir -p "${outside}"
  ln -s "${outside}" "${link_prefix}/.config-baseline"
  if ( save_config_baseline "${link_prefix}" ) >/dev/null 2>&1; then
    fail "save_config_baseline should reject a symlinked baseline directory"
  fi
  [[ -z "$(find "${outside}" -mindepth 1 -print -quit)" ]] \
    || fail "save_config_baseline must not write through a baseline symlink"
}

test_gate_no_baseline_warns_and_continues() {
  local prefix="${TMP_DIR}/gate-no-baseline"
  local err="${TMP_DIR}/gate-no-baseline.err"
  make_control_prefix "${prefix}"

  check_config_replacement_gate "${prefix}" 2>"${err}" \
    || fail "gate must not block when no baseline exists"
  assert_contains "${err}" "no component config baseline"
  assert_contains "${err}" "cannot tell whether component config files were customized"
  assert_contains "${err}" "replaced by the package"
}

test_gate_baseline_unchanged_passes() {
  local prefix="${TMP_DIR}/gate-unchanged"
  local err="${TMP_DIR}/gate-unchanged.err"
  local confirm_err="${TMP_DIR}/gate-unchanged-confirm.err"
  make_control_prefix "${prefix}"
  save_config_baseline "${prefix}" 2>/dev/null

  check_config_replacement_gate "${prefix}" 2>"${err}" \
    || fail "gate must pass when configs match baseline"
  assert_not_contains "${err}" "refusing to upgrade"
  assert_not_contains "${err}" "no component config baseline"

  # Confirmation is a no-op when nothing was modified.
  ONE_CLICK_CONFIRM_CONFIG_RESET=1 check_config_replacement_gate "${prefix}" 2>"${confirm_err}" \
    || fail "gate with confirm set must still pass when configs match baseline"
  assert_not_contains "${confirm_err}" "refusing to upgrade"
  assert_not_contains "${confirm_err}" "replacing manually modified"
}

test_gate_modified_refuses_without_confirm() {
  local prefix="${TMP_DIR}/gate-modified"
  local err="${TMP_DIR}/gate-modified.err"
  local ok_err="${TMP_DIR}/gate-confirmed.err"
  make_control_prefix "${prefix}"
  save_config_baseline "${prefix}" 2>/dev/null
  printf 'cubelet_conf:\n  default_timeout_insec: 12345\n' > "${prefix}/CubeMaster/conf.yaml"

  if ( check_config_replacement_gate "${prefix}" ) >/dev/null 2>"${err}"; then
    fail "gate should refuse upgrade when a tracked config differs from baseline"
  fi
  assert_contains "${err}" "${prefix}/CubeMaster/conf.yaml"
  assert_contains "${err}" "diff -u ${prefix}/.config-baseline/CubeMaster/conf.yaml ${prefix}/CubeMaster/conf.yaml"
  assert_contains "${err}" "ONE_CLICK_CONFIRM_CONFIG_RESET=1"
  assert_contains "${err}" ".backup/upgrade-"
  assert_contains "${err}" "replaced (not merged)"
  assert_contains "${prefix}/CubeMaster/conf.yaml" "default_timeout_insec: 12345" \
    || fail "refused upgrade must leave the config untouched"

  ONE_CLICK_CONFIRM_CONFIG_RESET=1 check_config_replacement_gate "${prefix}" 2>"${ok_err}" \
    || fail "gate should pass with ONE_CLICK_CONFIRM_CONFIG_RESET=1"
  assert_contains "${ok_err}" "ONE_CLICK_CONFIRM_CONFIG_RESET=1"
  assert_contains "${ok_err}" "${prefix}/CubeMaster/conf.yaml"

  # An unmodified file is not reported as custom even when another file is.
  local only_config="${TMP_DIR}/gate-role"
  local partial_err="${TMP_DIR}/gate-partial.err"
  mkdir -p "${only_config}/Cubelet/config"
  cat > "${only_config}/Cubelet/config/config.toml" <<'EOF'
cidr = "192.168.0.0/18"
EOF
  save_config_baseline "${only_config}" 2>/dev/null
  # A newly tracked file without its own baseline is not treated as modified,
  # but the gate warns that it cannot be judged.
  mkdir -p "${only_config}/CubeMaster"
  printf 'cubelet_conf:\n  default_timeout_insec: 1\n' > "${only_config}/CubeMaster/conf.yaml"
  check_config_replacement_gate "${only_config}" 2>"${partial_err}" \
    || fail "file absent from baseline must not trip the modified-config gate"
  assert_contains "${partial_err}" "no baseline entry for ${only_config}/CubeMaster/conf.yaml"
  assert_contains "${partial_err}" "cannot tell whether it was customized"
}

test_gate_and_record_reject_symlink_baseline() {
  local prefix="${TMP_DIR}/gate-baseline-symlink"
  local outside="${TMP_DIR}/gate-baseline-outside"
  local backup="${TMP_DIR}/gate-baseline-symlink-backup"
  make_control_prefix "${prefix}"
  mkdir -p "${outside}" "${backup}"
  ln -s "${outside}" "${prefix}/.config-baseline"

  if ( check_config_replacement_gate "${prefix}" ) >/dev/null 2>&1; then
    fail "gate should reject a symlinked baseline directory"
  fi
  if ( write_config_replacement_record "${prefix}" "${backup}" ) >/dev/null 2>&1; then
    fail "record writer should reject a symlinked baseline directory"
  fi
  [[ -z "$(find "${outside}" -mindepth 1 -print -quit)" ]] \
    || fail "gate/record must not write through a baseline symlink"
  [[ -z "$(find "${backup}" -mindepth 1 -print -quit)" ]] \
    || fail "record writer must fail before writing through a baseline symlink"
}

test_record_partial_baseline() {
  local prefix="${TMP_DIR}/record-partial"
  local log="${TMP_DIR}/record-partial.log"
  mkdir -p "${prefix}/Cubelet/config"
  cat > "${prefix}/Cubelet/config/config.toml" <<'EOF'
cidr = "192.168.0.0/18"
EOF
  save_config_baseline "${prefix}" 2>/dev/null
  mkdir -p "${prefix}/CubeMaster" "${prefix}/CubeTemplateCenter"
  printf 'cubelet_conf:\n  default_timeout_insec: 1\n' > "${prefix}/CubeMaster/conf.yaml"
  printf 'common:\n  http_port: 8090\n' > "${prefix}/CubeTemplateCenter/conf.yaml"

  local backup
  backup="$(backup_before_upgrade "${prefix}" 2>/dev/null)"
  write_config_replacement_record "${prefix}" "${backup}" 2>"${log}"
  local report="${backup}/config-replacement.txt"
  assert_contains "${report}" "- Cubelet/config/config.toml: unchanged"
  assert_contains "${report}" "- CubeMaster/conf.yaml: unknown (no baseline; manual changes cannot be detected)"
  assert_contains "${report}" "Summary: 0 modified, 1 unchanged, 2 unknown (no baseline)"
  assert_contains "${report}" "file(s) had no baseline entry and cannot be judged"
  assert_not_contains "${report}" "No manual modifications detected"
  assert_contains "${log}" "had no baseline entry and cannot be judged"

  # With a modified baselined file, the diff section still takes priority.
  printf 'cidr = "10.0.0.0/8"\n' > "${prefix}/Cubelet/config/config.toml"
  local backup2
  backup2="$(backup_before_upgrade "${prefix}" 2>/dev/null)"
  write_config_replacement_record "${prefix}" "${backup2}" 2>/dev/null
  local report2="${backup2}/config-replacement.txt"
  assert_contains "${report2}" "- Cubelet/config/config.toml: MODIFIED"
  assert_contains "${report2}" "Unified diff of local modifications: ${backup2}/config-changes.diff"
  assert_contains "${backup2}/config-changes.diff" "+cidr = \"10.0.0.0/8\""
  assert_not_contains "${report2}" "No manual modifications detected"
}

test_compute_role_gate_and_record() {
  local prefix="${TMP_DIR}/compute-role"
  local err="${TMP_DIR}/compute-role.err"
  local log="${TMP_DIR}/compute-role.log"
  mkdir -p "${prefix}/Cubelet/config"
  cat > "${prefix}/Cubelet/config/config.toml" <<'EOF'
cidr = "192.168.0.0/18"
EOF
  save_config_baseline "${prefix}" 2>/dev/null
  cat > "${prefix}/Cubelet/config/config.toml" <<'EOF'
cidr = "10.0.0.0/8"
EOF

  if ( check_config_replacement_gate "${prefix}" ) >/dev/null 2>"${err}"; then
    fail "compute gate should refuse a modified Cubelet config"
  fi
  assert_contains "${err}" "${prefix}/Cubelet/config/config.toml"
  ONE_CLICK_CONFIRM_CONFIG_RESET=1 check_config_replacement_gate "${prefix}" 2>/dev/null \
    || fail "compute gate should pass with ONE_CLICK_CONFIRM_CONFIG_RESET=1"

  local backup
  backup="$(backup_before_upgrade "${prefix}" 2>/dev/null)"
  write_config_replacement_record "${prefix}" "${backup}" 2>"${log}"
  local report="${backup}/config-replacement.txt"
  assert_contains "${report}" "- Cubelet/config/config.toml: MODIFIED"
  assert_not_contains "${report}" "CubeMaster/conf.yaml"
  assert_not_contains "${report}" "CubeTemplateCenter/conf.yaml"
  assert_contains "${report}" "Summary: 1 modified, 0 unchanged, 0 unknown (no baseline)"
  assert_contains "${backup}/config-changes.diff" "+++ current/Cubelet/config/config.toml"
}

test_record_without_baseline() {
  local prefix="${TMP_DIR}/record-no-baseline"
  local log="${TMP_DIR}/record-no-baseline.log"
  make_control_prefix "${prefix}"
  local backup
  backup="$(backup_before_upgrade "${prefix}" 2>/dev/null)"

  write_config_replacement_record "${prefix}" "${backup}" 2>"${log}"
  local report="${backup}/config-replacement.txt"
  [[ -f "${report}" ]] || fail "config replacement record must be written"
  [[ "$(stat -c '%a' "${report}")" == "600" ]] || fail "replacement record must be mode 600"
  [[ ! -e "${backup}/config-changes.diff" ]] \
    || fail "no diff file should be written without a baseline"
  assert_contains "${report}" "unknown (no baseline; manual changes cannot be detected)"
  assert_contains "${report}" "CubeMaster/conf.yaml"
  assert_contains "${report}" "CubeTemplateCenter/conf.yaml"
  assert_contains "${report}" "Cubelet/config/config.toml"
  assert_contains "${report}" "No historical config baseline exists"
  assert_contains "${report}" "${backup}"
  assert_contains "${log}" "No historical config baseline"
  assert_contains "${log}" "Old copies are backed up under ${backup}"
  assert_contains "${log}" "Backup directory: ${backup}"
}

test_record_with_baseline_diff_and_backup() {
  local prefix="${TMP_DIR}/record-modified"
  local log="${TMP_DIR}/record-modified.log"
  make_control_prefix "${prefix}"
  save_config_baseline "${prefix}" 2>/dev/null
  cat > "${prefix}/CubeMaster/conf.yaml" <<'EOF'
cubelet_conf:
  default_timeout_insec: 12345
EOF
  cat > "${prefix}/Cubelet/config/config.toml" <<'EOF'
[plugins."io.cubelet.internal.v1.volume"]
virtiofs_xattr = true
EOF

  local backup
  backup="$(backup_before_upgrade "${prefix}" 2>/dev/null)"
  [[ -f "${backup}/CubeTemplateCenter/conf.yaml" ]] \
    || fail "upgrade backup must include CubeTemplateCenter/conf.yaml"
  [[ "$(stat -c '%a' "${backup}/CubeTemplateCenter/conf.yaml")" == "600" ]] \
    || fail "CubeTemplateCenter/conf.yaml backup must be mode 600"

  write_config_replacement_record "${prefix}" "${backup}" 2>"${log}"
  local report="${backup}/config-replacement.txt"
  local diff="${backup}/config-changes.diff"
  [[ -f "${report}" ]] || fail "replacement record must be written"
  [[ -f "${diff}" ]] || fail "diff file must be written when baseline exists"
  [[ "$(stat -c '%a' "${report}")" == "600" ]] || fail "replacement record must be mode 600"
  [[ "$(stat -c '%a' "${diff}")" == "600" ]] || fail "config diff must be mode 600"

  assert_contains "${report}" "- CubeMaster/conf.yaml: MODIFIED"
  assert_contains "${report}" "- Cubelet/config/config.toml: MODIFIED"
  assert_contains "${report}" "- CubeTemplateCenter/conf.yaml: unchanged"
  assert_contains "${report}" "backup: ${backup}/CubeMaster/conf.yaml"
  assert_contains "${report}" "Unified diff of local modifications: ${diff}"
  assert_contains "${diff}" "--- baseline/CubeMaster/conf.yaml"
  assert_contains "${diff}" "+++ current/CubeMaster/conf.yaml"
  assert_contains "${diff}" "-  default_timeout_insec: -1"
  assert_contains "${diff}" "+  default_timeout_insec: 12345"
  assert_contains "${diff}" "--- baseline/Cubelet/config/config.toml"
  assert_contains "${diff}" "-virtiofs_xattr = false"
  assert_contains "${diff}" "+virtiofs_xattr = true"
  assert_contains "${diff}" "+++ current/Cubelet/config/config.toml"
  assert_not_contains "${diff}" "CubeTemplateCenter"

  assert_contains "${log}" "${prefix}/CubeMaster/conf.yaml (MODIFIED since last install)"
  assert_contains "${log}" "Backup directory: ${backup}"
  assert_contains "${log}" "Replacement record: ${report}"
  assert_contains "${log}" "config-changes.diff"

  # Unchanged configs still produce a record and an empty diff file.
  local clean="${TMP_DIR}/record-clean"
  make_control_prefix "${clean}"
  save_config_baseline "${clean}" 2>/dev/null
  local clean_backup
  clean_backup="$(backup_before_upgrade "${clean}" 2>/dev/null)"
  write_config_replacement_record "${clean}" "${clean_backup}" 2>/dev/null
  assert_contains "${clean_backup}/config-replacement.txt" "No manual modifications detected"
  [[ -f "${clean_backup}/config-changes.diff" ]] \
    || fail "diff file should be created when baseline exists"
  [[ ! -s "${clean_backup}/config-changes.diff" ]] \
    || fail "diff file should be empty when configs match baseline"
}

test_backup_symlink_still_rejected_with_record_helpers() {
  local prefix="${TMP_DIR}/record-symlink"
  local outside="${TMP_DIR}/record-outside"
  make_control_prefix "${prefix}"
  mkdir -p "${outside}"
  ln -s "${outside}" "${prefix}/.backup"
  if ( backup_before_upgrade "${prefix}" ) >/dev/null 2>&1; then
    fail "backup_before_upgrade must still reject a symlink .backup directory"
  fi
  [[ -z "$(find "${outside}" -mindepth 1 -print -quit)" ]] \
    || fail "backup must not write through .backup symlink"
}

test_invalidate_config_baseline_allows_retry_after_interrupted_upgrade() {
  local prefix="${TMP_DIR}/invalidate-retry"
  local err="${TMP_DIR}/invalidate-retry.err"
  make_control_prefix "${prefix}"
  save_config_baseline "${prefix}" 2>/dev/null
  [[ -d "${prefix}/.config-baseline" ]] || fail "baseline should exist before invalidation"

  invalidate_config_baseline "${prefix}"
  [[ ! -e "${prefix}/.config-baseline" ]] || fail "invalidate_config_baseline must remove .config-baseline"

  # Simulate new-release configs already written before a mid-upgrade failure:
  # the retry must degrade to the no-baseline warning path instead of refusing.
  printf 'cubelet_conf:\n  default_timeout_insec: 600\n' > "${prefix}/CubeMaster/conf.yaml"
  check_config_replacement_gate "${prefix}" 2>"${err}" \
    || fail "retry after invalidated baseline should warn and continue"
  assert_contains "${err}" "WARNING: no component config baseline"

  # Symlink baseline must still be refused.
  local outside="${TMP_DIR}/invalidate-outside"
  mkdir -p "${outside}"
  ln -s "${outside}" "${prefix}/.config-baseline"
  if ( invalidate_config_baseline "${prefix}" ) >/dev/null 2>&1; then
    fail "invalidate_config_baseline must reject symlink .config-baseline"
  fi
  [[ -d "${outside}" ]] || fail "outside dir must remain untouched"
}

test_confirm_flag_scrubbed_from_runtime_env() {
  local env_file="${TMP_DIR}/runtime.env"
  cat > "${env_file}" <<'EOF'
ONE_CLICK_DEPLOY_ROLE=control
ONE_CLICK_CONFIRM_CONFIG_RESET=1
export ONE_CLICK_CONFIRM_CONFIG_RESET=1
CUBE_SANDBOX_MINIO_ENABLED=1
EOF
  _remove_env_keys "${env_file}" ONE_CLICK_CONFIRM_CONFIG_RESET
  assert_not_contains "${env_file}" "ONE_CLICK_CONFIRM_CONFIG_RESET"
  assert_contains "${env_file}" "ONE_CLICK_DEPLOY_ROLE=control"
  assert_contains "${env_file}" "CUBE_SANDBOX_MINIO_ENABLED=1"
}

test_mount_scripts_sync_config_baseline_scoped() {
  local prefix="${TMP_DIR}/mount-sync"
  local cfg="${prefix}/Cubelet/config/config.toml"
  local base_cfg="${prefix}/.config-baseline/Cubelet/config/config.toml"
  mkdir -p "${prefix}/Cubelet/config"
  cat > "${cfg}" <<'EOF'
[plugins."io.cubelet.internal.v1.storage"]
  virtiofs_xattr = false

[plugins."io.cubelet.internal.v1.storage".cow.cubestor]
    enable = false
    local_dir = "/data/cubelet/storage/cubestor/local"
    shared_dir = "/data/cubelet/storage/cubestor/share"
    cubestorcli_path = "/usr/local/bin/cubestorcli"
    control_socket = "/run/cubestor/cubestord.ctl"
    config_path = "/usr/local/services/cubetoolbox/Cubelet/config/cubestor.conf"

[plugins."io.cubelet.internal.v1.storage".cow.jfs]
    enable = false
    mount_path = "/data/cubelet/storage/jfs"
    root = "."
    cache_dir = "/data/cubelet/jfs-cache"
EOF
  save_config_baseline "${prefix}" 2>/dev/null

  # Extract and run the real patch_cubelet_cubestor and patch_cubelet_jfs helpers.
  (
    PREFIX="${prefix}"
    CUBELET_CONFIG="${cfg}"
    local_dir="/data/cubelet/storage/cubestor/local"
    share_dir="/data/cubelet/storage/cubestor/share"
    cubestorcli_path="/usr/local/bin/cubestorcli"
    socket_path="/run/cubestor/cubestord.ctl"
    cubestor_conf="${prefix}/Cubelet/config/cubestor.conf"
    mount_path="/data/cubelet/storage/jfs"
    root="."
    cache_dir="/data/cubelet/jfs-cache"
    # shellcheck source=../scripts/common/cubelet_config.sh
    source "${ONE_CLICK_DIR}/scripts/common/cubelet_config.sh"
    eval "$(awk '/^patch_cubelet_cubestor\(\) \{/,/^\}/' "${ONE_CLICK_DIR}/scripts/cubestor/mount.sh")"
    eval "$(awk '/^patch_cubelet_jfs\(\) \{/,/^\}/' "${ONE_CLICK_DIR}/scripts/cube-jfs/mount.sh")"
    patch_cubelet_cubestor 1
    patch_cubelet_jfs 1
  ) 2>/dev/null

  [[ "$(stat -c '%a' "${base_cfg}")" == "600" ]] \
    || fail "baseline config.toml must stay mode 600 after mount script sync"
  check_config_replacement_gate "${prefix}" 2>/dev/null \
    || fail "official mount scripts must not trip the config replacement gate"

  # Unrelated operator hand edits must NOT be absorbed into the baseline when
  # mount scripts run again.
  sed -i 's/virtiofs_xattr = false/virtiofs_xattr = true/' "${cfg}"
  (
    PREFIX="${prefix}"
    CUBELET_CONFIG="${cfg}"
    local_dir="/data/cubelet/storage/cubestor/local"
    share_dir="/data/cubelet/storage/cubestor/share"
    cubestorcli_path="/usr/local/bin/cubestorcli"
    socket_path="/run/cubestor/cubestord.ctl"
    cubestor_conf="${prefix}/Cubelet/config/cubestor.conf"
    # shellcheck source=../scripts/common/cubelet_config.sh
    source "${ONE_CLICK_DIR}/scripts/common/cubelet_config.sh"
    eval "$(awk '/^patch_cubelet_cubestor\(\) \{/,/^\}/' "${ONE_CLICK_DIR}/scripts/cubestor/mount.sh")"
    patch_cubelet_cubestor 0
  ) 2>/dev/null

  if ( check_config_replacement_gate "${prefix}" ) >/dev/null 2>&1; then
    fail "mount script sync must preserve detection of unrelated manual edits"
  fi
  assert_contains "${base_cfg}" "virtiofs_xattr = false"
}

test_install_sh_wires_config_replacement() {
  local f="${ONE_CLICK_DIR}/install.sh"
  assert_contains "${f}" 'check_config_replacement_gate "${INSTALL_PREFIX}"'
  assert_contains "${f}" 'write_config_replacement_record "${INSTALL_PREFIX}" "${UPGRADE_BACKUP_DIR}"'
  assert_contains "${f}" 'invalidate_config_baseline "${INSTALL_PREFIX}"'
  assert_contains "${f}" '_remove_env_keys "${RUNTIME_ENV_FILE}" ONE_CLICK_CONFIRM_CONFIG_RESET'
  assert_contains "${f}" 'save_config_baseline "${INSTALL_PREFIX}"'
  if grep -Eq 'rm[[:space:]]+-rf.*\.config-baseline' "${f}"; then
    fail "install.sh must not delete .config-baseline in its rm -rf lists"
  fi

  local gate_line write_line inv_line rm_line stop_line start_line save_line quick_line
  gate_line="$(grep -n 'check_config_replacement_gate "${INSTALL_PREFIX}"' "${f}" | head -1 | cut -d: -f1)"
  write_line="$(grep -n 'write_config_replacement_record "${INSTALL_PREFIX}" "${UPGRADE_BACKUP_DIR}"' "${f}" | head -1 | cut -d: -f1)"
  inv_line="$(grep -n 'invalidate_config_baseline "${INSTALL_PREFIX}"' "${f}" | head -1 | cut -d: -f1)"
  rm_line="$(grep -n '"${INSTALL_PREFIX}/CubeMaster"' "${f}" | head -1 | cut -d: -f1)"
  stop_line="$(grep -n '^stop_existing_systemd_deployment$' "${f}" | head -1 | cut -d: -f1)"
  [[ "${gate_line}" -lt "${stop_line}" ]] \
    || fail "config replacement gate must run before services are stopped"
  [[ "${gate_line}" -lt "${write_line}" ]] \
    || fail "config replacement gate must run before the backup record is written"
  [[ "${inv_line}" -gt "${write_line}" && "${inv_line}" -lt "${rm_line}" ]] \
    || fail "old baseline must be invalidated after backup record and before package replacement"

  start_line="$(grep -n '^start_systemd_target$' "${f}" | head -1 | cut -d: -f1)"
  save_line="$(grep -n 'save_config_baseline "${INSTALL_PREFIX}"' "${f}" | head -1 | cut -d: -f1)"
  quick_line="$(grep -n '${ONE_CLICK_RUN_QUICKCHECK:-1}' "${f}" | head -1 | cut -d: -f1)"
  [[ "${save_line}" -gt "${start_line}" ]] \
    || fail "config baseline must be saved after services are started"
  [[ "${save_line}" -lt "${quick_line}" ]] \
    || fail "config baseline must be saved before quickcheck"
}

test_save_config_baseline_permissions_and_scope
test_gate_no_baseline_warns_and_continues
test_gate_baseline_unchanged_passes
test_gate_modified_refuses_without_confirm
test_gate_and_record_reject_symlink_baseline
test_record_without_baseline
test_record_partial_baseline
test_record_with_baseline_diff_and_backup
test_compute_role_gate_and_record
test_backup_symlink_still_rejected_with_record_helpers
test_invalidate_config_baseline_allows_retry_after_interrupted_upgrade
test_confirm_flag_scrubbed_from_runtime_env
test_mount_scripts_sync_config_baseline_scoped
test_install_sh_wires_config_replacement

echo "config replacement tests passed"
