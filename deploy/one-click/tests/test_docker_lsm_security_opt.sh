#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (c) 2026 Tencent Inc.
#
# Unit and end-to-end mock-docker tests for Docker LSM (AppArmor / SELinux)
# detection and --security-opt handling in scripts/common/docker_lsm.sh,
# cubestor-mount.sh, cube-jfs-mount.sh, and scripts/cubestor/check.sh.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
LSM_LIB="${ONE_CLICK_DIR}/scripts/common/docker_lsm.sh"
CUBESTOR_MOUNT="${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh"
JFS_MOUNT="${ONE_CLICK_DIR}/scripts/systemd/cube-jfs-mount.sh"
CUBESTOR_CHECK="${ONE_CLICK_DIR}/scripts/cubestor/check.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

assert_eq() {
  local want="$1" got="$2" label="$3"
  [[ "${got}" == "${want}" ]] || fail "${label}: want '${want}', got '${got}'"
}

assert_contains() {
  local haystack="$1" needle="$2" label="$3"
  [[ "${haystack}" == *"${needle}"* ]] || fail "${label}: expected '${needle}' in '${haystack}'"
}

assert_not_contains() {
  local haystack="$1" needle="$2" label="$3"
  [[ "${haystack}" != *"${needle}"* ]] || fail "${label}: did not expect '${needle}' in '${haystack}'"
}

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "== syntax checks"
for f in "${LSM_LIB}" "${CUBESTOR_MOUNT}" "${JFS_MOUNT}" "${CUBESTOR_CHECK}" "${BASH_SOURCE[0]}"; do
  bash -n "${f}"
done
if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -x --severity=warning -P "${ONE_CLICK_DIR}/scripts/systemd" "${LSM_LIB}" "${JFS_MOUNT}"
fi

# Build a fake docker binary driven by MOCK_DOCKER_* env vars so production
# scripts contain no test-only branches.
MOCK_BIN="${TMP_DIR}/mock-bin"
mkdir -p "${MOCK_BIN}"
cat > "${MOCK_BIN}/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
sub="${1:-}"
shift || true
case "${sub}" in
  info)
    if [[ -n "${MOCK_DOCKER_INFO_SLEEP:-}" ]]; then
      sleep "${MOCK_DOCKER_INFO_SLEEP}"
    fi
    if [[ "${MOCK_DOCKER_INFO_FAIL:-0}" == "1" ]]; then
      exit 1
    fi
    printf '%s\n' "${MOCK_DOCKER_SECOPTS:-}"
    ;;
  rm|stop|image|pull)
    exit 0
    ;;
  run)
    if [[ -n "${MOCK_DOCKER_RUN_LOG:-}" ]]; then
      printf '%s\n' "$*" >> "${MOCK_DOCKER_RUN_LOG}"
    fi
    if [[ " $* " == *" --name cube-sandbox-cubestord "* && -n "${MOCK_CUBESTORD_SOCK:-}" ]]; then
      python3 -c '
import os, socket, sys, time
path = sys.argv[1]
try:
    os.unlink(path)
except FileNotFoundError:
    pass
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(path)
s.listen(1)
time.sleep(0.4)
s.close()
' "${MOCK_CUBESTORD_SOCK}"
    elif [[ " $* " == *" --name cube-sandbox-cubestor-jfs "* ]]; then
      sleep 1
    fi
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
EOF
chmod 0755 "${MOCK_BIN}/docker"

# shellcheck source=../scripts/common/docker_lsm.sh
source "${LSM_LIB}"

LOG_FILE="${TMP_DIR}/lsm.log"
log() { printf '%s\n' "$*" >> "${LOG_FILE}"; }

printf 'Y\n' > "${TMP_DIR}/aa_y"
printf 'N\n' > "${TMP_DIR}/aa_n"
printf '1\n' > "${TMP_DIR}/se_1"
printf '0\n' > "${TMP_DIR}/se_0"

run_fuse_build() {
  : > "${LOG_FILE}"
  DOCKER_LSM_INFO_TIMEOUT_SECS="${DOCKER_LSM_INFO_TIMEOUT_SECS:-1}"
  PATH="${MOCK_BIN}:${PATH}" docker_lsm_build_fuse_security_opts "JuiceFS mount container"
}

