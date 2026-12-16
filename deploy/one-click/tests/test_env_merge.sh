#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the config-preserving env merge used by `install.sh --mode upgrade`
# (M3-1/M3-3). These exercise merge_env_three_way and the version/env helpers in
# lib/common.sh without touching the system.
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

# get_value FILE KEY -> prints raw RHS of the last active KEY= line.
get_value() {
  local file="$1" key="$2"
  sed -n "/^${key}=/{s/^${key}=//;p;}" "${file}" | tail -n 1
}

assert_value() {
  local file="$1" key="$2" expected="$3"
  local actual
  actual="$(get_value "${file}" "${key}")"
  [[ "${actual}" == "${expected}" ]] || fail "expected ${key}='${expected}', got '${actual}'"
}

assert_contains() {
  grep -Fq -- "$2" "$1" || fail "expected $1 to contain: $2"
}

assert_not_contains() {
  if grep -Fq -- "$2" "$1"; then
    fail "expected $1 NOT to contain: $2"
  fi
}

write_new_example() {
  cat > "$1" <<'EOF'
# sample env template
ONE_CLICK_DEPLOY_ROLE=control
CUBE_PVM_ENABLE=0
CUBE_SANDBOX_MYSQL_PORT=3306
CUBE_SANDBOX_REDIS_PASSWORD=ceuhvu123
WEB_UI_IMAGE=registry/openresty:1.21.4.1-6
CUBE_PROXY_CERT_DIR=/usr/local/services/cubetoolbox/cubeproxy/certs
DATABASE_URL=mysql://cube:cube_pass@127.0.0.1:3306/cube_mvp
NEW_FEATURE_FLAG=on
# CUBE_SANDBOX_NODE_IP=10.0.0.10
EOF
}

test_preserves_user_customized_value() {
  local new="${TMP_DIR}/new1.example" old="${TMP_DIR}/old1.env"
  local out="${TMP_DIR}/out1.env" diff="${TMP_DIR}/diff1.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_MYSQL_PORT=3307
CUBE_SANDBOX_REDIS_PASSWORD=mysecret
ONE_CLICK_DEPLOY_ROLE=control
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_SANDBOX_MYSQL_PORT 3307
  assert_value "${out}" CUBE_SANDBOX_REDIS_PASSWORD mysecret
  # untouched key keeps new default
  assert_value "${out}" NEW_FEATURE_FLAG on
}

test_adds_new_keys_with_defaults() {
  local new="${TMP_DIR}/new2.example" old="${TMP_DIR}/old2.env"
  local out="${TMP_DIR}/out2.env" diff="${TMP_DIR}/diff2.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_MYSQL_PORT=3306
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" NEW_FEATURE_FLAG on
  assert_contains "${diff}" "[added]"
  assert_contains "${diff}" "NEW_FEATURE_FLAG=on"
}

test_three_way_adopts_new_default_for_untouched_key() {
  local new="${TMP_DIR}/new3.example" old="${TMP_DIR}/old3.env" base="${TMP_DIR}/base3.example"
  local out="${TMP_DIR}/out3.env" diff="${TMP_DIR}/diff3.txt"
  write_new_example "${new}"
  # baseline (old defaults) had the OLD image tag
  cat > "${base}" <<'EOF'
WEB_UI_IMAGE=registry/openresty:1.21.4.0-OLD
CUBE_SANDBOX_MYSQL_PORT=3306
EOF
  # user never touched WEB_UI_IMAGE -> still equals old default
  cat > "${old}" <<'EOF'
WEB_UI_IMAGE=registry/openresty:1.21.4.0-OLD
CUBE_SANDBOX_MYSQL_PORT=3306
EOF

  merge_env_three_way "${new}" "${old}" "${base}" "" "${out}" "${diff}" 2>/dev/null

  # adopts the NEW default since the user never customized it
  assert_value "${out}" WEB_UI_IMAGE "registry/openresty:1.21.4.1-6"
  assert_contains "${diff}" "three-way"
  assert_contains "${diff}" "[default-updated]"
}

test_three_way_keeps_customized_over_new_default() {
  local new="${TMP_DIR}/new4.example" old="${TMP_DIR}/old4.env" base="${TMP_DIR}/base4.example"
  local out="${TMP_DIR}/out4.env" diff="${TMP_DIR}/diff4.txt"
  write_new_example "${new}"
  cat > "${base}" <<'EOF'
WEB_UI_IMAGE=registry/openresty:1.21.4.0-OLD
EOF
  # user DID customize WEB_UI_IMAGE
  cat > "${old}" <<'EOF'
WEB_UI_IMAGE=registry/my-custom-openresty:9.9
EOF

  merge_env_three_way "${new}" "${old}" "${base}" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" WEB_UI_IMAGE "registry/my-custom-openresty:9.9"
  assert_contains "${diff}" "[preserved]"
}

# CUBE_JFS_IMAGE used to default to the Docker Hub image juicedata/mount.
# The new template leaves it empty so install.sh selects by MIRROR; an
# untouched old default must be adopted (i.e. dropped to empty), while an
# operator override must survive.
test_three_way_adopts_empty_jfs_image_default() {
  local new="${TMP_DIR}/new-jfs.example" old="${TMP_DIR}/old-jfs.env"
  local base="${TMP_DIR}/base-jfs.example"
  local out="${TMP_DIR}/out-jfs.env" diff="${TMP_DIR}/diff-jfs.txt"
  cat > "${new}" <<'EOF'
CUBE_JFS_IMAGE=
EOF
  cat > "${base}" <<'EOF'
CUBE_JFS_IMAGE=juicedata/mount:ce-v1.4.1
EOF
  cat > "${old}" <<'EOF'
CUBE_JFS_IMAGE=juicedata/mount:ce-v1.4.1
EOF

  merge_env_three_way "${new}" "${old}" "${base}" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_JFS_IMAGE ""
  assert_contains "${diff}" "[default-updated]"
}

