#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# CUBE_IMAGE_BASE_PATH → Cubelet config.toml image_base_path.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

# Provide log/die before sourcing: macOS ships a /usr/bin/log that would
# otherwise satisfy `type log` inside cubelet_config.sh.
die() {
  echo "FAIL: $*" >&2
  exit 1
}
log() {
  echo "[test-image-paths] $*" >&2
}

# shellcheck source=../scripts/common/cubelet_config.sh
source "${ONE_CLICK_DIR}/scripts/common/cubelet_config.sh"
# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() {
  die "$@"
}

# Same order as install.sh: snapshot, source .env, capture, optionally source
# the upgrade merge output, then apply.
run_image_base_path_roundtrip() {
  local dotenv="$1" old="${2:-}"
  local out="${TMP_DIR}/image-path-merged.env" diff="${TMP_DIR}/image-path-merged.diff"
  snapshot_one_click_image_base_path_intent "${dotenv}"
  load_env_file "${dotenv}" >/dev/null 2>&1
  capture_one_click_image_base_path_dotenv_value
  if [[ -n "${old}" ]]; then
    merge_env_three_way "${ONE_CLICK_DIR}/env.example" "${old}" "" "${dotenv}" \
      "${out}" "${diff}" 2>/dev/null
    load_env_file "${out}" >/dev/null 2>&1
  fi
  apply_one_click_image_base_path_intent
}

assert_contains() {
  local path="$1"
  local needle="$2"
  grep -Fq -- "${needle}" "${path}" || fail "expected ${path} to contain ${needle}"
}

assert_not_contains() {
  local path="$1"
  local needle="$2"
  if grep -Fq -- "${needle}" "${path}"; then
    fail "expected ${path} not to contain ${needle}"
  fi
}

write_sample_config() {
  local path="$1"
  cat > "${path}" <<'EOF'
  [plugins."io.cubelet.internal.v1.images"]
    runtime_type = "io.containerd.cube.v2"
    image_base_path = ""
  [plugins."io.cubelet.internal.v1.cubebox"]
    default_runtime_name = "cube"
EOF
}

test_noop_when_unset() {
  local cfg="${TMP_DIR}/noop.toml"
  write_sample_config "${cfg}"
  write_cubelet_image_base_path "${cfg}" ""
  assert_contains "${cfg}" 'image_base_path = ""'
}

test_sets_absolute_path() {
  local cfg="${TMP_DIR}/set.toml"
  write_sample_config "${cfg}"
  write_cubelet_image_base_path "${cfg}" "/data/cubebox_os_image"
  assert_contains "${cfg}" 'image_base_path = "/data/cubebox_os_image"'
  assert_contains "${cfg}" 'runtime_type = "io.containerd.cube.v2"'
}

test_rejects_relative_path() {
  local cfg="${TMP_DIR}/relative.toml"
  write_sample_config "${cfg}"
  if ( write_cubelet_image_base_path "${cfg}" "relative/path" ) 2>/dev/null; then
    fail "relative CUBE_IMAGE_BASE_PATH must fail"
  fi
  assert_contains "${cfg}" 'image_base_path = ""'
}

test_rejects_quote_in_path() {
  local cfg="${TMP_DIR}/quote.toml"
  write_sample_config "${cfg}"
  if ( write_cubelet_image_base_path "${cfg}" '/data/a"b' ) 2>/dev/null; then
    fail "quoted CUBE_IMAGE_BASE_PATH must fail"
  fi
  assert_contains "${cfg}" 'image_base_path = ""'
}

test_rejects_backslash_in_path() {
  local cfg="${TMP_DIR}/backslash.toml"
  write_sample_config "${cfg}"
  if ( write_cubelet_image_base_path "${cfg}" '/data/a\b' ) 2>/dev/null; then
    fail "backslash CUBE_IMAGE_BASE_PATH must fail"
  fi
  assert_contains "${cfg}" 'image_base_path = ""'
}