echo "== Docker AppArmor enabled -> adds apparmor=unconfined and logs"
DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_n"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_missing"
MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="[name=apparmor name=seccomp,profile=builtin]" \
  run_fuse_build
assert_eq "--security-opt apparmor=unconfined" "${DOCKER_LSM_SECURITY_OPTS[*]}" "AppArmor enabled opts"
assert_contains "$(cat "${LOG_FILE}")" "Docker reports AppArmor enabled" "AppArmor log state"
assert_contains "$(cat "${LOG_FILE}")" "--security-opt apparmor=unconfined" "AppArmor log flag"

echo "== Docker AppArmor disabled (even when sysfs=Y) -> no AppArmor flag"
DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_missing"
MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="[name=seccomp,profile=builtin name=cgroupns]" \
  run_fuse_build
assert_eq "0" "${#DOCKER_LSM_SECURITY_OPTS[@]}" "AppArmor disabled opts count"
assert_eq "" "$(cat "${LOG_FILE}")" "no-LSM should not log"

echo "== Docker SELinux enabled + host enforcing -> warns only, no label=disable"
DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_n"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1"
MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="[name=selinux name=seccomp,profile=builtin]" \
  run_fuse_build
assert_eq "0" "${#DOCKER_LSM_SECURITY_OPTS[@]}" "SELinux enforcing must not add label=disable"
assert_contains "$(cat "${LOG_FILE}")" "Docker reports SELinux enabled and host SELinux is enforcing" "SELinux warning"
assert_contains "$(cat "${LOG_FILE}")" "AVC" "SELinux warning mentions AVC"

echo "== Docker SELinux disabled + host enforcing -> no warning, no flags"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1"
MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="[name=seccomp,profile=builtin]" \
  run_fuse_build
assert_eq "0" "${#DOCKER_LSM_SECURITY_OPTS[@]}" "Docker SELinux off opts count"
assert_eq "" "$(cat "${LOG_FILE}")" "Docker SELinux off should not warn"

echo "== Docker SELinux enabled + host permissive -> no warning, no flags"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_0"
MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="[name=selinux name=seccomp,profile=builtin]" \
  run_fuse_build
assert_eq "0" "${#DOCKER_LSM_SECURITY_OPTS[@]}" "SELinux permissive opts count"
assert_eq "" "$(cat "${LOG_FILE}")" "SELinux permissive should not warn"

echo "== Both AppArmor and SELinux enabled + enforcing -> applies each rule independently"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1"
MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="[name=apparmor name=selinux name=seccomp,profile=builtin]" \
  run_fuse_build
assert_eq "--security-opt apparmor=unconfined" "${DOCKER_LSM_SECURITY_OPTS[*]}" "both LSM active adds only apparmor=unconfined"
assert_contains "$(cat "${LOG_FILE}")" "Docker reports AppArmor enabled" "both LSM logs AppArmor"
assert_contains "$(cat "${LOG_FILE}")" "Docker reports SELinux enabled" "both LSM warns SELinux"

echo "== Docker query fails (even when sysfs AppArmor=Y and SELinux=1) -> fail closed"
DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1"
MOCK_DOCKER_INFO_FAIL=1 MOCK_DOCKER_INFO_SLEEP="" \
  MOCK_DOCKER_SECOPTS="" \
  run_fuse_build
assert_eq "0" "${#DOCKER_LSM_SECURITY_OPTS[@]}" "query failure must not relax confinement"
assert_contains "$(cat "${LOG_FILE}")" "failed to query Docker SecurityOptions" "query failure warning"

echo "== Docker query times out -> fail closed"
DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y"
DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1"
DOCKER_LSM_INFO_TIMEOUT_SECS=1 \
  MOCK_DOCKER_INFO_FAIL=0 MOCK_DOCKER_INFO_SLEEP="3" \
  MOCK_DOCKER_SECOPTS="[name=apparmor]" \
  run_fuse_build
assert_eq "0" "${#DOCKER_LSM_SECURITY_OPTS[@]}" "query timeout must not relax confinement"
assert_contains "$(cat "${LOG_FILE}")" "failed to query Docker SecurityOptions" "query timeout warning"

