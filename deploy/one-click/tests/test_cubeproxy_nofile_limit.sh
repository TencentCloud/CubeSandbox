#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit and render tests for cube-proxy worker_processes capping and
# ulimits.nofile clamping in scripts/one-click/up-cube-proxy.sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
ROOT_DIR="$(cd "${ONE_CLICK_DIR}/../.." && pwd)"
UP_PROXY_SH="${ONE_CLICK_DIR}/scripts/one-click/up-cube-proxy.sh"
BUNDLE_SH="${ONE_CLICK_DIR}/build-release-bundle.sh"
COMPOSE_TEMPLATE="${ONE_CLICK_DIR}/cubeproxy/docker-compose.yaml.template"
UPSTREAM_NGINX_CONF="${ROOT_DIR}/CubeProxy/nginx.conf"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

assert_eq() {
  local want="$1" got="$2" label="$3"
  [[ "${want}" == "${got}" ]] || fail "${label}: got '${got}' want '${want}'"
}

extract_fn() {
  local file="$1" name="$2"
  local src
  src="$(sed -n "/^${name}() {/,/^}/p" "${file}")"
  [[ -n "${src}" ]] || {
    echo "FAIL: function ${name} not found in ${file}" >&2
    exit 1
  }
  printf '%s\n' "${src}"
}

worker_fn_src="$(extract_fn "${UP_PROXY_SH}" "resolve_cube_proxy_worker_processes")"
nofile_fn_src="$(extract_fn "${UP_PROXY_SH}" "resolve_cube_proxy_nofile_limits")"
nginx_gen_fn_src="$(extract_fn "${BUNDLE_SH}" "generate_cube_proxy_nginx_template")"

die() { printf '[up-cube-proxy] ERROR: %s\n' "$*" >&2; exit 99; }
log() { printf '[log] %s\n' "${1:-}" >&2; }
ensure_file() { [[ -f "$1" ]] || die "missing file: $1"; }

eval "${worker_fn_src}"
eval "${nofile_fn_src}"
eval "${nginx_gen_fn_src}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

FAKE_NPROC="4"
nproc() {
  if [[ "${FAKE_NPROC}" == "FAIL" ]]; then
    return 1
  fi
  printf '%s\n' "${FAKE_NPROC}"
}

CASE_RC=0
CASE_OUT=""
CASE_WORKERS=""
CASE_SOFT=""
CASE_HARD=""

run_resolve_workers() {
  local result
  result="$(
    exec 2>&1
    set +e
    trap 'printf "RC=%s\nWORKERS=%s\n" "$?" "${CUBE_PROXY_WORKER_PROCESSES:-}"' EXIT
    resolve_cube_proxy_worker_processes
  )" || true
  CASE_OUT="${result}"
  CASE_RC="$(sed -n 's/^RC=//p' <<<"${result}")"
  CASE_WORKERS="$(sed -n 's/^WORKERS=//p' <<<"${result}")"
  : "${CASE_RC:=99}"
}

run_resolve_nofile() {
  local result
  result="$(
    exec 2>&1
    set +e
    trap 'printf "RC=%s\nSOFT=%s\nHARD=%s\n" "$?" "${CUBE_PROXY_NOFILE_SOFT:-}" "${CUBE_PROXY_NOFILE_HARD:-}"' EXIT
    resolve_cube_proxy_nofile_limits
  )" || true
  CASE_OUT="${result}"
  CASE_RC="$(sed -n 's/^RC=//p' <<<"${result}")"
  CASE_SOFT="$(sed -n 's/^SOFT=//p' <<<"${result}")"
  CASE_HARD="$(sed -n 's/^HARD=//p' <<<"${result}")"
  : "${CASE_RC:=99}"
}

echo "== worker_processes defaults to min(nproc, 16)"
unset CUBE_PROXY_WORKER_PROCESSES
FAKE_NPROC="4"
run_resolve_workers
assert_eq 0 "${CASE_RC}" "4-CPU default succeeds"
assert_eq "4" "${CASE_WORKERS}" "4-CPU host keeps 4 workers"