test_three_way_keeps_customized_jfs_image_over_empty_default() {
  local new="${TMP_DIR}/new-jfs2.example" old="${TMP_DIR}/old-jfs2.env"
  local base="${TMP_DIR}/base-jfs2.example"
  local out="${TMP_DIR}/out-jfs2.env" diff="${TMP_DIR}/diff-jfs2.txt"
  cat > "${new}" <<'EOF'
CUBE_JFS_IMAGE=
EOF
  cat > "${base}" <<'EOF'
CUBE_JFS_IMAGE=juicedata/mount:ce-v1.4.1
EOF
  cat > "${old}" <<'EOF'
CUBE_JFS_IMAGE=harbor.internal/cube/juicefs:ce-v1.4.1
EOF

  merge_env_three_way "${new}" "${old}" "${base}" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_JFS_IMAGE "harbor.internal/cube/juicefs:ce-v1.4.1"
  assert_contains "${diff}" "[preserved]"
}

test_preserves_shell_sensitive_values() {
  local new="${TMP_DIR}/new5.example" old="${TMP_DIR}/old5.env"
  local out="${TMP_DIR}/out5.env" diff="${TMP_DIR}/diff5.txt"
  write_new_example "${new}"
  # user customized a value containing '=' and a URL with ://@
  cat > "${old}" <<'EOF'
DATABASE_URL=mysql://u:p@host:3306/db2
WEIRD_KEY=a=b=c
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_PROXY_CERT_DIR "/usr/local/services/cubetoolbox/cubeproxy/certs"
  assert_value "${out}" DATABASE_URL "mysql://u:p@host:3306/db2"
  # WEIRD_KEY is old-only -> appended verbatim, value with '=' intact
  assert_value "${out}" WEIRD_KEY "a=b=c"

  # The merged file must remain valid shell that sources cleanly.
  (
    set -a
    # shellcheck disable=SC1090
    source "${out}"
    set +a
    [[ "${CUBE_PROXY_CERT_DIR}" == "/usr/local/services/cubetoolbox/cubeproxy/certs" ]] \
      || { echo "expansion failed: ${CUBE_PROXY_CERT_DIR}" >&2; exit 1; }
    [[ "${DATABASE_URL}" == "mysql://u:p@host:3306/db2" ]] || exit 1
    [[ "${WEIRD_KEY}" == "a=b=c" ]] || exit 1
  ) || fail "merged env did not source/expand correctly"
}

test_upsert_env_kv_preserves_shell_sensitive_values() {
  local env_file="${TMP_DIR}/upsert-sensitive.env"
  local secret=$'p@$$ word `tick` "quote" #hash;\\slash'

  upsert_env_kv "${env_file}" "CUBE_EXTERNAL_MYSQL_PASSWORD" "${secret}"

  assert_contains "${env_file}" 'CUBE_EXTERNAL_MYSQL_PASSWORD="'
  (
    unset CUBE_EXTERNAL_MYSQL_PASSWORD
    load_env_file "${env_file}"
    [[ "${CUBE_EXTERNAL_MYSQL_PASSWORD}" == "${secret}" ]] || {
      echo "expected '${secret}', got '${CUBE_EXTERNAL_MYSQL_PASSWORD:-}'" >&2
      exit 1
    }
  ) || fail "upsert_env_kv did not preserve shell-sensitive value"
}

test_upsert_env_kv_quotes_shell_metachar_only_values() {
  local env_file="${TMP_DIR}/upsert-metachar.env"
  local secret='CubeSandbox123;'

  upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_PASSWORD" "${secret}"

  assert_contains "${env_file}" 'CUBE_EXTERNAL_REDIS_PASSWORD="CubeSandbox123;'
  (
    unset CUBE_EXTERNAL_REDIS_PASSWORD
    load_env_file "${env_file}"
    [[ "${CUBE_EXTERNAL_REDIS_PASSWORD}" == "${secret}" ]] || {
      echo "expected '${secret}', got '${CUBE_EXTERNAL_REDIS_PASSWORD:-}'" >&2
      exit 1
    }
  ) || fail "shell metachar-only value should still be quoted safely"
}

test_upsert_env_kv_keeps_plain_scalars_readable() {
  local env_file="${TMP_DIR}/upsert-plain.env"

  cat > "${env_file}" <<'EOF'
ONE_CLICK_DEPLOY_ROLE=control
KEEP_ME=1
EOF

  upsert_env_kv "${env_file}" "ONE_CLICK_DEPLOY_ROLE" "compute"

  assert_value "${env_file}" ONE_CLICK_DEPLOY_ROLE compute
  assert_value "${env_file}" KEEP_ME 1
  [[ "$(read_env_key "${env_file}" ONE_CLICK_DEPLOY_ROLE)" == "compute" ]] \
    || fail "read_env_key should keep seeing plain scalar values"
}

test_remove_env_kv_drops_key() {
  local env_file="${TMP_DIR}/remove-sentinel.env"

  upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_HOST" "10.0.0.1"
  upsert_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_MASTER_NAME" "mymaster"
  upsert_env_kv "${env_file}" "CUBE_PROXY_REDIS_MASTER_NAME" "mymaster"
  remove_env_kv "${env_file}" "CUBE_EXTERNAL_REDIS_MASTER_NAME"
  remove_env_kv "${env_file}" "CUBE_PROXY_REDIS_MASTER_NAME"

  assert_value "${env_file}" CUBE_EXTERNAL_REDIS_HOST 10.0.0.1
  if grep -q '^CUBE_EXTERNAL_REDIS_MASTER_NAME=' "${env_file}"; then
    fail "CUBE_EXTERNAL_REDIS_MASTER_NAME should be removed"
  fi
  if grep -q '^CUBE_PROXY_REDIS_MASTER_NAME=' "${env_file}"; then
    fail "CUBE_PROXY_REDIS_MASTER_NAME should be removed"
  fi
}

test_keeps_old_only_host_keys() {
  local new="${TMP_DIR}/new6.example" old="${TMP_DIR}/old6.env"
  local out="${TMP_DIR}/out6.env" diff="${TMP_DIR}/diff6.txt"
  write_new_example "${new}"
  # NODE_IP is commented in the template; it must survive as an active key.
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_NODE_IP=10.0.0.5
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.11
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_SANDBOX_NODE_IP 10.0.0.5
  assert_value "${out}" ONE_CLICK_CONTROL_PLANE_IP 10.0.0.11
  assert_contains "${out}" "preserved custom settings"
  assert_contains "${diff}" "[kept-extra]"
}

