#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the installer desired-state mechanism (ONE_CLICK_TOGGLE_KEYS,
# snapshot_one_click_toggles, apply_one_click_toggles) in lib/common.sh.
# These on/off switches and selectors must preserve this-run intent (process
# environment or bundle .env, except copied template defaults for protected
# keys) across the upgrade env merge.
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
    ONE_CLICK_ENABLE_JFS \
    ONE_CLICK_ENABLE_CUBESTOR \
    ONE_CLICK_ENABLE_OBSERVABILITY \
    CUBE_LOGS_BACKEND \
    CUBE_SANDBOX_MINIO_ENABLED \
    CUBE_PVM_ENABLE \
    OTEL_EXPORTER_OTLP_ENDPOINT \
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT \
    OTEL_TRACES_SAMPLER \
    OTEL_TRACES_SAMPLER_ARG \
    CUBE_GUEST_TRACE \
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
  ONE_CLICK_ENABLE_JFS="${MERGED_JFS:-}"
  ONE_CLICK_ENABLE_CUBESTOR="${MERGED_STOR:-}"
  ONE_CLICK_ENABLE_OBSERVABILITY="${MERGED_OBSERVABILITY:-}"
  CUBE_LOGS_BACKEND="${MERGED_LOGS_BACKEND:-}"
  CUBE_SANDBOX_MINIO_ENABLED="${MERGED_MINIO:-}"
  CUBE_PVM_ENABLE="${MERGED_PVM:-}"
  OTEL_EXPORTER_OTLP_ENDPOINT="${MERGED_OTEL:-}"
  OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${MERGED_TRACES_OTEL:-}"
  OTEL_TRACES_SAMPLER="${MERGED_TRACES_SAMPLER:-}"
  OTEL_TRACES_SAMPLER_ARG="${MERGED_TRACES_SAMPLER_ARG:-}"
  CUBE_API_ALLOW_GET_HOST_PORT="${MERGED_ALLOW_GET_HOST_PORT:-}"
  CUBE_PROXY_OTEL_ENDPOINT="${MERGED_PROXY_OTEL:-}"
  CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED=false
  CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT=
  apply_one_click_toggles 2>/dev/null
}

test_toggle_keys_registry() {
  assert_toggle_keys \
    CUBE_SANDBOX_CUBE_PROXY_IMAGE \
    ONE_CLICK_ENABLE_JFS \
    ONE_CLICK_ENABLE_CUBESTOR \
    ONE_CLICK_ENABLE_OBSERVABILITY \
    CUBE_LOGS_BACKEND \
    CUBE_SANDBOX_MINIO_ENABLED \
    CUBE_PVM_ENABLE \
    OTEL_EXPORTER_OTLP_ENDPOINT \
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT \
    OTEL_TRACES_SAMPLER \
    OTEL_TRACES_SAMPLER_ARG \
    CUBE_GUEST_TRACE \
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
ONE_CLICK_ENABLE_JFS=0
ONE_CLICK_ENABLE_OBSERVABILITY=0
CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_PVM_ENABLE=1
EOF
  reset_toggle_vars
  MERGED_JFS=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=1
  MERGED_PVM=0
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_JFS}" == "0" ]] \
    || fail "expected .env ONE_CLICK_ENABLE_JFS=0 to disable the runtime 1"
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
  ONE_CLICK_ENABLE_JFS=0
  ONE_CLICK_ENABLE_OBSERVABILITY=0
  CUBE_SANDBOX_MINIO_ENABLED=0
  MERGED_JFS=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=1
  MERGED_PVM=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_JFS}" == "0" ]] \
    || fail "expected process-env ONE_CLICK_ENABLE_JFS=0 to disable the runtime 1"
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
ONE_CLICK_ENABLE_JFS=1
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_SANDBOX_MINIO_ENABLED=1
EOF
  reset_toggle_vars
  ONE_CLICK_ENABLE_JFS=0
  ONE_CLICK_ENABLE_OBSERVABILITY=0
  CUBE_SANDBOX_MINIO_ENABLED=0
  MERGED_JFS=0
  MERGED_OBSERVABILITY=0
  MERGED_MINIO=0
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_JFS}" == "1" ]] \
    || fail "expected .env ONE_CLICK_ENABLE_JFS=1 to beat the process-env 0"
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
  MERGED_JFS=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=0
  MERGED_PVM=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_JFS}" == "1" ]] \
    || fail "expected no-intent run to keep the merged ONE_CLICK_ENABLE_JFS=1"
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
# ONE_CLICK_ENABLE_JFS=0
# ONE_CLICK_ENABLE_OBSERVABILITY=0
# CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_PVM_ENABLE=0
EOF
  reset_toggle_vars
  MERGED_JFS=1
  MERGED_OBSERVABILITY=1
  MERGED_MINIO=1
  MERGED_PVM=1
  run_toggle_roundtrip "${dotenv}"
  [[ "${ONE_CLICK_ENABLE_JFS}" == "1" ]] \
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

