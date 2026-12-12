#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the Cubestor node-local XFS project quota
# (scripts/common/cubestor_quota.sh).
#
# Covers the size parser and the decision logic of cubestor_quota_apply --
# disabled/garbage values, a filesystem mounted without prjquota, a project ID
# already owned by another tree, and a shrink below current usage. XFS itself is
# faked by overriding the xfs_* wrappers, so this runs anywhere (no loop device,
# no root, no prjquota support) and stays in the cloud-free one-click suite.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
QUOTA_LIB="${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh"

# shellcheck source=../scripts/common/cubestor_quota.sh
source "${QUOTA_LIB}"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

assertEquals() {
  local want="$1" got="$2" label="$3"
  [[ "${want}" == "${got}" ]] || fail "${label}: got '${got}' want '${want}'"
}

# assertRc WANT_RC LABEL -- runs the rest as a command and compares its status.
assertRc() {
  local want="$1" label="$2"
  shift 2
  local rc=0
  "$@" >/dev/null 2>&1 || rc=$?
  [[ "${rc}" -eq "${want}" ]] || fail "${label}: rc ${rc} want ${want}"
}

echo "== size parser"
assertEquals 20480 "$(cubestor_quota_parse_mib 20G)" "20G"
assertEquals 20480 "$(cubestor_quota_parse_mib 20g)" "20g (lower case)"
assertEquals 20480 "$(cubestor_quota_parse_mib 20GiB)" "20GiB"
assertEquals 20480 "$(cubestor_quota_parse_mib 20GB)" "20GB (xfs_quota itself rejects this spelling)"
assertEquals 20480 "$(cubestor_quota_parse_mib 20480M)" "20480M"
assertEquals 20480 "$(cubestor_quota_parse_mib 20480MiB)" "20480MiB"
assertEquals 20480 "$(cubestor_quota_parse_mib ' 20G ')" "surrounding whitespace"
assertEquals 21474836480 "$(cubestor_quota_parse_mib 21474836480)" "bare number is MiB, never bytes"
assertEquals 1048576 "$(cubestor_quota_parse_mib 1T)" "1T"
assertEquals 1 "$(cubestor_quota_parse_mib 1024K)" "1024K"
# A bare number is MiB, matching CUBE_CUBESTOR_CACHE_SIZE_MB in the same env
# file, so 102400 means 100 GiB rather than 100 KiB.
assertEquals 102400 "$(cubestor_quota_parse_mib 102400)" "bare number is MiB"
assertEquals 20480 "$(cubestor_quota_parse_mib 20480)" "bare number equal to 20G"
# Sub-MiB values must not round down to 0: 0 means "no limit", the opposite of
# what a tiny quota asks for.
assertRc 1 "sub-MiB size rejected" cubestor_quota_parse_mib 1K
# Disabled spellings are a distinct (non-error) outcome so callers can tell
# "operator turned it off" from "operator typed garbage".
assertRc 2 "0 disables" cubestor_quota_parse_mib 0
assertRc 2 "off disables" cubestor_quota_parse_mib off
assertRc 2 "empty disables" cubestor_quota_parse_mib ''
assertRc 1 "abc rejected" cubestor_quota_parse_mib abc
assertRc 1 "20X rejected" cubestor_quota_parse_mib 20X
assertRc 1 "negative rejected" cubestor_quota_parse_mib -5G
assertRc 1 "overflow-ish length rejected" cubestor_quota_parse_mib 999999999999999999999G

# Fake XFS tooling. Each test sets the state these wrappers report.
FAKE_STATE="on"
FAKE_DIR_PROJID="0"
FAKE_USED_MIB="0"
FAKE_PROJECT_OTHER_USED_MIB="0"
FAKE_SET_LIMIT_OK=1
FAKE_XFS_QUOTA_PRESENT=1

xfs_quota() {
  [[ "${FAKE_XFS_QUOTA_PRESENT}" == "1" ]] || return 127
  local all="$*" mountpoint="${*: -1}" id
  case "${all}" in
    *"state -p"*)
      # Real xfs_quota prints nothing on a noquota filesystem.
      [[ "${FAKE_STATE}" == "on" ]] &&
        printf 'Project quota state on %s (/dev/fake)\n  Accounting: ON\n  Enforcement: ON\n' "${mountpoint}"
      return 0
      ;;
    *"quota -p -b -N"*)
      # DEVICE USED SOFT HARD GRACE FLAGS MOUNTPOINT, in 1 KiB blocks.
      [[ "${all}" =~ quota\ -p\ -b\ -N\ ([0-9]+) ]] && id="${BASH_REMATCH[1]}"
      local used_mib="${FAKE_USED_MIB}"
      # A project ID can only be "someone else's" while our dir is not tagged
      # with it; once tagged, the same usage is ours.
      if [[ "${id}" != "${FAKE_DIR_PROJID}" ]]; then
        used_mib="${FAKE_PROJECT_OTHER_USED_MIB}"
      fi
      [[ "${used_mib}" == "0" ]] && return 0
      printf '/dev/fake %d 0 0 00 [--------] %s\n' "$((used_mib * 1024))" "${mountpoint}"
      return 0
      ;;
    *"project -s"*)
      [[ "${FAKE_SET_LIMIT_OK}" == "1" ]] || return 1
      FAKE_DIR_PROJID="4242"
      return 0
      ;;
    *"limit -p"*)
      [[ "${FAKE_SET_LIMIT_OK}" == "1" ]] || return 1
      return 0
      ;;
  esac
  return 0
}

