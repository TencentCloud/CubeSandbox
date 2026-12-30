#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# A fresh install turns Cubestor on. An upgrade that never stored the key leaves it off.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"
# shellcheck source=../scripts/common/cubestor_env.sh
source "${ONE_CLICK_DIR}/scripts/common/cubestor_env.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_contains() { grep -Fq -- "$2" "$1" || fail "expected $1 to contain: $2"; }
assert_eq() { [[ "$1" == "$2" ]] || fail "expected '$2', got '$1'"; }

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

new="${TMP_DIR}/new.example"
old="${TMP_DIR}/old.env"
out="${TMP_DIR}/out.env"
diff="${TMP_DIR}/diff.txt"
printf 'ONE_CLICK_ENABLE_CUBESTOR=1\n' > "${new}"
printf 'CUBE_SANDBOX_MYSQL_PORT=3306\n' > "${old}"
merge_env_three_way "${new}" "${old}" "" "" "${out}" "${diff}" 2>/dev/null
grep -qx 'ONE_CLICK_ENABLE_CUBESTOR=0' "${out}" || fail "v0.8 upgrade must keep Cubestor off"

enable="${ONE_CLICK_DIR}/scripts/cubestor/enable.sh"
install="${ONE_CLICK_DIR}/install.sh"
helper="${ONE_CLICK_DIR}/scripts/common/cubestor_env.sh"
assert_contains "${enable}" 'ONE_CLICK_DEPLOY_ROLE'
assert_contains "${enable}" 'bash "${SCRIPT_DIR}/init.sh"'
assert_contains "${enable}" '[[ "${role}" != "compute" ]]'
assert_contains "${enable}" 'bash "${SCRIPT_DIR}/mount.sh"'
assert_contains "${enable}" 'minio-postcheck.sh'
assert_contains "${enable}" 'cubestor_env.sh'
assert_contains "${install}" 'initializing Cubestor JuiceFS volume (control node)'
assert_contains "${install}" 'DEPLOY_ROLE}" != "compute"'
assert_contains "${install}" 'minio-postcheck.sh'
assert_contains "${install}" 'CUBESTOR_START_RC'
assert_contains "${install}" 'ONE_CLICK_TOGGLE_ENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]'
assert_contains "${install}" 'ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]'

reset_meta() {
  unset CUBE_CUBESTOR_META_URL CUBE_CUBESTOR_META_PASSWORD CUBE_CUBESTOR_BUCKET \
    ONE_CLICK_CONTROL_PLANE_IP ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR CUBE_SANDBOX_NODE_IP \
    CUBE_SANDBOX_MINIO_ENABLED CUBE_S3_ENDPOINT || true
  CUBE_CUBESTOR_META_URL=""
  CUBE_CUBESTOR_META_PASSWORD=""
  CUBE_CUBESTOR_BUCKET=""
}

reset_meta
ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR="10.1.2.3:8089"
cubestor_derive_meta_defaults compute
assert_eq "${CUBE_CUBESTOR_META_URL}" "redis://10.1.2.3:6381/0"
assert_eq "${CUBE_CUBESTOR_META_PASSWORD}" ""