test_traces_sampler_dotenv_value_and_clear() {
  local dotenv="${TMP_DIR}/traces-sampler.env"
  local MERGED_TRACES_SAMPLER="parentbased_traceidratio" MERGED_TRACES_SAMPLER_ARG="0.05"
  reset_toggle_vars
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_TRACES_SAMPLER}" == "parentbased_traceidratio" && "${OTEL_TRACES_SAMPLER_ARG}" == "0.05" ]] \
    || fail "omitting sampler keys must preserve installed values"

  cat > "${dotenv}" <<'EOF'
OTEL_TRACES_SAMPLER=parentbased_traceidratio
OTEL_TRACES_SAMPLER_ARG=0.1
EOF
  reset_toggle_vars
  MERGED_TRACES_SAMPLER="always_on"
  MERGED_TRACES_SAMPLER_ARG="1.0"
  run_toggle_roundtrip "${dotenv}"
  [[ "${OTEL_TRACES_SAMPLER}" == "parentbased_traceidratio" ]] \
    || fail "traces sampler in .env must win over the merged value"
  [[ "${OTEL_TRACES_SAMPLER_ARG}" == "0.1" ]] \
    || fail "traces sampler arg in .env must win over the merged value"

  cat > "${dotenv}" <<'EOF'
OTEL_TRACES_SAMPLER=
OTEL_TRACES_SAMPLER_ARG=
EOF
  reset_toggle_vars
  MERGED_TRACES_SAMPLER="parentbased_traceidratio"
  MERGED_TRACES_SAMPLER_ARG="0.1"
  run_toggle_roundtrip "${dotenv}"
  [[ -z "${OTEL_TRACES_SAMPLER}" && -z "${OTEL_TRACES_SAMPLER_ARG}" ]] \
    || fail "empty traces sampler keys must clear merged values on upgrade"
}

trace_env() {
  env -i PATH="${PATH}" bash -c '
    source "$1/lib/common.sh"
    shift
    export "$@"
    snapshot_one_click_observability_intent /nonexistent
    resolve_one_click_trace_env
    printf "%s|%s|%s|%s|%s|%s\n" \
      "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}" \
      "${CUBE_PROXY_OTEL_ENDPOINT:-}" \
      "${CUBE_GUEST_TRACE:-}" \
      "${CUBE_TRACES_MANAGED_ENDPOINT:-}" \
      "${CUBE_TRACES_MANAGED_PROXY_ENDPOINT:-}" \
      "${CUBE_TRACES_MANAGED_GUEST:-}"
  ' _ "${ONE_CLICK_DIR}" "$@"
}

