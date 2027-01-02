#!/usr/bin/env bash
# Several behavioral tests below source one-click scripts and drive their helper
# functions indirectly (dispatched via `"$@"`) inside subshells. shellcheck
# cannot follow the dynamic `source` or the indirect dispatch, so it reports the
# stub bodies as unreachable (SC2317), the budget variables as unused (SC2034),
# and the in-subshell assignments as lost (SC2030/SC2031) even though the reads
# happen in the same subshell. These are false positives for this test pattern.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

: > "${TMP_DIR}/empty-runtime.env"
export ONE_CLICK_RUNTIME_ENV_FILE="${TMP_DIR}/empty-runtime.env"
export ONE_CLICK_RUNTIME_DIR="${TMP_DIR}/run"
export ONE_CLICK_LOG_DIR="${TMP_DIR}/log"

# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"
# shellcheck source=../scripts/one-click/common.sh
source "${ONE_CLICK_DIR}/scripts/one-click/common.sh"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

assert_file() {
  [[ -f "$1" ]] || fail "expected file: $1"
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

assert_stdout_contains() {
  local haystack="$1"
  local needle="$2"
  case "${haystack}" in
    *"${needle}"*) : ;;
    *) fail "expected output to contain '${needle}', got: ${haystack}" ;;
  esac
}

run_cube_proxy_postcheck_case() {
  local env_content="$1"
  local listen_port="$2"
  local expected_port="$3"
  local grpc_listen_port="${4:-9090}"
  local grpc_expected_port="${5:-9090}"
  local admin_port="${6:-8082}"
  local case_dir="${TMP_DIR}/cube-proxy-postcheck-${expected_port}-${grpc_expected_port}-${admin_port}"
  local env_file="${case_dir}/.one-click.env"
  local stub_dir="${case_dir}/bin"
  local ss_log="${case_dir}/ss.args"

  mkdir -p "${stub_dir}"
  printf '%s\n' "${env_content}" > "${env_file}"
  # The postcheck probes HTTP + gRPC + admin, so the ss stub is invoked three
  # times and must APPEND (>>) -- not overwrite (>) -- each call's args.
  cat > "${stub_dir}/ss" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${SS_ARGS_LOG}"
port=""
for arg in "$@"; do
  case "${arg}" in
    *"sport = :"*) port="${arg#*sport = :}"; port="${port%% )*}" ;;
  esac
done
if [[ "${port}" == "${SS_HTTP_PORT}" || "${port}" == "${SS_GRPC_PORT}" || "${port}" == "${SS_ADMIN_PORT}" ]]; then
  printf 'LISTEN 0 128 0.0.0.0:%s 0.0.0.0:*\n' "${port}"
fi
SH
  chmod +x "${stub_dir}/ss"

  PATH="${stub_dir}:${PATH}" \
    ONE_CLICK_RUNTIME_ENV_FILE="${env_file}" \
    SS_ARGS_LOG="${ss_log}" \
    SS_HTTP_PORT="${listen_port}" \
    SS_GRPC_PORT="${grpc_listen_port}" \
    SS_ADMIN_PORT="${admin_port}" \
    bash "${ONE_CLICK_DIR}/scripts/systemd/cube-proxy-postcheck.sh" >/dev/null

  assert_contains "${ss_log}" "sport = :${expected_port}"
  assert_contains "${ss_log}" "sport = :${grpc_expected_port}"
  assert_contains "${ss_log}" "sport = :${admin_port}"
}

test_render_template_replaces_empty_directory() {
  local template="${TMP_DIR}/template.conf"
  local output="${TMP_DIR}/generated.conf"

  printf 'hello __NAME__\n' > "${template}"
  mkdir -p "${output}"

  render_template_atomic \
    "${template}" \
    "${output}" \
    -e "s/__NAME__/cube/g"

  assert_file "${output}"
  assert_contains "${output}" "hello cube"
}

test_render_template_rejects_non_empty_directory() {
  local template="${TMP_DIR}/template-non-empty.conf"
  local output="${TMP_DIR}/generated-non-empty.conf"

  printf 'hello\n' > "${template}"
  mkdir -p "${output}"
  printf 'keep\n' > "${output}/content"

  if (
    render_template_atomic \
      "${template}" \
      "${output}" \
      -e "s/hello/world/g"
  ) >/dev/null 2>&1; then
    fail "expected non-empty output directory to be rejected"
  fi
}

test_unit_prepare_hooks_are_wired() {
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-mysql.service" "/usr/local/services/cubetoolbox/scripts/systemd/mysql-prepare.sh"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-redis.service" "/usr/local/services/cubetoolbox/scripts/systemd/redis-prepare.sh"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-minio.service" "/usr/local/services/cubetoolbox/scripts/systemd/minio-prepare.sh"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-coredns.service" "/usr/local/services/cubetoolbox/scripts/systemd/coredns-prepare.sh"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-coredns.service" "/usr/local/services/cubetoolbox/scripts/systemd/coredns-postcheck.sh"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-proxy.service" "/usr/local/services/cubetoolbox/scripts/systemd/cube-proxy-prepare.sh"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-webui.service" "/usr/local/services/cubetoolbox/scripts/systemd/webui-prepare.sh"
}

test_support_compose_render_is_locked_and_atomic() {
  local path="${ONE_CLICK_DIR}/scripts/one-click/up-support.sh"

  assert_contains "${path}" "require_cmd flock"
  assert_contains "${path}" "flock -x 9"
  assert_contains "${path}" "render_template_atomic"
  assert_not_contains "${path}" "> \"\${SUPPORT_COMPOSE_FILE}\""
}

test_compose_wrappers_reject_directories() {
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/compose-lib.sh" "ensure_bind_mount_file \"\${COMPOSE_FILE}\""
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/webui-compose-lib.sh" "ensure_bind_mount_file \"\${WEBUI_COMPOSE_FILE}\""
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/coredns-compose-lib.sh" "ensure_bind_mount_file \"\${COREDNS_COMPOSE_FILE}\""
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/support-compose-lib.sh" "ensure_bind_mount_file \"\${SUPPORT_COMPOSE_FILE}\""
}

test_coredns_direct_outputs_prepare_file_path() {
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/up-dns.sh" "prepare_file_output \"\${dst_path}\""
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/coredns-start.sh" "prepare_file_output \"\${dst_path}\""
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/common.sh" "wait_for_udp_port()"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/systemd/common.sh" "require_cmd rg"
}

test_cube_jfs_mount_waits_for_fuse_propagation() {
  local path="${ONE_CLICK_DIR}/scripts/cube-jfs/mount.sh"

  assert_contains "${path}" 'CUBE_JFS_MOUNT_WAIT_SECONDS'
  assert_contains "${path}" 'wait_for_juicefs_mount'
  assert_contains "${path}" '[[ "${fs_type}" == "fuse.juicefs" ]]'
  assert_not_contains "${path}" "findmnt -rn -T \"\${mount_path}\" -o FSTYPE | grep -q"
}

test_cube_jfs_metadata_password_is_separate_from_url() {
  local install_sh="${ONE_CLICK_DIR}/install.sh"
  local env_example="${ONE_CLICK_DIR}/env.example"
  local init_sh="${ONE_CLICK_DIR}/scripts/cube-jfs/init.sh"
  local check_sh="${ONE_CLICK_DIR}/scripts/cube-jfs/check.sh"
  local service_sh="${ONE_CLICK_DIR}/scripts/systemd/cube-jfs-mount.sh"

  assert_contains "${env_example}" 'CUBE_JFS_META_URL="redis://external-redis.example.com:6379/0"'
  assert_contains "${env_example}" 'CUBE_JFS_META_PASSWORD="cube_jfs_redis_pass"'
  assert_contains "${install_sh}" 'CUBE_JFS_META_URL="redis://${ONE_CLICK_CONTROL_PLANE_IP}:6380/0"'
  assert_contains "${install_sh}" 'CUBE_JFS_META_URL="redis://${CUBE_SANDBOX_NODE_IP}:6380/0"'
  assert_contains "${install_sh}" 'CUBE_JFS_BUCKET="${CUBE_S3_ENDPOINT%/}/cube-jfs"'
  assert_contains "${install_sh}" 'upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_META_PASSWORD"'
  assert_contains "${init_sh}" 'meta_env_args+=(--env META_PASSWORD)'
  assert_contains "${check_sh}" 'meta_env_args+=(--env META_PASSWORD)'
  assert_contains "${service_sh}" 'meta_env_args+=(--env META_PASSWORD)'
}

test_uninstall_removes_cube_egress_export_pin() {
  local path="${ONE_CLICK_DIR}/scripts/one-click/uninstall.sh"

  assert_contains "${path}" 'remove_cube_egress_export_pin'
  assert_contains "${path}" '/sys/fs/bpf/cube-egress/ingress_sessions'
  assert_contains "${path}" 'rmdir "${dir}"'
  assert_contains "${path}" 'check_path_glob bpf /sys/fs/bpf/cube-egress/ingress_sessions /sys/fs/bpf/cube-egress'
}

test_uninstall_preserves_container_images() {
  local path="${ONE_CLICK_DIR}/scripts/one-click/uninstall.sh"
  local docker_cleanup podman_cleanup

  docker_cleanup="$(sed -n '/^remove_docker_objects()/,/^}/p' "${path}")"
  podman_cleanup="$(sed -n '/^remove_podman_objects()/,/^}/p' "${path}")"
  [[ "${docker_cleanup}" != *'docker image rm'* ]] \
    || fail "uninstall Docker cleanup must preserve images"
  [[ "${podman_cleanup}" != *'podman image rm'* ]] \
    || fail "uninstall Podman cleanup must preserve images"
  assert_contains "${path}" 'PRESERVED'
  assert_contains "${path}" 'print_image_cleanup_hint'
  assert_contains "${path}" 'docker image rm -f'
}

test_unit_dependency_order() {
  assert_not_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-control.target" "cube-sandbox-cube-lifecycle-manager.service"
  assert_not_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-proxy.service" "cube-sandbox-cube-lifecycle-manager.service"
  [[ ! -e "${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-lifecycle-manager.service" ]] || fail 'retired executor unit is still packaged'
  # Route invalidation requires registration and the admin credential.
  assert_not_contains "${ONE_CLICK_DIR}/scripts/one-click/up-cube-proxy.sh" 'CUBE_PROXY_REGISTRY_ENABLE=0'
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/cubemaster-start.sh" 'load_idle_role_env cubemaster'
  assert_contains "${ONE_CLICK_DIR}/cubeproxy/docker-compose.yaml.template" 'CUBE_PROXY_ADMIN_TOKEN:'
  assert_not_contains "${ONE_CLICK_DIR}/scripts/systemd/cube-api-start.sh" 'load_idle_role_env'
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-cubemaster.service" "After=network-online.target cube-sandbox-mysql.service cube-sandbox-redis.service"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-api.service" "After=network-online.target cube-sandbox-cubemaster.service"
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-webui.service" "After=docker.service network-online.target cube-sandbox-cubemaster.service cube-sandbox-cubeops.service"
}

test_detect_glibc_version_consumes_full_ldd_output() {
  ldd() {
    printf 'ldd (GNU libc) 2.39\n'
    seq 1 100000
  }

  local version
  version="$(detect_glibc_version)" || fail "expected detect_glibc_version to succeed with long ldd output"
  [[ "${version}" == "2.39" ]] || fail "expected glibc version 2.39, got ${version}"
}

test_online_install_glibc_detection_avoids_head_pipe() {
  local path="${ONE_CLICK_DIR}/online-install.sh"

  assert_contains "${path}" "detect_glibc_version()"
  assert_contains "${path}" "ldd_output=\"\$(ldd --version 2>&1)\""
  assert_not_contains "${path}" "ldd --version 2>&1 | head -1 | awk '{print \$NF}'"
}

test_one_click_scripts_do_not_require_ripgrep() {
  assert_not_contains "${ONE_CLICK_DIR}/install.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/install.sh" "install_ripgrep"
  assert_not_contains "${ONE_CLICK_DIR}/lib/common.sh" "install_ripgrep"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/one-click/common.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/systemd/common.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/one-click/up-with-deps.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/one-click/down-with-deps.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/one-click/up-webui.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/one-click/up-compute.sh" "require_cmd rg"
  assert_not_contains "${ONE_CLICK_DIR}/scripts/systemd/prepare-compute-role.sh" "require_cmd rg"
}

