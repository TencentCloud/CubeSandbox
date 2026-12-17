#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Behavioral tests for resolve_openssl (scripts/systemd/common.sh) and its
# wiring into cube-egress-prepare.sh (issue #2731). Boot-time systemd units do
# not inherit the operator's interactive PATH, so openssl picked from a conda
# environment at install time disappears after restart/reboot and
# cube-egress-prepare.sh fails. Resolution must prefer the install-time
# recorded path (CUBE_OPENSSL_BIN), then PATH, then well-known locations.

set -euo pipefail

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${TESTS_DIR}/.." && pwd)"
COMMON_SH="${ONE_CLICK_DIR}/scripts/systemd/common.sh"
PREPARE_SH="${ONE_CLICK_DIR}/scripts/systemd/cube-egress-prepare.sh"
INSTALL_SH="${ONE_CLICK_DIR}/install.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

mkdir -p "${TMP}/bin" "${TMP}/custom" "${TMP}/fallback" "${TMP}/empty"

make_fake_openssl() {
  local path="$1"
  cat > "${path}" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
  chmod +x "${path}"
}
make_fake_openssl "${TMP}/bin/openssl"
make_fake_openssl "${TMP}/custom/openssl"
make_fake_openssl "${TMP}/fallback/openssl"

# common.sh is sourced once with the ambient PATH (its header resolves its own
# directory via external tools). resolve_openssl itself only uses builtins, so
# the per-case PATH restriction below cleanly controls what `command -v
# openssl` sees.
# shellcheck source=../scripts/systemd/common.sh
source "${COMMON_SH}"

command -v resolve_openssl >/dev/null 2>&1 \
  || fail "resolve_openssl not defined after sourcing ${COMMON_SH}"

# run_resolve runs resolve_openssl in a subshell with the caller-chosen PATH /
# CUBE_OPENSSL_BIN / CUBE_OPENSSL_FALLBACK_PATHS. Env changes stay confined to
# the subshell; the restricted PATH only affects openssl lookup.
run_resolve() {
  local path_env="$1" openssl_bin="$2" fallback_paths="$3"
  (
    export PATH="${path_env}"
    if [[ -n "${openssl_bin}" ]]; then
      export CUBE_OPENSSL_BIN="${openssl_bin}"
    else
      unset CUBE_OPENSSL_BIN 2>/dev/null || true
    fi
    if [[ -n "${fallback_paths}" ]]; then
      export CUBE_OPENSSL_FALLBACK_PATHS="${fallback_paths}"
    else
      unset CUBE_OPENSSL_FALLBACK_PATHS 2>/dev/null || true
    fi
    resolve_openssl
  )
}

assert_resolves_to() {
  local expected="$1"; shift
  local got
  got="$(run_resolve "$@")" || fail "resolve_openssl exited non-zero (expected ${expected})"
  [[ "${got}" == "${expected}" ]] || fail "resolve_openssl resolved to '${got}', expected '${expected}'"
}

assert_resolves_with_warning() {
  local expected="$1" needle="$2"; shift 2
  local got err
  err="$(mktemp "${TMP}/stderr.XXXXXX")"
  got="$(run_resolve "$@" 2>"${err}")" || fail "resolve_openssl exited non-zero (expected ${expected})"
  [[ "${got}" == "${expected}" ]] || fail "resolve_openssl resolved to '${got}', expected '${expected}'"
  grep -Fq -- "${needle}" "${err}" || fail "expected stderr to mention '${needle}'"
  rm -f "${err}"
}

assert_dies() {
  local needle="$1"; shift
  local err
  err="$(mktemp "${TMP}/stderr.XXXXXX")"
  if run_resolve "$@" 2>"${err}"; then
    fail "resolve_openssl exited 0, expected failure"
  fi
  grep -Fq -- "${needle}" "${err}" || fail "expected stderr to mention '${needle}'"
  rm -f "${err}"
}

# --- resolve_openssl behavior ------------------------------------------------

# 1. Plain PATH resolution.
assert_resolves_to "${TMP}/bin/openssl" "${TMP}/bin" "" ""

# 2. CUBE_OPENSSL_BIN wins over PATH (install-time custom/conda build).
assert_resolves_to "${TMP}/custom/openssl" "${TMP}/bin" "${TMP}/custom/openssl" ""

# 3. Non-executable CUBE_OPENSSL_BIN is ignored with a warning; PATH is used.
assert_resolves_with_warning "${TMP}/bin/openssl" \
  "CUBE_OPENSSL_BIN='${TMP}/custom/openssl.txt' is missing or not executable" \
  "${TMP}/bin" "${TMP}/custom/openssl.txt" ""

# 4. No PATH openssl: falls back to well-known locations (overridable for the
#    test); the fallback use is logged.
assert_resolves_with_warning "${TMP}/fallback/openssl" \
  "openssl not found on PATH" \
  "${TMP}/empty" "" "${TMP}/fallback/openssl"

# 5. Nothing resolvable anywhere: die with operator guidance mentioning
#    CUBE_OPENSSL_BIN. The fallback list is overridden to a non-existent path
#    so the host's own /usr/bin/openssl cannot satisfy the probe.
assert_dies "CUBE_OPENSSL_BIN" "${TMP}/empty" "" "${TMP}/empty/no-openssl-here"

# --- wiring ------------------------------------------------------------------

bash -n "${COMMON_SH}" || fail "common.sh has a syntax error"
bash -n "${PREPARE_SH}" || fail "cube-egress-prepare.sh has a syntax error"

grep -Fq 'OPENSSL_BIN="$(resolve_openssl)"' "${PREPARE_SH}" \
  || fail "cube-egress-prepare.sh must resolve openssl via resolve_openssl"
if grep -Fq 'require_cmd openssl' "${PREPARE_SH}"; then
  fail "cube-egress-prepare.sh must not require openssl from PATH directly"
fi
if grep -En '(^|[^$"{])openssl (x509|pkey|dgst|ecparam|req)' "${PREPARE_SH}" >/dev/null; then
  fail "cube-egress-prepare.sh must invoke openssl via OPENSSL_BIN"
fi

grep -Fq 'upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPENSSL_BIN"' "${INSTALL_SH}" \
  || fail "install.sh must persist the resolved openssl path as CUBE_OPENSSL_BIN"

echo "test_egress_prepare_openssl: all assertions passed"