test_preserves_comments_and_structure() {
  local new="${TMP_DIR}/new7.example" old="${TMP_DIR}/old7.env"
  local out="${TMP_DIR}/out7.env" diff="${TMP_DIR}/diff7.txt"
  write_new_example "${new}"
  : > "${old}"

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_contains "${out}" "# sample env template"
  assert_contains "${out}" "# CUBE_SANDBOX_NODE_IP=10.0.0.10"
}

test_two_way_fallback_without_baseline() {
  local new="${TMP_DIR}/new8.example" old="${TMP_DIR}/old8.env"
  local out="${TMP_DIR}/out8.env" diff="${TMP_DIR}/diff8.txt"
  write_new_example "${new}"
  # untouched-by-user key equals OLD default; with no baseline we cannot tell,
  # so the old value must be kept (two-way: old wins).
  cat > "${old}" <<'EOF'
WEB_UI_IMAGE=registry/openresty:1.21.4.0-OLD
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" WEB_UI_IMAGE "registry/openresty:1.21.4.0-OLD"
  assert_contains "${diff}" "two-way-fallback"
}

test_two_way_migrates_legacy_cube_proxy_cert_dir_default() {
  local new="${TMP_DIR}/new_proxy_default.example" old="${TMP_DIR}/old_proxy_default.env"
  local out="${TMP_DIR}/out_proxy_default.env" diff="${TMP_DIR}/diff_proxy_default.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
ONE_CLICK_INSTALL_PREFIX=/usr/local/services/cubetoolbox
CUBE_PROXY_CERT_DIR="${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs"
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_not_contains "${out}" "ONE_CLICK_INSTALL_PREFIX="
  assert_value "${out}" CUBE_PROXY_CERT_DIR "/usr/local/services/cubetoolbox/cubeproxy/certs"
  assert_contains "${diff}" "[migrated-legacy]"
  assert_contains "${diff}" 'CUBE_PROXY_CERT_DIR: "${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs" -> /usr/local/services/cubetoolbox/cubeproxy/certs'
  (
    set -a
    # shellcheck disable=SC1090
    source "${out}"
    set +a
    [[ "${CUBE_PROXY_CERT_DIR}" == "/usr/local/services/cubetoolbox/cubeproxy/certs" ]] \
      || { echo "unexpected cert dir: ${CUBE_PROXY_CERT_DIR}" >&2; exit 1; }
  ) || fail "legacy CUBE_PROXY_CERT_DIR default was not migrated to fixed path"
}

test_two_way_migrates_single_quoted_legacy_cube_proxy_cert_dir_default() {
  local new="${TMP_DIR}/new_proxy_single_default.example" old="${TMP_DIR}/old_proxy_single_default.env"
  local out="${TMP_DIR}/out_proxy_single_default.env" diff="${TMP_DIR}/diff_proxy_single_default.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
ONE_CLICK_INSTALL_PREFIX=/usr/local/services/cubetoolbox
CUBE_PROXY_CERT_DIR='${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs'
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_not_contains "${out}" "ONE_CLICK_INSTALL_PREFIX="
  assert_value "${out}" CUBE_PROXY_CERT_DIR "/usr/local/services/cubetoolbox/cubeproxy/certs"
  assert_contains "${diff}" "[migrated-legacy]"
  assert_contains "${diff}" "CUBE_PROXY_CERT_DIR: '\${ONE_CLICK_INSTALL_PREFIX}/cubeproxy/certs' -> /usr/local/services/cubetoolbox/cubeproxy/certs"
  (
    set -a
    # shellcheck disable=SC1090
    source "${out}"
    set +a
    [[ "${CUBE_PROXY_CERT_DIR}" == "/usr/local/services/cubetoolbox/cubeproxy/certs" ]] \
      || { echo "unexpected cert dir: ${CUBE_PROXY_CERT_DIR}" >&2; exit 1; }
  ) || fail "single-quoted legacy CUBE_PROXY_CERT_DIR default was not migrated to fixed path"
}

test_two_way_preserves_custom_cube_proxy_cert_dir() {
  local new="${TMP_DIR}/new_proxy_custom.example" old="${TMP_DIR}/old_proxy_custom.env"
  local out="${TMP_DIR}/out_proxy_custom.env" diff="${TMP_DIR}/diff_proxy_custom.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_PROXY_CERT_DIR=/custom/certs
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_PROXY_CERT_DIR "/custom/certs"
  assert_contains "${diff}" "[preserved]"
}

# Each invocation starts with a fresh installer environment and writes the next
# runtime file. Only the generic merge sees the previous installation.
run_auth_install() (
  local role="$1" dotenv="$2" old="$3" out="$4"
  local template="${ONE_CLICK_DIR}/env.example"
  snapshot_one_click_auth
  if [[ -n "${dotenv}" ]]; then
    load_env_file "${dotenv}"
    snapshot_one_click_auth
  fi
  if [[ -n "${old}" ]]; then
    normalize_one_click_env "${old}" > "${out}.old"
    merge_env_three_way "${template}" "${out}.old" "${template}" "${dotenv}" "${out}" "${out}.diff"
    load_env_file "${out}"
  else
    normalize_one_click_env "${dotenv:-/dev/null}" > "${out}"
  fi
  ensure_internal_auth_tokens "${role}"
  persist_one_click_auth "${out}"
)