test_rejects_missing_key() {
  local cfg="${TMP_DIR}/missing.toml"
  cat > "${cfg}" <<'EOF'
  [plugins."io.cubelet.internal.v1.images"]
    runtime_type = "io.containerd.cube.v2"
  [plugins."io.cubelet.internal.v1.cubebox"]
    default_runtime_name = "cube"
EOF
  if ( write_cubelet_image_base_path "${cfg}" "/data/cubebox_os_image" ) 2>/dev/null; then
    fail "missing image_base_path key must fail"
  fi
  assert_not_contains "${cfg}" 'image_base_path = "/data/cubebox_os_image"'
}

test_does_not_touch_other_sections() {
  local cfg="${TMP_DIR}/scoped.toml"
  cat > "${cfg}" <<'EOF'
  [plugins."io.cubelet.cbri.v1.cubebox"]
    image_base_path = "/legacy/should-stay"
  [plugins."io.cubelet.internal.v1.images"]
    runtime_type = "io.containerd.cube.v2"
    image_base_path = ""
EOF
  write_cubelet_image_base_path "${cfg}" "/data/cubebox_os_image"
  assert_contains "${cfg}" 'image_base_path = "/legacy/should-stay"'
  assert_contains "${cfg}" 'image_base_path = "/data/cubebox_os_image"'
}

test_shipped_config_has_empty_key() {
  local shipped="${ONE_CLICK_DIR}/../../Cubelet/config/config.toml"
  [[ -f "${shipped}" ]] || fail "missing shipped ${shipped}"
  assert_contains "${shipped}" 'image_base_path = ""'
  if grep -Eq 'shared_kernel_path[[:space:]]*=' "${shipped}"; then
    fail "shipped config.toml must not declare shared_kernel_path for one-click override"
  fi
}

test_install_sh_wires_writer() {
  local path="${ONE_CLICK_DIR}/install.sh"
  local patch_line write_line
  patch_line="$(grep -n 'patch_cubelet_config_template' "${path}" | head -1 | cut -d: -f1)"
  write_line="$(grep -n 'write_cubelet_image_base_path' "${path}" | head -1 | cut -d: -f1)"
  [[ -n "${patch_line}" ]] || fail "install.sh must call patch_cubelet_config_template"
  [[ -n "${write_line}" ]] || fail "install.sh must call write_cubelet_image_base_path"
  (( write_line > patch_line )) || fail "write_cubelet_image_base_path must run after patch_cubelet_config_template (patch=${patch_line} write=${write_line})"
  assert_contains "${path}" 'CUBE_IMAGE_BASE_PATH'
  assert_contains "${path}" 'scripts/common/cubelet_config.sh'
  assert_contains "${path}" 'snapshot_one_click_image_base_path_intent'
  assert_contains "${path}" 'capture_one_click_image_base_path_dotenv_value'
  assert_contains "${path}" 'apply_one_click_image_base_path_intent'
  if grep -Eq 'CUBE_SHARED_KERNEL_PATH' "${path}"; then
    fail "install.sh must not wire CUBE_SHARED_KERNEL_PATH"
  fi
}

test_env_example_documents_key() {
  assert_contains "${ONE_CLICK_DIR}/env.example" 'CUBE_IMAGE_BASE_PATH='
  if grep -Eq 'CUBE_SHARED_KERNEL_PATH' "${ONE_CLICK_DIR}/env.example"; then
    fail "env.example must not document CUBE_SHARED_KERNEL_PATH"
  fi
}

