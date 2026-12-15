#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the installer desired-state mechanism (ONE_CLICK_TOGGLE_KEYS,
# snapshot_one_click_toggles, apply_one_click_toggles) in lib/common.sh.
# These on/off switches and selectors must preserve this-run intent (process
# environment or bundle .env, except copied template defaults for protected
# keys) across the upgrade env merge. The storage log keys
# (ONE_CLICK_RCOW_LOG_KEYS) follow the same rule.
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

# Assert that every entry in "$@" is present in ONE_CLICK_TOGGLE_KEYS, in
# order, with no extras — removing a key here silently resurrects the
# "cannot flip back to default on upgrade" bug for that key.
assert_toggle_keys() {
  local expected="${*}"
  local actual
  actual="${ONE_CLICK_TOGGLE_KEYS[*]}"
  [[ "${actual}" == "${expected}" ]] \
    || fail "expected ONE_CLICK_TOGGLE_KEYS='${expected}', got '${actual}'"
}

# Reset the toggle variables so leftovers from a previous scenario cannot
# leak into the next snapshot as process-env intent.
reset_toggle_vars() {
  unset \
    CUBE_SANDBOX_CUBE_PROXY_IMAGE \
    ONE_CLICK_ENABLE_S3LVOL \
    ONE_CLICK_ENABLE_JFS \
    ONE_CLICK_ENABLE_CUBESTOR \
    ONE_CLICK_ENABLE_OBSERVABILITY \
    CUBE_LOGS_BACKEND \
    CUBE_SANDBOX_MINIO_ENABLED \
    CUBE_PVM_ENABLE \
    OTEL_EXPORTER_OTLP_ENDPOINT \
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT \
    CUBE_API_ALLOW_GET_HOST_PORT \
    CUBE_PROXY_OTEL_ENDPOINT \
    CUBE_PROXY_OTEL_SERVICE_NAME \
    CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS \
    CUBE_PROXY_OTEL_TIMEOUT_MS \
    CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED \
    CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT \
    CUBE_S3_ADDRESSING_STYLE \
    CUBE_OPS_S3_ADDRESSING_STYLE
}

# Simulate what install.sh does around the upgrade merge for the toggle keys:
# snapshot presence/process intent, source the .env (stacked as install.sh does),
# capture the shell-interpreted dotenv values, let the merged old-runtime value
# clobber the variables (as `load_env_file "${MERGED_ENV}"` would), then re-apply.
run_toggle_roundtrip() {
  local dotenv="$1"
  snapshot_one_click_toggles "${dotenv}"
  if [[ -f "${dotenv}" ]]; then
    load_env_file "${dotenv}"
    capture_one_click_toggle_dotenv_values
  fi
  CUBE_SANDBOX_CUBE_PROXY_IMAGE="${MERGED_PROXY_IMAGE:-}"
  ONE_CLICK_ENABLE_S3LVOL="${MERGED_S3LVOL:-}"
  ONE_CLICK_ENABLE_CUBESTOR="${MERGED_STOR:-}"
  ONE_CLICK_ENABLE_OBSERVABILITY="${MERGED_OBSERVABILITY:-}"
  CUBE_LOGS_BACKEND="${MERGED_LOGS_BACKEND:-}"
  CUBE_SANDBOX_MINIO_ENABLED="${MERGED_MINIO:-}"
  CUBE_PVM_ENABLE="${MERGED_PVM:-}"
  OTEL_EXPORTER_OTLP_ENDPOINT="${MERGED_OTEL:-}"
  OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${MERGED_TRACES_OTEL:-}"
  CUBE_API_ALLOW_GET_HOST_PORT="${MERGED_ALLOW_GET_HOST_PORT:-}"
  CUBE_PROXY_OTEL_ENDPOINT="${MERGED_PROXY_OTEL:-}"
  CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED=false
  CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT=
  apply_one_click_toggles 2>/dev/null
}

test_toggle_keys_registry() {
  assert_toggle_keys \
    CUBE_SANDBOX_CUBE_PROXY_IMAGE \
    ONE_CLICK_ENABLE_S3LVOL \
    ONE_CLICK_ENABLE_JFS \
    ONE_CLICK_ENABLE_CUBESTOR \
    ONE_CLICK_ENABLE_OBSERVABILITY \
    CUBE_LOGS_BACKEND \
    CUBE_SANDBOX_MINIO_ENABLED \
    CUBE_PVM_ENABLE \
    OTEL_EXPORTER_OTLP_ENDPOINT \
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT \
    CUBE_API_ALLOW_GET_HOST_PORT \
    CUBE_PROXY_OTEL_ENDPOINT \
    CUBE_PROXY_OTEL_SERVICE_NAME \
    CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS \
    CUBE_PROXY_OTEL_TIMEOUT_MS \
    CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED \
    CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT \
    CUBE_S3_ADDRESSING_STYLE \
    CUBE_OPS_S3_ADDRESSING_STYLE
}