test_internal_auth_upgrade() (
  local old="${TMP_DIR}/auth.old" dotenv="${TMP_DIR}/auth.env" out="${TMP_DIR}/auth.out"
  unset "${ONE_CLICK_AUTH_KEYS[@]}" EMPTY_TOKEN
  printf '%s\n' CUBE_INTERNAL_AUTH_MODE=warn '  export CUBE_NODE_TOKEN=old-node' \
    CUBE_CONTROL_PLANE_TOKEN=control > "${old}"
  cat > "${dotenv}" <<'EOF'
export CUBE_NODE_TOKEN="new,$CUBE_NODE_TOKEN"
CUBE_CONTROL_PLANE_TOKEN='' # keep
EOF
  CUBE_INTERNAL_AUTH_MODE=enforce CUBE_NODE_TOKEN=process \
    run_auth_install control "${dotenv}" "${old}" "${out}"
  assert_value "${out}" CUBE_INTERNAL_AUTH_MODE enforce
  assert_value "${out}" CUBE_NODE_TOKEN new,process
  assert_value "${out}" CUBE_CONTROL_PLANE_TOKEN control
  [[ "$(<"${TMP_DIR}/.internal-auth/mode")" == enforce &&
     "$(<"${TMP_DIR}/.internal-auth/cube-node-token")" == new,process &&
     "$(<"${TMP_DIR}/.internal-auth/cube-control-plane-token")" == control ]] ||
    fail "control hot-reload auth files did not match persisted env"
  assert_not_contains "${out}.diff" "new,process"
  assert_not_contains "${out}.diff" "old-node"

  # Empty / whitespace-only placeholders in .env keep previously persisted tokens.
  cat > "${dotenv}" <<'EOF'
CUBE_NODE_TOKEN="${EMPTY_TOKEN:-}"
CUBE_CONTROL_PLANE_TOKEN=" , "
EOF
  run_auth_install control "${dotenv}" "${out}" "${out}.keep"
  assert_value "${out}.keep" CUBE_NODE_TOKEN new,process
  assert_value "${out}.keep" CUBE_CONTROL_PLANE_TOKEN control

  run_auth_install control "" "${out}" "${out}.next"
  load_env_file "${out}.next"
  [[ "${CUBE_NODE_TOKEN}" == new,process && "${CUBE_INTERNAL_AUTH_MODE}" == enforce ]] ||
    fail "upgrade without overrides changed auth settings"
)

test_internal_auth_generated_tokens_survive_upgrade() (
  local out="${TMP_DIR}/generated.env" key
  unset "${ONE_CLICK_AUTH_KEYS[@]}"
  generate_alnum_secret() { printf generated; }
  run_auth_install control "" "" "${out}"
  generate_alnum_secret() { fail "upgrade regenerated an existing token"; }
  run_auth_install control "" "${out}" "${out}.next"
  for key in "${ONE_CLICK_NODE_TOKENS[@]}" CUBE_CONTROL_PLANE_TOKEN; do
    assert_value "${out}.next" "${key}" generated
  done
)

test_internal_auth_compute_runtime() (
  local dotenv="${TMP_DIR}/compute.env" out="${TMP_DIR}/compute.out"
  unset "${ONE_CLICK_AUTH_KEYS[@]}"
  printf '%s\n' 'export CUBE_CONTROL_PLANE_TOKEN=control' 'export CUBE_NODE_TOKEN=worker' \
    CUBE_INTERNAL_AUTH_MODE=enforce > "${dotenv}"
  run_auth_install compute "${dotenv}" "" "${out}"
  assert_not_contains "${out}" CUBE_CONTROL_PLANE_TOKEN
  assert_not_contains "${out}" 'export CUBE_NODE_TOKEN'
  assert_value "${out}" CUBE_NODE_TOKEN worker
  [[ ! -e "${TMP_DIR}/.internal-auth/cube-control-plane-token" &&
     "$(<"${TMP_DIR}/.internal-auth/cube-node-token")" == worker ]] ||
    fail "compute hot-reload auth files leaked control-plane token or missed node token"
  CUBE_NODE_TOKEN=rotated run_auth_install compute "" "${out}" "${out}.next"
  load_env_file "${out}.next"
  [[ "${CUBE_NODE_TOKEN}" == rotated ]] ||
    fail "compute upgrade did not persist the requested rotation"
)

test_internal_auth_install() (
  unset CUBE_NODE_TOKEN CUBE_CONTROL_PLANE_TOKEN
  CUBE_INTERNAL_AUTH_MODE=warn
  ensure_internal_auth_tokens compute
  [[ -z "${CUBE_NODE_TOKEN:-}" ]] || fail "compute generated tokens"

  CUBE_INTERNAL_AUTH_MODE=enforce
  for mode in enforce strict ','; do
    if (CUBE_INTERNAL_AUTH_MODE="${mode}" ensure_internal_auth_tokens compute) 2>/dev/null; then
      fail "${mode} accepted missing node token"
    fi
  done
  CUBE_NODE_TOKEN=worker
  ensure_internal_auth_tokens compute
  [[ -z "${CUBE_CONTROL_PLANE_TOKEN:-}" ]] || fail "compute generated a control plane token"

  CUBE_CONTROL_PLANE_TOKEN=" , "
  generate_alnum_secret() { return 1; }
  if ensure_internal_auth_tokens control; then
    fail "control ignored token generation failure"
  fi
  generate_alnum_secret() { printf generated; }
  ensure_internal_auth_tokens control
  [[ "${CUBE_CONTROL_PLANE_TOKEN}" == generated && "${CUBE_NODE_TOKEN}" == worker ]] ||
    fail "control should generate only missing tokens"
)

test_new_dotenv_overrides_take_priority() {
  local new="${TMP_DIR}/new9.example" old="${TMP_DIR}/old9.env" dotenv="${TMP_DIR}/new9.env"
  local out="${TMP_DIR}/out9.env" diff="${TMP_DIR}/diff9.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_MYSQL_PORT=3307
EOF
  # operator explicitly sets a different value in the new bundle .env
  cat > "${dotenv}" <<'EOF'
CUBE_SANDBOX_MYSQL_PORT=3399
EOF

  merge_env_three_way "${new}" "${old}" "" "${dotenv}" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_SANDBOX_MYSQL_PORT 3399
  assert_contains "${diff}" "[explicit]"
}