test_quickcheck_reports_node_registration_failure_explicitly() {
  local path="${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh"

  assert_contains "${path}" "failed to query CubeOps node registration for "
  assert_contains "${path}" "CubeOps node registration missing IP="
  assert_not_contains "${path}" "| rg -q"
}

# quickcheck runs once right after `systemctl enable --now <target>` returns, so
# it must tolerate the brief startup race before cubelet binds
# their sockets and serve their health endpoints. Guard the retry semantics so a
# future refactor cannot reintroduce one-shot probes (which produced spurious
# "compute installation failed ... exit 1" failures on healthy nodes).
test_quickcheck_probes_are_race_tolerant() {
  local path="${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh"

  assert_contains "${path}" "CUBE_QUICKCHECK_READY_TIMEOUT"
  assert_contains "${path}" "wait_until"
  # Socket / health probes must go through the retrying helpers, never a bare
  # one-shot check that dies on the first transient miss.
  assert_contains "${path}" "check_socket "
  assert_contains "${path}" "check_http "
  assert_not_contains "${path}" 'curl -fsS "http://${NA_HEALTH_ADDR}/healthz" >/dev/null'
  assert_not_contains "${path}" 'test -S "/data/cubelet/cubelet.sock"'
}

# The targets only Wants= the egress units, so quickcheck is what turns a failed
# start into a failed install.
test_quickcheck_checks_egress_net_unit() {
  local path="${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh"

  assert_contains "${path}" "check_unit_active cube-sandbox-cube-egress-net.service"
  assert_contains "${path}" "check_unit_active cube-sandbox-cube-egress.service"
  assert_contains "${path}" 'check_container_ready "${CUBE_SANDBOX_CUBE_EGRESS_CONTAINER:-cube-egress}"'
  assert_contains "${path}" 'check_http "${CUBE_EGRESS_ADMIN_HEALTH_URL}"'
  assert_contains "${path}" "check_unit_active cube-sandbox-cubelet.service"
}

# StartLimitIntervalSec must exceed Burst * (worst-case start + RestartSec) so
# repeated failures hit start-limit instead of looping forever. One start can
# wait 60s in prepare and 10s for the ingress_sessions pin in the container.
test_cube_egress_unit_bounds_restart_loop() {
  local unit="${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-egress.service"
  local interval burst restart_sec
  local worst_start_sec=240

  interval="$(awk -F= '/^\[Unit\]/{u=1;next} /^\[/{u=0} u && $1=="StartLimitIntervalSec"{print $2}' "${unit}")"
  burst="$(awk -F= '/^\[Unit\]/{u=1;next} /^\[/{u=0} u && $1=="StartLimitBurst"{print $2}' "${unit}")"
  restart_sec="$(awk -F= '/^RestartSec=/{gsub(/s$/,"",$2); print $2}' "${unit}")"

  [[ "${interval}" =~ ^[0-9]+$ && "${burst}" =~ ^[0-9]+$ && "${restart_sec}" =~ ^[0-9]+$ ]] \
    || fail "cube-sandbox-cube-egress.service must set numeric StartLimitIntervalSec/StartLimitBurst in [Unit]"
  (( burst > 0 && interval > burst * (worst_start_sec + restart_sec) )) \
    || fail "StartLimitIntervalSec=${interval} too small for burst=${burst} with ${worst_start_sec}s worst-case start"
}

# Source quickcheck.sh for its helper functions (its probe sequence is guarded
# behind a BASH_SOURCE check) so the retry semantics can be exercised at
# runtime, not just asserted as source text. `sleep` is stubbed to a no-op so
# the retry loops run instantly.
_quickcheck_source() {
  # shellcheck source=../scripts/one-click/quickcheck.sh
  source "${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh"
}

test_quickcheck_wait_until_retries_then_succeeds() {
  local counter_file="${TMP_DIR}/wait-until-attempts"
  printf '0\n' > "${counter_file}"
  (
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    flaky() {
      local n
      n="$(<"${counter_file}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${counter_file}"
      (( n >= 3 ))
    }
    wait_until "flaky predicate never ready" flaky
  ) || fail "wait_until should succeed once the predicate passes"
  local attempts
  attempts="$(<"${counter_file}")"
  (( attempts == 3 )) || fail "wait_until should retry until success (expected 3 attempts, got ${attempts})"
}

test_quickcheck_wait_until_times_out_with_descriptive_die() {
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=4
    QUICKCHECK_READY_INTERVAL=2
    # Deadline already in the past -> fail on the first miss without hanging.
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    wait_until "widget not ready" false
  )"; then
    fail "wait_until should die when the predicate never passes"
  fi
  assert_stdout_contains "${out}" "widget not ready (not ready within 4s)"
}

test_quickcheck_timeout_zero_is_fail_fast() {
  # With timeout=0 wait_until must probe exactly once and die WITHOUT sleeping.
  # All three guards (no sleep, descriptive die, single probe) are asserted in
  # the parent shell so a regression of the `>=` deadline boundary is caught --
  # an in-subshell `fail` inside the dying call would be swallowed by die's exit.
  local counter_file="${TMP_DIR}/fail-fast-attempts"
  local sleep_log="${TMP_DIR}/fail-fast-slept"
  printf '0\n' > "${counter_file}"
  : > "${sleep_log}"
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    CUBE_QUICKCHECK_READY_TIMEOUT=0
    unset CUBE_QUICKCHECK_READY_INTERVAL || true
    quickcheck_init_budget
    sleep() { echo slept >> "${sleep_log}"; }
    always_fail() {
      local n
      n="$(<"${counter_file}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${counter_file}"
      return 1
    }
    wait_until "x not ready" always_fail
  )"; then
    fail "wait_until must fail-fast (die) with timeout=0"
  fi
  # The "within 0s" message confirms the budget normalized to 0.
  assert_stdout_contains "${out}" "x not ready (not ready within 0s)"
  [[ ! -s "${sleep_log}" ]] || fail "timeout=0 must not sleep before failing"
  local attempts
  attempts="$(<"${counter_file}")"
  (( attempts == 1 )) || fail "timeout=0 must probe exactly once, got ${attempts}"
}

test_quickcheck_invalid_budget_falls_back_to_defaults() {
  (
    _quickcheck_source
    CUBE_QUICKCHECK_READY_TIMEOUT="abc"
    CUBE_QUICKCHECK_READY_INTERVAL="0"
    quickcheck_init_budget 2>/dev/null
    (( QUICKCHECK_READY_TIMEOUT == 120 )) || fail "invalid timeout should fall back to 120, got ${QUICKCHECK_READY_TIMEOUT}"
    (( QUICKCHECK_READY_INTERVAL == 2 )) || fail "invalid/zero interval should fall back to 2, got ${QUICKCHECK_READY_INTERVAL}"
  ) || fail "invalid budget fallback test failed"
}

test_quickcheck_budget_normalizes_leading_zeros() {
  # Leading-zero values must be parsed as base 10, not octal (which would abort
  # the arithmetic under set -e for digits 8/9).
  (
    _quickcheck_source
    CUBE_QUICKCHECK_READY_TIMEOUT="0090"
    CUBE_QUICKCHECK_READY_INTERVAL="08"
    quickcheck_init_budget
    (( QUICKCHECK_READY_TIMEOUT == 90 )) || fail "leading-zero timeout should normalize to 90, got ${QUICKCHECK_READY_TIMEOUT}"
    (( QUICKCHECK_READY_INTERVAL == 8 )) || fail "leading-zero interval should normalize to 8, got ${QUICKCHECK_READY_INTERVAL}"
  ) || fail "leading-zero normalization test failed"
}

test_quickcheck_interval_clamped_to_timeout() {
  (
    _quickcheck_source
    CUBE_QUICKCHECK_READY_TIMEOUT=3
    CUBE_QUICKCHECK_READY_INTERVAL=10
    quickcheck_init_budget
    (( QUICKCHECK_READY_INTERVAL == 3 )) || fail "interval should clamp to timeout (3), got ${QUICKCHECK_READY_INTERVAL}"
  ) || fail "interval clamp test failed"
}

test_quickcheck_timeout_clamped_to_max() {
  (
    _quickcheck_source
    CUBE_QUICKCHECK_READY_TIMEOUT=99999
    unset CUBE_QUICKCHECK_READY_INTERVAL || true
    quickcheck_init_budget 2>/dev/null
    (( QUICKCHECK_READY_TIMEOUT == 3600 )) || fail "timeout should clamp to 3600, got ${QUICKCHECK_READY_TIMEOUT}"
  ) || fail "timeout max clamp test failed"
}

test_quickcheck_timeout_overflow_falls_back_to_default() {
  # An 8+ digit value fails the ^[0-9]{1,7}$ guard entirely, so it must fall back
  # to the default (120) -- NOT be clamped to the 3600 max, which only applies to
  # in-range values. This distinguishes the overflow-reject branch from the
  # max-clamp branch.
  (
    _quickcheck_source
    CUBE_QUICKCHECK_READY_TIMEOUT=12345678
    unset CUBE_QUICKCHECK_READY_INTERVAL || true
    quickcheck_init_budget 2>/dev/null
    (( QUICKCHECK_READY_TIMEOUT == 120 )) || fail "overflow timeout should fall back to 120, got ${QUICKCHECK_READY_TIMEOUT}"
  ) || fail "timeout overflow fallback test failed"
}

test_quickcheck_check_executable_behaviour() {
  local exe="${TMP_DIR}/qc-exe"
  printf '#!/bin/sh\n' > "${exe}"
  chmod +x "${exe}"
  (
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=5
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 5 ))
    check_executable "${exe}"
  ) || fail "check_executable should pass for an executable file"

  local missing="${TMP_DIR}/qc-missing-exe"
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=2
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    check_executable "${missing}"
  )"; then
    fail "check_executable should die for a missing executable"
  fi
  assert_stdout_contains "${out}" "expected executable not ready: ${missing}"
}

test_quickcheck_bind_mount_file_uses_specific_message() {
  # check_bind_mount_source_file must keep its specific message rather than the
  # generic check_file default.
  local missing="${TMP_DIR}/qc-missing-bind"
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=2
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    check_bind_mount_source_file "${missing}"
  )"; then
    fail "check_bind_mount_source_file should die for a missing file"
  fi
  assert_stdout_contains "${out}" "expected bind mount source file not ready: ${missing}"
}

test_quickcheck_node_registration_keeps_missing_ip_after_blip() {
  # Once CubeOps has been reached (registration present but IP wrong), a
  # later connectivity blip must NOT downgrade the diagnostic reason back to
  # "failed to query". Drive the wall clock deterministically with a stubbed
  # date so the deadline is crossed exactly on the second iteration.
  local curl_counter="${TMP_DIR}/reg-curl-calls"
  local date_counter="${TMP_DIR}/reg-date-calls"
  printf '0\n' > "${curl_counter}"
  printf '0\n' > "${date_counter}"
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    MASTER_ADDR="127.0.0.1:8089"
    QUICKCHECK_READY_TIMEOUT=10
    QUICKCHECK_READY_INTERVAL=2
    QUICKCHECK_DEADLINE=101
    date() {
      local n
      n="$(<"${date_counter}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${date_counter}"
      printf '%s\n' "$(( 99 + n ))"
    }
    curl() {
      local n
      n="$(<"${curl_counter}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${curl_counter}"
      if (( n == 1 )); then
        # Iteration 1: reachable CubeOps, wrong IP -> reached=1.
        printf '{"IP":"10.0.0.99"}\n'
        return 0
      fi
      # Iteration 2: connectivity blip.
      return 7
    }
    check_node_registration "10.0.0.10" "${MASTER_ADDR}"
  )"; then
    fail "check_node_registration should die when IP never matches"
  fi
  assert_stdout_contains "${out}" "CubeOps node registration missing IP=10.0.0.10"
  case "${out}" in
    *"failed to query CubeOps node registration for 10.0.0.10"*)
      fail "reason must stay sticky as 'missing IP' after CubeOps was reached" ;;
  esac
}