test_global_egress_inputs() {
  reset_toggle_vars
  CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED=true
  CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT=10.0.0.0/8
  printf "CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT='[]'\n" > "${TMP_DIR}/egress.env"
  run_toggle_roundtrip "${TMP_DIR}/egress.env"
  [[ "${CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED}" == true ]] || fail "lost process deny switch"
  [[ "${CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT}" == '[]' ]] || fail "lost explicit empty deny list"
}
test_global_egress_inputs

# Some toggles still accept their template default as explicit intent. The
# observability default is protected so a copied template cannot disable it.
test_dotenv_default_value_is_explicit() {
  local dotenv="${TMP_DIR}/dotenv1.env"
  cat > "${dotenv}" <<'EOF'
ONE_CLICK_ENABLE_S3LVOL=0
ONE_CLICK_ENABLE_OBSERVABILITY=0
CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_PVM_ENABLE=1
EOF
  reset_toggle_vars
  MERGED_S3LVOL=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=1
  MERGED_PVM=0
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_S3LVOL}" == "0" ]] \
    || fail "expected .env ONE_CLICK_ENABLE_S3LVOL=0 to disable the runtime 1"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "1" ]] \
    || fail "copied observability default must not disable the runtime 1"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "0" ]] \
    || fail "expected .env CUBE_SANDBOX_MINIO_ENABLED=0 to disable the runtime 1"
  [[ "${CUBE_PVM_ENABLE}" == "1" ]] \
    || fail "expected .env CUBE_PVM_ENABLE=1 to win over the runtime 0"
}

# `VAR=x ./install.sh`: process-environment intent survives the merge even
# without any .env.
test_process_env_is_explicit() {
  local dotenv="${TMP_DIR}/absent.env"
  reset_toggle_vars
  ONE_CLICK_ENABLE_S3LVOL=0
  ONE_CLICK_ENABLE_OBSERVABILITY=0
  CUBE_SANDBOX_MINIO_ENABLED=0
  MERGED_S3LVOL=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=1
  MERGED_PVM=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_S3LVOL}" == "0" ]] \
    || fail "expected process-env ONE_CLICK_ENABLE_S3LVOL=0 to disable the runtime 1"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "0" ]] \
    || fail "expected process-env ONE_CLICK_ENABLE_OBSERVABILITY=0 to disable the runtime 1"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "0" ]] \
    || fail "expected process-env CUBE_SANDBOX_MINIO_ENABLED=0 to disable the runtime 1"
  [[ "${CUBE_PVM_ENABLE}" == "1" ]] \
    || fail "expected untouched CUBE_PVM_ENABLE to keep the merged value 1"
}

# Both channels set: .env wins, mirroring the toggle channel order
# (.env file > process environment > defaults).
test_dotenv_beats_process_env() {
  local dotenv="${TMP_DIR}/dotenv2.env"
  cat > "${dotenv}" <<'EOF'
ONE_CLICK_ENABLE_S3LVOL=1
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_SANDBOX_MINIO_ENABLED=1
EOF
  reset_toggle_vars
  ONE_CLICK_ENABLE_S3LVOL=0
  ONE_CLICK_ENABLE_OBSERVABILITY=0
  CUBE_SANDBOX_MINIO_ENABLED=0
  MERGED_S3LVOL=0
  MERGED_OBSERVABILITY=0
  MERGED_MINIO=0
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_S3LVOL}" == "1" ]] \
    || fail "expected .env ONE_CLICK_ENABLE_S3LVOL=1 to beat the process-env 0"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "1" ]] \
    || fail "expected .env ONE_CLICK_ENABLE_OBSERVABILITY=1 to beat the process-env 0"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "0" ]] \
    || fail "template-default MinIO must not override explicit process-env 0"
}

