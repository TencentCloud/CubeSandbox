#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Regression coverage for uutils install rejecting an unmapped numeric GID and
# for cleanup of compute-role download files after an error.

set -euo pipefail

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PREPARE_SH_SRC="${TESTS_DIR}/../scripts/systemd/cube-egress-prepare.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

bash -n "${PREPARE_SH_SRC}" || fail "cube-egress-prepare.sh fails bash -n"

TMP="$(mktemp -d)"
trap 'rm -rf -- "${TMP}"' EXIT
LAYOUT="${TMP}/toolbox"
BIN="${TMP}/bin"
MASTER_CA_DIR="${TMP}/master-ca"
INSTALL_LOG="${TMP}/install.log"
CHOWN_LOG="${TMP}/chown.log"
mkdir -p "${LAYOUT}/scripts/systemd" "${BIN}" "${MASTER_CA_DIR}"
cp "${PREPARE_SH_SRC}" "${LAYOUT}/scripts/systemd/cube-egress-prepare.sh"

cat > "${LAYOUT}/scripts/systemd/common.sh" <<'EOF'
log() { :; }
die() { echo "ERROR: $*" >&2; exit 1; }
require_root() { :; }
require_cmd() { command -v "$1" >/dev/null; }
is_compute_role() { [[ "${ONE_CLICK_DEPLOY_ROLE:-control}" == compute ]]; }
resolve_control_plane_cubemaster_addr() { printf '127.0.0.1:8089\n'; }
wait_for_http() { return 0; }
EOF

REAL_INSTALL="$(command -v install)"
cat > "${BIN}/install" <<EOF
#!/usr/bin/env bash
set -euo pipefail
printf 'install' >> "${INSTALL_LOG}"
printf ' %q' "\$@" >> "${INSTALL_LOG}"
printf '\n' >> "${INSTALL_LOG}"
args=()
while (( \$# )); do
  case "\$1" in
    -g|-o)
      value="\$2"
      [[ ! "\${value}" =~ ^[0-9]+\$ ]] || { echo "install: invalid identity: '\${value}'" >&2; exit 1; }
      shift 2
      ;;
    -g[0-9]*|-o[0-9]*) echo "install: invalid numeric identity" >&2; exit 1 ;;
    -g*|-o*) shift ;;
    *) args+=("\$1"); shift ;;
  esac
done
if [[ -f "${TMP}/install_fail_download" ]]; then
  for arg in "\${args[@]}"; do
    if [[ "\${arg}" == *.download.* ]]; then
      echo "install: injected download failure" >&2
      exit 1
    fi
  done
fi
exec "${REAL_INSTALL}" "\${args[@]}"
EOF
chmod +x "${BIN}/install"

cat > "${BIN}/chown" <<EOF
#!/usr/bin/env bash
set -euo pipefail
printf 'chown' >> "${CHOWN_LOG}"
printf ' %q' "\$@" >> "${CHOWN_LOG}"
printf '\n' >> "${CHOWN_LOG}"
EOF
chmod +x "${BIN}/chown"

cat > "${BIN}/curl" <<EOF
#!/usr/bin/env bash
set -euo pipefail
out=""
url=""
while (( \$# )); do
  case "\$1" in
    -o) out="\$2"; shift 2 ;;
    -w|--max-time) shift 2 ;;
    -*) shift ;;
    *) url="\$1"; shift ;;
  esac
done
name="\${url##*/}"
if [[ -f "${TMP}/curl_404" || ! -f "${MASTER_CA_DIR}/\${name}" ]]; then
  printf '404'
else
  cp -- "${MASTER_CA_DIR}/\${name}" "\${out}"
  printf '200'
fi
EOF
chmod +x "${BIN}/curl"

run_prepare() {
  local role="$1" ca_dir="$2" audit_dir="$3"
  shift 3
  env -u CUBE_EGRESS_WORKER_UID -u CUBE_EGRESS_WORKER_GID \
    PATH="${BIN}:${PATH}" \
    ONE_CLICK_DEPLOY_ROLE="${role}" \
    CUBE_EGRESS_CA_DIR="${ca_dir}" \
    CUBE_EGRESS_AUDIT_DIR="${audit_dir}" \
    "$@" bash "${LAYOUT}/scripts/systemd/cube-egress-prepare.sh"
}