# Real xfs_io always prints a projid line, with 0 meaning "not in a project".
xfs_io() { printf 'fsxattr.projid = %s\n' "${FAKE_DIR_PROJID:-0}"; }

command() {
  # Only the xfs availability probe is intercepted; everything else passes through.
  if [[ "$1" == "-v" && ( "$2" == "xfs_quota" || "$2" == "xfs_io" ) ]]; then
    [[ "${FAKE_XFS_QUOTA_PRESENT}" == "1" ]] && return 0
    return 1
  fi
  builtin command "$@"
}

findmnt() {
  # Pretend PATH lives on /fake/mnt.
  printf '/fake/mnt\n'
}

FAKE_LOCAL="${TMPDIR:-/tmp}/cubestor-quota-test-local"
mkdir -p "${FAKE_LOCAL}"

reset_fake_state() {
  FAKE_STATE="on"
  FAKE_DIR_PROJID="0"
  FAKE_USED_MIB="0"
  FAKE_PROJECT_OTHER_USED_MIB="0"
  FAKE_SET_LIMIT_OK=1
  FAKE_XFS_QUOTA_PRESENT=1
}

echo "== disabled and invalid values never touch the filesystem"
reset_fake_state
assertRc 0 "0 is a no-op" cubestor_quota_apply "${FAKE_LOCAL}" 0 4242
assertRc 0 "off is a no-op" cubestor_quota_apply "${FAKE_LOCAL}" off 4242
assertRc 0 "empty is a no-op" cubestor_quota_apply "${FAKE_LOCAL}" "" 4242
# Invalid values are reported but must not abort the data plane.
assertRc 1 "garbage is reported" cubestor_quota_apply "${FAKE_LOCAL}" 20X 4242

echo "== filesystem mounted without prjquota"
reset_fake_state
FAKE_STATE="off"
assertRc 1 "quota skipped without prjquota" cubestor_quota_apply "${FAKE_LOCAL}" 20G 4242
# A noquota mount must not be mistaken for an error by the state probe, or the
# warning path would be skipped in favour of a hard failure.
assertEquals off "$(cubestor_quota_state /fake/mnt)" "state probe reports off"

echo "== xfsprogs missing"
reset_fake_state
FAKE_XFS_QUOTA_PRESENT=0
assertRc 1 "missing xfs_quota is reported" cubestor_quota_apply "${FAKE_LOCAL}" 20G 4242

echo "== apply, grow, and re-apply"
reset_fake_state
assertRc 0 "fresh apply" cubestor_quota_apply "${FAKE_LOCAL}" 20G 4242
assertEquals 4242 "$(cubestor_quota_dir_project_id "${FAKE_LOCAL}")" "dir tagged after apply"
reset_fake_state
FAKE_DIR_PROJID="4242"
FAKE_USED_MIB="512"
assertRc 0 "re-apply on an already tagged dir" cubestor_quota_apply "${FAKE_LOCAL}" 40G 4242

echo "== shrink below current usage is refused"
reset_fake_state
FAKE_DIR_PROJID="4242"
FAKE_USED_MIB="2048"
assertRc 1 "shrink refused" cubestor_quota_apply "${FAKE_LOCAL}" 1G 4242

echo "== project ID owned by another tree"
reset_fake_state
FAKE_PROJECT_OTHER_USED_MIB="64"
assertRc 1 "collision refused" cubestor_quota_apply "${FAKE_LOCAL}" 20G 4242
assertEquals 0 "$(cubestor_quota_dir_project_id "${FAKE_LOCAL}")" "collision leaves dir untagged"

echo "== usage parsing"
reset_fake_state
FAKE_DIR_PROJID="4242"
FAKE_USED_MIB="1536"
assertEquals 1536 "$(cubestor_quota_project_used_mib /fake/mnt 4242)" "used MiB parsed from quota rows"
reset_fake_state
assertEquals 0 "$(cubestor_quota_project_used_mib /fake/mnt 4242)" "absent project reports 0"

rm -rf "${FAKE_LOCAL}"

echo
if (( failures > 0 )); then
  echo "cubestor quota tests: ${failures} failure(s)" >&2
  exit 1
fi
echo "cubestor quota tests: OK"