# No intent anywhere: the merged (old runtime) value is left untouched.
test_no_intent_keeps_merged_value() {
  local dotenv="${TMP_DIR}/dotenv3.env"
  echo "CUBE_SANDBOX_MYSQL_PORT=3307" > "${dotenv}"
  reset_toggle_vars
  MERGED_S3LVOL=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=0
  MERGED_PVM=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_S3LVOL}" == "1" ]] \
    || fail "expected no-intent run to keep the merged ONE_CLICK_ENABLE_S3LVOL=1"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "1" ]] \
    || fail "expected no-intent run to keep the merged ONE_CLICK_ENABLE_OBSERVABILITY=1"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "0" ]] \
    || fail "expected no-intent run to keep the merged CUBE_SANDBOX_MINIO_ENABLED=0"
  [[ "${CUBE_PVM_ENABLE}" == "1" ]] \
    || fail "expected no-intent run to keep the merged CUBE_PVM_ENABLE=1"
}

# A commented-out or absent key in .env is not intent: the snapshot must key
# off an active KEY= line, not a template comment.
test_commented_dotenv_line_is_not_intent() {
  local dotenv="${TMP_DIR}/dotenv4.env"
  cat > "${dotenv}" <<'EOF'
# ONE_CLICK_ENABLE_S3LVOL=0
# ONE_CLICK_ENABLE_OBSERVABILITY=0
# CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_PVM_ENABLE=0
EOF
  reset_toggle_vars
  MERGED_S3LVOL=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=1
  MERGED_PVM=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_S3LVOL}" == "1" ]] \
    || fail "commented .env line must not count as intent"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "1" ]] \
    || fail "commented observability .env line must not count as intent"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "1" ]] \
    || fail "commented MinIO .env line must not count as intent"
  [[ "${CUBE_PVM_ENABLE}" == "0" ]] \
    || fail "active .env CUBE_PVM_ENABLE=0 must count as intent"
}

test_logs_backend_can_switch_back_to_default() {
  local dotenv="${TMP_DIR}/logs-backend.env"
  cat > "${dotenv}" <<'EOF'
CUBE_LOGS_BACKEND=loki
EOF
  reset_toggle_vars
  CUBE_LOGS_BACKEND=loki
  MERGED_LOGS_BACKEND=elasticsearch
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_LOGS_BACKEND}" == "loki" ]] \
    || fail "expected explicit process-env Loki selection to replace the merged Elasticsearch backend"
}

test_legacy_es_endpoint_beats_new_template_default() {
  local resolved
  resolved="$(resolve_one_click_logs_backend_selection \
    loki http://127.0.0.1:9200 0 0)"
  [[ "${resolved}" == "elasticsearch" ]] \
    || fail "expected a legacy ES endpoint to beat the newly introduced Loki template default"

  resolved="$(resolve_one_click_logs_backend_selection \
    loki http://127.0.0.1:9200 0 1)"
  [[ "${resolved}" == "loki" ]] \
    || fail "expected an explicit Loki selection to beat the legacy ES endpoint"
}

test_observability_intent_rotates_and_clears_values() {
  local dotenv="${TMP_DIR}/observability-intent.env"
  cat > "${dotenv}" <<'EOF'
CUBE_LOGS_ES_ENDPOINT=https://new-es.example:9200
CUBE_LOGS_ES_PASSWORD='new password'
CUBE_LOKI_RETENTION_PERIOD=
EOF
  unset CUBE_LOGS_ES_ENDPOINT CUBE_LOGS_ES_PASSWORD CUBE_LOKI_RETENTION_PERIOD
  snapshot_one_click_observability_intent "${dotenv}"
  load_env_file "${dotenv}" >/dev/null 2>&1
  capture_one_click_observability_dotenv_values

  CUBE_LOGS_ES_ENDPOINT=http://old-es:9200
  CUBE_LOGS_ES_PASSWORD=old-password
  CUBE_LOKI_RETENTION_PERIOD=30d
  apply_one_click_observability_intent

  [[ "${CUBE_LOGS_ES_ENDPOINT}" == "https://new-es.example:9200" ]] \
    || fail "expected this-run Elasticsearch endpoint to replace the merged runtime value"
  [[ "${CUBE_LOGS_ES_PASSWORD}" == "new password" ]] \
    || fail "expected quoted this-run password to be shell-interpreted and preserved"
  [[ -z "${CUBE_LOKI_RETENTION_PERIOD}" ]] \
    || fail "expected an explicit empty value to clear merged retention"
  one_click_observability_intent_declared CUBE_LOKI_RETENTION_PERIOD \
    || fail "expected an empty observability value to remain declared intent"
}