test_quickcheck_container_ready_retries_transient_states() {
  # Every transient startup status (empty/created/restarting/starting) must be
  # retried (not an immediate die) until the container reports running. Covering
  # each one guards the transient arm of the case statement against a refactor
  # that moves one into the terminal `*)` branch.
  local docker_calls="${TMP_DIR}/container-docker-calls"
  printf '0\n' > "${docker_calls}"
  (
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    docker() {
      local n
      n="$(<"${docker_calls}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${docker_calls}"
      case "${n}" in
        1) printf '\n' ;;           # not created yet -> empty status
        2) printf 'created\n' ;;
        3) printf 'restarting\n' ;;
        4) printf 'starting\n' ;;
        *) printf 'running\n' ;;
      esac
    }
    check_container_ready "cube-sandbox-mysql"
  ) || fail "check_container_ready should retry transient states then succeed"
  local calls
  calls="$(<"${docker_calls}")"
  (( calls == 5 )) || fail "expected 5 docker inspect calls, got ${calls}"
}

test_quickcheck_container_ready_dies_on_terminal_status() {
  # A terminal status (e.g. exited) must die immediately without retrying.
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { fail "terminal status must not be retried"; }
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    docker() { printf 'exited\n'; }
    check_container_ready "cube-sandbox-mysql"
  )"; then
    fail "check_container_ready should die on a terminal container status"
  fi
  assert_stdout_contains "${out}" "container is not ready: cube-sandbox-mysql (status=exited)"
}

test_quickcheck_container_ready_bounded_by_overall_deadline() {
  # Even with a huge per-container budget, the shared overall deadline caps the
  # wait and the failure is attributed to the overall budget.
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    CUBE_QUICKCHECK_CONTAINER_TIMEOUT=9999
    QUICKCHECK_READY_TIMEOUT=5
    QUICKCHECK_READY_INTERVAL=2
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    docker() { printf 'starting\n'; }
    check_container_ready "cube-sandbox-mysql"
  )"; then
    fail "check_container_ready should die when the overall deadline has passed"
  fi
  assert_stdout_contains "${out}" "overall quickcheck budget"
}

test_quickcheck_container_ready_dies_on_per_container_timeout() {
  # A small CUBE_QUICKCHECK_CONTAINER_TIMEOUT must fail a wedged-but-not-terminal
  # container sooner than (and attributed to) the overall budget. Drive the wall
  # clock with a stubbed date so the per-container budget trips before the much
  # larger overall deadline.
  local date_counter="${TMP_DIR}/per-container-date-calls"
  printf '0\n' > "${date_counter}"
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    CUBE_QUICKCHECK_CONTAINER_TIMEOUT=2
    quickcheck_init_budget
    QUICKCHECK_READY_INTERVAL=2
    # Overall deadline far in the future so only the per-container budget can trip.
    date() {
      local n
      n="$(<"${date_counter}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${date_counter}"
      printf '%s\n' "$(( 1000 + n ))"
    }
    QUICKCHECK_DEADLINE=999999
    docker() { printf 'starting\n'; }
    check_container_ready "cube-sandbox-mysql"
  )"; then
    fail "check_container_ready should die when the per-container timeout is exhausted"
  fi
  assert_stdout_contains "${out}" "container is not ready within 2s: cube-sandbox-mysql (status=starting)"
  case "${out}" in
    *"overall quickcheck budget"*)
      fail "per-container timeout failure must not be attributed to the overall budget" ;;
  esac
}

test_quickcheck_container_ready_accepts_healthy_status() {
  # A docker healthcheck reporting "healthy" must be accepted, not just "running".
  (
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    docker() { printf 'healthy\n'; }
    check_container_ready "cube-sandbox-mysql"
  ) || fail "check_container_ready should accept a healthy container"
}

test_quickcheck_budget_is_shared_across_sequential_probes() {
  # The headline invariant: QUICKCHECK_DEADLINE is computed once and is NOT reset
  # per probe, so a later probe runs against the same (already-elapsing) deadline
  # rather than getting a fresh window. A stubbed clock advances 1s per call;
  # wait_until is invoked WITHOUT recomputing the deadline between calls, exactly
  # as quickcheck_main does. The second probe must die once the shared deadline
  # passes -- a per-probe reset would let it loop forever against this stub.
  local date_counter="${TMP_DIR}/shared-budget-date-calls"
  printf '0\n' > "${date_counter}"
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=3
    QUICKCHECK_READY_INTERVAL=1
    date() {
      local n
      n="$(<"${date_counter}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${date_counter}"
      printf '%s\n' "${n}"
    }
    # Shared deadline at "second" 3. Re-running quickcheck_init_budget here would
    # move it; the production code does not, and neither does this test.
    QUICKCHECK_DEADLINE=3
    # An earlier probe that succeeds, then a later probe that never does. The
    # later probe inherits the same deadline and must terminate.
    wait_until "first probe" true
    wait_until "second probe" false
  )"; then
    fail "second probe must die against the shared (already-elapsing) deadline"
  fi
  assert_stdout_contains "${out}" "second probe (not ready"
}

test_quickcheck_callers_do_not_wrap_in_retry_loop() {
  # quickcheck self-retries now; up.sh / up-compute.sh must call it exactly once
  # and must not re-introduce the old outer retry loop.
  local up="${ONE_CLICK_DIR}/scripts/one-click/up.sh"
  local upc="${ONE_CLICK_DIR}/scripts/one-click/up-compute.sh"
  assert_contains "${up}" '"${SCRIPT_DIR}/quickcheck.sh"'
  assert_contains "${upc}" '"${SCRIPT_DIR}/quickcheck.sh"'
  assert_not_contains "${up}" 'for _ in {1..30}'
  assert_not_contains "${upc}" 'for _ in {1..30}'
}

test_quickcheck_node_registration_prefers_missing_ip_reason() {
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    MASTER_ADDR="127.0.0.1:8089"
    QUICKCHECK_READY_TIMEOUT=4
    QUICKCHECK_READY_INTERVAL=2
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    # Reachable CubeOps, but the registered IP never matches.
    curl() { printf '{"IP":"10.0.0.99"}\n'; }
    check_node_registration "10.0.0.10" "${MASTER_ADDR}"
  )"; then
    fail "check_node_registration should die when IP never matches"
  fi
  assert_stdout_contains "${out}" "CubeOps node registration missing IP=10.0.0.10"
}

test_quickcheck_node_registration_reports_unreachable_reason() {
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    MASTER_ADDR="127.0.0.1:8089"
    QUICKCHECK_READY_TIMEOUT=4
    QUICKCHECK_READY_INTERVAL=2
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    # Simulate a refused connection (curl exit 7).
    curl() { return 7; }
    check_node_registration "10.0.0.10" "${MASTER_ADDR}"
  )"; then
    fail "check_node_registration should die when CubeOps is unreachable"
  fi
  assert_stdout_contains "${out}" "failed to query CubeOps node registration for 10.0.0.10"
}

test_quickcheck_node_registration_succeeds_on_first_match() {
  (
    _quickcheck_source
    sleep() { :; }
    MASTER_ADDR="127.0.0.1:8089"
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    curl() { printf '{"IP":"10.0.0.10"}\n'; }
    check_node_registration "10.0.0.10" "${MASTER_ADDR}"
  ) || fail "check_node_registration should succeed when IP matches on the first attempt"
}

test_quickcheck_node_registration_response_missing_ip_field() {
  # When curl returns valid JSON without an IP field, the reason must
  # distinguish "unrecognized response" from "known format, wrong IP".
  local out
  if out="$(
    exec 2>&1
    _quickcheck_source
    sleep() { :; }
    MASTER_ADDR="127.0.0.1:8089"
    QUICKCHECK_READY_TIMEOUT=4
    QUICKCHECK_READY_INTERVAL=2
    QUICKCHECK_DEADLINE=$(( $(date +%s) - 1 ))
    curl() { printf '{"error":"not ready"}\n'; }
    check_node_registration "10.0.0.10" "${MASTER_ADDR}"
  )"; then
    fail "check_node_registration should die when response lacks IP field"
  fi
  assert_stdout_contains "${out}" "CubeOps node registration response missing IP field for 10.0.0.10"
}

test_quickcheck_check_socket_retries_then_succeeds() {
  local test_counter="${TMP_DIR}/socket-test-calls"
  printf '0\n' > "${test_counter}"
  local sock="${TMP_DIR}/qc-test-sock"
  (
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    test() {
      if [[ "$1" == "-S" ]]; then
        local n
        n="$(<"${test_counter}")"
        n=$(( n + 1 ))
        printf '%s\n' "${n}" > "${test_counter}"
        (( n >= 3 ))
      else
        command test "$@"
      fi
    }
    check_socket "${sock}"
  ) || fail "check_socket should retry then succeed once the socket appears"
  local calls
  calls="$(<"${test_counter}")"
  (( calls == 3 )) || fail "check_socket should retry 3 times, got ${calls}"
}

test_quickcheck_check_http_retries_then_succeeds() {
  local curl_counter="${TMP_DIR}/http-test-calls"
  printf '0\n' > "${curl_counter}"
  (
    _quickcheck_source
    sleep() { :; }
    QUICKCHECK_READY_TIMEOUT=30
    QUICKCHECK_READY_INTERVAL=1
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 30 ))
    curl() {
      local n
      n="$(<"${curl_counter}")"
      n=$(( n + 1 ))
      printf '%s\n' "${n}" > "${curl_counter}"
      (( n >= 3 ))
    }
    check_http "http://127.0.0.1:9998/v1/policies/dump"
  ) || fail "check_http should retry then succeed once the endpoint responds"
  local calls
  calls="$(<"${curl_counter}")"
  (( calls == 3 )) || fail "check_http should retry 3 times, got ${calls}"
}

# A unit that has already failed (e.g. cube-proxy nginx aborting on a bind
# conflict) will never become active. check_unit_active must die immediately
# instead of polling until QUICKCHECK_DEADLINE.
test_quickcheck_check_unit_active_dies_fast_on_failed_unit() {
  local sleep_log="${TMP_DIR}/failed-unit-slept"
  local out_log="${TMP_DIR}/failed-unit-out"
  : > "${sleep_log}"
  : > "${out_log}"
  (
    exec >"${out_log}" 2>&1
    _quickcheck_source
    QUICKCHECK_READY_TIMEOUT=120
    QUICKCHECK_READY_INTERVAL=2
    QUICKCHECK_DEADLINE=$(( $(date +%s) + 120 ))
    sleep() { echo slept >> "${sleep_log}"; }
    systemctl() {
      case "$1" in
        show) printf 'failed\n' ;;
        status) echo "status stub"; return 0 ;;
      esac
    }
    check_unit_active cube-sandbox-cube-proxy.service
  ) && fail "check_unit_active should die fast when the unit has failed" || true
  local out
  out="$(<"${out_log}")"
  assert_stdout_contains "${out}" "systemd unit failed: cube-sandbox-cube-proxy.service"
  assert_stdout_contains "${out}" "status stub"
  [[ ! -s "${sleep_log}" ]] || fail "check_unit_active must not sleep before failing on a failed (terminal) unit"
}

test_cube_proxy_postcheck_defaults_to_http_port_80() {
  run_cube_proxy_postcheck_case \
    "CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" \
    80 \
    80
}

test_cube_proxy_postcheck_follows_http_port() {
  run_cube_proxy_postcheck_case \
    "CUBE_PROXY_HTTP_PORT=8081
CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" \
    8081 \
    8081
}

test_cube_proxy_postcheck_ignores_https_port() {
  run_cube_proxy_postcheck_case \
    "CUBE_PROXY_HTTPS_PORT=8843
CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" \
    80 \
    80
}

test_cube_proxy_postcheck_ignores_deprecated_host_port() {
  run_cube_proxy_postcheck_case \
    "CUBE_PROXY_HOST_PORT=9443
CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" \
    80 \
    80
}

test_cube_proxy_postcheck_prefers_http_over_deprecated_host_port() {
  run_cube_proxy_postcheck_case \
    "CUBE_PROXY_HTTP_PORT=8081
CUBE_PROXY_HOST_PORT=9443
CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" \
    8081 \
    8081
}

test_cube_proxy_postcheck_follows_grpc_port() {
  run_cube_proxy_postcheck_case \
    "CUBE_PROXY_HTTP_PORT=8081
CUBE_PROXY_GRPC_PORT=50051
CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" \
    8081 \
    8081 \
    50051 \
    50051
}