FAKE_NPROC="16"
run_resolve_workers
assert_eq 0 "${CASE_RC}" "16-CPU default succeeds"
assert_eq "16" "${CASE_WORKERS}" "16-CPU host keeps 16 workers"

FAKE_NPROC="512"
run_resolve_workers
assert_eq 0 "${CASE_RC}" "512-CPU default succeeds"
assert_eq "16" "${CASE_WORKERS}" "512-CPU host caps workers at 16"

FAKE_NPROC="FAIL"
run_resolve_workers
assert_eq 0 "${CASE_RC}" "nproc failure falls back cleanly"
assert_eq "4" "${CASE_WORKERS}" "nproc failure falls back to 4 workers"

echo "== worker_processes honors explicit valid overrides and rejects garbage"
CUBE_PROXY_WORKER_PROCESSES="32" run_resolve_workers
assert_eq 0 "${CASE_RC}" "explicit integer succeeds"
assert_eq "32" "${CASE_WORKERS}" "explicit integer preserved"

CUBE_PROXY_WORKER_PROCESSES="auto" run_resolve_workers
assert_eq 0 "${CASE_RC}" "explicit auto succeeds"
assert_eq "auto" "${CASE_WORKERS}" "explicit auto preserved"

CUBE_PROXY_WORKER_PROCESSES="512" run_resolve_workers
assert_eq 0 "${CASE_RC}" "explicit high integer succeeds with warning"
assert_eq "512" "${CASE_WORKERS}" "explicit high integer preserved"
case "${CASE_OUT}" in
  *"WARNING: CUBE_PROXY_WORKER_PROCESSES=512 is high"*) : ;;
  *) fail "high explicit worker_processes should warn (got '${CASE_OUT}')" ;;
esac

for bad in 0 -1 08 abc "16; evil"; do
  CUBE_PROXY_WORKER_PROCESSES="${bad}" run_resolve_workers
  assert_eq 99 "${CASE_RC}" "worker_processes '${bad}' dies"
done

echo "== nofile limits default to 65536:524288 on standard hosts and clamp to fs.nr_open"
NR_OPEN_FILE="${TMP_DIR}/nr_open"
unset CUBE_PROXY_NOFILE_SOFT CUBE_PROXY_NOFILE_HARD
export CUBE_PROXY_NR_OPEN_PATH="${NR_OPEN_FILE}"

printf '1048576\n' > "${NR_OPEN_FILE}"
run_resolve_nofile
assert_eq 0 "${CASE_RC}" "standard nr_open succeeds"
assert_eq "65536" "${CASE_SOFT}" "standard soft default"
assert_eq "524288" "${CASE_HARD}" "standard hard default"

printf '65536\n' > "${NR_OPEN_FILE}"
run_resolve_nofile
assert_eq 0 "${CASE_RC}" "hardened nr_open=65536 succeeds"
assert_eq "65536" "${CASE_SOFT}" "hardened nr_open=65536 keeps soft=65536"
assert_eq "65536" "${CASE_HARD}" "hardened nr_open=65536 clamps hard=65536"
case "${CASE_OUT}" in
  *"clamping cube-proxy nofile hard limit"*) : ;;
  *) fail "hard clamping should be logged (got '${CASE_OUT}')" ;;
esac

printf '16384\n' > "${NR_OPEN_FILE}"
run_resolve_nofile
assert_eq 0 "${CASE_RC}" "tight nr_open=16384 succeeds"
assert_eq "16384" "${CASE_SOFT}" "tight nr_open=16384 clamps soft=16384"
assert_eq "16384" "${CASE_HARD}" "tight nr_open=16384 clamps hard=16384"

echo "== nofile limits honor valid overrides and reject inverted or invalid values"
printf '1048576\n' > "${NR_OPEN_FILE}"
CUBE_PROXY_NOFILE_SOFT="100000" CUBE_PROXY_NOFILE_HARD="262144" run_resolve_nofile
assert_eq 0 "${CASE_RC}" "explicit soft/hard succeeds"
assert_eq "100000" "${CASE_SOFT}" "explicit soft applied"
assert_eq "262144" "${CASE_HARD}" "explicit hard applied"