test_copied_template_preserves_external_backends() {
  local dotenv="${TMP_DIR}/copied.env" old="${TMP_DIR}/old.env"
  local out="${TMP_DIR}/merged.env" diff="${TMP_DIR}/merged.diff"
  cp "${ONE_CLICK_DIR}/env.example" "${dotenv}"
  cat > "${old}" <<'EOF'
CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_S3_ENDPOINT=https://external-s3.example
CUBE_S3_BUCKET=existing-bucket
CUBE_LOGS_BACKEND=elasticsearch
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_LOGS_ES_ENDPOINT=https://external-es.example:9200
CUBE_LOGS_ES_INDEX=existing-logs
CUBE_LOGS_ES_USER=existing-user
CUBE_LOGS_ES_PASSWORD=existing-password
EOF
  reset_toggle_vars
  unset CUBE_LOGS_ES_ENDPOINT CUBE_LOGS_ES_INDEX CUBE_LOGS_ES_USER CUBE_LOGS_ES_PASSWORD
  snapshot_one_click_toggles "${dotenv}"
  snapshot_one_click_observability_intent "${dotenv}"
  load_env_file "${dotenv}" >/dev/null 2>&1
  capture_one_click_observability_dotenv_values
  merge_env_three_way "${ONE_CLICK_DIR}/env.example" "${old}" "" "${dotenv}" "${out}" "${diff}" 2>/dev/null
  load_env_file "${out}" >/dev/null 2>&1
  apply_one_click_toggles 2>/dev/null
  apply_one_click_observability_intent
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "0" ]] || fail "copied template re-enabled MinIO"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "1" ]] || fail "copied template disabled observability"
  [[ -z "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_OBSERVABILITY]+x}" ]] || fail "copied observability default counted as explicit"
  [[ "${CUBE_S3_ENDPOINT}" == "https://external-s3.example" ]] || fail "external S3 endpoint changed"
  [[ "${CUBE_LOGS_BACKEND}" == "elasticsearch" ]] || fail "copied template switched ES to Loki"
  [[ "${CUBE_LOGS_ES_ENDPOINT}" == "https://external-es.example:9200" ]] || fail "ES endpoint changed"
  [[ "${CUBE_LOGS_ES_INDEX}" == "existing-logs" && "${CUBE_LOGS_ES_USER}" == "existing-user" && "${CUBE_LOGS_ES_PASSWORD}" == "existing-password" ]] || fail "ES index or credentials changed"
  [[ -z "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[CUBE_LOGS_BACKEND]+x}" ]] || fail "copied Loki default counted as explicit"
  [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "0" ]] || fail "v0.8 runtime without ONE_CLICK_ENABLE_CUBESTOR must stay off (got '${ONE_CLICK_ENABLE_CUBESTOR}')"
  [[ -z "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]+x}" ]] || fail "copied Cubestor default counted as explicit"

  reset_toggle_vars
  CUBE_SANDBOX_MINIO_ENABLED=1
  CUBE_LOGS_BACKEND=loki
  ONE_CLICK_ENABLE_OBSERVABILITY=0
  MERGED_MINIO=0
  MERGED_LOGS_BACKEND=elasticsearch
  MERGED_OBSERVABILITY=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "1" && "${CUBE_LOGS_BACKEND}" == "loki" ]] || fail "explicit process defaults must still work"
  [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "0" ]] || fail "explicit process default must still disable observability"

  printf 'CUBE_SANDBOX_MINIO_ENABLED=0\nCUBE_LOGS_BACKEND=elasticsearch\n' > "${dotenv}"
  reset_toggle_vars
  CUBE_SANDBOX_MINIO_ENABLED=1
  CUBE_LOGS_BACKEND=loki
  MERGED_MINIO=1
  MERGED_LOGS_BACKEND=loki
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "0" && "${CUBE_LOGS_BACKEND}" == "elasticsearch" ]] || fail "non-default dotenv must override process environment"
}

# An explicit empty .env endpoint CLEARS a previously set value on upgrade.
test_otel_endpoint_can_be_cleared_on_upgrade() {
  local dotenv="${TMP_DIR}/dotenv5.env"
  echo "OTEL_EXPORTER_OTLP_ENDPOINT=" > "${dotenv}"
  reset_toggle_vars
  MERGED_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ -z "${OTEL_EXPORTER_OTLP_ENDPOINT}" ]] \
    || fail "empty .env OTEL endpoint must clear the merged value"
}