assert_pair() {
  local crt="$1" key="$2" cert_hash key_hash
  cert_hash="$(openssl x509 -in "${crt}" -noout -pubkey | openssl pkey -pubin -outform DER | openssl dgst -sha256)"
  key_hash="$(openssl pkey -in "${key}" -pubout -outform DER | openssl dgst -sha256)"
  [[ "${cert_hash}" == "${key_hash}" ]] || fail "certificate and key do not match"
  [[ "$(stat -c %a "${crt}")" == 644 ]] || fail "certificate mode is not 0644"
  [[ "$(stat -c %a "${key}")" == 640 ]] || fail "private-key mode is not 0640"
}

assert_no_temps() {
  local dir="$1"
  [[ -z "$(find "${dir}" -maxdepth 1 -type f -name '.*' -print -quit)" ]] \
    || fail "temporary files remain in ${dir}"
}

CONTROL_CA="${TMP}/control-ca"
: > "${INSTALL_LOG}"
: > "${CHOWN_LOG}"
mkdir -p "${TMP}/control-audit"
echo legacy > "${TMP}/control-audit/access.jsonl"
run_prepare control "${CONTROL_CA}" "${TMP}/control-audit" \
  2>"${TMP}/control.err" || fail "control prepare failed: $(<"${TMP}/control.err")"
grep -Fq "chown -h 0:0 ${TMP}/control-audit/access.jsonl" "${CHOWN_LOG}" || fail "legacy audit log not migrated"
[[ "$(<"${TMP}/control-audit/access.jsonl")" == legacy ]] || fail "audit log truncated"
assert_pair "${CONTROL_CA}/cube-root-ca.crt" "${CONTROL_CA}/cube-root-ca.key"
assert_pair "${CONTROL_CA}/placeholder.crt" "${CONTROL_CA}/placeholder.key"
grep -Fq "chown 0:8049" "${CHOWN_LOG}" || fail "private keys were not chowned to numeric GID 8049"
grep -Fq "chown 0:0 ${TMP}/control-audit" "${CHOWN_LOG}" || fail "audit dir was not chowned to root"
if grep -Eq 'install .* -(g|o) [0-9]+' "${INSTALL_LOG}"; then
  fail "numeric identity was passed to install"
fi
assert_no_temps "${CONTROL_CA}"

cp "${CONTROL_CA}/cube-root-ca.crt" "${MASTER_CA_DIR}/cube-root-ca.crt"
cp "${CONTROL_CA}/cube-root-ca.key" "${MASTER_CA_DIR}/cube-root-ca.key"
COMPUTE_CA="${TMP}/compute-ca"
: > "${CHOWN_LOG}"
run_prepare compute "${COMPUTE_CA}" "${TMP}/compute-audit" \
  CUBE_EGRESS_WORKER_UID=9001 CUBE_EGRESS_WORKER_GID=9002 \
  2>"${TMP}/compute.err" || fail "compute prepare failed: $(<"${TMP}/compute.err")"
cmp -s "${MASTER_CA_DIR}/cube-root-ca.crt" "${COMPUTE_CA}/cube-root-ca.crt" || fail "downloaded certificate changed"
cmp -s "${MASTER_CA_DIR}/cube-root-ca.key" "${COMPUTE_CA}/cube-root-ca.key" || fail "downloaded key changed"
grep -Fq "chown 0:9002" "${CHOWN_LOG}" || fail "custom worker GID was not applied"
grep -Fq "chown 0:0 ${TMP}/compute-audit" "${CHOWN_LOG}" || fail "compute audit dir was not chowned to root"
assert_pair "${COMPUTE_CA}/cube-root-ca.crt" "${COMPUTE_CA}/cube-root-ca.key"
assert_no_temps "${COMPUTE_CA}"

FAILED_CA="${TMP}/failed-ca"
touch "${TMP}/install_fail_download"
if run_prepare compute "${FAILED_CA}" "${TMP}/failed-audit" 2>"${TMP}/failed.err"; then
  fail "compute prepare unexpectedly accepted install failure"
fi
grep -Fq "install: injected download failure" "${TMP}/failed.err" \
  || fail "install failure was not reported"
if grep -Fq "unbound variable" "${TMP}/failed.err"; then
  fail "cleanup trap referenced function-local variables"
fi
assert_no_temps "${FAILED_CA}"

echo "test_cube_egress_prepare: all scenarios passed"