CUBE_PROXY_NOFILE_SOFT="524288" CUBE_PROXY_NOFILE_HARD="65536" run_resolve_nofile
assert_eq 99 "${CASE_RC}" "soft > hard dies"

for bad in 0 -1 010 abc unlimited; do
  CUBE_PROXY_NOFILE_SOFT="${bad}" CUBE_PROXY_NOFILE_HARD="524288" run_resolve_nofile
  assert_eq 99 "${CASE_RC}" "invalid soft '${bad}' dies"
  CUBE_PROXY_NOFILE_SOFT="65536" CUBE_PROXY_NOFILE_HARD="${bad}" run_resolve_nofile
  assert_eq 99 "${CASE_RC}" "invalid hard '${bad}' dies"
done

echo "== rendered nginx.conf and docker-compose.yaml satisfy runtime contracts"
FAKE_NPROC="512"
unset CUBE_PROXY_WORKER_PROCESSES CUBE_PROXY_NOFILE_SOFT CUBE_PROXY_NOFILE_HARD
printf '1048576\n' > "${NR_OPEN_FILE}"
resolve_cube_proxy_worker_processes
resolve_cube_proxy_nofile_limits

rendered_nginx_tpl="${TMP_DIR}/nginx.conf.template"
rendered_nginx="${TMP_DIR}/nginx.conf"
generate_cube_proxy_nginx_template "${UPSTREAM_NGINX_CONF}" "${rendered_nginx_tpl}"
sed "s/__CUBE_PROXY_WORKER_PROCESSES__/${CUBE_PROXY_WORKER_PROCESSES}/g" \
  "${rendered_nginx_tpl}" > "${rendered_nginx}"

grep -qxF 'worker_processes 16;' "${rendered_nginx}" \
  || fail "rendered nginx.conf on 512-CPU host must cap worker_processes to 16"
if grep -qF 'worker_processes auto;' "${rendered_nginx}"; then
  fail "rendered nginx.conf on 512-CPU host must not default to worker_processes auto"
fi

rendered_compose="${TMP_DIR}/docker-compose.yaml"
sed \
  -e "s#__CUBE_PROXY_NOFILE_SOFT__#${CUBE_PROXY_NOFILE_SOFT}#g" \
  -e "s#__CUBE_PROXY_NOFILE_HARD__#${CUBE_PROXY_NOFILE_HARD}#g" \
  "${COMPOSE_TEMPLATE}" > "${rendered_compose}"

nginx_rlimit="$(awk '/^[[:space:]]*worker_rlimit_nofile[[:space:]]+[0-9]+;/{gsub(/;/,"",$2); print $2; exit}' "${UPSTREAM_NGINX_CONF}")"
[[ "${nginx_rlimit}" =~ ^[0-9]+$ ]] || fail "could not parse worker_rlimit_nofile from CubeProxy/nginx.conf"

if python3 -c 'import yaml' 2>/dev/null; then
  python3 - "${rendered_compose}" "${nginx_rlimit}" <<'PY' || fail "rendered compose YAML validation failed"
import sys, yaml
path, rlimit = sys.argv[1], int(sys.argv[2])
with open(path, encoding="utf-8") as fh:
    doc = yaml.safe_load(fh)
nofile = doc["services"]["cube-proxy"]["ulimits"]["nofile"]
soft, hard = nofile["soft"], nofile["hard"]
if type(soft) is not int or type(hard) is not int:
    raise SystemExit(f"rendered ulimits.nofile values must be ints: {nofile!r}")
if soft < 65536 or hard < soft or hard < rlimit:
    raise SystemExit(
        f"rendered ulimits.nofile invalid: soft={soft} hard={hard} worker_rlimit_nofile={rlimit}"
    )
PY
fi

if grep -qE '__CUBE_PROXY_NOFILE_(SOFT|HARD)__' "${rendered_compose}"; then
  fail "rendered docker-compose.yaml still contains nofile placeholders"
fi

echo
if (( failures > 0 )); then
  echo "cube-proxy nofile tests: ${failures} failure(s)" >&2
  exit 1
fi
echo "cube-proxy nofile tests: OK"
