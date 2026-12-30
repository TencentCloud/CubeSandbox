#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Verifies that the reclaim knobs live in one-click's env rather than in the
# cubestord defaults.
#
# cubestor-mount.sh regenerates cubestor.conf from .one-click.env on every
# service start, so CUBE_CUBESTOR_RECLAIM* reach cubestord without touching its
# code. This test drives write_cubestor_conf in isolation and asserts:
#   - unset env emits no reclaim keys (cubestord's own default applies),
#   - set env is written verbatim into the [backend] section,
#   - the keys stay inside [backend] and do not leak into [cli].
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
MOUNT_SH="${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

log() { :; }
die() { echo "die: $*" >&2; exit 1; }

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

# write_cubestor_conf converts reclaim watermarks with cubestor_quota_parse_mib,
# which lives in the shared quota helper mount.sh sources at startup.
# shellcheck source=../scripts/common/cubestor_quota.sh
source "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh"

conf_src="$(sed -n '/^write_cubestor_conf() {/,/^}/p' "${MOUNT_SH}")"
[[ -n "${conf_src}" ]] || fail "write_cubestor_conf not found in ${MOUNT_SH}"
eval "${conf_src}"

# Variables mount.sh derives before it calls write_cubestor_conf.
setup() {
  export CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}/local"
  export CUBE_CUBESTOR_SHARE_DIR="${TMP_DIR}/share"
  export CUBE_CUBESTOR_CONTROL_SOCKET=/run/cubestord.ctl
  CUBESTOR_CONF="${TMP_DIR}/cubestor.conf"
  LOCAL_DIR="${CUBE_CUBESTOR_LOCAL_DIR}"
  MOUNT_PATH="${CUBE_CUBESTOR_SHARE_DIR}"
  CONTROL_SOCKET="${CUBE_CUBESTOR_CONTROL_SOCKET}"
  # Top-level constant in mount.sh; the generated conf's log-file line reads it.
  CUBESTOR_LOG_FILE=/data/log/cubestor/cubestord.log
  FRONTEND_TYPE=nvme
  NVME_PORT=4420
  NBD_PORT=10809
  UBLK_PORT=10810
  IO_QUEUES=""
  unset CUBE_CUBESTOR_RECLAIM CUBE_CUBESTOR_RECLAIM_LOW CUBE_CUBESTOR_RECLAIM_HIGH \
    CUBE_CUBESTOR_RECLAIM_INTERVAL CUBE_CUBESTOR_SYNC_IOPS CUBE_CUBESTOR_SYNC_BANDWIDTH \
    CUBE_CUBESTOR_THREADS CUBE_CUBESTOR_IO_QUEUES CUBE_CUBESTOR_NVME_IO_QUEUES
  write_cubestor_conf >/dev/null
}

backend_section() {
  sed -n '/^\[backend\]/,/^\[/p' "${CUBESTOR_CONF}"
}

echo "== unset env leaves cubestord's own defaults in charge"
setup
backend_section | grep -q '^reclaim' \
  && fail "reclaim keys must not be emitted when the env is unset"
grep -q '^local-dir' "${CUBESTOR_CONF}" || fail "[backend] local-dir missing"

echo "== size suffixes are converted to the MiB cubestord reads"
setup
export CUBE_CUBESTOR_RECLAIM=2
export CUBE_CUBESTOR_RECLAIM_LOW=10G
export CUBE_CUBESTOR_RECLAIM_HIGH=100G
export CUBE_CUBESTOR_RECLAIM_INTERVAL=60
write_cubestor_conf >/dev/null
backend_section > "${TMP_DIR}/backend.txt"
grep -qx 'reclaim = 2' "${TMP_DIR}/backend.txt" || fail "reclaim not written"
grep -qx 'reclaim-low = 10240' "${TMP_DIR}/backend.txt" || fail "10G should become 10240 MiB"
grep -qx 'reclaim-high = 102400' "${TMP_DIR}/backend.txt" || fail "100G should become 102400 MiB"
grep -qx 'reclaim-interval = 60' "${TMP_DIR}/backend.txt" || fail "reclaim-interval not written"

echo "== bare MiB is still accepted"
setup
export CUBE_CUBESTOR_RECLAIM_LOW=2048
write_cubestor_conf >/dev/null
grep -qx 'reclaim-low = 2048' "${CUBESTOR_CONF}" || fail "bare MiB should pass through"

echo "== zero stays zero"
setup
export CUBE_CUBESTOR_RECLAIM_LOW=0
write_cubestor_conf >/dev/null
grep -qx 'reclaim-low = 0' "${CUBESTOR_CONF}" || fail "0 should pass through"