reset_meta
CUBE_SANDBOX_NODE_IP="10.0.0.8"
cubestor_derive_meta_defaults control
assert_eq "${CUBE_CUBESTOR_META_URL}" "redis://10.0.0.8:6381/0"
[[ ${#CUBE_CUBESTOR_META_PASSWORD} -eq 24 ]] || fail "control node must generate a 24-char password (got len=${#CUBE_CUBESTOR_META_PASSWORD})"
[[ "${CUBE_CUBESTOR_META_PASSWORD}" != "cube_stor_redis_pass" ]] || fail "control node must not use hardcoded cube_stor_redis_pass"
assert_eq "${CUBESTOR_META_PASSWORD_GENERATED}" "1"
first_pw="${CUBE_CUBESTOR_META_PASSWORD}"

reset_meta
CUBE_SANDBOX_NODE_IP="10.0.0.8"
cubestor_derive_meta_defaults control
[[ "${CUBE_CUBESTOR_META_PASSWORD}" != "${first_pw}" ]] || fail "generated passwords must be random"

# Existing stored password is kept (never overwritten on upgrade).
reset_meta
CUBE_SANDBOX_NODE_IP="10.0.0.8"
CUBE_CUBESTOR_META_PASSWORD="existing-custom-pass"
cubestor_derive_meta_defaults control
assert_eq "${CUBE_CUBESTOR_META_PASSWORD}" "existing-custom-pass"
assert_eq "${CUBESTOR_META_PASSWORD_GENERATED}" "0"

# Compute node using default-derived Redis without a password fails fast.
reset_meta
ONE_CLICK_ENABLE_CUBESTOR=1
ONE_CLICK_CONTROL_PLANE_IP="10.1.2.3"
cubestor_derive_meta_defaults compute
set +e
( die() { printf '%s\n' "$*" >&2; exit 9; }; cubestor_require_compute_meta_password compute ) 2>"${TMP_DIR}/comp-pw.err"
comp_pw_rc=$?
set -e
[[ "${comp_pw_rc}" -eq 9 ]] || fail "compute node missing meta password must fail (rc=${comp_pw_rc})"
grep -q "CUBE_CUBESTOR_META_PASSWORD=" "${TMP_DIR}/comp-pw.err" || fail "missing copy hint in compute password error"

reset_meta
CUBE_CUBESTOR_META_URL="redis://:s3cret@redis.example:6379/0"
cubestor_derive_meta_defaults control
assert_eq "${CUBE_CUBESTOR_META_URL}" "redis://:s3cret@redis.example:6379/0"
assert_eq "${CUBE_CUBESTOR_META_PASSWORD}" ""
cubestor_url_has_password "${CUBE_CUBESTOR_META_URL}" || fail "embedded password was not detected"

reset_meta
CUBE_CUBESTOR_META_URL="redis://redis.example:6379/0"
cubestor_derive_meta_defaults control
assert_eq "${CUBE_CUBESTOR_META_PASSWORD}" ""
if cubestor_url_has_password "${CUBE_CUBESTOR_META_URL}"; then
  fail "passwordless URL was treated as having a password"
fi

die() { printf '%s\n' "$*" >&2; exit 7; }
cubestor_kernel_module_ready() { return 0; }

# Known frontends (nvme, nbd, ublk) pass when their kernel modules are ready;
# missing modules and unsupported frontends fail fast.
cubestor_check_kernel_and_ports nvme >/dev/null
cubestor_check_kernel_and_ports nbd >/dev/null
cubestor_check_kernel_and_ports ublk >/dev/null
if ( cubestor_kernel_module_ready() { [[ "$1" != "ublk_drv" ]]; }; cubestor_check_kernel_and_ports ublk ) >/dev/null 2>&1; then
  fail "missing ublk_drv must fail cubestor_check_kernel_and_ports"
fi
if ( cubestor_check_kernel_and_ports future-blk ) >/dev/null 2>&1; then
  fail "unsupported frontend must fail cubestor_check_kernel_and_ports"
fi

# Explicit 0 is operator intent, so the v0.8 hint must not be selected.
dotenv="${TMP_DIR}/explicit-off.env"
printf 'ONE_CLICK_ENABLE_CUBESTOR=0\n' > "${dotenv}"
reset_toggle_vars() { unset ONE_CLICK_ENABLE_CUBESTOR || true; }
reset_toggle_vars
snapshot_one_click_toggles "${dotenv}"
ONE_CLICK_ENABLE_CUBESTOR=0
legacy=0
if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" != "1" \
      && "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" != "0" \
      && "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" != "0" ]]; then
  legacy=1
fi
[[ "${legacy}" == "0" ]] || fail "explicit ONE_CLICK_ENABLE_CUBESTOR=0 must not look like a v0.8 upgrade"
[[ "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" == "0" ]] \
  || fail "dotenv 0 must be recorded as explicit intent"

bin="${TMP_DIR}/bin"
mkdir -p "${bin}" "${TMP_DIR}/prefix/scripts/systemd" "${TMP_DIR}/tree/scripts/cubestor" "${TMP_DIR}/tree/scripts/common" "${TMP_DIR}/tree/scripts/systemd"
cat > "${bin}/modinfo" <<'EOF'
#!/bin/sh
echo "/lib/modules/test.ko"
EOF
cat > "${bin}/findmnt" <<'EOF'
#!/bin/sh
echo xfs
EOF
cat > "${bin}/systemctl" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >> "${SYSTEMCTL_LOG}"
exit 0
EOF
cat > "${TMP_DIR}/prefix/scripts/systemd/minio-postcheck.sh" <<'EOF'
#!/bin/sh
printf 'postcheck\n' >> "${ACTION_LOG}"
EOF
cat > "${TMP_DIR}/tree/scripts/cubestor/init.sh" <<'EOF'
#!/bin/sh
printf 'init\n' >> "${ACTION_LOG}"
EOF
cat > "${TMP_DIR}/tree/scripts/cubestor/mount.sh" <<'EOF'
#!/bin/sh
printf 'mount\n' >> "${ACTION_LOG}"
EOF
sed '/id -u/s/.*/true/' "${enable}" > "${TMP_DIR}/tree/scripts/cubestor/enable.sh"
chmod 0755 "${bin}/modinfo" "${bin}/findmnt" "${bin}/systemctl" \
  "${TMP_DIR}/prefix/scripts/systemd/minio-postcheck.sh" \
  "${TMP_DIR}/tree/scripts/cubestor/init.sh" \
  "${TMP_DIR}/tree/scripts/cubestor/mount.sh" \
  "${TMP_DIR}/tree/scripts/cubestor/enable.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/cubestor_env.sh" "${TMP_DIR}/tree/scripts/common/cubestor_env.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh" "${TMP_DIR}/tree/scripts/common/cubestor_quota.sh"
# The copied enable.sh resolves postcheck from CUBE_INSTALL_PREFIX, not this tree.
ln -s "${TMP_DIR}/prefix/scripts/systemd/minio-postcheck.sh" "${TMP_DIR}/tree/scripts/systemd/minio-postcheck.sh"

run_enable() {
  local env_body="$1"
  ACTION_LOG="${TMP_DIR}/actions"
  SYSTEMCTL_LOG="${TMP_DIR}/systemctl.log"
  : > "${ACTION_LOG}"
  : > "${SYSTEMCTL_LOG}"
  printf '%s\n' "${env_body}" > "${TMP_DIR}/prefix/.one-click.env"
  chmod 600 "${TMP_DIR}/prefix/.one-click.env"
  PATH="${bin}:${PATH}" \
    CUBE_INSTALL_PREFIX="${TMP_DIR}/prefix" \
    ACTION_LOG="${ACTION_LOG}" \
    SYSTEMCTL_LOG="${SYSTEMCTL_LOG}" \
    bash "${TMP_DIR}/tree/scripts/cubestor/enable.sh"
}

run_enable $'ONE_CLICK_DEPLOY_ROLE=control\nCUBE_SANDBOX_NODE_IP=10.0.0.8\nCUBE_SANDBOX_MINIO_ENABLED=1\nCUBE_S3_ENDPOINT=http://10.0.0.8:9000\n'
grep -qx postcheck "${ACTION_LOG}" || fail "control enable must create the MinIO bucket"
grep -qx init "${ACTION_LOG}" || fail "control enable must initialize the volume"
grep -qx mount "${ACTION_LOG}" || fail "control enable must mount"
grep -q 'start cube-sandbox-minio.service' "${SYSTEMCTL_LOG}" || fail "control enable must start MinIO"
# shellcheck disable=SC1090
source "${TMP_DIR}/prefix/.one-click.env"
assert_eq "${CUBE_CUBESTOR_META_URL}" "redis://10.0.0.8:6381/0"
[[ ${#CUBE_CUBESTOR_META_PASSWORD} -eq 24 ]] || fail "control enable must generate a 24-char password"
[[ "${CUBE_CUBESTOR_META_PASSWORD}" != "cube_stor_redis_pass" ]] || fail "control enable must not write hardcoded password"
assert_eq "${ONE_CLICK_ENABLE_CUBESTOR}" "1"

# Compute enable without password fails fast; with copied password succeeds.
set +e
run_enable $'ONE_CLICK_DEPLOY_ROLE=compute\nONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR=10.9.8.7:8089\nCUBE_SANDBOX_MINIO_ENABLED=0\n' >/dev/null 2>"${TMP_DIR}/enable-comp.err"
enable_comp_rc=$?
set -e
[[ "${enable_comp_rc}" -ne 0 ]] || fail "compute enable without password must fail"
grep -q 'CUBE_CUBESTOR_META_PASSWORD' "${TMP_DIR}/enable-comp.err" || fail "compute enable error must mention CUBE_CUBESTOR_META_PASSWORD"

run_enable $'ONE_CLICK_DEPLOY_ROLE=compute\nONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR=10.9.8.7:8089\nCUBE_CUBESTOR_META_PASSWORD=copied-control-secret-24\nCUBE_SANDBOX_MINIO_ENABLED=0\n'
if grep -q postcheck "${ACTION_LOG}" || grep -q init "${ACTION_LOG}"; then
  fail "compute enable must not initialize MinIO or the volume"
fi
grep -qx mount "${ACTION_LOG}" || fail "compute enable must mount"
# shellcheck disable=SC1090
source "${TMP_DIR}/prefix/.one-click.env"
assert_eq "${CUBE_CUBESTOR_META_URL}" "redis://10.9.8.7:6381/0"
assert_eq "${CUBE_CUBESTOR_META_PASSWORD}" "copied-control-secret-24"

run_enable $'ONE_CLICK_DEPLOY_ROLE=compute\nexport CUBE_CUBESTOR_META_URL="redis://:s3cret@redis.example:6379/0"\nCUBE_CUBESTOR_BUCKET="my bucket#1"\n'
unset CUBE_CUBESTOR_META_PASSWORD || true
# shellcheck disable=SC1090
source "${TMP_DIR}/prefix/.one-click.env"
assert_eq "${CUBE_CUBESTOR_META_URL}" "redis://:s3cret@redis.example:6379/0"
assert_eq "${CUBE_CUBESTOR_BUCKET}" "my bucket#1"
if [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
  fail "external metadata URL must not receive the built-in Redis password"
fi

# Compute node using default-derived :6381 falls back to off when unreachable.
reset_meta
ONE_CLICK_ENABLE_CUBESTOR=1
ONE_CLICK_CONTROL_PLANE_IP="127.0.0.1"
cubestor_derive_meta_defaults compute
cubestor_tcp_reachable() { return 1; }
if cubestor_compute_probe_default_redis compute 0; then
  fail "unreachable default-derived control Redis must fall back"
fi
assert_eq "${ONE_CLICK_ENABLE_CUBESTOR}" "0"

# Explicit opt-in does not silently fall back even when unreachable.
ONE_CLICK_ENABLE_CUBESTOR=1
cubestor_compute_probe_default_redis compute 1 \
  || fail "explicit compute Cubestor opt-in must not silently fall back"
assert_eq "${ONE_CLICK_ENABLE_CUBESTOR}" "1"

# Quickcheck honors ONE_CLICK_QUICKCHECK_SKIP_CUBESTOR=1.
assert_contains "${ONE_CLICK_DIR}/scripts/one-click/quickcheck.sh" 'ONE_CLICK_QUICKCHECK_SKIP_CUBESTOR'
assert_contains "${install}" 'ONE_CLICK_QUICKCHECK_SKIP_CUBESTOR=1'
assert_contains "${install}" 'ONE_CLICK_RUNTIME_ENV_FILE="${RUNTIME_ENV_FILE}"'
assert_contains "${enable}" 'ONE_CLICK_RUNTIME_ENV_FILE="${ENV_FILE}"'

# Verify real minio-postcheck.sh loads ONE_CLICK_RUNTIME_ENV_FILE without
# relying on pre-exported credentials and ensures the cubestor bucket.
postcheck_env="${TMP_DIR}/postcheck.env"
cat > "${postcheck_env}" <<'EOF'
CUBE_SANDBOX_MINIO_ENABLED=1
CUBE_SANDBOX_MINIO_ROOT_USER=cubeminio
CUBE_SANDBOX_MINIO_ROOT_PASSWORD=random24charpassword1234
CUBE_SANDBOX_MINIO_API_BIND=127.0.0.1
CUBE_SANDBOX_MINIO_API_PORT=9000
ONE_CLICK_ENABLE_CUBESTOR=1
CUBE_CUBESTOR_BUCKET=http://127.0.0.1:9000/cubestor-custom
EOF
pc_bin="${TMP_DIR}/pc-bin"
mkdir -p "${pc_bin}"
cat > "${pc_bin}/docker" <<'EOF'
#!/bin/sh
echo "healthy"
EOF
cat > "${pc_bin}/curl" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "${pc_bin}/python3" <<'EOF'
#!/bin/sh
printf '%s|%s|%s\n' "${AWS_ACCESS_KEY_ID:-}" "${AWS_SECRET_ACCESS_KEY:-}" "$*" >> "${PC_LOG}"
EOF
chmod 0755 "${pc_bin}/docker" "${pc_bin}/curl" "${pc_bin}/python3"
PC_LOG="${TMP_DIR}/pc.log"
: > "${PC_LOG}"
mkdir -p "${TMP_DIR}/pc-root/scripts/systemd" "${TMP_DIR}/pc-root/scripts/common"
sed "s|^TOOLBOX_ROOT=.*|TOOLBOX_ROOT=\"${TMP_DIR}/pc-root\"|" \
  "${ONE_CLICK_DIR}/scripts/systemd/common.sh" > "${TMP_DIR}/pc-root/scripts/systemd/common.sh"
cp "${ONE_CLICK_DIR}/scripts/systemd/minio-postcheck.sh" "${TMP_DIR}/pc-root/scripts/systemd/minio-postcheck.sh"
cp "${ONE_CLICK_DIR}/scripts/systemd/s3_bucket.py" "${TMP_DIR}/pc-root/scripts/systemd/s3_bucket.py"
cp "${ONE_CLICK_DIR}/scripts/common/"*.sh "${TMP_DIR}/pc-root/scripts/common/"
env -i PATH="${pc_bin}:/usr/bin:/bin" \
  ONE_CLICK_RUNTIME_ENV_FILE="${postcheck_env}" \
  PC_LOG="${PC_LOG}" \
  bash "${TMP_DIR}/pc-root/scripts/systemd/minio-postcheck.sh"
grep -q 'cubeminio|random24charpassword1234|.*-b cubestor-custom' "${PC_LOG}" \
  || fail "minio-postcheck.sh failed to load password and ensure cubestor bucket from ONE_CLICK_RUNTIME_ENV_FILE"

# Verify cubestor_ensure_local_redis keeps existing container on matching
# password and recreates it (preserving the data volume) when rotated.
rot_bin="${TMP_DIR}/rot-bin"
mkdir -p "${rot_bin}"
ROT_LOG="${TMP_DIR}/rot.log"
: > "${ROT_LOG}"
cat > "${rot_bin}/ip" <<'EOF'
#!/bin/sh
echo "2: eth0    inet 10.0.0.8/24 brd 10.0.0.255 scope global eth0"
EOF
cat > "${rot_bin}/docker" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >> "${ROT_LOG}"
case "$1" in
  container)
    exit 0
    ;;
  inspect)
    printf 'PATH=/usr/bin\nREDIS_PASSWORD=%s\n' "${EXISTING_REDIS_PW}"
    exit 0
    ;;
  exec)
    echo "PONG"
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
EOF
chmod 0755 "${rot_bin}/ip" "${rot_bin}/docker"

# Matching password: only docker start, never rm/run.
: > "${ROT_LOG}"
PATH="${rot_bin}:${PATH}" EXISTING_REDIS_PW="old-pass" CUBE_CUBESTOR_META_PASSWORD="old-pass" ROT_LOG="${ROT_LOG}" \
  bash -c "source '${ONE_CLICK_DIR}/scripts/common/cubestor_env.sh'; log() { :; }; die() { exit 1; }; cubestor_ensure_local_redis 'redis://10.0.0.8:6381/0' 0"
grep -q '^start cube-sandbox-cubestor-redis$' "${ROT_LOG}" || fail "matching password should only start container"
if grep -q '^rm -f' "${ROT_LOG}" || grep -q '^run ' "${ROT_LOG}"; then
  fail "matching password must not recreate container"
fi

# Rotated password: rm -f old container + run new container with same data volume.
: > "${ROT_LOG}"
PATH="${rot_bin}:${PATH}" EXISTING_REDIS_PW="old-pass" CUBE_CUBESTOR_META_PASSWORD="new-rotated-pass" ROT_LOG="${ROT_LOG}" \
  bash -c "source '${ONE_CLICK_DIR}/scripts/common/cubestor_env.sh'; log() { :; }; die() { exit 1; }; cubestor_ensure_local_redis 'redis://10.0.0.8:6381/0' 0"
grep -q '^rm -f cube-sandbox-cubestor-redis$' "${ROT_LOG}" || fail "password rotation must remove old container"
grep -q '^run -d .* -v cube-sandbox-cubestor-redis-data:/data ' "${ROT_LOG}" || fail "password rotation must keep persistent data volume"
grep -q '^exec cube-sandbox-cubestor-redis redis-cli -a new-rotated-pass ping$' "${ROT_LOG}" || fail "password rotation must verify new password"

# check.sh dep must be read-only (never invoke modprobe with default parameters).
dep_bin="${TMP_DIR}/dep-bin"
mkdir -p "${dep_bin}" "${TMP_DIR}/dep-tree/scripts/cubestor" "${TMP_DIR}/dep-tree/scripts/common"
cat > "${dep_bin}/modprobe" <<'EOF'
#!/bin/sh
echo "unexpected modprobe invocation: $*" >&2
exit 99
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
sed '/id -u/s/.*/true/' "${ONE_CLICK_DIR}/scripts/cubestor/check.sh" > "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/cubestor_quota.sh" "${TMP_DIR}/dep-tree/scripts/common/cubestor_quota.sh"
ln -s "${ONE_CLICK_DIR}/scripts/common/docker_lsm.sh" "${TMP_DIR}/dep-tree/scripts/common/docker_lsm.sh"
chmod 0755 "${dep_bin}/modprobe" "${dep_bin}/modinfo" "${dep_bin}/findmnt" "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh"
for fe in nvme nbd ublk; do
  PATH="${dep_bin}:${PATH}" \
    CUBE_INSTALL_PREFIX="${TMP_DIR}/no-env-prefix" \
    CUBE_CUBESTOR_FRONTEND="${fe}" \
    CUBE_CUBESTOR_LOCAL_DIR="${TMP_DIR}" \
    CUBE_CUBESTOR_LOCAL_QUOTA=0 \
    bash "${TMP_DIR}/dep-tree/scripts/cubestor/check.sh" dep >/dev/null \
    || fail "check.sh dep must succeed read-only without calling modprobe for frontend=${fe}"
done

# Non-numeric CUBE_CUBESTOR_UBLKS_MAX / NBDS_MAX must fail validation in install.sh and cubestor-mount.sh,
# and cubestor-mount.sh must not silently fall back to parameterless modprobe ublk_drv.
assert_contains "${install}" 'CUBE_CUBESTOR_UBLKS_MAX must be a positive integer'
assert_contains "${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh" 'CUBE_CUBESTOR_UBLKS_MAX must be a positive integer'
if grep -Fq '|| modprobe ublk_drv' "${ONE_CLICK_DIR}/scripts/systemd/cubestor-mount.sh"; then
  fail "cubestor-mount.sh must not silently fall back to parameterless modprobe ublk_drv"
fi

echo "test_cubestor_default_enable: ok"