# Contract boundary: the merge stays generic — a .env value that EQUALS the
# env.example default is never an explicit override, for toggle keys too.
# Toggle intent (flipping ONE_CLICK_ENABLE_CUBESTOR back to 0 on upgrade) is
# handled outside the merge by snapshot_one_click_toggles /
# apply_one_click_toggles (see tests/test_toggle_inputs.sh), and the final
# value is persisted by install.sh's upsert_env_kv.
test_dotenv_default_valued_key_not_explicit() {
  local new="${TMP_DIR}/new_cubestor.example" old="${TMP_DIR}/old_cubestor.env"
  local dotenv="${TMP_DIR}/new_cubestor.env"
  local out="${TMP_DIR}/out_cubestor.env" diff="${TMP_DIR}/diff_cubestor.txt"
  cat > "${new}" <<'EOF'
ONE_CLICK_ENABLE_CUBESTOR=0
CUBE_SANDBOX_MYSQL_PORT=3306
EOF
  cat > "${old}" <<'EOF'
ONE_CLICK_ENABLE_CUBESTOR=1
CUBE_SANDBOX_MYSQL_PORT=3307
EOF
  cat > "${dotenv}" <<'EOF'
ONE_CLICK_ENABLE_CUBESTOR=0
CUBE_SANDBOX_MYSQL_PORT=3306
EOF

  merge_env_three_way "${new}" "${old}" "" "${dotenv}" "${out}" "${diff}" 2>/dev/null

  # Both keys equal the new defaults, so the old runtime values are preserved
  # (cp env.example .env regression guard).
  assert_value "${out}" ONE_CLICK_ENABLE_CUBESTOR 1
  assert_value "${out}" CUBE_SANDBOX_MYSQL_PORT 3307
  assert_contains "${diff}" "[preserved]"
  assert_contains "${diff}" "= ONE_CLICK_ENABLE_CUBESTOR=1"
}

test_absent_dotenv_preserves_cubestor() {
  local new="${TMP_DIR}/new_cubestor2.example" old="${TMP_DIR}/old_cubestor2.env"
  local out="${TMP_DIR}/out_cubestor2.env" diff="${TMP_DIR}/diff_cubestor2.txt"
  cat > "${new}" <<'EOF'
ONE_CLICK_ENABLE_CUBESTOR=0
EOF
  cat > "${old}" <<'EOF'
ONE_CLICK_ENABLE_CUBESTOR=1
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" ONE_CLICK_ENABLE_CUBESTOR 1
  assert_contains "${diff}" "[preserved]"
  assert_contains "${diff}" "= ONE_CLICK_ENABLE_CUBESTOR=1"
}

test_version_lt() {
  version_lt 1.0.0 2.0.0 || fail "1.0.0 < 2.0.0 should be true"
  version_lt v0.2.2 v0.2.3 || fail "v0.2.2 < v0.2.3 should be true"
  ! version_lt 2.0.0 1.0.0 || fail "2.0.0 < 1.0.0 should be false"
  ! version_lt 1.2.3 1.2.3 || fail "equal versions should not be <"
  # non-semver / SHA-like inputs are intentionally not comparable by version_lt:
  # the upgrade downgrade guard must not block on legacy labels.
  ! version_lt a1b2c3d e5f6a7b || fail "git SHA-like versions should not compare as <"
  ! version_lt 1.0.0 a1b2c3d || fail "mixed semver/SHA-like inputs should not compare as <"
}

test_diff_report_redacts_secrets() {
  local new="${TMP_DIR}/new_sec.example" old="${TMP_DIR}/old_sec.env"
  local out="${TMP_DIR}/out_sec.env" diff="${TMP_DIR}/diff_sec.txt"
  write_new_example "${new}"
  # User customized the secret values -> they appear in [preserved]/[kept-extra].
  # Use neutral secret-bearing var names (matched by the redaction regex via
  # API_KEY/TOKEN) that are NOT in the obsolete deny-list, so they are preserved.
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_REDIS_PASSWORD=topsecret123
DATABASE_URL=mysql://u:p@host:3306/realdb
CUSTOM_THIRD_PARTY_API_KEY=sk-custom-secret
MY_SERVICE_AUTH_TOKEN=tok-openclaw-secret
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  # The diff report must NOT leak plaintext secrets...
  assert_contains "${diff}" "CUBE_SANDBOX_REDIS_PASSWORD=***REDACTED***"
  assert_contains "${diff}" "DATABASE_URL=***REDACTED***"
  assert_contains "${diff}" "CUSTOM_THIRD_PARTY_API_KEY=***REDACTED***"
  assert_contains "${diff}" "MY_SERVICE_AUTH_TOKEN=***REDACTED***"
  assert_not_contains "${diff}" "topsecret123"
  assert_not_contains "${diff}" "realdb"
  assert_not_contains "${diff}" "sk-custom-secret"
  assert_not_contains "${diff}" "tok-openclaw-secret"

  # ...but the merged runtime env MUST keep the real values intact.
  assert_value "${out}" CUBE_SANDBOX_REDIS_PASSWORD topsecret123
  assert_value "${out}" DATABASE_URL "mysql://u:p@host:3306/realdb"
  assert_value "${out}" CUSTOM_THIRD_PARTY_API_KEY "sk-custom-secret"
  assert_value "${out}" MY_SERVICE_AUTH_TOKEN "tok-openclaw-secret"
}

test_drops_obsolete_agenthub_keys() {
  local new="${TMP_DIR}/new_obs.example" old="${TMP_DIR}/old_obs.env"
  local out="${TMP_DIR}/out_obs.env" diff="${TMP_DIR}/diff_obs.txt"
  write_new_example "${new}"
  # Old runtime carries the now-obsolete AgentHub LLM env vars plus a legit
  # custom key. Only the obsolete ones must be dropped.
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_MYSQL_PORT=3306
AGENTHUB_DEEPSEEK_API_KEY=sk-agenthub-secret
OPENCLAW_DEEPSEEK_API_KEY=sk-openclaw-secret
AGENTHUB_LLM_API_KEY=sk-llm-secret
OPENCLAW_LLM_API_KEY=sk-openclaw-llm-secret
AGENTHUB_LLM_PROVIDER=deepseek
OPENCLAW_LLM_PROVIDER=openai
AGENTHUB_LLM_BASE_URL=https://api.example.com
OPENCLAW_LLM_BASE_URL=https://api.openclaw.example.com
AGENTHUB_LLM_MODEL=custom-model
OPENCLAW_DEFAULT_MODEL=deepseek/deepseek-v4-flash
AGENTHUB_LLM_CREDENTIAL_MODE=egress
AGENTHUB_SECRET_KEY=base64key
CUBE_API_DATABASE_URL=mysql://old:pass@host:3306/db
ONE_CLICK_INSTALL_PREFIX=/opt/cube
ONE_CLICK_TOOLBOX_ROOT=/opt/cube
MY_CUSTOM_KEEP=stays
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  # All DEPRECATED_KEYS must be removed from the merged runtime env.
  for k in \
    AGENTHUB_DEEPSEEK_API_KEY OPENCLAW_DEEPSEEK_API_KEY \
    AGENTHUB_LLM_API_KEY OPENCLAW_LLM_API_KEY \
    AGENTHUB_LLM_PROVIDER OPENCLAW_LLM_PROVIDER \
    AGENTHUB_LLM_BASE_URL OPENCLAW_LLM_BASE_URL \
    AGENTHUB_LLM_MODEL OPENCLAW_DEFAULT_MODEL \
    AGENTHUB_LLM_CREDENTIAL_MODE \
    AGENTHUB_SECRET_KEY CUBE_API_DATABASE_URL \
    ONE_CLICK_INSTALL_PREFIX ONE_CLICK_TOOLBOX_ROOT; do
    if grep -q "^${k}=" "${out}"; then
      fail "obsolete key ${k} should have been dropped from ${out}"
    fi
  done
  assert_not_contains "${out}" "sk-agenthub-secret"
  assert_not_contains "${out}" "sk-llm-secret"
  # The report records the drops without leaking secrets.
  assert_contains "${diff}" "[dropped] obsolete keys removed on upgrade:"
  assert_not_contains "${diff}" "sk-agenthub-secret"
  # A non-obsolete custom key is still preserved verbatim.
  assert_value "${out}" MY_CUSTOM_KEEP stays
}