echo "== an invalid watermark is rejected"
setup
export CUBE_CUBESTOR_RECLAIM_LOW=notasize
if ( write_cubestor_conf ) >"${TMP_DIR}/bad.out" 2>&1; then
  fail "invalid reclaim-low must be rejected"
fi
grep -q 'not a size' "${TMP_DIR}/bad.out" || fail "rejection should explain the expected form"
grep -q 'notasize' "${TMP_DIR}/bad.out" || fail "rejection should keep the bad value"

echo "== reclaim keys stay inside [backend]"
# They must land before [cli]; otherwise cubestord would parse them under the
# CLI section and silently ignore them.
awk '
  /^\[backend\]/ { be = NR }
  /^\[cli\]/     { cli = NR }
  /^reclaim/     { seen = NR }
  END {
    if (!seen) exit 0
    if (cli && seen > cli) exit 1
    if (be && seen < be) exit 1
  }
' "${CUBESTOR_CONF}" || fail "reclaim keys leaked outside [backend]"

echo "== [cli] section still emitted separately"
setup
export CUBE_CUBESTOR_SYNC_IOPS=5000
write_cubestor_conf >/dev/null
grep -qx 'sync-iops = 5000' "${CUBESTOR_CONF}" || fail "[cli] sync-iops missing"
grep -q '^\[cli\]' "${CUBESTOR_CONF}" || fail "[cli] section missing"

echo "== regenerated file is what cubestord reads"
setup
export CUBE_CUBESTOR_RECLAIM=2
write_cubestor_conf >/dev/null
[[ -f "${CUBESTOR_CONF}" ]] || fail "cubestor.conf not written"
grep -q 'Shared by cubestord and cubestorcli' "${CUBESTOR_CONF}" \
  || fail "generated header missing"

echo "== threads is omitted by default (auto-derived) and emitted when CUBE_CUBESTOR_THREADS is explicitly set"
setup
if grep -Eq '^[[:space:]]*threads[[:space:]]*=' "${CUBESTOR_CONF}"; then
  fail "cubestor.conf must not emit threads when CUBE_CUBESTOR_THREADS is unset"
fi
export CUBE_CUBESTOR_THREADS=32
write_cubestor_conf >/dev/null
grep -qx 'threads = 32' "${CUBESTOR_CONF}" \
  || fail "explicit CUBE_CUBESTOR_THREADS=32 must be written to cubestor.conf"
awk '
  /^\[common\]/   { cm = NR }
  /^\[frontend\]/ { fe = NR }
  /^threads = 32$/ { seen = NR }
  END { if (!(seen && cm && fe && seen > cm && seen < fe)) exit 1 }
' "${CUBESTOR_CONF}" || fail "threads must stay inside [common]"
for bad_threads in 0 -4 abc 1.5; do
  export CUBE_CUBESTOR_THREADS="${bad_threads}"
  if ( write_cubestor_conf ) >"${TMP_DIR}/bad-threads.out" 2>&1; then
    fail "invalid CUBE_CUBESTOR_THREADS='${bad_threads}' must be rejected"
  fi
  grep -Fq 'CUBE_CUBESTOR_THREADS must be a positive integer' "${TMP_DIR}/bad-threads.out" \
    || fail "invalid CUBE_CUBESTOR_THREADS='${bad_threads}' error must explain positive integer requirement"
done
unset CUBE_CUBESTOR_THREADS

echo "== all frontends emit default io-queues = 4 and honor CUBE_CUBESTOR_IO_QUEUES / legacy fallback"
for fe in nvme nbd ublk; do
  setup
  FRONTEND_TYPE="${fe}"
  write_cubestor_conf >/dev/null
  grep -qx "type = ${fe}" "${CUBESTOR_CONF}" || fail "${fe} frontend type not written"
  grep -qx 'io-queues = 4' "${CUBESTOR_CONF}" || fail "${fe} frontend must default to io-queues = 4"
  export CUBE_CUBESTOR_IO_QUEUES=8
  write_cubestor_conf >/dev/null
  grep -qx 'io-queues = 8' "${CUBESTOR_CONF}" || fail "${fe} frontend must honor CUBE_CUBESTOR_IO_QUEUES=8"
  unset CUBE_CUBESTOR_IO_QUEUES