# Shared mock host tools for end-to-end mount script tests.
E2E_BIN="${TMP_DIR}/e2e-bin"
mkdir -p "${E2E_BIN}"
ln -s "${MOCK_BIN}/docker" "${E2E_BIN}/docker"
cat > "${E2E_BIN}/mountpoint" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${E2E_BIN}/mount" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${E2E_BIN}/umount" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${E2E_BIN}/fusermount" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${E2E_BIN}/modprobe" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${E2E_BIN}/findmnt" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  *"/share"*|*"/jfs"*) echo "fuse.juicefs" ;;
  *) echo "xfs" ;;
esac
EOF
chmod 0755 "${E2E_BIN}/mountpoint" "${E2E_BIN}/mount" "${E2E_BIN}/umount" \
  "${E2E_BIN}/fusermount" "${E2E_BIN}/modprobe" "${E2E_BIN}/findmnt"

# Stage runnable copies that only adjust /run/cubestor (unprivileged runner) and
# /dev/fuse if the test host lacks a FUSE char device.
E2E_ROOT="${TMP_DIR}/e2e-root"
mkdir -p "${E2E_ROOT}/scripts/systemd" "${E2E_ROOT}/scripts/common"
ln -s "${ONE_CLICK_DIR}/scripts/common/docker_lsm.sh" "${E2E_ROOT}/scripts/common/docker_lsm.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh" "${E2E_ROOT}/scripts/common/cubestor_quota.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/cubestor_env.sh" "${E2E_ROOT}/scripts/common/cubestor_env.sh"
cp "${JFS_MOUNT}" "${E2E_ROOT}/scripts/systemd/cube-jfs-mount.sh"
sed "s|CUBESTORD_RUN_DIR=\"/run/cubestor\"|CUBESTORD_RUN_DIR=\"${TMP_DIR}/run/cubestor\"|" \
  "${CUBESTOR_MOUNT}" > "${E2E_ROOT}/scripts/systemd/cubestor-mount.sh"
if [[ ! -c /dev/fuse ]]; then
  sed -i 's/\[\[ -c \/dev\/fuse \]\]/true/g; s/\[\[ ! -c \/dev\/fuse \]\]/false/g' \
    "${E2E_ROOT}/scripts/systemd/cube-jfs-mount.sh" \
    "${E2E_ROOT}/scripts/systemd/cubestor-mount.sh"
fi
chmod 0755 "${E2E_ROOT}/scripts/systemd/cube-jfs-mount.sh" "${E2E_ROOT}/scripts/systemd/cubestor-mount.sh"

echo "== e2e cube-jfs-mount.sh final docker run arguments"
jfs_run_log="${TMP_DIR}/jfs-docker-run.log"
: > "${jfs_run_log}"
PATH="${E2E_BIN}:${PATH}" \
  MOCK_DOCKER_RUN_LOG="${jfs_run_log}" \
  MOCK_DOCKER_SECOPTS="[name=apparmor name=selinux name=seccomp,profile=builtin]" \
  DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  CUBE_JFS_META_URL="redis://example.invalid:6380/0" \
  CUBE_JFS_MOUNT_PATH="${TMP_DIR}/jfs" \
  CUBE_JFS_CACHE_DIR="${TMP_DIR}/jfs-cache" \
  bash "${E2E_ROOT}/scripts/systemd/cube-jfs-mount.sh" start >/dev/null
jfs_args="$(cat "${jfs_run_log}")"
assert_contains "${jfs_args}" "--security-opt apparmor=unconfined" "cube-jfs-mount.sh adds apparmor=unconfined"
assert_not_contains "${jfs_args}" "label=disable" "cube-jfs-mount.sh must not add label=disable"

: > "${jfs_run_log}"
PATH="${E2E_BIN}:${PATH}" \
  MOCK_DOCKER_RUN_LOG="${jfs_run_log}" \
  MOCK_DOCKER_INFO_FAIL=1 \
  DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y" \
  DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  CUBE_JFS_META_URL="redis://example.invalid:6380/0" \
  CUBE_JFS_MOUNT_PATH="${TMP_DIR}/jfs" \
  CUBE_JFS_CACHE_DIR="${TMP_DIR}/jfs-cache" \
  bash "${E2E_ROOT}/scripts/systemd/cube-jfs-mount.sh" start >/dev/null