test_drops_legacy_build_keys() {
  local new="${TMP_DIR}/new_build.example" old="${TMP_DIR}/old_build.env"
  local out="${TMP_DIR}/out_build.env" diff="${TMP_DIR}/diff_build.txt"
  write_new_example "${new}"
  # Old runtime env leaked build-machine knobs from the previously shared
  # env.example. They must be dropped rather than kept as extra custom keys.
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_MYSQL_PORT=3306
ONE_CLICK_CUBEMASTER_BUILD_MODE=local
ONE_CLICK_CUBELET_BUILD_MODE=local
ONE_CLICK_CUBE_API_BUILD_MODE=local
ONE_CLICK_CUBEMASTER_BIN=/tmp/cubemaster
ONE_CLICK_TEMPLATECENTER_BIN=/tmp/templatecenter
ENVD_LOCAL_PATH=/tmp/envd
ONE_CLICK_WEB_DIST_DIR=/tmp/web/dist
ONE_CLICK_MKCERT_BIN=/tmp/mkcert
CUBE_BUILD_TIME=2026-01-01T00:00:00Z
MY_CUSTOM_KEEP=stays
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  for k in \
    ONE_CLICK_CUBEMASTER_BUILD_MODE ONE_CLICK_CUBELET_BUILD_MODE \
    ONE_CLICK_CUBE_API_BUILD_MODE ONE_CLICK_CUBEMASTER_BIN \
    ONE_CLICK_TEMPLATECENTER_BIN \
    ENVD_LOCAL_PATH ONE_CLICK_WEB_DIST_DIR ONE_CLICK_MKCERT_BIN \
    CUBE_BUILD_TIME; do
    if grep -q "^${k}=" "${out}"; then
      fail "build-only key ${k} should have been dropped from ${out}"
    fi
  done
  assert_contains "${diff}" "[dropped] obsolete keys removed on upgrade:"
  assert_value "${out}" MY_CUSTOM_KEEP stays
}

test_migrates_custom_cube_proxy_image_tag() {
  local new="${TMP_DIR}/new_proxy_img.example" old="${TMP_DIR}/old_proxy_img.env"
  local out="${TMP_DIR}/out_proxy_img.env" diff="${TMP_DIR}/diff_proxy_img.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_PROXY_IMAGE_TAG=my.reg/cube-proxy:custom
CUBE_PROXY_BASE_IMAGE=cube-sandbox-image.tencentcloudcr.com/opensource/openresty:1.21.4.1-6-alpine-fat
CUBE_SANDBOX_MYSQL_PORT=3306
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_SANDBOX_CUBE_PROXY_IMAGE "my.reg/cube-proxy:custom"
  if grep -q "^CUBE_PROXY_IMAGE_TAG=" "${out}"; then
    fail "CUBE_PROXY_IMAGE_TAG should have been dropped after migration"
  fi
  if grep -q "^CUBE_PROXY_BASE_IMAGE=" "${out}"; then
    fail "CUBE_PROXY_BASE_IMAGE should have been dropped on upgrade"
  fi
  assert_contains "${diff}" "[migrated-legacy]"
  assert_contains "${diff}" "CUBE_PROXY_IMAGE_TAG: my.reg/cube-proxy:custom -> CUBE_SANDBOX_CUBE_PROXY_IMAGE=my.reg/cube-proxy:custom"
  assert_contains "${diff}" "[dropped]"
}

test_drops_default_cube_proxy_image_tag_without_migration() {
  local new="${TMP_DIR}/new_proxy_def.example" old="${TMP_DIR}/old_proxy_def.env"
  local out="${TMP_DIR}/out_proxy_def.env" diff="${TMP_DIR}/diff_proxy_def.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_PROXY_IMAGE_TAG=cube-proxy:one-click
CUBE_PROXY_BASE_IMAGE=cube-sandbox-image.tencentcloudcr.com/opensource/openresty:1.21.4.1-6-alpine-fat
CUBE_SANDBOX_MYSQL_PORT=3306
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  if grep -q "^CUBE_PROXY_IMAGE_TAG=" "${out}"; then
    fail "default CUBE_PROXY_IMAGE_TAG should have been dropped"
  fi
  if grep -q "^CUBE_PROXY_BASE_IMAGE=" "${out}"; then
    fail "CUBE_PROXY_BASE_IMAGE should have been dropped"
  fi
  if grep -q "^CUBE_SANDBOX_CUBE_PROXY_IMAGE=" "${out}"; then
    fail "default cube-proxy:one-click must not migrate to CUBE_SANDBOX_CUBE_PROXY_IMAGE"
  fi
  assert_contains "${diff}" "[dropped]"
}