done
setup
export CUBE_CUBESTOR_NVME_IO_QUEUES=6
write_cubestor_conf >/dev/null
grep -qx 'io-queues = 6' "${CUBESTOR_CONF}" || fail "legacy CUBE_CUBESTOR_NVME_IO_QUEUES must still act as fallback"
unset CUBE_CUBESTOR_NVME_IO_QUEUES
for bad_q in 0 -2 129 abc; do
  export CUBE_CUBESTOR_IO_QUEUES="${bad_q}"
  if ( write_cubestor_conf ) >"${TMP_DIR}/bad-q.out" 2>&1; then
    fail "invalid CUBE_CUBESTOR_IO_QUEUES='${bad_q}' must be rejected"
  fi
  grep -Fq 'CUBE_CUBESTOR_IO_QUEUES must be an integer in 1..=128' "${TMP_DIR}/bad-q.out" \
    || fail "invalid CUBE_CUBESTOR_IO_QUEUES='${bad_q}' error must explain range"
done
unset CUBE_CUBESTOR_IO_QUEUES

echo "== ublk emits default port 10810 and unsupported frontends fail fast"
setup
FRONTEND_TYPE=ublk
write_cubestor_conf >/dev/null
grep -qx 'type = ublk' "${CUBESTOR_CONF}" || fail "ublk frontend type not written"
grep -qx 'listen = 127.0.0.1:10810' "${CUBESTOR_CONF}" \
  || fail "ublk frontend must emit default listen = 127.0.0.1:10810"

UBLK_PORT=10820
write_cubestor_conf >/dev/null
grep -qx 'listen = 127.0.0.1:10820' "${CUBESTOR_CONF}" \
  || fail "ublk frontend must honor UBLK_PORT override"

for bad_fe in future-blk " nbd " ""; do
  FRONTEND_TYPE="${bad_fe}"
  if ( write_cubestor_conf ) >"${TMP_DIR}/bad-fe.out" 2>&1; then
    fail "unsupported FRONTEND_TYPE='${bad_fe}' must fail fast"
  fi
  grep -q 'unsupported CUBE_CUBESTOR_FRONTEND' "${TMP_DIR}/bad-fe.out" \
    || fail "unsupported FRONTEND_TYPE='${bad_fe}' error must explain valid values"
done

echo "== build_cubestord_security_args grants ublk permissions only in ublk mode and fails fast without ublk_drv"
sec_src="$(sed -n '/^cubestor_ublk_control_mm() {/,/^do_start() {/p' "${MOUNT_SH}" | sed '$d')"
[[ -n "${sec_src}" ]] || fail "build_cubestord_security_args not found in ${MOUNT_SH}"
eval "${sec_src}"

cubestord_security_args=()
build_cubestord_security_args nvme
[[ " ${cubestord_security_args[*]} " == *" --cap-drop ALL "* ]] || fail "nvme must drop ALL capabilities"
[[ " ${cubestord_security_args[*]} " != *" SYS_ADMIN "* ]] || fail "nvme must not add SYS_ADMIN"
[[ " ${cubestord_security_args[*]} " != *" seccomp=unconfined "* ]] || fail "nvme must not disable seccomp"

cubestor_ublk_control_mm() { printf 'a:77\n'; }
cubestor_ublk_char_major() { printf '244\n'; }
cubestord_security_args=()
build_cubestord_security_args ublk
[[ " ${cubestord_security_args[*]} " == *" --cap-add SYS_ADMIN "* ]] || fail "ublk must add SYS_ADMIN"
[[ " ${cubestord_security_args[*]} " == *" --security-opt seccomp=unconfined "* ]] || fail "ublk must set seccomp=unconfined"
[[ " ${cubestord_security_args[*]} " == *" --mount type=bind,source=/dev,target=/dev "* ]] || fail "ublk must bind-mount /dev"
[[ " ${cubestord_security_args[*]} " == *" --device-cgroup-rule=c 10:119 rwm "* ]] || fail "ublk must allow ublk-control major:minor (got: ${cubestord_security_args[*]})"
[[ " ${cubestord_security_args[*]} " == *" --device-cgroup-rule=c 244:* rwm "* ]] || fail "ublk must allow ublk-char major (got: ${cubestord_security_args[*]})"

cubestor_ublk_control_mm() { return 1; }
if ( build_cubestord_security_args ublk ) >"${TMP_DIR}/ublk-missing.out" 2>&1; then
  fail "ublk must fail fast when /dev/ublk-control is missing"
fi
grep -q 'ublk_drv' "${TMP_DIR}/ublk-missing.out" || fail "ublk missing-device error must mention ublk_drv"

echo
echo "cubestor reclaim env wiring tests: OK"
