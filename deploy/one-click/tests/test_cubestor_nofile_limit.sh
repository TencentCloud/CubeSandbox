#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for apply_nofile_limit in scripts/systemd/cubestor-mount.sh.
#
# The knob exists because systemd does not expand ${VAR} inside unit files: the
# unit pins LimitNOFILE=524288:infinity and the entrypoint moves the soft limit
# to CUBE_CUBESTOR_MAX_OPEN_FILES. These cases cover the decisions that matter
# (unset keeps the default, clamping to the hard limit, rejecting garbage) by
# stubbing ulimit, so the suite stays cloud-free and needs no systemd.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
MOUNT_SH="${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

assertEquals() {
  local want="$1" got="$2" label="$3"
  [[ "${want}" == "${got}" ]] || fail "${label}: got '${got}' want '${want}'"
}

# Pull just the function under test out of the entrypoint script: sourcing the
# whole file would run its dispatch and require a live Cubestor node.
function_src="$(sed -n '/^apply_nofile_limit() {/,/^}/p' "${MOUNT_SH}")"
[[ -n "${function_src}" ]] || {
  echo "FAIL: apply_nofile_limit not found in ${MOUNT_SH}" >&2
  exit 1
}

CASE_RC=0
CASE_SOFT=0
CASE_OUT=""
# die() must terminate like the real one (it writes to stderr and calls `exit`):
# returning instead would let execution fall through to code the real script
# never reaches -- e.g. `(( want > 0 ))` on a non-numeric value, itself fatal.
die() { printf '[cubestor] ERROR: %s\n' "$*" >&2; exit 99; }
log() { printf '[log] %s\n' "${1:-}"; }
eval "${function_src}"

# Fake limits. FAKE_SOFT/FAKE_HARD are what ulimit reports; FAKE_REFUSE_RAISE
# models a hard limit that dropped after it was sampled.
FAKE_SOFT=524288
FAKE_HARD=1073741816
FAKE_REFUSE_RAISE=0
LAST_RAISE=""

ulimit() {
  case "${1:-}" in
    -Sn)
      if [[ -n "${2:-}" ]]; then
        LAST_RAISE="$2"
        (( FAKE_REFUSE_RAISE )) && return 1
        if [[ "${FAKE_HARD}" != "unlimited" ]] && (( $2 > FAKE_HARD )); then
          return 1
        fi
        FAKE_SOFT="$2"
        return 0
      fi
      printf '%s' "${FAKE_SOFT}"
      ;;
    -Hn) printf '%s' "${FAKE_HARD}" ;;
    -n) printf '%s' "${FAKE_SOFT}" ;;
    *) return 0 ;;
  esac
}

reset_fake() {
  FAKE_SOFT=524288
  FAKE_HARD=1073741816
  FAKE_REFUSE_RAISE=0
  LAST_RAISE=""
  CASE_RC=0
  CASE_SOFT=0
  CASE_OUT=""
  unset CUBE_CUBESTOR_MAX_OPEN_FILES
}

# run_apply executes apply_nofile_limit in a subshell (so die()'s `exit` behaves
# like the real one) and reads back the status, soft limit and messages. The
# EXIT trap is what lets an exit-ing die() still report state.
run_apply() {
  local result
  result="$(
    exec 2>&1
    set +e
    trap 'rc=$?; printf "RC=%s\nSOFT=%s\n" "${rc}" "${FAKE_SOFT}"' EXIT
    apply_nofile_limit
  )" || true
  CASE_OUT="${result}"
  CASE_RC="$(sed -n 's/^RC=//p' <<<"${result}")"
  CASE_SOFT="$(sed -n 's/^SOFT=//p' <<<"${result}")"
  : "${CASE_RC:=99}"
}

echo "== unset keeps the inherited default"
reset_fake
run_apply
assertEquals 0 "${CASE_RC}" "unset must not fail"
assertEquals 524288 "${CASE_SOFT}" "unset leaves the soft limit alone"
case "${CASE_OUT}" in
  *"CUBE_CUBESTOR_MAX_OPEN_FILES unset"*) : ;;
  *) fail "unset should be logged (got '${CASE_OUT}')" ;;
esac

echo "== explicit value raises the soft limit"
reset_fake
export CUBE_CUBESTOR_MAX_OPEN_FILES=1048576
run_apply
assertEquals 0 "${CASE_RC}" "explicit value must not fail"
assertEquals 1048576 "${CASE_SOFT}" "explicit value applied"

reset_fake
export CUBE_CUBESTOR_MAX_OPEN_FILES=2097152
run_apply
assertEquals 0 "${CASE_RC}" "larger value must not fail"
assertEquals 2097152 "${CASE_SOFT}" "larger value applied"

echo "== a value above the hard limit is clamped, not fatal"
reset_fake
FAKE_HARD=1048576
export CUBE_CUBESTOR_MAX_OPEN_FILES=99999999
run_apply
assertEquals 0 "${CASE_RC}" "clamping must not fail"
assertEquals 1048576 "${CASE_SOFT}" "clamped to the hard limit"
case "${CASE_OUT}" in
  *"exceeds the hard limit"*) : ;;
  *) fail "clamping should be logged (got '${CASE_OUT}')" ;;
esac

echo "== garbage and non-positive values are rejected"
for bad in abc 0 -1 1.5; do
  reset_fake
  export CUBE_CUBESTOR_MAX_OPEN_FILES="${bad}"
  run_apply
  assertEquals 99 "${CASE_RC}" "value '${bad}' dies"
  assertEquals 524288 "${CASE_SOFT}" "value '${bad}' leaves the soft limit alone"
  case "${CASE_OUT}" in
    *"must be a positive integer"*) : ;;
    *) fail "value '${bad}' should report the expected shape (got '${CASE_OUT}')" ;;
  esac
done

echo "== a failed raise keeps the inherited limit instead of aborting"
reset_fake
FAKE_REFUSE_RAISE=1
export CUBE_CUBESTOR_MAX_OPEN_FILES=1048576
run_apply
assertEquals 0 "${CASE_RC}" "a failed raise must not abort the unit"
assertEquals 524288 "${CASE_SOFT}" "failed raise leaves the soft limit"
case "${CASE_OUT}" in
  *"could not raise"*) : ;;
  *) fail "failed raise should be reported (got '${CASE_OUT}')" ;;
esac

echo
if (( failures > 0 )); then
  echo "cubestor nofile tests: ${failures} failure(s)" >&2
  exit 1
fi
echo "cubestor nofile tests: OK"