test_keeps_existing_cube_sandbox_cube_proxy_image_over_legacy_tag() {
  local new="${TMP_DIR}/new_proxy_keep.example" old="${TMP_DIR}/old_proxy_keep.env"
  local out="${TMP_DIR}/out_proxy_keep.env" diff="${TMP_DIR}/diff_proxy_keep.txt"
  write_new_example "${new}"
  cat > "${old}" <<'EOF'
CUBE_PROXY_IMAGE_TAG=my.reg/cube-proxy:stale
CUBE_SANDBOX_CUBE_PROXY_IMAGE=my.reg/cube-proxy:already-set
EOF

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_SANDBOX_CUBE_PROXY_IMAGE "my.reg/cube-proxy:already-set"
  if grep -q "^CUBE_PROXY_IMAGE_TAG=" "${out}"; then
    fail "CUBE_PROXY_IMAGE_TAG should have been dropped"
  fi
  # Must not rewrite an already-present override from the stale IMAGE_TAG.
  assert_not_contains "${diff}" "CUBE_PROXY_IMAGE_TAG: my.reg/cube-proxy:stale ->"
}

test_non_utf8_env_fails_cleanly() {
  local new="${TMP_DIR}/new_bad_utf8.example" old="${TMP_DIR}/old_bad_utf8.env"
  local out="${TMP_DIR}/out_bad_utf8.env" diff="${TMP_DIR}/diff_bad_utf8.txt" err="${TMP_DIR}/bad_utf8.err"
  write_new_example "${new}"
  printf 'CUBE_SANDBOX_MYSQL_PORT=3307\nBAD=\xff\n' > "${old}"

  if merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>"${err}"; then
    fail "merge_env_three_way should reject non-UTF-8 input"
  fi
  assert_contains "${err}" "env merge input is not valid UTF-8"
  assert_contains "${err}" "${old}"
  [[ ! -e "${out}" || ! -s "${out}" ]] || fail "merged env should not be written for invalid UTF-8 input"
}

test_read_helpers_reject_invalid_key() {
  local f="${TMP_DIR}/inv.env"
  cat > "${f}" <<'EOF'
ONE_CLICK_DEPLOY_ROLE=control
EOF
  if ( read_env_key "${f}" 'bad/key' ) >/dev/null 2>&1; then
    fail "read_env_key should reject an invalid key name"
  fi
  if ( read_version_field "${f}" 'bad.field' ) >/dev/null 2>&1; then
    fail "read_version_field should reject an invalid field name"
  fi
}

test_read_helpers() {
  local f="${TMP_DIR}/ver.txt"
  cat > "${f}" <<'EOF'
release_version=v0.5.0
git_commit=abc123
EOF
  [[ "$(read_version_field "${f}" release_version)" == "v0.5.0" ]] || fail "read_version_field"
  [[ "$(read_version_field "${f}" missing)" == "" ]] || fail "read_version_field missing"

  local e="${TMP_DIR}/role.env"
  cat > "${e}" <<'EOF'
ONE_CLICK_DEPLOY_ROLE=compute
EOF
  [[ "$(read_env_key "${e}" ONE_CLICK_DEPLOY_ROLE)" == "compute" ]] || fail "read_env_key"
}

test_detect_existing_install() {
  local d="${TMP_DIR}/inst"
  mkdir -p "${d}"
  ! detect_existing_install "${d}" || fail "should not detect install without .one-click.env"
  : > "${d}/.one-click.env"
  detect_existing_install "${d}" || fail "should detect install with .one-click.env"
}

test_crlf_inputs_do_not_leak_carriage_returns() {
  local new="${TMP_DIR}/new10.example" old="${TMP_DIR}/old10.env"
  local out="${TMP_DIR}/out10.env" diff="${TMP_DIR}/diff10.txt"
  write_new_example "${new}"
  # old runtime written with CRLF line endings
  printf 'CUBE_SANDBOX_MYSQL_PORT=3307\r\nCUSTOM_ONLY=keepme\r\n' > "${old}"

  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null

  # No carriage returns should survive into the merged output
  if grep -q $'\r' "${out}"; then
    fail "merged output contains carriage returns"
  fi
  assert_value "${out}" CUBE_SANDBOX_MYSQL_PORT 3307
  assert_value "${out}" CUSTOM_ONLY keepme
}

# An active tuning key set in the new bundle's .env must override the stale
# value kept in .one-click.env by the previous install.
test_active_tuning_key_overrides_stale_runtime_value() {
  local new="${TMP_DIR}/new-egress.example" old="${TMP_DIR}/old-egress.env"
  local dotenv="${TMP_DIR}/new-egress.env"
  local out="${TMP_DIR}/out-egress.env" diff="${TMP_DIR}/diff-egress.txt"
  cat > "${new}" <<'EOF'
ONE_CLICK_DEPLOY_ROLE=control
CUBE_EGRESS_NET_WAIT_TIMEOUT=300
EOF
  cat > "${old}" <<'EOF'
CUBE_EGRESS_NET_WAIT_TIMEOUT=300
EOF
  cat > "${dotenv}" <<'EOF'
CUBE_EGRESS_NET_WAIT_TIMEOUT=600
EOF

  merge_env_three_way "${new}" "${old}" "${new}" "${dotenv}" "${out}" "${diff}" 2>/dev/null

  assert_value "${out}" CUBE_EGRESS_NET_WAIT_TIMEOUT 600
}

test_cidr_preflight_skip_conflict_param() {
  # skip=1 must still enforce format validation (invalid format -> die)
  if ( check_cidr_preflight "not-a-cidr" 1 ) >/dev/null 2>&1; then
    fail "invalid CIDR should fail format validation even with skip=1"
  fi
  # misaligned network address -> die even with skip=1
  if ( check_cidr_preflight "10.0.0.5/16" 1 ) >/dev/null 2>&1; then
    fail "misaligned CIDR should fail even with skip=1"
  fi
  # valid + skip=1 -> passes without touching host interfaces/routes
  ( check_cidr_preflight "10.123.0.0/16" 1 ) >/dev/null 2>&1 \
    || fail "valid CIDR with skip=1 should pass"
}