# A non-empty .env endpoint wins over the merged (old runtime) value.
test_otel_endpoint_dotenv_value_wins() {
  local dotenv="${TMP_DIR}/dotenv6.env"
  echo "OTEL_EXPORTER_OTLP_ENDPOINT=http://10.0.0.9:4317" > "${dotenv}"
  reset_toggle_vars
  MERGED_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_EXPORTER_OTLP_ENDPOINT}" == "http://10.0.0.9:4317" ]] \
    || fail "expected .env OTEL endpoint to win over the merged value"
}

# `OTEL_EXPORTER_OTLP_ENDPOINT=x ./install.sh` intent survives with no .env.
test_otel_endpoint_process_env_is_explicit() {
  local dotenv="${TMP_DIR}/absent-otel.env"
  reset_toggle_vars
  OTEL_EXPORTER_OTLP_ENDPOINT="http://10.0.0.9:4317"
  MERGED_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_EXPORTER_OTLP_ENDPOINT}" == "http://10.0.0.9:4317" ]] \
    || fail "expected process-env OTEL endpoint to win over the merged value"
}

# No endpoint intent anywhere: the merged (old runtime) value is preserved.
test_otel_endpoint_absent_key_keeps_merged_value() {
  local dotenv="${TMP_DIR}/dotenv7.env"
  echo "CUBE_SANDBOX_MYSQL_PORT=3307" > "${dotenv}"
  reset_toggle_vars
  MERGED_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_EXPORTER_OTLP_ENDPOINT}" == "http://10.0.0.5:4317" ]] \
    || fail "expected no-intent run to keep the merged OTEL endpoint"
}

# A quoted .env endpoint is stored unquoted (load_env_file strips one quote layer).
test_otel_endpoint_quoted_dotenv_is_unquoted() {
  local dotenv="${TMP_DIR}/dotenv8.env"
  echo 'OTEL_EXPORTER_OTLP_ENDPOINT="http://10.0.0.9:4317"' > "${dotenv}"
  reset_toggle_vars
  MERGED_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_EXPORTER_OTLP_ENDPOINT}" == "http://10.0.0.9:4317" ]] \
    || fail "expected quoted .env OTEL endpoint to round-trip unquoted"
}

# A quoted .env endpoint containing a variable expansion must be shell-interpreted
# by source, not stored as raw RHS text: the ".env parsing" must expand ${HOST}.
test_otel_endpoint_quoted_variable_expansion() {
  local dotenv="${TMP_DIR}/dotenv9.env"
  cat > "${dotenv}" <<'EOF'
OTEL_HOST=10.0.0.9
OTEL_EXPORTER_OTLP_ENDPOINT="http://${OTEL_HOST}:4317"
EOF
  reset_toggle_vars
  MERGED_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_EXPORTER_OTLP_ENDPOINT}" == "http://10.0.0.9:4317" ]] \
    || fail "expected quoted .env OTEL endpoint to expand its variable reference"
}

# The traces-specific endpoint is also persisted across upgrades; clearing it
# must override an older value so the generic endpoint can be used again.
test_traces_endpoint_can_be_cleared_on_upgrade() {
  local dotenv="${TMP_DIR}/traces.env"
  echo "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=" > "${dotenv}"
  reset_toggle_vars
  MERGED_TRACES_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ -z "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT}" ]] \
    || fail "empty traces endpoint must clear the merged value"
}

test_traces_endpoint_dotenv_value_wins() {
  local dotenv="${TMP_DIR}/traces-value.env"
  echo "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://10.0.0.9:4317" > "${dotenv}"
  reset_toggle_vars
  MERGED_TRACES_OTEL="http://10.0.0.5:4317"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT}" == "http://10.0.0.9:4317" ]] \
    || fail "traces endpoint in .env must win over the merged value"
}

reset_rcow_log_vars() {
  unset RCOW_LOG_DIR RCOW_LOG RCOW_LOG_ARCHIVE_DIR RCOW_LOG_RESERVE_BYTES \
    RCOW_LOG_RESTART_RETAIN
}

# Same order as install.sh: snapshot, source .env, capture, optionally source
# the upgrade merge output, then apply.
run_rcow_log_roundtrip() {
  local dotenv="$1" old="${2:-}"
  local out="${TMP_DIR}/rcow-merged.env" diff="${TMP_DIR}/rcow-merged.diff"
  snapshot_one_click_rcow_log_intent "${dotenv}"
  load_env_file "${dotenv}" >/dev/null 2>&1
  capture_one_click_rcow_log_dotenv_values
  if [[ -n "${old}" ]]; then
    merge_env_three_way "${ONE_CLICK_DIR}/env.example" "${old}" "" "${dotenv}" \
      "${out}" "${diff}" 2>/dev/null
    load_env_file "${out}" >/dev/null 2>&1
  fi
  apply_one_click_rcow_log_intent
}

