#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Cloud-free regression tests for trusted-CA Terraform variable validation
# and the managed ConfigMap reconcile contract.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/../terraform/tencentcloud" && pwd)"

if ! command -v terraform >/dev/null 2>&1; then
  echo "FAIL: terraform not found in PATH" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

MOD_DIR="${TMP_DIR}/mod"
mkdir -p "${MOD_DIR}"
cp "${TF_DIR}/variables.tf" "${MOD_DIR}/variables.tf"
: >"${MOD_DIR}/main.tf"

terraform -chdir="${MOD_DIR}" init -backend=false -input=false >/dev/null

pass=0
fail=0

ok() {
  pass=$((pass + 1))
}

bad() {
  echo "FAIL: $*" >&2
  fail=$((fail + 1))
}

run_plan() {
  local name="$1" json="$2"
  local varfile="${TMP_DIR}/${name}.tfvars.json"
  local errfile="${TMP_DIR}/${name}.err"
  printf '%s\n' "${json}" >"${varfile}"
  terraform -chdir="${MOD_DIR}" plan -input=false -no-color -var-file="${varfile}" >/dev/null 2>"${errfile}"
}

expect_pass() {
  local name="$1" json="$2"
  if run_plan "${name}" "${json}"; then
    ok
  else
    bad "${name}: expected plan to pass, got: $(tr '\n' ' ' <"${TMP_DIR}/${name}.err")"
  fi
}

expect_fail() {
  local name="$1" needle="$2" json="$3"
  if run_plan "${name}" "${json}"; then
    bad "${name}: expected plan to fail"
  elif ! grep -qiF "${needle}" "${TMP_DIR}/${name}.err"; then
    bad "${name}: failure did not mention '${needle}': $(tr '\n' ' ' <"${TMP_DIR}/${name}.err")"
  else
    ok
  fi
}

# --- 1. Valid inputs --------------------------------------------------------
expect_pass default_empty '{}'

expect_pass valid_single_cert \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A\n-----END CERTIFICATE-----"]}'

expect_pass valid_indented_spaces_tabs_nbsp \
  '{"templatecenter_trusted_ca_certs": ["  -----BEGIN CERTIFICATE-----\n\tMIIBIjANBgkqhkiG9w0B\n\u00a0\u00a0AQEFAAOCAQ8A==\n  -----END CERTIFICATE-----  "]}'

expect_pass valid_crlf \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\r\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A\r\n-----END CERTIFICATE-----\r\n"]}'

expect_pass valid_chain_with_comments_and_blank_lines \
  '{"templatecenter_trusted_ca_certs": ["# Root CA\n-----BEGIN CERTIFICATE-----\nMIIBIjAN\n\nAQEFAA==\n-----END CERTIFICATE-----\n\n# Intermediate CA\n-----BEGIN CERTIFICATE-----\nMIICXAIB\n-----END CERTIFICATE-----"]}'

expect_pass valid_existing_config_map \
  '{"templatecenter_trusted_ca_existing_config_map": "my-org-ca"}'

# --- 2. Invalid / malformed PEM and private-key inputs ----------------------
expect_fail empty_string_entry 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": [""]}'

expect_fail plain_garbage 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["not a certificate"]}'

expect_fail placeholder_dots 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----"]}'

expect_fail empty_body 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----"]}'

expect_fail lowercase_markers 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----begin certificate-----\nMIIBIjAN\n-----end certificate-----"]}'

expect_fail missing_end_marker 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN"]}'

expect_fail mismatched_end_type 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END PRIVATE KEY-----"]}'

expect_fail trailing_garbage_on_begin 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----garbage\nMIIBIjAN\n-----END CERTIFICATE-----"]}'

expect_fail reversed_end_before_begin 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----END CERTIFICATE-----\nMIIBIjAN\n-----BEGIN CERTIFICATE-----"]}'

expect_fail private_key_only 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN PRIVATE KEY-----\nMIIEvAIB\n-----END PRIVATE KEY-----"]}'

expect_fail cert_plus_indented_private_key 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\n  -----BEGIN PRIVATE KEY-----\n  MIIEvAIB\n  -----END PRIVATE KEY-----"]}'

expect_fail cert_plus_nbsp_private_key 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\n\u00a0-----BEGIN PRIVATE KEY-----\n\u00a0MIIEvAIB\n\u00a0-----END PRIVATE KEY-----"]}'

expect_fail cert_plus_zwsp_private_key 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\n\u200b-----BEGIN PRIVATE KEY-----\nMIIEvAIB\n-----END PRIVATE KEY-----"]}'

expect_fail cert_plus_bom_private_key 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\n\ufeff-----BEGIN PRIVATE KEY-----\nMIIEvAIB\n-----END PRIVATE KEY-----"]}'

expect_fail cert_plus_yaml_prefix_private_key 'CERTIFICATE' \
  '{"templatecenter_trusted_ca_certs": ["-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\nkey: -----BEGIN PRIVATE KEY-----\nMIIEvAIB\n-----END PRIVATE KEY-----"]}'

# --- 3. Reserved managed ConfigMap name & reconcile contract ----------------
expect_fail reserved_existing_config_map_name 'reserved' \
  '{"templatecenter_trusted_ca_existing_config_map": "cube-templatecenter-trusted-ca"}'

if grep -qF 'kubernetes_config_map.templatecenter_trusted_ca|-n cubesandbox delete configmap cube-templatecenter-trusted-ca' "${TF_DIR}/create.sh"; then
  ok
else
  bad "create.sh _reconcile_addons is missing the cube-templatecenter-trusted-ca drift entry"
fi

if grep -qF 'name      = "cube-templatecenter-trusted-ca"' "${TF_DIR}/tke-addons.tf"; then
  ok
else
  bad "tke-addons.tf managed ConfigMap name drifted from cube-templatecenter-trusted-ca"
fi

echo "test_trusted_ca.sh: ${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