test_cube_proxy_postcheck_fails_when_grpc_port_not_ready() {
  local case_dir="${TMP_DIR}/cube-proxy-postcheck-grpc-fail"
  local env_file="${case_dir}/.one-click.env"
  local stub_dir="${case_dir}/bin"
  local ss_log="${case_dir}/ss.args"

  mkdir -p "${stub_dir}"
  printf '%s\n' \
    "CUBE_PROXY_HTTP_PORT=80
CUBE_PROXY_GRPC_PORT=9090
CUBE_PROXY_POSTCHECK_RETRIES=1
CUBE_PROXY_POSTCHECK_DELAY=0" > "${env_file}"
  cat > "${stub_dir}/ss" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${SS_ARGS_LOG}"
port=""
for arg in "$@"; do
  case "${arg}" in
    *"sport = :"*) port="${arg#*sport = :}"; port="${port%% )*}" ;;
  esac
done
if [[ "${port}" == "${SS_HTTP_PORT}" ]]; then
  printf 'LISTEN 0 128 0.0.0.0:%s 0.0.0.0:*\n' "${port}"
fi
SH
  chmod +x "${stub_dir}/ss"

  if PATH="${stub_dir}:${PATH}" \
    ONE_CLICK_RUNTIME_ENV_FILE="${env_file}" \
    SS_ARGS_LOG="${ss_log}" \
    SS_HTTP_PORT="80" \
    bash "${ONE_CLICK_DIR}/scripts/systemd/cube-proxy-postcheck.sh" >/dev/null 2>&1; then
    fail "expected postcheck to fail when gRPC port is not ready"
  fi

  assert_contains "${ss_log}" "sport = :80"
  assert_contains "${ss_log}" "sport = :9090"
}

test_postcheck_skips_when_external_host_set() {
  # When an external endpoint is configured the local container is never
  # started, so the postcheck must short-circuit with exit 0 instead of
  # blocking on wait_for_container_health (which would otherwise need docker
  # and ~80s before failing into Restart=on-failure).
  CUBE_EXTERNAL_MYSQL_HOST=db.example.com \
    bash "${ONE_CLICK_DIR}/scripts/systemd/mysql-postcheck.sh" \
    || fail "mysql-postcheck must exit 0 when CUBE_EXTERNAL_MYSQL_HOST is set"
  CUBE_EXTERNAL_POSTGRES_HOST=pg.example.com \
    CUBE_DATABASE_DRIVER=postgres \
    bash "${ONE_CLICK_DIR}/scripts/systemd/mysql-postcheck.sh" \
    || fail "mysql-postcheck must exit 0 when CUBE_EXTERNAL_POSTGRES_HOST is set"
  CUBE_EXTERNAL_REDIS_HOST=cache.example.com \
    bash "${ONE_CLICK_DIR}/scripts/systemd/redis-postcheck.sh" \
    || fail "redis-postcheck must exit 0 when CUBE_EXTERNAL_REDIS_HOST is set"
  # Sentinel-only external Redis has no fixed HOST; MASTER_NAME alone must
  # also skip the local container health wait.
  CUBE_EXTERNAL_REDIS_MASTER_NAME=mymaster \
    bash "${ONE_CLICK_DIR}/scripts/systemd/redis-postcheck.sh" \
    || fail "redis-postcheck must exit 0 when CUBE_EXTERNAL_REDIS_MASTER_NAME is set"
  CUBE_SANDBOX_MINIO_ENABLED=0 \
    bash "${ONE_CLICK_DIR}/scripts/systemd/minio-postcheck.sh" \
    || fail "minio-postcheck must exit 0 when CUBE_SANDBOX_MINIO_ENABLED=0"
}

test_external_redis_sentinel_wiring() {
  # Contract checks for "connect to an existing Sentinel" (no local Redis).
  # These are source-level assertions so they stay docker/redis-free like the
  # rest of this suite; they catch accidental drops of the Sentinel branch.
  local install_sh="${ONE_CLICK_DIR}/install.sh"
  local up_deps="${ONE_CLICK_DIR}/scripts/one-click/up-with-deps.sh"
  local up_support="${ONE_CLICK_DIR}/scripts/one-click/up-support.sh"
  local up_proxy="${ONE_CLICK_DIR}/scripts/one-click/up-cube-proxy.sh"
  local quickcheck="${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh"
  local env_example="${ONE_CLICK_DIR}/env.example"
  local global_conf="${ONE_CLICK_DIR}/cubeproxy/global.conf.template"
  local proxy_compose="${ONE_CLICK_DIR}/cubeproxy/docker-compose.yaml.template"
  local postcheck="${ONE_CLICK_DIR}/scripts/systemd/redis-postcheck.sh"

  assert_contains "${env_example}" "CUBE_EXTERNAL_REDIS_MASTER_NAME"
  assert_contains "${env_example}" "CUBE_EXTERNAL_REDIS_SENTINEL_NODES"
  assert_contains "${env_example}" "CUBE_S3_ENDPOINT"
  assert_contains "${env_example}" "CUBE_SANDBOX_MINIO_ENABLED"
  assert_contains "${env_example}" "CUBE_SANDBOX_MINIO_IMAGE"
  assert_contains "${env_example}" "minio:RELEASE.2025-09-07T16-13-09Z"
  assert_contains "${up_support}" "minio:RELEASE.2025-09-07T16-13-09Z"
  assert_contains "${install_sh}" "fill_s3_from_local_minio"
  assert_contains "${install_sh}" "local_minio_s3_endpoint"
  assert_contains "${install_sh}" "check_minio_not_combined_with_user_s3"
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" "local_minio_s3_endpoint"
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" "s3_config_is_local_minio_fill"
  assert_contains "${install_sh}" "compute role does not deploy MinIO"
  if grep -A80 '^write_volume_s3_conf()' "${ONE_CLICK_DIR}/lib/common.sh" | grep -q 'CUBE_SANDBOX_MINIO_'; then
    fail "write_volume_s3_conf must read only CUBE_S3_* (not CUBE_SANDBOX_MINIO_*)"
  fi
  # The S3 volume plugin is a Go binary (examples/volume/s3). These are static
  # guards on the invariants that are easy to break by refactoring; the
  # behavioural assertions live in the module's own Go unit tests.
  local volume_s3_dir="${ONE_CLICK_DIR}/../../examples/volume/s3"
  local volume_s3_main="${volume_s3_dir}/cmd/cube-volume-s3/main.go"
  local volume_s3_api="${volume_s3_dir}/internal/s3api/client.go"
  local volume_s3_mount="${volume_s3_dir}/internal/s3fsmnt/mount.go"
  local volume_s3_lock="${volume_s3_dir}/internal/lockfile/lockfile.go"
  local volume_s3_config="${volume_s3_dir}/internal/config/config.go"
  local volume_s3_binding="${volume_s3_dir}/internal/binding/binding.go"
  assert_file "${volume_s3_main}"
  assert_file "${volume_s3_api}"
  assert_file "${volume_s3_mount}"
  assert_file "${volume_s3_lock}"
  assert_file "${volume_s3_config}"
  assert_file "${volume_s3_binding}"
  assert_file "${volume_s3_dir}/go.mod"

  # The control plane must not shell out to an S3 command line tool: dropping
  # the AWS CLI dependency is the whole point of the Go rewrite.
  if grep -rE 'exec\.Command\("aws"' "${volume_s3_dir}" --include='*.go' >/dev/null; then
    fail "cube-volume-s3 must not exec the aws CLI; use the minio-go client"
  fi

  # One process per hook, so the attach/detach lock has to be a file lock. A
  # sync.Mutex would silently stop serialising anything and let two sandboxes
  # double-mount the same volume.
  if ! grep -Fq 'syscall.Flock' "${volume_s3_lock}"; then
    fail "lockfile must use syscall.Flock (binary plugins get one process per op)"
  fi
  # LOCK_EX only appears on the acquire path, so this catches an acquire that
  # stops locking while Release still mentions Flock.
  if ! grep -Fq 'syscall.LOCK_EX' "${volume_s3_lock}"; then
    fail "lockfile must take an exclusive flock (syscall.LOCK_EX)"
  fi
  # Guard on the import rather than on "sync.Mutex", so the comment in
  # lockfile.go explaining why a mutex is wrong does not trip this check.
  if grep -rn '"sync"' "${volume_s3_dir}" --include='*.go' \
      | grep -v '_test\.go' >/dev/null; then
    fail "cube-volume-s3 must not import sync; attach/detach needs a cross-process flock"
  fi
  if ! grep -Fq 'lockfile.Acquire' "${volume_s3_main}"; then
    fail "attach/detach must acquire the per-volume lock"
  fi

  # s3fs 1.91+ stats the trailing-slash directory object when mounting a subdir,
  # so create must PUT the volume's trailing-slash prefix (not a .keep file).
  # The legacy default layout stays volumes/<id>/ even when create PUTs a
  # caller-supplied prefix through CreatePrefix.
  if ! grep -Fq 'return "volumes/" + volumeID + "/"' "${volume_s3_config}"; then
    fail "VolumePrefix must be the trailing-slash directory object key"
  fi
  if ! grep -Fq 'return DefaultPrefixRoot + volumeID + "/"' "${volume_s3_binding}"; then
    fail "binding.DefaultPrefix must keep the legacy trailing-slash volumes/<id>/ layout"
  fi
  if grep -Fq 'func (c *Client) CreateVolumeDir(' "${volume_s3_api}"; then
    if ! grep -Fq 'key := config.VolumePrefix(volumeID)' "${volume_s3_api}" || \
       ! grep -Fq 'c.inner.PutObject(ctx, c.bucket, key,' "${volume_s3_api}"; then
      fail "CreateVolumeDir must PUT the trailing-slash directory object"
    fi
  else
    # Newer S3 plugins pass the resolved prefix into a shared CreatePrefix API.
    if ! grep -Fq 'client.CreatePrefix(ctx, volume.state.Prefix)' "${volume_s3_main}" || \
       ! grep -Fq 'if err := checkPrefix(prefix); err != nil {' "${volume_s3_api}" || \
       ! grep -Fq 'strings.HasSuffix(prefix, "/")' "${volume_s3_api}" || \
       ! grep -Fq 'c.inner.PutObject(ctx, c.bucket, prefix,' "${volume_s3_api}"; then
      fail "CreatePrefix must validate and PUT the trailing-slash directory object"
    fi
  fi
  if grep -Fq -- '-ocompat_dir' "${volume_s3_mount}"; then
    fail "s3fs mount must not hardcode -ocompat_dir (unknown on s3fs 1.90; create writes dir/ instead)"
  fi

  # Concurrent first creates race on MakeBucket; the loser must not fail.
  if ! grep -Fq 'BucketAlreadyOwnedByYou' "${volume_s3_api}"; then
    fail "EnsureBucket must treat BucketAlreadyOwnedByYou as success"
  fi
  if ! grep -Fq 'BucketAlreadyExists' "${volume_s3_api}"; then
    fail "EnsureBucket must treat BucketAlreadyExists as success"
  fi
  # AWS rejects LocationConstraint for us-east-1 and R2 (region=auto) rejects it
  # outright; minio-go omits it exactly when the location is us-east-1.
  if ! grep -A12 '^func BucketCreateRegion' "${volume_s3_api}" | grep -Fq '"us-east-1", "auto"'; then
    fail "BucketCreateRegion must map both us-east-1 and auto onto us-east-1"
  fi
  # destroy may only swallow not-found; anything else has to propagate so
  # CubeMaster does not drop the volume record while objects remain.
  if ! grep -A8 '^func IsNotFound' "${volume_s3_api}" | grep -Fq 'NoSuchBucket'; then
    fail "IsNotFound must treat NoSuchBucket as already gone"
  fi
  if ! grep -A8 '^func IsNotFound' "${volume_s3_api}" | grep -Fq 'NoSuchKey'; then
    fail "IsNotFound must treat NoSuchKey as already gone"
  fi
  assert_contains "${postcheck}" "CUBE_EXTERNAL_REDIS_MASTER_NAME"
  assert_contains "${up_support}" "CUBE_EXTERNAL_REDIS_MASTER_NAME"
  assert_contains "${up_support}" "CUBE_SANDBOX_MINIO_ENABLED"
  assert_contains "${up_support}" "minio"
  assert_contains "${up_support}" "SUPPORT_SERVICES:-mysql redis minio"
  assert_contains "${up_support}" "do not run compose down"
  assert_not_contains "${up_support}" "down --remove-orphans"
  assert_contains "${up_deps}" "CUBE_PROXY_REDIS_MASTER_NAME"
  assert_contains "${up_deps}" "CUBE_PROXY_REDIS_SENTINEL_NODES"
  assert_contains "${up_proxy}" "CUBE_PROXY_REDIS_MASTER_NAME"
  assert_contains "${up_proxy}" "__CUBE_PROXY_REDIS_MASTER_NAME__"
  assert_contains "${up_proxy}" "__CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES__"
  assert_contains "${quickcheck}" "EXTERNAL_REDIS_MASTER_NAME"
  assert_contains "${install_sh}" "CUBE_EXTERNAL_REDIS_MASTER_NAME"
  assert_contains "${install_sh}" "CUBE_EXTERNAL_REDIS_SENTINEL_NODES"
  assert_contains "${install_sh}" "SENTINEL get-master-addr-by-name"
  assert_contains "${install_sh}" "master_name:"
  assert_contains "${install_sh}" "sentinel_nodes:"
  # Leaving Sentinel mode must scrub conf.yaml keys (env side uses remove_env_kv).
  assert_contains "${install_sh}" "removing stale Redis Sentinel keys from conf.yaml"
  assert_contains "${install_sh}" "/^  master_name:/d; /^  sentinel_nodes:/d; /^  sentinel_password:/d"
  # Back to bundled Redis must also drop external Redis markers from .one-click.env
  # and persist CUBE_SANDBOX_REDIS_PASSWORD (extracted into common.sh).
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" "Back to bundled local Redis: drop every external Redis marker"
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" 'CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123'
  assert_contains "${install_sh}" 'persist_one_click_redis_runtime_env "${RUNTIME_ENV_FILE}"'
  # SENTINEL lookup must reuse credentials without putting the password in argv.
  assert_contains "${install_sh}" 'REDISCLI_AUTH="${sentinel_pd}"'
  # Redis endpoint patching is shared by Master and TemplateCenter in lib/common.sh.
  # Leaving Sentinel for bundled Redis must restore password as well as nodes.
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" 'restoring bundled Redis nodes/password in ${component} conf.yaml'
  # Sentinel → external standalone must scrub leftover master_name/sentinel_* keys.
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" "patching \${component} conf.yaml for external Redis:"
  assert_contains "${ONE_CLICK_DIR}/lib/common.sh" "-e '/^  master_name:/d'"
  # Empty CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD must not AUTH with the master password.
  if grep -E 'sentinel_pd="\$\{CUBE_EXTERNAL_REDIS_PASSWORD\}"' "${install_sh}" >/dev/null; then
    fail "install.sh must not fall back Sentinel AUTH to CUBE_EXTERNAL_REDIS_PASSWORD"
  fi
  assert_contains "${env_example}" "Leave SENTINEL_PASSWORD empty"
  assert_contains "${global_conf}" "redis_master_name"
  assert_contains "${global_conf}" "redis_sentinel_nodes"
  assert_contains "${proxy_compose}" "CUBE_PROXY_REGISTRY_REDIS_MASTER_NAME"
  assert_contains "${proxy_compose}" "CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES"
}