test_rcow_log_keys_registry() {
  [[ "${ONE_CLICK_RCOW_LOG_KEYS[*]}" == "RCOW_LOG_DIR RCOW_LOG RCOW_LOG_ARCHIVE_DIR RCOW_LOG_RESERVE_BYTES RCOW_LOG_RESTART_RETAIN" ]] \
    || fail "unexpected ONE_CLICK_RCOW_LOG_KEYS='${ONE_CLICK_RCOW_LOG_KEYS[*]}'"
}

# `cp env.example .env; RCOW_LOG=/x ./install.sh`: the copied empty or default
# values must not clobber the command-line values, including an explicit empty
# RCOW_LOG_RESTART_RETAIN (keep every restart archive).
test_rcow_log_copied_template_keeps_process_env() {
  local dotenv="${TMP_DIR}/rcow-copied.env"
  cp "${ONE_CLICK_DIR}/env.example" "${dotenv}"
  reset_rcow_log_vars
  export RCOW_LOG=/x/override.log RCOW_LOG_RESTART_RETAIN=
  run_rcow_log_roundtrip "${dotenv}"
  [[ "${RCOW_LOG}" == "/x/override.log" ]] \
    || fail "copied template cleared process-env RCOW_LOG (got '${RCOW_LOG}')"
  [[ -n "${RCOW_LOG_RESTART_RETAIN+x}" && -z "${RCOW_LOG_RESTART_RETAIN}" ]] \
    || fail "copied template replaced explicit empty RCOW_LOG_RESTART_RETAIN with '${RCOW_LOG_RESTART_RETAIN-unset}'"
  [[ -z "${RCOW_LOG_DIR}" ]] || fail "untouched RCOW_LOG_DIR changed"
  [[ "$(bash -c 'printf %s "${RCOW_LOG-unset}"')" == "/x/override.log" ]] \
    || fail "RCOW_LOG must stay exported for install-logrotate.sh"
}

# Upgrade with a copied .env: the previous runtime value survives, and a
# process-env value still wins over it.
test_rcow_log_upgrade_keeps_runtime_and_process_env() {
  local dotenv="${TMP_DIR}/rcow-upgrade.env" old="${TMP_DIR}/rcow-old.env"
  cp "${ONE_CLICK_DIR}/env.example" "${dotenv}"
  printf 'RCOW_LOG=/old/s3lvol_tgt.log\nRCOW_LOG_RESTART_RETAIN=3\n' > "${old}"

  reset_rcow_log_vars
  run_rcow_log_roundtrip "${dotenv}" "${old}"
  [[ "${RCOW_LOG}" == "/old/s3lvol_tgt.log" && "${RCOW_LOG_RESTART_RETAIN}" == "3" ]] \
    || fail "upgrade with a copied .env lost runtime values (RCOW_LOG='${RCOW_LOG}', RETAIN='${RCOW_LOG_RESTART_RETAIN}')"

  reset_rcow_log_vars
  export RCOW_LOG=/x/override.log
  run_rcow_log_roundtrip "${dotenv}" "${old}"
  [[ "${RCOW_LOG}" == "/x/override.log" ]] \
    || fail "upgrade merge clobbered process-env RCOW_LOG (got '${RCOW_LOG}')"
  [[ "${RCOW_LOG_RESTART_RETAIN}" == "3" ]] \
    || fail "upgrade lost runtime RCOW_LOG_RESTART_RETAIN (got '${RCOW_LOG_RESTART_RETAIN}')"
}

# A non-default .env value is intent and beats the process environment; a
# .env value equal to the template default is not.
test_rcow_log_non_default_dotenv_beats_process_env() {
  local dotenv="${TMP_DIR}/rcow-explicit.env"
  printf 'RCOW_LOG="/dotenv/s3lvol_tgt.log"\nRCOW_LOG_RESTART_RETAIN=8\n' > "${dotenv}"
  reset_rcow_log_vars
  export RCOW_LOG=/x/override.log RCOW_LOG_RESTART_RETAIN=2
  run_rcow_log_roundtrip "${dotenv}"
  [[ "${RCOW_LOG}" == "/dotenv/s3lvol_tgt.log" ]] \
    || fail "non-default .env RCOW_LOG must win (got '${RCOW_LOG}')"
  [[ "${RCOW_LOG_RESTART_RETAIN}" == "2" ]] \
    || fail "template-default .env RETAIN must not beat process env (got '${RCOW_LOG_RESTART_RETAIN}')"
  reset_rcow_log_vars
}