# Once persisted, editing CUBE_IMAGE_BASE_PATH in .env must win over the
# kept-extra merge re-append of the old .one-click.env value.
test_upgrade_dotenv_can_change_path() {
  local dotenv="${TMP_DIR}/image-change.env" old="${TMP_DIR}/image-old.env"
  printf 'CUBE_IMAGE_BASE_PATH=/data/new_images\n' > "${dotenv}"
  printf 'CUBE_IMAGE_BASE_PATH=/data/old_images\n' > "${old}"
  unset CUBE_IMAGE_BASE_PATH || true
  run_image_base_path_roundtrip "${dotenv}" "${old}"
  [[ "${CUBE_IMAGE_BASE_PATH}" == "/data/new_images" ]] \
    || fail "dotenv change must beat sticky runtime path (got '${CUBE_IMAGE_BASE_PATH}')"
  unset CUBE_IMAGE_BASE_PATH || true
}

# Empty CUBE_IMAGE_BASE_PATH= must clear a previously persisted path so the
# toolbox default (<toolbox>/cubebox_os_image) is used again.
test_upgrade_dotenv_can_clear_path() {
  local dotenv="${TMP_DIR}/image-clear.env" old="${TMP_DIR}/image-old-clear.env"
  printf 'CUBE_IMAGE_BASE_PATH=\n' > "${dotenv}"
  printf 'CUBE_IMAGE_BASE_PATH=/data/old_images\n' > "${old}"
  unset CUBE_IMAGE_BASE_PATH || true
  run_image_base_path_roundtrip "${dotenv}" "${old}"
  [[ -z "${CUBE_IMAGE_BASE_PATH}" ]] \
    || fail "empty dotenv must clear sticky runtime path (got '${CUBE_IMAGE_BASE_PATH}')"
  unset CUBE_IMAGE_BASE_PATH || true
}

# Process-env override (including empty clear) must beat the merged sticky value.
test_upgrade_process_env_beats_sticky() {
  local dotenv="${TMP_DIR}/image-proc.env" old="${TMP_DIR}/image-old-proc.env"
  : > "${dotenv}"
  printf 'CUBE_IMAGE_BASE_PATH=/data/old_images\n' > "${old}"
  CUBE_IMAGE_BASE_PATH=/data/from_cli
  run_image_base_path_roundtrip "${dotenv}" "${old}"
  [[ "${CUBE_IMAGE_BASE_PATH}" == "/data/from_cli" ]] \
    || fail "process-env path must beat sticky runtime (got '${CUBE_IMAGE_BASE_PATH}')"
  CUBE_IMAGE_BASE_PATH=
  run_image_base_path_roundtrip "${dotenv}" "${old}"
  [[ -z "${CUBE_IMAGE_BASE_PATH}" ]] \
    || fail "empty process-env must clear sticky runtime (got '${CUBE_IMAGE_BASE_PATH}')"
  unset CUBE_IMAGE_BASE_PATH || true
}

# No this-run intent: keep the merged (persisted) value.
test_upgrade_no_intent_keeps_sticky() {
  local dotenv="${TMP_DIR}/image-keep.env" old="${TMP_DIR}/image-old-keep.env"
  : > "${dotenv}"
  printf 'CUBE_IMAGE_BASE_PATH=/data/old_images\n' > "${old}"
  unset CUBE_IMAGE_BASE_PATH || true
  run_image_base_path_roundtrip "${dotenv}" "${old}"
  [[ "${CUBE_IMAGE_BASE_PATH}" == "/data/old_images" ]] \
    || fail "absent intent must keep sticky runtime path (got '${CUBE_IMAGE_BASE_PATH}')"
  unset CUBE_IMAGE_BASE_PATH || true
}

main() {
  test_noop_when_unset
  test_sets_absolute_path
  test_rejects_relative_path
  test_rejects_quote_in_path
  test_rejects_backslash_in_path
  test_rejects_missing_key
  test_does_not_touch_other_sections
  test_shipped_config_has_empty_key
  test_install_sh_wires_writer
  test_env_example_documents_key
  test_upgrade_dotenv_can_change_path
  test_upgrade_dotenv_can_clear_path
  test_upgrade_process_env_beats_sticky
  test_upgrade_no_intent_keeps_sticky
  echo "OK: test_image_paths.sh"
}

main "$@"