jfs_args="$(cat "${jfs_run_log}")"
assert_not_contains "${jfs_args}" "--security-opt" "cube-jfs-mount.sh fails closed when docker info fails"

echo "== e2e cubestor-mount.sh final docker run arguments (JuiceFS and cubestord)"
cs_run_log="${TMP_DIR}/cubestor-docker-run.log"
cs_sock="${TMP_DIR}/run/cubestor/cubestord.ctl"
: > "${cs_run_log}"
PATH="${E2E_BIN}:${PATH}" \
  MOCK_DOCKER_RUN_LOG="${cs_run_log}" \
  MOCK_CUBESTORD_SOCK="${cs_sock}" \
  MOCK_DOCKER_SECOPTS="[name=apparmor name=selinux name=seccomp,profile=builtin]" \
  DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  CUBE_CUBESTOR_META_URL="redis://example.invalid:6381/0" \
  CUBE_CUBESTOR_SHARE_DIR="${TMP_DIR}/share" \
  CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}/local" \
  CUBE_CUBESTOR_CACHE_DIR="${TMP_DIR}/cache" \
  CUBE_CUBESTOR_LOCAL_QUOTA=0 \
  CUBE_CUBESTOR_FRONTEND=nvme \
  CUBE_CUBESTOR_CONTROL_SOCKET="${cs_sock}" \
  CUBE_CUBESTOR_CONFIG_PATH="${TMP_DIR}/cubestor.conf" \
  CUBE_CUBESTOR_LOG_FILE="${TMP_DIR}/log/cubestord.log" \
  bash "${E2E_ROOT}/scripts/systemd/cubestor-mount.sh" start >/dev/null 2>&1 || true

cs_jfs_line="$(grep -F -- "--name cube-sandbox-cubestor-jfs" "${cs_run_log}" || true)"
cs_daemon_line="$(grep -F -- "--name cube-sandbox-cubestord" "${cs_run_log}" || true)"
[[ -n "${cs_jfs_line}" ]] || fail "cubestor-mount.sh did not invoke JuiceFS docker run"
[[ -n "${cs_daemon_line}" ]] || fail "cubestor-mount.sh did not invoke cubestord docker run"
assert_contains "${cs_jfs_line}" "--security-opt apparmor=unconfined" "cubestor JuiceFS adds apparmor=unconfined"
assert_not_contains "${cs_jfs_line}" "label=disable" "cubestor JuiceFS must not add label=disable"
assert_contains "${cs_daemon_line}" "--cap-drop ALL" "cubestord keeps --cap-drop ALL"
assert_contains "${cs_daemon_line}" "--security-opt no-new-privileges:true" "cubestord keeps no-new-privileges"
assert_not_contains "${cs_daemon_line}" "apparmor=unconfined" "cubestord must not add apparmor=unconfined"
assert_not_contains "${cs_daemon_line}" "label=disable" "cubestord must not add label=disable"

: > "${cs_run_log}"
PATH="${E2E_BIN}:${PATH}" \
  MOCK_DOCKER_RUN_LOG="${cs_run_log}" \
  MOCK_CUBESTORD_SOCK="${cs_sock}" \
  MOCK_DOCKER_INFO_FAIL=1 \
  DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y" \
  DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  CUBE_CUBESTOR_META_URL="redis://example.invalid:6381/0" \
  CUBE_CUBESTOR_SHARE_DIR="${TMP_DIR}/share" \
  CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}/local" \
  CUBE_CUBESTOR_CACHE_DIR="${TMP_DIR}/cache" \
  CUBE_CUBESTOR_LOCAL_QUOTA=0 \
  CUBE_CUBESTOR_FRONTEND=nvme \
  CUBE_CUBESTOR_CONTROL_SOCKET="${cs_sock}" \
  CUBE_CUBESTOR_CONFIG_PATH="${TMP_DIR}/cubestor.conf" \
  CUBE_CUBESTOR_LOG_FILE="${TMP_DIR}/log/cubestord.log" \
  bash "${E2E_ROOT}/scripts/systemd/cubestor-mount.sh" start >/dev/null 2>&1 || true