# Host-port endpoint lookup is a security-motivated switch: writing the
# template default (false) back into .env must turn an enabled runtime off,
# and a run without intent must keep whatever the runtime had.
test_allow_get_host_port_can_be_turned_off_on_upgrade() {
  local dotenv="${TMP_DIR}/allow-host-port-off.env"
  echo "CUBE_API_ALLOW_GET_HOST_PORT=false" > "${dotenv}"
  reset_toggle_vars
  MERGED_ALLOW_GET_HOST_PORT=true
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_API_ALLOW_GET_HOST_PORT}" == "false" ]] \
    || fail "expected .env CUBE_API_ALLOW_GET_HOST_PORT=false to disable the runtime true (got '${CUBE_API_ALLOW_GET_HOST_PORT}')"

  dotenv="${TMP_DIR}/allow-host-port-absent.env"
  echo "CUBE_SANDBOX_MYSQL_PORT=3307" > "${dotenv}"
  reset_toggle_vars
  MERGED_ALLOW_GET_HOST_PORT=true
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_API_ALLOW_GET_HOST_PORT}" == "true" ]] \
    || fail "expected no-intent run to keep the merged CUBE_API_ALLOW_GET_HOST_PORT=true"

  reset_toggle_vars
  CUBE_API_ALLOW_GET_HOST_PORT=false
  MERGED_ALLOW_GET_HOST_PORT=true
  run_toggle_roundtrip "${TMP_DIR}/absent.env"
  [[ "${CUBE_API_ALLOW_GET_HOST_PORT}" == "false" ]] \
    || fail "expected process-env CUBE_API_ALLOW_GET_HOST_PORT=false to disable the runtime true"
  unset MERGED_ALLOW_GET_HOST_PORT
  reset_toggle_vars
}

# `cp env.example .env` on upgrade carries only a commented default, so it is
# not intent and must keep an enabled runtime enabled.
test_copied_template_keeps_allow_get_host_port() {
  local dotenv="${TMP_DIR}/allow-host-port-template.env"
  cp "${ONE_CLICK_DIR}/env.example" "${dotenv}"
  reset_toggle_vars
  MERGED_ALLOW_GET_HOST_PORT=true
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_API_ALLOW_GET_HOST_PORT}" == "true" ]] \
    || fail "copied template disabled CUBE_API_ALLOW_GET_HOST_PORT (got '${CUBE_API_ALLOW_GET_HOST_PORT}')"
  unset MERGED_ALLOW_GET_HOST_PORT
  reset_toggle_vars
}

test_proxy_trace_endpoint_upgrade() {
  local dotenv="${TMP_DIR}/proxy-trace.env"
  local configured
  for configured in 'http://first.example:4318/v1/traces' 'http://second.example:4318/v1/traces' ''; do
    reset_toggle_vars
    printf 'CUBE_PROXY_OTEL_ENDPOINT=%s\n' "${configured}" > "${dotenv}"
    run_toggle_roundtrip "${dotenv}"
    [[ "${CUBE_PROXY_OTEL_ENDPOINT}" == "${configured}" ]] \
      || fail "explicit CubeProxy endpoint must win after upgrade"
    MERGED_PROXY_OTEL="${configured}"
  done

  reset_toggle_vars
  MERGED_PROXY_OTEL='http://retained.example:4318/v1/traces'
  printf '# no trace settings supplied\n' > "${dotenv}"
  run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_PROXY_OTEL_ENDPOINT}" == "${MERGED_PROXY_OTEL}" ]] \
    || fail "omitting the CubeProxy endpoint must preserve the installed value"
  reset_toggle_vars
}

test_cubestor_process_env_turns_legacy_off_on() {
  local dotenv="${TMP_DIR}/cubestor-process.env"
  echo "CUBE_SANDBOX_MYSQL_PORT=3307" > "${dotenv}"
  reset_toggle_vars
  ONE_CLICK_ENABLE_CUBESTOR=1
  MERGED_STOR=0
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" ]] \
    || fail "process-env ONE_CLICK_ENABLE_CUBESTOR=1 must beat a merged 0"
  unset MERGED_STOR
  reset_toggle_vars
}