test_webui_postcheck_skips_when_disabled() {
  local stub_dir="${TMP_DIR}/webui-disabled/bin"

  mkdir -p "${stub_dir}"
  cat > "${stub_dir}/ss" <<'SH'
#!/usr/bin/env bash
echo "ss must not be called when WebUI is disabled" >&2
exit 1
SH
  chmod +x "${stub_dir}/ss"

  PATH="${stub_dir}:${PATH}" \
    WEB_UI_ENABLE=0 \
    bash "${ONE_CLICK_DIR}/scripts/systemd/webui-postcheck.sh" \
    || fail "webui-postcheck must exit 0 when WEB_UI_ENABLE is disabled"
}

test_cube_runtime_images_prefer_local_cache() {
  local proxy="${ONE_CLICK_DIR}/scripts/one-click/up-cube-proxy.sh"
  local egress="${ONE_CLICK_DIR}/scripts/systemd/cube-egress-start.sh"
  local path

  for path in "${proxy}" "${egress}"; do
    assert_contains "${path}" 'if docker_image_exists "${'
    assert_contains "${path}" 'log "using local image ${'
    assert_contains "${path}" 'log "local image not found; pulling ${'
  done

  assert_not_contains "${proxy}" 'log "pulling ${CUBE_PROXY_IMAGE}"'
  assert_not_contains "${egress}" 'log "pulling image ${CUBE_EGRESS_IMAGE}"'
}

test_cube_egress_keeps_sys_admin_for_map_lookup() {
  local start="${ONE_CLICK_DIR}/scripts/systemd/cube-egress-start.sh"
  local nginx="${ONE_CLICK_DIR}/../../CubeEgress/nginx.conf"

  assert_contains "${start}" '--cap-add=SYS_ADMIN'
  assert_contains "${start}" '--cap-add=CHOWN'
  assert_not_contains "${start}" '--cap-add=SETUID'
  assert_contains "${start}" '--cap-add=SETGID'
  assert_not_contains "${start}" '--cap-add=DAC_READ_SEARCH'
  assert_contains "${start}" '/sys/fs/bpf/cube-egress:/sys/fs/bpf:ro'
  assert_not_contains "${start}" 'wait_for_ingress_sessions'
  assert_contains "${start}" '/sys/fs/bpf/cube-egress/ingress_sessions'
  assert_not_contains "${start}" '-v /sys/fs/bpf:/sys/fs/bpf:ro'
  assert_contains "${start}" '--security-opt no-new-privileges:true'
  assert_not_contains "${start}" 'seccomp='
  assert_not_contains "${start}" 'cube-egress-seccomp.json'
  assert_contains "${nginx}" 'user root;'
  assert_contains "${nginx}" 'bpf_session.restrict_master()'
  assert_contains "${nginx}" 'restrict_worker()'
}

test_mask_external_dep_services_remove_then_mask() {
  local path="${ONE_CLICK_DIR}/install.sh"

  # Both local dependency units are routed through the shared masking helper.
  assert_contains "${path}" "mask_local_dep_service cube-sandbox-mysql.service"
  assert_contains "${path}" "mask_local_dep_service cube-sandbox-redis.service"
  assert_contains "${path}" "mask_local_dep_service cube-sandbox-minio.service"
  # Core fix: remove the installed regular file BEFORE masking, otherwise plain
  # `systemctl mask` fails to overlay its /dev/null symlink on an existing file.
  assert_contains "${path}" "rm -f \"\${unit_dir}/\${unit}\""
  assert_contains "${path}" "systemctl mask \"\${unit}\""
  # Switch-back-to-local path still unmasks both units, and a daemon-reload
  # follows so the new (un)masked state is picked up before the target starts.
  assert_contains "${path}" "systemctl unmask cube-sandbox-mysql.service"
  assert_contains "${path}" "systemctl unmask cube-sandbox-redis.service"
  assert_contains "${path}" "systemctl unmask cube-sandbox-minio.service"
  assert_contains "${path}" "systemctl daemon-reload"
}