test_preserves_user_customized_value
test_adds_new_keys_with_defaults
test_three_way_adopts_new_default_for_untouched_key
test_three_way_keeps_customized_over_new_default
test_three_way_adopts_empty_jfs_image_default
test_three_way_keeps_customized_jfs_image_over_empty_default
test_preserves_shell_sensitive_values
test_upsert_env_kv_preserves_shell_sensitive_values
test_upsert_env_kv_quotes_shell_metachar_only_values
test_upsert_env_kv_keeps_plain_scalars_readable
test_remove_env_kv_drops_key
test_keeps_old_only_host_keys
test_preserves_comments_and_structure
test_two_way_fallback_without_baseline
test_two_way_migrates_legacy_cube_proxy_cert_dir_default
test_two_way_migrates_single_quoted_legacy_cube_proxy_cert_dir_default
test_two_way_preserves_custom_cube_proxy_cert_dir
test_internal_auth_upgrade
test_internal_auth_generated_tokens_survive_upgrade
test_internal_auth_compute_runtime
test_internal_auth_install
test_new_dotenv_overrides_take_priority
test_dotenv_default_valued_key_not_explicit
test_absent_dotenv_preserves_cubestor
test_version_lt
test_diff_report_redacts_secrets
test_drops_obsolete_agenthub_keys
test_drops_legacy_build_keys
test_migrates_custom_cube_proxy_image_tag
test_drops_default_cube_proxy_image_tag_without_migration
test_keeps_existing_cube_sandbox_cube_proxy_image_over_legacy_tag
test_non_utf8_env_fails_cleanly
test_read_helpers_reject_invalid_key
test_read_helpers
test_detect_existing_install
test_crlf_inputs_do_not_leak_carriage_returns
test_cidr_preflight_skip_conflict_param
test_active_tuning_key_overrides_stale_runtime_value

# A missing key stays off when the new template default is on.
test_v08_missing_cubestor_key_stays_off() {
  local new="${TMP_DIR}/cs-new.example" old="${TMP_DIR}/cs-old.env"
  local out="${TMP_DIR}/cs-out.env" diff="${TMP_DIR}/cs-diff.txt"
  printf 'ONE_CLICK_ENABLE_CUBESTOR=1\nCUBE_SANDBOX_MYSQL_PORT=3306\n' > "${new}"
  printf 'CUBE_SANDBOX_MYSQL_PORT=3307\n' > "${old}"
  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null
  assert_value "${out}" ONE_CLICK_ENABLE_CUBESTOR 0
  assert_value "${out}" CUBE_SANDBOX_MYSQL_PORT 3307
}

test_stored_cubestor_off_does_not_adopt_new_default() {
  local new="${TMP_DIR}/cs-new2.example" old="${TMP_DIR}/cs-old2.env" base="${TMP_DIR}/cs-base2.env"
  local out="${TMP_DIR}/cs-out2.env" diff="${TMP_DIR}/cs-diff2.txt"
  printf 'ONE_CLICK_ENABLE_CUBESTOR=1\n' > "${new}"
  printf 'ONE_CLICK_ENABLE_CUBESTOR=0\n' > "${base}"
  printf 'ONE_CLICK_ENABLE_CUBESTOR=0\n' > "${old}"
  merge_env_three_way "${new}" "${old}" "${base}" "" "${out}" "${diff}" 2>/dev/null
  assert_value "${out}" ONE_CLICK_ENABLE_CUBESTOR 0
  assert_not_contains "${diff}" "ONE_CLICK_ENABLE_CUBESTOR: 0 -> 1"
}

test_stored_cubestor_on_stays_on() {
  local new="${TMP_DIR}/cs-new3.example" old="${TMP_DIR}/cs-old3.env"
  local out="${TMP_DIR}/cs-out3.env" diff="${TMP_DIR}/cs-diff3.txt"
  printf 'ONE_CLICK_ENABLE_CUBESTOR=1\n' > "${new}"
  printf 'ONE_CLICK_ENABLE_CUBESTOR=1\n' > "${old}"
  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null
  assert_value "${out}" ONE_CLICK_ENABLE_CUBESTOR 1
}

test_v08_missing_cubestor_key_stays_off
test_stored_cubestor_off_does_not_adopt_new_default
test_stored_cubestor_on_stays_on

test_legacy_missing_paused_ratio_stays_zero() {
  local new="${TMP_DIR}/pr-new.example" old="${TMP_DIR}/pr-old.env"
  local out="${TMP_DIR}/pr-out.env" diff="${TMP_DIR}/pr-diff.txt"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=\nCUBE_SANDBOX_MYSQL_PORT=3306\n' > "${new}"
  printf 'CUBE_SANDBOX_MYSQL_PORT=3307\n' > "${old}"
  merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null
  assert_value "${out}" CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO 0
  assert_value "${out}" CUBE_SANDBOX_MYSQL_PORT 3307
}

test_stored_paused_ratio_one_preserved_on_upgrade() {
  local new="${TMP_DIR}/pr-new2.example" old="${TMP_DIR}/pr-old2.env" base="${TMP_DIR}/pr-base2.env"
  local out="${TMP_DIR}/pr-out2.env" diff="${TMP_DIR}/pr-diff2.txt"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=\n' > "${new}"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=\n' > "${base}"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=1\n' > "${old}"
  merge_env_three_way "${new}" "${old}" "${base}" "" "${out}" "${diff}" 2>/dev/null
  assert_value "${out}" CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO 1
}

test_explicit_dotenv_paused_ratio_overrides_upgrade_zero() {
  local new="${TMP_DIR}/pr-new3.example" old="${TMP_DIR}/pr-old3.env" dotenv="${TMP_DIR}/pr-dot3.env"
  local out="${TMP_DIR}/pr-out3.env" diff="${TMP_DIR}/pr-diff3.txt"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=\n' > "${new}"
  printf 'CUBE_SANDBOX_MYSQL_PORT=3306\n' > "${old}"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=0.8\n' > "${dotenv}"
  merge_env_three_way "${new}" "${old}" "" "${dotenv}" "${out}" "${diff}" 2>/dev/null
  assert_value "${out}" CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO 0.8
}

test_legacy_missing_paused_ratio_stays_zero
test_stored_paused_ratio_one_preserved_on_upgrade
test_explicit_dotenv_paused_ratio_overrides_upgrade_zero

echo "env merge tests OK"