test_cubestor_dotenv_off_beats_merged_on() {
  local dotenv="${TMP_DIR}/cubestor-off.env"
  echo "ONE_CLICK_ENABLE_CUBESTOR=0" > "${dotenv}"
  reset_toggle_vars
  MERGED_STOR=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "0" ]] \
    || fail "non-default .env ONE_CLICK_ENABLE_CUBESTOR=0 must turn a merged 1 off"
  unset MERGED_STOR
  reset_toggle_vars
}

test_proxy_image_override() (
  local dotenv="${TMP_DIR}/proxy.env"
  reset_toggle_vars
  printf 'CUBE_SANDBOX_CUBE_PROXY_IMAGE=proxy:new\n' > "${dotenv}"
  MERGED_PROXY_IMAGE=proxy:old run_toggle_roundtrip "${dotenv}"
  [[ "${CUBE_SANDBOX_CUBE_PROXY_IMAGE}" == proxy:new ]] || fail 'lost explicit proxy image'
)

test_proxy_image_override
test_cubestor_process_env_turns_legacy_off_on
test_cubestor_dotenv_off_beats_merged_on
test_toggle_keys_registry
test_allow_get_host_port_can_be_turned_off_on_upgrade
test_copied_template_keeps_allow_get_host_port
test_proxy_trace_endpoint_upgrade
test_dotenv_default_value_is_explicit
test_process_env_is_explicit
test_dotenv_beats_process_env
test_no_intent_keeps_merged_value
test_commented_dotenv_line_is_not_intent
test_logs_backend_can_switch_back_to_default
test_legacy_es_endpoint_beats_new_template_default
test_observability_intent_rotates_and_clears_values
test_copied_template_preserves_external_backends
test_otel_endpoint_can_be_cleared_on_upgrade
test_otel_endpoint_dotenv_value_wins
test_otel_endpoint_process_env_is_explicit
test_otel_endpoint_absent_key_keeps_merged_value
test_otel_endpoint_quoted_dotenv_is_unquoted
test_otel_endpoint_quoted_variable_expansion
test_traces_endpoint_can_be_cleared_on_upgrade
test_traces_endpoint_dotenv_value_wins
test_rcow_log_keys_registry
test_rcow_log_copied_template_keeps_process_env
test_rcow_log_upgrade_keeps_runtime_and_process_env
test_rcow_log_non_default_dotenv_beats_process_env

test_ops_ratio_process_env_beats_merged_zero() {
  local dotenv="${TMP_DIR}/ops-ratio-empty.env"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=\n' > "${dotenv}"
  CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=1
  snapshot_one_click_ops_ratio_intent "${dotenv}"
  load_env_file "${dotenv}"
  capture_one_click_ops_ratio_dotenv_value
  # Simulate upgrade merge pinning legacy missing key to 0.
  CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=0
  apply_one_click_ops_ratio_intent
  [[ "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}" == "1" ]] \
    || fail "process-env CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=1 must beat merged 0 (got '${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}')"
  unset CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO
}

test_ops_ratio_dotenv_beats_process_env() {
  local dotenv="${TMP_DIR}/ops-ratio-explicit.env"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=0.8\n' > "${dotenv}"
  CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=1
  snapshot_one_click_ops_ratio_intent "${dotenv}"
  load_env_file "${dotenv}"
  capture_one_click_ops_ratio_dotenv_value
  CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=0
  apply_one_click_ops_ratio_intent
  [[ "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}" == "0.8" ]] \
    || fail "explicit .env CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=0.8 must beat process env (got '${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}')"
  unset CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO
}

test_ops_ratio_no_intent_keeps_merged_zero() {
  local dotenv="${TMP_DIR}/ops-ratio-default.env"
  printf 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=\n' > "${dotenv}"
  unset CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO || true
  snapshot_one_click_ops_ratio_intent "${dotenv}"
  load_env_file "${dotenv}"
  capture_one_click_ops_ratio_dotenv_value
  CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO=0
  apply_one_click_ops_ratio_intent
  [[ "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}" == "0" ]] \
    || fail "copied template default must keep merged 0 (got '${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}')"
  unset CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO
}

test_ops_ratio_process_env_beats_merged_zero
test_ops_ratio_dotenv_beats_process_env
test_ops_ratio_no_intent_keeps_merged_zero

echo "test_toggle_inputs: all tests passed"