test_cubestor_release_and_runtime_wiring() {
  local builder="${ONE_CLICK_DIR}/build-release-bundle-builder.sh"
  local bundle="${ONE_CLICK_DIR}/build-release-bundle.sh"
  local install_sh="${ONE_CLICK_DIR}/install.sh"
  local env_example="${ONE_CLICK_DIR}/env.example"
  local cubelet_config="${ONE_CLICK_DIR}/scripts/common/cubelet_config.sh"
  local cubelet_start="${ONE_CLICK_DIR}/scripts/systemd/cubelet-start.sh"
  local mount_sh="${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh"
  local release_images_wf="${ONE_CLICK_DIR}/../../.github/workflows/release-docker-images.yml"

  # Only cubestorcli is built and packaged as a host binary; cubestord runs as
  # a Docker container image built and published via release-docker-images.yml.
  assert_contains "${builder}" 'track_cubestor'
  assert_contains "${builder}" '/workspace/Cubestor/target/release/cubestorcli'
  assert_not_contains "${builder}" '/workspace/Cubestor/target/release/cubestord'
  assert_contains "${bundle}" '"${PACKAGE_ROOT}/cubestor/bin/cubestorcli"'
  assert_not_contains "${bundle}" '"${PACKAGE_ROOT}/cubestor/bin/cubestord"'
  assert_contains "${bundle}" '"${PACKAGE_ROOT}/scripts/cubestor"'
  assert_contains "${install_sh}" 'install -m 0755 "${cubestor_payload}/bin/cubestorcli" /usr/local/bin/cubestorcli'
  assert_not_contains "${install_sh}" 'install -m 0755 "${cubestor_payload}/bin/cubestord" /usr/local/bin/cubestord'
  assert_file "${ONE_CLICK_DIR}/cubestord/Dockerfile"
  assert_file "${ONE_CLICK_DIR}/cubestord/Dockerfile.dockerignore"
  assert_contains "${release_images_wf}" '"dockerfile": "deploy/one-click/cubestord/Dockerfile"'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_CONTROL_SOCKET=/run/cubestor/cubestord.ctl'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_CUBESTORD_IMAGE=cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord:'
  assert_not_contains "${env_example}" 'CUBE_CUBESTOR_CUBESTORD_PATH='
  assert_contains "${env_example}" '# CUBE_CUBESTOR_THREADS=16'
  if grep -Eq '^CUBE_CUBESTOR_THREADS=' "${env_example}"; then
    fail "env.example must keep CUBE_CUBESTOR_THREADS commented out so cubestord auto-derives threads"
  fi
  assert_contains "${install_sh}" 'NOTE: CUBE_CUBESTOR_THREADS=16 was commented out on upgrade'
  assert_contains "${install_sh}" 'remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_THREADS"'
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_CUBESTORD_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord:'
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_CUBESTORD_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cubestord:'
  assert_contains "${install_sh}" 'systemctl restart cube-sandbox-cubestor.service'
  assert_contains "${mount_sh}" 'CUBESTORD_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord:'
  assert_contains "${mount_sh}" 'CUBESTORD_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cubestord:'
  assert_contains "${mount_sh}" 'if docker image inspect "${CUBESTORD_IMAGE}" >/dev/null 2>&1; then'
  # The documented workflow flips ONE_CLICK_ENABLE_CUBESTOR=1 *after* install, so
  # cubestorcli must be staged whenever the payload exists, not only when the
  # installer-time toggle is already on.
  assert_contains "${install_sh}" 'if [[ -d "${cubestor_payload}" ]]; then'
  assert_contains "${install_sh}" 'ONE_CLICK_ENABLE_CUBESTOR=1 but the release bundle has no cubestor payload'
  # The share dir is bind-mounted onto itself, so findmnt -T returns the
  # underlying XFS mount plus the JuiceFS entries: the readiness probe must
  # match a line, not compare the whole output.
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_MOUNT_OPTS="${CUBE_CUBESTOR_MOUNT_OPTS:---writeback=false}"'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_MOUNT_OPTS=--writeback=false'
  assert_contains "${env_example}" 'ONE_CLICK_ENABLE_CUBESTOR=1'
  assert_contains "${install_sh}" 'ONE_CLICK_ENABLE_CUBESTOR="${ONE_CLICK_ENABLE_CUBESTOR:-1}"'
  assert_contains "${install_sh}" 'check_cubestor_preflight'
  assert_contains "${install_sh}" 'bash "${INSTALL_PREFIX}/scripts/cubestor/init.sh"'
  assert_contains "${install_sh}" 'scripts/cubestor/enable.sh'
  assert_file "${ONE_CLICK_DIR}/scripts/cubestor/enable.sh"
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh" 'check_unit_active cube-sandbox-cubestor.service'
  assert_contains "${mount_sh}" 'Cubestor requires JuiceFS writeback disabled'
  # Upgrade merge migrates host-binary cubestord defaults to container defaults,
  # updates old official TCR tags, drops CUBE_CUBESTOR_CUBESTORD_PATH, and keeps
  # custom operator images intact.
  local old_env="${TMP_DIR}/cubestor-old.env"
  local merged_env="${TMP_DIR}/cubestor-merged.env"
  local merged_diff="${TMP_DIR}/cubestor-merged.diff"
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_CONTROL_SOCKET=/run/cubestord.ctl
CUBE_CUBESTOR_CUBESTORD_PATH=/usr/local/bin/cubestord
CUBE_CUBESTOR_THREADS=16
CUBE_CUBESTOR_SHARED_FALLBACK_LOW=0
CUBE_CUBESTOR_SHARED_FALLBACK_HIGH=4096
CUBE_CUBESTOR_NVME_IO_QUEUES=8
CUBE_CUBESTOR_CUBESTORD_IMAGE=
EOF
  merge_env_three_way "${env_example}" "${old_env}" "" "" "${merged_env}" "${merged_diff}" 2>"${TMP_DIR}/cubestor-merge.log"
  assert_not_contains "${merged_env}" "CUBE_CUBESTOR_SHARED_FALLBACK_"
  assert_contains "${TMP_DIR}/cubestor-merge.log" "removed obsolete CUBE_CUBESTOR_SHARED_FALLBACK_"
  assert_contains "${merged_env}" 'CUBE_CUBESTOR_CONTROL_SOCKET=/run/cubestor/cubestord.ctl'
  assert_contains "${merged_env}" 'CUBE_CUBESTOR_CUBESTORD_IMAGE=cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord:'
  assert_not_contains "${merged_env}" 'CUBE_CUBESTOR_CUBESTORD_PATH'
  assert_contains "${merged_env}" 'CUBE_CUBESTOR_IO_QUEUES=8'
  assert_not_contains "${merged_env}" 'CUBE_CUBESTOR_NVME_IO_QUEUES'
  if grep -Eq '^CUBE_CUBESTOR_THREADS=' "${merged_env}"; then
    fail "legacy default CUBE_CUBESTOR_THREADS=16 must be commented out on upgrade"
  fi
  assert_contains "${merged_env}" '# CUBE_CUBESTOR_THREADS=16'
  assert_contains "${merged_diff}" '  ^ CUBE_CUBESTOR_THREADS: 16 -> auto'
  # Custom thread count is preserved across upgrades, and uncommenting 16 after
  # upgrading to a baseline where it is commented out is also preserved.
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_THREADS=64
EOF
  merge_env_three_way "${env_example}" "${old_env}" "" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  assert_contains "${merged_env}" 'CUBE_CUBESTOR_THREADS=64'
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_THREADS=16
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${env_example}" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  assert_contains "${merged_env}" 'CUBE_CUBESTOR_THREADS=16'
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_CUBESTORD_IMAGE=my-registry.internal/cubestord:custom
EOF
  merge_env_three_way "${env_example}" "${old_env}" "" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  assert_contains "${merged_env}" 'CUBE_CUBESTOR_CUBESTORD_IMAGE=my-registry.internal/cubestord:custom'
  local cubestor_unit="${ONE_CLICK_DIR}/systemd/cube-sandbox-cubestor.service"
  assert_contains "${cubestor_unit}" 'grep -qx "fuse.juicefs"'
  assert_not_contains "${cubestor_unit}" 'test "$(findmnt'
  # Systemd expands single-dollar ${var} in ExecStartPost before bash sees it;
  # shell-local variables must be escaped as $${var} or readiness loops forever.
  assert_contains "${cubestor_unit}" '$${ctl}'
  assert_contains "${cubestor_unit}" '$${ready}'
  assert_not_contains "${cubestor_unit}" '"${ctl}"'
  assert_not_contains "${cubestor_unit}" '"${ready}"'
  assert_contains "${ONE_CLICK_DIR}/scripts/one-click/uninstall.sh" '/usr/local/bin/cubestorcli'
  assert_contains "${env_example}" 'CUBE_JFS_MOUNT_PATH=/data/cubelet/storage/jfs'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_LOCAL_DIR=/data/cubelet/storage/cubestor/local'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_SHARE_DIR=/data/cubelet/storage/cubestor/share'
  # An upgrade replaces config.toml, so Cubelet's own start path must re-apply
  # cow.cubestor from .one-click.env; otherwise a working Cubestor backend silently
  # comes back disabled ("cubestor storage is not configured").
  assert_contains "${cubelet_config}" 'write_cubelet_cubestor_config()'
  assert_contains "${cubelet_start}" 'write_cubelet_cubestor_config'
  assert_contains "${cubelet_start}" '${ONE_CLICK_ENABLE_CUBESTOR:-0}'
  # The MinIO unit must create the artifact bucket: no blobstore call site
  # enables create_bucket, so a missing bucket only surfaces after an ext4 build.
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/minio-postcheck.sh" 's3_bucket.py'
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/minio-postcheck.sh" 'CUBE_S3_BUCKET'
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/minio-postcheck.sh" 'CUBE_OPS_S3_BUCKET'
  # The local layer is capped with an XFS project quota (default 1024G). Keep the
  # env default, the apply call on every service start, and the failure checks
  # wired together: dropping any one of them silently removes the cap.
  assert_contains "${env_example}" 'CUBE_CUBESTOR_LOCAL_QUOTA=1024G'
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_LOCAL_QUOTA="${CUBE_CUBESTOR_LOCAL_QUOTA:-1024G}"'
  assert_contains "${install_sh}" 'upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_LOCAL_QUOTA"'
  assert_contains "${install_sh}" 'source "${SCRIPT_DIR}/scripts/common/cubestor_quota.sh"'
  assert_contains "${install_sh}" 'check_cubestor_quota_preflight'
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh" 'cubestor_quota_apply "${LOCAL_DIR}"'
  assert_contains "${ONE_CLICK_DIR}/scripts/cubestor/check.sh" 'cubestor_quota_describe'
  # Both `check.sh dep` and end-to-end `check.sh` treat local XFS prjquota as
  # advisory: emit a mild warning without remediation steps or aborting.
  assert_contains "${ONE_CLICK_DIR}/scripts/cubestor/check.sh" 'dep_warn'
  assert_contains "${ONE_CLICK_DIR}/scripts/cubestor/check.sh" 'mounted without XFS prjquota'
  assert_not_contains "${ONE_CLICK_DIR}/scripts/cubestor/check.sh" 'prjquota_enable_steps'
  assert_not_contains "${ONE_CLICK_DIR}/scripts/cubestor/check.sh" 'die "CUBE_CUBESTOR_LOCAL_QUOTA='
  # prjquota cannot be turned on by remounting, so the helper must probe the
  # quota state instead of assuming success, and the documented fstab hint must
  # name prjquota explicitly.
  assert_contains "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh" "state -p"
  assert_contains "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh" "prjquota"
  # Descriptor limit: systemd does not expand ${VAR} in unit files, so the unit
  # must leave the hard limit at the kernel ceiling and the entrypoint raises
  # only the soft limit from the env. Dropping either half silently caps the knob.
  assert_contains "${ONE_CLICK_DIR}/systemd/cube-sandbox-cubestor.service" 'LimitNOFILE=524288:infinity'
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh" 'apply_nofile_limit'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_MAX_OPEN_FILES'
  assert_contains "${install_sh}" 'upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_MAX_OPEN_FILES"'
  # Reclaim defaults to level 2 (level 1 only drops orphans, so a busy node grows
  # until the disk fills), while reclaim-low/high stay commented out on fresh
  # installs so cubestord uses its built-in capacity-based defaults (20% / 40%).
  # cubestor-mount.sh writes non-empty values into cubestor.conf on each start.
  assert_contains "${env_example}" 'CUBE_CUBESTOR_RECLAIM=2'
  assert_contains "${env_example}" '# CUBE_CUBESTOR_RECLAIM_LOW=10G'
  assert_contains "${env_example}" '# CUBE_CUBESTOR_RECLAIM_HIGH=100G'
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_(LOW|HIGH)=' "${env_example}"; then
    fail "env.example must keep CUBE_CUBESTOR_RECLAIM_LOW/HIGH commented out"
  fi
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_RECLAIM="${CUBE_CUBESTOR_RECLAIM:-2}"'
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_RECLAIM_LOW="${CUBE_CUBESTOR_RECLAIM_LOW:-}"'
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_RECLAIM_HIGH="${CUBE_CUBESTOR_RECLAIM_HIGH:-}"'
  assert_contains "${install_sh}" 'remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_LOW"'
  assert_contains "${install_sh}" 'remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_HIGH"'
  # Legacy v0.9.0/v0.9.1 default pair (10G/100G) migrates to auto on upgrade
  # regardless of baseline (covers 0.9->rc2 and rc1->rc2).
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=10G
CUBE_CUBESTOR_RECLAIM_HIGH=100G
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_(LOW|HIGH)=' "${merged_env}"; then
    fail "legacy default CUBE_CUBESTOR_RECLAIM_LOW=10G / HIGH=100G must migrate to auto on upgrade"
  fi
  assert_contains "${merged_diff}" '  ^ CUBE_CUBESTOR_RECLAIM_LOW: 10G -> auto'
  assert_contains "${merged_diff}" '  ^ CUBE_CUBESTOR_RECLAIM_HIGH: 100G -> auto'
  # rc1-style upgrade: baseline already commented them out, runtime still holds 10G/100G.
  merge_env_three_way "${env_example}" "${old_env}" "${env_example}" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_(LOW|HIGH)=' "${merged_env}"; then
    fail "legacy 10G/100G must also migrate when old baseline already commented them out (rc1->rc2)"
  fi
  # Custom pair (not the legacy 10G/100G default) is preserved untouched.
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=10G
CUBE_CUBESTOR_RECLAIM_HIGH=80G
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  grep -qx 'CUBE_CUBESTOR_RECLAIM_LOW=10G' "${merged_env}" || fail "custom CUBE_CUBESTOR_RECLAIM_LOW=10G must be preserved"
  grep -qx 'CUBE_CUBESTOR_RECLAIM_HIGH=80G' "${merged_env}" || fail "custom CUBE_CUBESTOR_RECLAIM_HIGH=80G must be preserved"
  # Missing baseline (two-way fallback) still migrates lowercase legacy 10g/100g
  # and values with trailing inline comments.
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=10g # legacy low
CUBE_CUBESTOR_RECLAIM_HIGH=100g # legacy high
EOF
  merge_env_three_way "${env_example}" "${old_env}" "" "" "${merged_env}" "${merged_diff}" 2>/dev/null
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_(LOW|HIGH)=' "${merged_env}"; then
    fail "two-way merge must migrate lowercase legacy 10g/100g with trailing comments to auto"
  fi
  # Single-sided override or clear on legacy 10G/100G still migrates the other legacy key.
  cat > "${old_env}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=10G
CUBE_CUBESTOR_RECLAIM_HIGH=100G
EOF
  local rec_dotenv="${TMP_DIR}/cubestor-reclaim.dotenv"
  cat > "${rec_dotenv}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=20G
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "${rec_dotenv}" "${merged_env}" "${merged_diff}" 2>/dev/null
  grep -qx 'CUBE_CUBESTOR_RECLAIM_LOW=20G' "${merged_env}" || fail "single-sided override must keep LOW=20G"
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_HIGH=' "${merged_env}"; then
    fail "single-sided LOW override must still migrate legacy HIGH=100G to auto"
  fi
  cat > "${rec_dotenv}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "${rec_dotenv}" "${merged_env}" "${merged_diff}" 2>/dev/null
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_(LOW|HIGH)=' "${merged_env}"; then
    fail "single-sided LOW= clear must not leave legacy HIGH=100G behind"
  fi
  # Explicit values (including 10G/100G) in new .env take precedence.
  cat > "${rec_dotenv}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=2G
CUBE_CUBESTOR_RECLAIM_HIGH=8G
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "${rec_dotenv}" "${merged_env}" "${merged_diff}" 2>/dev/null
  grep -qx 'CUBE_CUBESTOR_RECLAIM_LOW=2G' "${merged_env}" || fail "expected active CUBE_CUBESTOR_RECLAIM_LOW=2G override after upgrade merge"
  grep -qx 'CUBE_CUBESTOR_RECLAIM_HIGH=8G' "${merged_env}" || fail "expected active CUBE_CUBESTOR_RECLAIM_HIGH=8G override after upgrade merge"
  cat > "${rec_dotenv}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=10G
CUBE_CUBESTOR_RECLAIM_HIGH=100G
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "${rec_dotenv}" "${merged_env}" "${merged_diff}" 2>/dev/null
  grep -qx 'CUBE_CUBESTOR_RECLAIM_LOW=10G' "${merged_env}" || fail "explicit CUBE_CUBESTOR_RECLAIM_LOW=10G in new .env must be honored"
  grep -qx 'CUBE_CUBESTOR_RECLAIM_HIGH=100G' "${merged_env}" || fail "explicit CUBE_CUBESTOR_RECLAIM_HIGH=100G in new .env must be honored"
  cat > "${rec_dotenv}" <<'EOF'
CUBE_CUBESTOR_RECLAIM_LOW=
CUBE_CUBESTOR_RECLAIM_HIGH=
EOF
  merge_env_three_way "${env_example}" "${old_env}" "${old_env}" "${rec_dotenv}" "${merged_env}" "${merged_diff}" 2>/dev/null
  if grep -Eq '^CUBE_CUBESTOR_RECLAIM_(LOW|HIGH)=' "${merged_env}"; then
    fail "explicit empty CUBE_CUBESTOR_RECLAIM_LOW/HIGH in new .env must clear old values on upgrade"
  fi
  # Pre-stop fail-fast check: extract check_cubestor_reclaim_preflight and test with mocked stat.
  local rec_fn="${TMP_DIR}/reclaim-preflight.sh"
  awk '/^check_cubestor_reclaim_preflight\(\)/{p=1} p{print; if(/^\}$/) exit}' "${install_sh}" > "${rec_fn}"
  test_reclaim_preflight() {
    local expect="$1" enabled="$2" level="$3" low="$4" high="$5" cap_gib="$6"
    local fakebin="${TMP_DIR}/fakebin-reclaim"
    mkdir -p "${fakebin}"
    local blocks=$(( cap_gib * 1024 * 1024 * 1024 / 4096 ))
    cat > "${fakebin}/stat" <<EOF
#!/usr/bin/env bash
echo "${blocks} 4096"
EOF
    chmod +x "${fakebin}/stat"
    local out rc=0
    out="$(
      PATH="${fakebin}:${PATH}" \
      INSTALL_PREFIX="${TMP_DIR}" \
      ONE_CLICK_ENABLE_CUBESTOR="${enabled}" \
      CUBE_CUBESTOR_RECLAIM="${level}" \
      CUBE_CUBESTOR_RECLAIM_LOW="${low}" \
      CUBE_CUBESTOR_RECLAIM_HIGH="${high}" \
      CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}/nonexistent/sub/local" \
      bash -ec '
        die() { echo "DIE: $*" >&2; exit 1; }
        source "'"${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh"'"
        source "'"${rec_fn}"'"
        check_cubestor_reclaim_preflight
      ' 2>&1
    )" || rc=$?
    if [[ "${expect}" == "ok" && "${rc}" -ne 0 ]]; then
      fail "reclaim preflight expected ok (${enabled}/${level}/${low}/${high}/${cap_gib}G), got rc=${rc}: ${out}"
    fi
    if [[ "${expect}" == "fail" && "${rc}" -eq 0 ]]; then
      fail "reclaim preflight expected fail (${enabled}/${level}/${low}/${high}/${cap_gib}G), got ok"
    fi
  }
  test_reclaim_preflight ok   1 2 ""    ""     80
  test_reclaim_preflight ok   1 2 "10G" "40G"  80
  test_reclaim_preflight ok   1 2 ""    "1G"   100
  test_reclaim_preflight ok   1 2 ""    "1M"   100
  test_reclaim_preflight ok   0 2 "10G" "100G" 80
  test_reclaim_preflight ok   1 1 "10G" "100G" 80
  test_reclaim_preflight fail 1 2 "0"   "40G"  80
  test_reclaim_preflight fail 1 2 "bad" "40G"  80
  test_reclaim_preflight fail 1 2 "40G" "40G"  80
  test_reclaim_preflight fail 1 2 "50G" "40G"  80
  test_reclaim_preflight fail 1 2 "10G" "80G"  80
  test_reclaim_preflight fail 1 2 "10G" "100G" 80
  test_reclaim_preflight fail 1 2 "90G" ""     80
  test_reclaim_preflight fail 1 1 "0"   "10G"  80
  # stat failure must fail fast instead of silently passing.
  local fail_stat_bin="${TMP_DIR}/fakebin-stat-fail"
  mkdir -p "${fail_stat_bin}"
  cat > "${fail_stat_bin}/stat" <<'EOF'