cs_jfs_line="$(grep -F -- "--name cube-sandbox-cubestor-jfs" "${cs_run_log}" || true)"
[[ -n "${cs_jfs_line}" ]] || fail "cubestor-mount.sh (fail-closed) did not invoke JuiceFS docker run"
assert_not_contains "${cs_jfs_line}" "--security-opt" "cubestor JuiceFS fails closed when docker info fails"

echo "== check.sh dep reports confirmed LSM, Docker-SELinux-off, and unavailable Docker states"
dep_bin="${TMP_DIR}/dep-bin"
mkdir -p "${dep_bin}" "${TMP_DIR}/dep-tree/scripts/cubestor" "${TMP_DIR}/dep-tree/scripts/common"
ln -s "${MOCK_BIN}/docker" "${dep_bin}/docker"
cat > "${dep_bin}/modprobe" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${dep_bin}/modinfo" <<'EOF'
#!/bin/sh
echo "/lib/modules/fake/$3.ko"
EOF
cat > "${dep_bin}/findmnt" <<'EOF'
#!/bin/sh
case "$*" in
  *"-o TARGET"*) echo "/" ;;
  *"-o FSTYPE"*) echo "xfs" ;;
  *) echo "xfs" ;;
esac
EOF
chmod 0755 "${dep_bin}/modprobe" "${dep_bin}/modinfo" "${dep_bin}/findmnt"
sed '/id -u/s/.*/true/' "${CUBESTOR_CHECK}" > "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh" "${TMP_DIR}/dep-tree/scripts/common/cubestor_quota.sh"
ln -s "${LSM_LIB}" "${TMP_DIR}/dep-tree/scripts/common/docker_lsm.sh"
chmod 0755 "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh"

dep_out="$(
  PATH="${dep_bin}:${PATH}" \
    CUBE_INSTALL_PREFIX="${TMP_DIR}/no-env-prefix" \
    CUBE_CUBESTOR_FRONTEND=nvme \
    CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}" \
    CUBE_CUBESTOR_LOCAL_QUOTA=0 \
    MOCK_DOCKER_SECOPTS="[name=apparmor name=selinux]" \
    DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    bash "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh" dep
)"
assert_contains "${dep_out}" "Docker AppArmor is enabled" "check.sh dep reports confirmed AppArmor"
assert_contains "${dep_out}" "--security-opt apparmor=unconfined" "check.sh dep explains AppArmor flag"
assert_contains "${dep_out}" "Docker SELinux is enabled and host SELinux is enforcing" "check.sh dep warns SELinux"
assert_not_contains "${dep_out}" "label=disable" "check.sh dep must not promise label=disable"

dep_out="$(
  PATH="${dep_bin}:${PATH}" \
    CUBE_INSTALL_PREFIX="${TMP_DIR}/no-env-prefix" \
    CUBE_CUBESTOR_FRONTEND=nvme \
    CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}" \
    CUBE_CUBESTOR_LOCAL_QUOTA=0 \
    MOCK_DOCKER_SECOPTS="[name=seccomp,profile=builtin]" \
    DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    bash "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh" dep
)"
assert_contains "${dep_out}" "Docker AppArmor is not enabled" "check.sh dep reports AppArmor disabled"
assert_contains "${dep_out}" "Docker SELinux is not enabled" "check.sh dep distinguishes host vs Docker SELinux"

dep_out="$(
  PATH="${dep_bin}:${PATH}" \
    CUBE_INSTALL_PREFIX="${TMP_DIR}/no-env-prefix" \
    CUBE_CUBESTOR_FRONTEND=nvme \
    CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}" \
    CUBE_CUBESTOR_LOCAL_QUOTA=0 \
    MOCK_DOCKER_INFO_FAIL=1 \
    DOCKER_LSM_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y" \
    DOCKER_LSM_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    bash "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh" dep
)"
assert_contains "${dep_out}" "Docker SecurityOptions unavailable" "check.sh dep reports unknown Docker state"
assert_contains "${dep_out}" "host kernel AppArmor is enabled" "check.sh dep surfaces sysfs AppArmor hint"
assert_contains "${dep_out}" "host SELinux is enforcing" "check.sh dep surfaces sysfs SELinux hint"

echo
echo "test_docker_lsm_security_opt: OK"