# The switches track ownership via CUBE_TRACES_MANAGED_* so operator-owned
# endpoints (including loopback) and legacy CUBE_GUEST_TRACE=1 survive
# install/upgrade while installer-managed values clear when disabled.
test_trace_switches_map_to_component_env() {
  local managed="http://127.0.0.1:4317" proxy_managed="http://127.0.0.1:4318/v1/traces"
  local direct="http://10.0.0.9:4317" proxy_direct="http://10.0.0.9:4318/v1/traces"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1)" == "|||||" ]] || fail "tracing must default off"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=1)" == "${managed}|${proxy_managed}||1|1|" ]] \
    || fail "CUBE_TRACES_ENABLED=1 must export component and CubeProxy traces to the local Collector"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=true CUBE_TRACES_GUEST_ENABLED=1)" == "${managed}|${proxy_managed}|1|1|1|1" ]] \
    || fail "guest tracing must follow CUBE_TRACES_GUEST_ENABLED"
  if trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_GUEST_ENABLED=1 >/dev/null 2>&1; then
    fail "CUBE_TRACES_GUEST_ENABLED=1 without CUBE_TRACES_ENABLED=1 must be rejected"
  fi
  if trace_env ONE_CLICK_ENABLE_OBSERVABILITY=0 CUBE_TRACES_ENABLED=1 >/dev/null 2>&1; then
    fail "CUBE_TRACES_ENABLED=1 without ONE_CLICK_ENABLE_OBSERVABILITY=1 must be rejected"
  fi
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=0 CUBE_TRACES_ENABLED=0 CUBE_TRACES_MANAGED_ENDPOINT=1 CUBE_TRACES_MANAGED_PROXY_ENDPOINT=1 CUBE_TRACES_MANAGED_GUEST=1 OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${managed}" CUBE_PROXY_OTEL_ENDPOINT="${proxy_managed}" CUBE_GUEST_TRACE=1)" == "|||||" ]] \
    || fail "disabling tracing must clear installer-managed endpoints and guest flag"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=0 OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${managed}" CUBE_PROXY_OTEL_ENDPOINT="${proxy_managed}")" == "${managed}|${proxy_managed}||||" ]] \
    || fail "operator-owned loopback OTLP endpoints must not be erased"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=0 CUBE_GUEST_TRACE=1)" == "||1|||" ]] \
    || fail "legacy operator-provided CUBE_GUEST_TRACE=1 must survive upgrade"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 ONE_CLICK_OBSERVABILITY_ROLE=backend CUBE_TRACES_ENABLED=1)" == "|||||" ]] \
    || fail "a backend-only host has no Collector to export to"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=1 OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${direct}" CUBE_PROXY_OTEL_ENDPOINT="${proxy_direct}")" == "${direct}|${proxy_direct}||||" ]] \
    || fail "direct traces endpoints must be kept"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=1 OTEL_EXPORTER_OTLP_ENDPOINT="${direct}")" == "|${proxy_managed}|||1|" ]] \
    || fail "a direct generic endpoint must not be shadowed by the Collector address"
  [[ "$(trace_env CUBE_TRACES_ENABLED=0 OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="${direct}")" == "${direct}|||||" ]] \
    || fail "legacy direct export must keep working with the switch off"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=1 CUBE_TRACES_PROXY_ENABLED=0)" == "${managed}|||1||" ]] \
    || fail "CUBE_TRACES_PROXY_ENABLED=0 must opt CubeProxy out while keeping lifecycle tracing enabled"
  [[ "$(trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=1 CUBE_TRACES_PROXY_ENABLED=0 CUBE_PROXY_OTEL_ENDPOINT="http://10.0.0.9:4318/v1/traces")" == "${managed}|http://10.0.0.9:4318/v1/traces||1||" ]] \
    || fail "explicit CUBE_PROXY_OTEL_ENDPOINT must still win when CUBE_TRACES_PROXY_ENABLED=0"
  if trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=1 CUBE_TRACES_PROXY_ENABLED=yes >/dev/null 2>&1; then
    fail "non-boolean CUBE_TRACES_PROXY_ENABLED must be rejected"
  fi
  if trace_env ONE_CLICK_ENABLE_OBSERVABILITY=1 CUBE_TRACES_ENABLED=yes >/dev/null 2>&1; then
    fail "non-boolean CUBE_TRACES_ENABLED must be rejected"
  fi
  # Upgrade disabling parent switch must gracefully clear persisted child switches
  # when the child switch was inherited from .one-click.env rather than explicitly set.
  local inherited_off
  inherited_off="$(env -i PATH="${PATH}" bash -c '
    source "$1/lib/common.sh"
    declare -gA ONE_CLICK_OBS_DOTENV_PRESENT=()
    declare -gA ONE_CLICK_OBS_ENV_SNAPSHOT=()
    ONE_CLICK_ENABLE_OBSERVABILITY=0
    CUBE_TRACES_ENABLED=1
    CUBE_TRACES_GUEST_ENABLED=1
    CUBE_TRACES_MANAGED_ENDPOINT=1
    CUBE_TRACES_MANAGED_PROXY_ENDPOINT=1
    CUBE_TRACES_MANAGED_GUEST=1
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://127.0.0.1:4317"
    CUBE_PROXY_OTEL_ENDPOINT="http://127.0.0.1:4318/v1/traces"
    CUBE_GUEST_TRACE=1
    resolve_one_click_trace_env 2>/dev/null
    printf "%s|%s|%s|%s|%s|%s|%s|%s\n" \
      "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}" \
      "${CUBE_PROXY_OTEL_ENDPOINT:-}" \
      "${CUBE_GUEST_TRACE:-}" \
      "${CUBE_TRACES_MANAGED_ENDPOINT:-}" \
      "${CUBE_TRACES_MANAGED_PROXY_ENDPOINT:-}" \
      "${CUBE_TRACES_MANAGED_GUEST:-}" \
      "${CUBE_TRACES_ENABLED:-}" \
      "${CUBE_TRACES_GUEST_ENABLED:-}"
  ' _ "${ONE_CLICK_DIR}")"
  [[ "${inherited_off}" == "||||||0|0" ]] \
    || fail "turning ONE_CLICK_ENABLE_OBSERVABILITY=0 on upgrade must cleanly disable inherited traces (got '${inherited_off}')"
  # Turning CUBE_TRACES_ENABLED=0 must also clear inherited CUBE_TRACES_GUEST_ENABLED=1
  # so it cannot silently re-enable on a later upgrade, while backend-only role
  # must keep CUBE_TRACES_ENABLED=1 for Tempo/Grafana provisioning.
  local inherited_guest_off
  inherited_guest_off="$(env -i PATH="${PATH}" bash -c '
    source "$1/lib/common.sh"
    declare -gA ONE_CLICK_OBS_DOTENV_PRESENT=()
    declare -gA ONE_CLICK_OBS_ENV_SNAPSHOT=()
    ONE_CLICK_ENABLE_OBSERVABILITY=1
    CUBE_TRACES_ENABLED=0
    CUBE_TRACES_GUEST_ENABLED=1
    CUBE_TRACES_MANAGED_GUEST=1
    CUBE_GUEST_TRACE=1
    resolve_one_click_trace_env 2>/dev/null
    printf "%s|%s|%s\n" "${CUBE_GUEST_TRACE:-}" "${CUBE_TRACES_MANAGED_GUEST:-}" "${CUBE_TRACES_GUEST_ENABLED:-}"
  ' _ "${ONE_CLICK_DIR}")"
  [[ "${inherited_guest_off}" == "||0" ]] \
    || fail "turning CUBE_TRACES_ENABLED=0 must clear inherited CUBE_TRACES_GUEST_ENABLED (got '${inherited_guest_off}')"
  local backend_keeps_toggle
  backend_keeps_toggle="$(env -i PATH="${PATH}" bash -c '
    source "$1/lib/common.sh"
    ONE_CLICK_ENABLE_OBSERVABILITY=1
    ONE_CLICK_OBSERVABILITY_ROLE=backend
    CUBE_TRACES_ENABLED=1
    resolve_one_click_trace_env 2>/dev/null
    printf "%s|%s\n" "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}" "${CUBE_TRACES_ENABLED:-}"
  ' _ "${ONE_CLICK_DIR}")"
  [[ "${backend_keeps_toggle}" == "|1" ]] \
    || fail "backend-only role must preserve CUBE_TRACES_ENABLED=1 while skipping local export (got '${backend_keeps_toggle}')"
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
test_traces_sampler_dotenv_value_and_clear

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
test_trace_switches_map_to_component_env

echo "test_toggle_inputs: all tests passed"