#!/usr/bin/env bash
exit 1
EOF
  chmod +x "${fail_stat_bin}/stat"
  if PATH="${fail_stat_bin}:${PATH}" INSTALL_PREFIX="${TMP_DIR}" \
     ONE_CLICK_ENABLE_CUBESTOR=1 CUBE_CUBESTOR_RECLAIM=2 \
     CUBE_CUBESTOR_RECLAIM_LOW=10G CUBE_CUBESTOR_RECLAIM_HIGH=100G \
     CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}/nonexistent/sub/local" \
     bash -ec 'die() { echo "DIE: $*" >&2; exit 1; }; source "'"${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh"'"; source "'"${rec_fn}"'"; check_cubestor_reclaim_preflight' >/dev/null 2>&1; then
    fail "reclaim preflight must fail fast when stat -f fails"
  fi
  # Overflow must be caught even when stat fails.
  local overflow_out=""
  overflow_out="$(PATH="${fail_stat_bin}:${PATH}" INSTALL_PREFIX="${TMP_DIR}" \
     ONE_CLICK_ENABLE_CUBESTOR=1 CUBE_CUBESTOR_RECLAIM=2 \
     CUBE_CUBESTOR_RECLAIM_LOW=9000000000G CUBE_CUBESTOR_RECLAIM_HIGH="" \
     CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}/nonexistent/sub/local" \
     bash -ec 'die() { echo "DIE: $*" >&2; exit 1; }; source "'"${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh"'"; source "'"${rec_fn}"'"; check_cubestor_reclaim_preflight' 2>&1)" && fail "reclaim preflight must reject overflowing LOW even when stat fails"
  [[ "${overflow_out}" == *"overflows supported size range"* ]] || fail "unexpected overflow message: ${overflow_out}"
  # The env -> cubestor.conf bridge is what makes those values effective.
  assert_contains "${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh" 'for key in reclaim reclaim-low reclaim-high'
  # Cubelet bounds metadata calls tightly and `sync` separately: sharing one
  # value either aborts healthy publishes or hides a wedged cubestord.
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_SYNC_TIMEOUT_MS="${CUBE_CUBESTOR_SYNC_TIMEOUT_MS:-300000}"'
  assert_contains "${cubelet_start}" 'CUBE_CUBESTOR_SYNC_TIMEOUT_MS'
  assert_contains "${cubelet_config}" 'sync_timeout_ms'
  assert_contains "${ONE_CLICK_DIR}/../../Cubelet/config/config.toml" 'sync_timeout_ms = 300000'
  assert_contains "${ONE_CLICK_DIR}/../../Cubelet/config/config.toml" 'command_timeout_ms = 30000'
  assert_contains "${env_example}" 'CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL=60'
  assert_contains "${install_sh}" 'CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL="${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL:-60}"'
  assert_contains "${install_sh}" 'upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL"'
  assert_contains "${cubelet_start}" 'CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL'
  assert_contains "${ONE_CLICK_DIR}/scripts/cubestor/mount.sh" 'CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL'
  assert_contains "${cubelet_config}" 'memory_device_idle_ttl'
  assert_contains "${ONE_CLICK_DIR}/../../Cubelet/config/config.toml" 'memory_device_idle_ttl = 60'
  # The helper ships with scripts/common, which the bundle already copies; a
  # dedicated copy step would drift from that single source.
  assert_contains "${bundle}" 'copy_dir_contents "${SCRIPT_DIR}/scripts/common" "${PACKAGE_ROOT}/scripts/common"'
}

test_retired_executor_guard() (
  local prefix="${TMP_DIR}/old-install"
  local old_unit="cube-sandbox-cube-lifecycle-manager.service"
  require_executor_drain_ack "${prefix}" 0
  mkdir -p "${prefix}/cube-lifecycle-manager"
  if (require_executor_drain_ack "${prefix}" 0) 2>/dev/null; then fail 'overwrote old executor without drain acknowledgement'; fi
  require_executor_drain_ack "${prefix}" 1
  docker() { [[ ${docker_rc:-0} == 0 ]] || return 1; printf '%s\n' "${mock_containers:-}"; }
  systemctl() {
    [[ ${systemctl_rc:-0} == 0 ]] || return 1
    case "$1" in
      list-units)
        printf '%s\n' "${mock_units:-sshd.service loaded active running}"
        ;;
      list-unit-files)
        # Emulate systemd 255: filtered pattern queries exit 1 on 0 matches.
        local arg
        for arg in "$@"; do
          case "${arg}" in
            --state=*|*.service) return 1 ;;
          esac
        done
        printf '%s\n' "${mock_unit_files:-sshd.service enabled enabled}"
        ;;
      *) return 1 ;;
    esac
  }
  pgrep() { return "${proc_rc:-1}"; }
  # Fresh install: unit absent from both list-units and list-unit-files.
  check_retired_executor_absent
  # Disabled upgrade: unit present in list-unit-files as disabled and inactive.
  mock_units="${old_unit} loaded inactive dead" mock_unit_files="${old_unit} disabled enabled" check_retired_executor_absent
  if (proc_rc=0 check_retired_executor_absent) 2>/dev/null; then fail 'allowed unmanaged executor process'; fi
  if (proc_rc=2 check_retired_executor_absent) 2>/dev/null; then fail 'accepted unknown process state'; fi
  if (mock_containers='custom private/image:v1 cube-lifecycle-manager' check_retired_executor_absent) 2>/dev/null; then fail 'allowed renamed compose executor'; fi
  if (mock_containers='custom registry/cube-lifecycle-manager:v1 ' check_retired_executor_absent) 2>/dev/null; then fail 'allowed retired image'; fi
  if (mock_containers='cube-lifecycle-manager ' check_retired_executor_absent) 2>/dev/null; then fail 'allowed unmanaged executor'; fi
  if (mock_units="${old_unit} loaded activating auto-restart" check_retired_executor_absent) 2>/dev/null; then fail 'allowed restarting executor'; fi
  if (mock_unit_files="${old_unit} enabled enabled" check_retired_executor_absent) 2>/dev/null; then fail 'allowed enabled executor unit'; fi
  if (mock_unit_files="${old_unit} enabled-runtime enabled" check_retired_executor_absent) 2>/dev/null; then fail 'allowed runtime-enabled executor unit'; fi
  if (systemctl_rc=1 check_retired_executor_absent) 2>/dev/null; then fail 'accepted unavailable systemd'; fi
  if (docker_rc=1 check_retired_executor_absent) 2>/dev/null; then fail 'accepted unknown container state'; fi
)

test_node_lifecycle_credentials() (
  local dir="${TMP_DIR}/idle" admin output
  admin=$(printf 'c%.0s' {1..64})
  mkdir -m 0700 "${dir}"
  umask 077
  # Emulate a root-owned temp directory on unprivileged CI only; permissions
  # are real in both cases. No files under the system credentials path change.
  if (( EUID != 0 )); then
    stat() { command stat "$@" | sed "s/^${EUID}:/0:/"; }
  fi
  if (load_idle_role_env cubemaster "${dir}") 2>/dev/null; then fail 'accepted missing master secret'; fi
  # Compute-only hosts do not need lifecycle secret files.
  validate_idle_host_credentials compute "${dir}"
  printf 'CUBE_PROXY_ADMIN_TOKEN=%s\n' "${admin}" > "${dir}/cubemaster.env"
  printf 'CUBE_IDLE_MASTER_ADDR=127.0.0.1:8089\nCUBE_PROXY_ADMIN_TOKEN=%s\n' "${admin}" > "${dir}/cube-proxy.env"
  validate_idle_host_credentials control "${dir}"
  # Exercise the clean env -i boundary used by the old pidfile entry points.
  # Only redirect the credential directory; use the actual parser in the child.
  local ONE_CLICK_RUNTIME_SCRIPT_DIR="${TMP_DIR}/pid-launch/one-click"
  mkdir -p "${ONE_CLICK_RUNTIME_SCRIPT_DIR}" "${TMP_DIR}/pid-launch/common"
  {
    printf 'source %q\n' "${ONE_CLICK_DIR}/scripts/common/validation.sh"
    if (( EUID != 0 )); then declare -f stat; fi
    declare -f load_idle_role_env | sed '1s/load_idle_role_env/read_test_role/'
    printf 'load_idle_role_env() { read_test_role "$1" %q; }\n' "${dir}"
  } > "${TMP_DIR}/pid-launch/common/validation.sh"
  start_with_pidfile cubemaster '[[ -n $CUBE_PROXY_ADMIN_TOKEN ]]'
  wait "$(<"${RUNTIME_DIR}/cubemaster.pid")" || fail 'pidfile Master role is incomplete'
  CUBE_SANDBOX_NODE_ID=node-a start_with_pidfile cubelet '[[ $CUBE_SANDBOX_NODE_ID == node-a && ! ${CUBE_PROXY_ADMIN_TOKEN+x} ]]'
  wait "$(<"${RUNTIME_DIR}/cubelet.pid")" || fail 'pidfile Cubelet role leaked credentials or lost node ID'
  start_with_pidfile cube-api '[[ ! ${CUBE_PROXY_ADMIN_TOKEN+x} ]]'
  wait "$(<"${RUNTIME_DIR}/cube-api.pid")" || fail 'pidfile API inherited lifecycle credentials'
  output=$( (set -x; load_idle_role_env cubemaster "${dir}") 2>&1)
  [[ "${output}" != *"${admin}"* ]] || fail 'printed secret in shell trace'
  if output=$(reject_shared_idle_settings "${dir}/cubemaster.env" 2>&1); then fail 'accepted shared env credentials'; fi
  [[ "${output}" != *"${admin}"* ]] || fail 'printed shared credential'
  load_idle_role_env cubemaster "${dir}"
  [[ "${CUBE_PROXY_ADMIN_TOKEN}" == "${admin}" ]]
  load_idle_role_env cube-proxy "${dir}"
  [[ "${CUBE_IDLE_MASTER_ADDR}" == 127.0.0.1:8089 && "${CUBE_PROXY_ADMIN_TOKEN}" == "${admin}" ]]
  printf 'CUBE_PROXY_ADMIN_TOKEN=short\n' > "${dir}/cubemaster.env"
  if output=$(load_idle_role_env cubemaster "${dir}" 2>&1); then fail 'accepted short admin token'; fi
  [[ "${output}" != *"short"* ]] || fail 'printed secret on error'
  chmod 0644 "${dir}/cube-proxy.env"
  if (load_idle_role_env cube-proxy "${dir}") 2>/dev/null; then fail 'accepted world-readable credential'; fi

  # Single-host control install auto-generates valid isolated credentials when none exist.
  local autodir="${TMP_DIR}/idle-auto"
  ensure_local_idle_credentials control "${autodir}"
  validate_idle_host_credentials control "${autodir}"
  [[ ! -e "${autodir}/cubelet.env" ]] || fail 'ensure_local_idle_credentials must not create cubelet.env'
  # Existing files must not be overwritten on rerun.
  local before_master
  before_master=$(<"${autodir}/cubemaster.env")
  ensure_local_idle_credentials control "${autodir}"
  [[ "$(<"${autodir}/cubemaster.env")" == "${before_master}" ]] || fail 'ensure_local_idle_credentials overwrote existing credentials'
)

test_retired_executor_guard
test_node_lifecycle_credentials
test_render_template_replaces_empty_directory
test_render_template_rejects_non_empty_directory
test_unit_prepare_hooks_are_wired
test_support_compose_render_is_locked_and_atomic
test_compose_wrappers_reject_directories
test_coredns_direct_outputs_prepare_file_path
test_cube_jfs_mount_waits_for_fuse_propagation
test_cube_jfs_metadata_password_is_separate_from_url
test_uninstall_removes_cube_egress_export_pin
test_uninstall_preserves_container_images
test_unit_dependency_order
test_detect_glibc_version_consumes_full_ldd_output
test_online_install_glibc_detection_avoids_head_pipe
test_one_click_scripts_do_not_require_ripgrep
test_quickcheck_reports_node_registration_failure_explicitly
test_quickcheck_probes_are_race_tolerant
test_quickcheck_wait_until_retries_then_succeeds
test_quickcheck_wait_until_times_out_with_descriptive_die
test_quickcheck_timeout_zero_is_fail_fast
test_quickcheck_invalid_budget_falls_back_to_defaults
test_quickcheck_budget_normalizes_leading_zeros
test_quickcheck_interval_clamped_to_timeout
test_quickcheck_timeout_clamped_to_max
test_quickcheck_timeout_overflow_falls_back_to_default
test_quickcheck_check_executable_behaviour
test_quickcheck_bind_mount_file_uses_specific_message
test_quickcheck_node_registration_prefers_missing_ip_reason
test_quickcheck_node_registration_reports_unreachable_reason
test_quickcheck_node_registration_keeps_missing_ip_after_blip
test_quickcheck_container_ready_retries_transient_states
test_quickcheck_container_ready_dies_on_terminal_status
test_quickcheck_container_ready_bounded_by_overall_deadline
test_quickcheck_container_ready_dies_on_per_container_timeout
test_quickcheck_container_ready_accepts_healthy_status
test_quickcheck_budget_is_shared_across_sequential_probes
test_quickcheck_callers_do_not_wrap_in_retry_loop
test_quickcheck_node_registration_succeeds_on_first_match
test_quickcheck_node_registration_response_missing_ip_field
test_quickcheck_check_socket_retries_then_succeeds
test_quickcheck_check_http_retries_then_succeeds
test_quickcheck_check_unit_active_dies_fast_on_failed_unit
test_quickcheck_checks_egress_net_unit
test_cube_egress_unit_bounds_restart_loop
test_cube_proxy_postcheck_defaults_to_http_port_80
test_cube_proxy_postcheck_follows_http_port
test_cube_proxy_postcheck_ignores_https_port
test_cube_proxy_postcheck_ignores_deprecated_host_port
test_cube_proxy_postcheck_prefers_http_over_deprecated_host_port
test_cube_proxy_postcheck_follows_grpc_port
test_cube_proxy_postcheck_fails_when_grpc_port_not_ready
test_postcheck_skips_when_external_host_set
test_webui_postcheck_skips_when_disabled
test_cube_runtime_images_prefer_local_cache
test_cube_egress_keeps_sys_admin_for_map_lookup
test_external_redis_sentinel_wiring
test_mask_external_dep_services_remove_then_mask
test_cubestor_release_and_runtime_wiring

test_ops_default_paused_ratio_wiring() {
  local install_sh="${ONE_CLICK_DIR}/install.sh"
  local start_sh="${ONE_CLICK_DIR}/scripts/systemd/cubeops-start.sh"
  local env_example="${ONE_CLICK_DIR}/env.example"
  assert_contains "${env_example}" 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO='
  assert_contains "${install_sh}" 'upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}"'
  assert_contains "${start_sh}" 'export CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO'
}

test_ops_default_paused_ratio_wiring

test_cubelet_config_staging_wiring() {
  local install_sh="${ONE_CLICK_DIR}/install.sh"
  local common_sh="${ONE_CLICK_DIR}/lib/common.sh"
  local env_example="${ONE_CLICK_DIR}/env.example"
  assert_not_contains "${env_example}" "CUBE_SANDBOX_DNS_SERVERS"
  assert_not_contains "${env_example}" "CUBE_SANDBOX_OPERATOR_ALLOW_OUT"
  assert_not_contains "${install_sh}" "CUBE_SANDBOX_DNS_SERVERS"
  assert_not_contains "${install_sh}" "CUBE_SANDBOX_OPERATOR_ALLOW_OUT"
  assert_not_contains "${common_sh}" "CUBE_SANDBOX_DNS_SERVERS"
  assert_not_contains "${common_sh}" "CUBE_SANDBOX_OPERATOR_ALLOW_OUT"
  assert_not_contains "${common_sh}" "--inherit-dns-and-allow"
  assert_contains "${install_sh}" 'stage_cubelet_config "${INSTALL_MODE}" "${INSTALL_PREFIX}" "${PKG_ROOT}"'
}

# The config package tests exercise the real packaged YAML. Here verify that
# one-click passes --installed only on upgrade (when an existing conf.yaml is
# present), while install resets to the packaged defaults.
test_cubelet_config_staging() (
  local package="${TMP_DIR}/gep-pkg" old="${TMP_DIR}/gep-old"
  local config=Cubelet/dynamicconf/conf.yaml
  mkdir -p "${package}/Cubelet/bin" "${old}/Cubelet/dynamicconf"
  printf 'common:\n  global_egress_policy:\n    deny_enabled: true\n' > "${old}/${config}"
  cat > "${package}/Cubelet/bin/cubecli" <<'EOF'
#!/usr/bin/env bash
set -eu
[[ "$1 $2" == "config stage" && "$3" == "--staged=${EXPECTED_STAGE}" ]] || exit 1
shift 3
case "$#" in
  0) [[ "${EXPECT_INSTALLED}" == "0" ]] || exit 1 ;;
  1) [[ "${EXPECT_INSTALLED}" == "1" && "$1" == "--installed=${EXPECTED_OLD}" ]] || exit 1 ;;
  *) exit 1 ;;
esac
EOF
  chmod -x "${package}/Cubelet/bin/cubecli"
  export EXPECTED_STAGE="${package}/${config}" EXPECTED_OLD="${old}/${config}"

  EXPECT_INSTALLED=0 stage_cubelet_config install "${TMP_DIR}/new" "${package}"
  EXPECT_INSTALLED=0 stage_cubelet_config install "${old}" "${package}"
  EXPECT_INSTALLED=0 stage_cubelet_config upgrade "${TMP_DIR}/new" "${package}"
  EXPECT_INSTALLED=1 stage_cubelet_config upgrade "${old}" "${package}"

  if EXPECT_INSTALLED=1 stage_cubelet_config install "${old}" "${package}"; then
    fail "cubecli failure did not propagate"
  fi

  local backup
  backup="$(backup_before_upgrade "${old}")"
  assert_contains "${backup}/${config}" "deny_enabled: true"
)

test_cube_proxy_default_image_and_capability_check() (
  local proxy="${ONE_CLICK_DIR}/scripts/one-click/up-cube-proxy.sh"
  local install_sh="${ONE_CLICK_DIR}/install.sh"
  local bump_sh="${ONE_CLICK_DIR}/../../scripts/bump-image.sh"

  assert_contains "${proxy}" 'CUBE_PROXY_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-proxy:'
  assert_contains "${proxy}" 'CUBE_PROXY_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cube-proxy:'
  assert_contains "${proxy}" 'elif [[ "${MIRROR:-}" == "cn" ]]; then'
  assert_contains "${proxy}" 'verify_cube_proxy_master_wake_support "${CUBE_PROXY_IMAGE}"'
  assert_contains "${proxy}" 'master_wake.inc'
  assert_not_contains "${proxy}" 'CUBE_PROXY_IMAGE="${CUBE_SANDBOX_CUBE_PROXY_IMAGE:?'
  assert_not_contains "${install_sh}" 'set CUBE_SANDBOX_CUBE_PROXY_IMAGE to a matching Master-wake capable Proxy image'
  assert_contains "${install_sh}" 'remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_CUBE_PROXY_IMAGE"'
  assert_contains "${bump_sh}" 'deploy/one-click/scripts/one-click/up-cube-proxy.sh'

  local fn_src
  fn_src="$(sed -n '/^verify_cube_proxy_master_wake_support() {/,/^}/p' "${proxy}")"
  [[ -n "${fn_src}" ]] || fail "verify_cube_proxy_master_wake_support not found in ${proxy}"
  eval "${fn_src}"
  die() { printf '[die] %s\n' "$*" >&2; exit 42; }
  docker() {
    [[ "$1" == "run" && "$2" == "--rm" && "$3" == "--entrypoint" && "$4" == "test" ]] || return 2
    [[ "$6" == "-f" && "$7" == "/usr/local/openresty/nginx/conf/includes/master_wake.inc" ]] || return 2
    [[ "${FAKE_HAS_MASTER_WAKE}" == "1" ]]
  }
  FAKE_HAS_MASTER_WAKE=1 verify_cube_proxy_master_wake_support "cube-proxy:good"
  local err="${TMP_DIR}/proxy-cap.err"
  if ( FAKE_HAS_MASTER_WAKE=0 verify_cube_proxy_master_wake_support "cube-proxy:old" ) 2>"${err}"; then
    fail "verify_cube_proxy_master_wake_support must reject incompatible image"
  fi
  assert_contains "${err}" "cube-proxy image cube-proxy:old is incompatible"
)

test_cubelet_config_staging_wiring
test_cubelet_config_staging
test_cube_proxy_default_image_and_capability_check

echo "runtime file safety tests OK"
