#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# JuiceFS volume plugin install semantics:
#   - the packaged client is installed from PKG_ROOT (compute nodes do not copy
#     support/ into the install prefix) and self-checked by absolute path;
#   - the plugin config is never seeded (an empty example must stay empty);
#   - an operator-edited volume-juicefs.conf survives an upgrade.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

# ── client install from PKG_ROOT ─────────────────────────────────────────────
make_stub_client() {
  local path="$1" rc="${2:-0}"
  cat > "${path}" <<EOF
#!/usr/bin/env bash
if [[ "\${1:-}" == "version" ]]; then
  echo "juicefs version 1.4.2 (stub)"
  exit ${rc}
fi
exit ${rc}
EOF
  chmod +x "${path}"
}

pkg="${TMP_DIR}/pkg"
mkdir -p "${pkg}/support/bin" "${TMP_DIR}/bin"
make_stub_client "${pkg}/support/bin/juicefs"
dest="${TMP_DIR}/bin/juicefs"
CUBE_JUICEFS_INSTALL_BIN="${dest}" install_juicefs_volume_client "${pkg}"
[[ -x "${dest}" ]] || fail "client was not installed to ${dest}"
[[ "$("${dest}" version)" == "juicefs version 1.4.2 (stub)" ]] \
  || fail "installed client did not pass the version self-check"

# A missing bundled client means a broken package and must fail the install.
missing_pkg="${TMP_DIR}/missing"
mkdir -p "${missing_pkg}"
if out="$(CUBE_JUICEFS_INSTALL_BIN="${TMP_DIR}/bin/absent" \
  install_juicefs_volume_client "${missing_pkg}" 2>&1)"; then
  fail "missing bundled client must fail the install"
fi
grep -Fq 'bundled juicefs client not found' <<<"${out}" \
  || fail "missing bundled client must report the missing file"

# A client that cannot report its version must fail the install loudly.
bad_pkg="${TMP_DIR}/bad"
mkdir -p "${bad_pkg}/support/bin"
make_stub_client "${bad_pkg}/support/bin/juicefs" 1
if ( CUBE_JUICEFS_INSTALL_BIN="${TMP_DIR}/bin/bad-juicefs" \
    install_juicefs_volume_client "${bad_pkg}" ) >/dev/null 2>&1; then
  fail "a client whose version check fails must abort the install"
fi

# ── no config seeding ────────────────────────────────────────────────────────
prefix="${TMP_DIR}/prefix"
mkdir -p "${prefix}/Cubelet/plugin" "${prefix}/CubeMaster/plugin"
printf 'SECRET_ID=x\n' > "${prefix}/Cubelet/plugin/volume-cos.conf.example"
cp "${prefix}/Cubelet/plugin/volume-cos.conf.example" "${prefix}/CubeMaster/plugin/volume-cos.conf.example"
printf "META_URL=''\n" > "${prefix}/Cubelet/plugin/volume-juicefs.conf.example"
cp "${prefix}/Cubelet/plugin/volume-juicefs.conf.example" "${prefix}/CubeMaster/plugin/volume-juicefs.conf.example"

seed_volume_plugin_config "${prefix}" compute
[[ -f "${prefix}/Cubelet/plugin/volume-cos.conf" ]] \
  || fail "the COS example should still be seeded"
[[ ! -e "${prefix}/Cubelet/plugin/volume-juicefs.conf" ]] \
  || fail "volume-juicefs.conf must not be seeded (an empty example would hang on a fake META_URL)"

# ── upgrade backup/restore ───────────────────────────────────────────────────
printf "META_URL='redis://metadata:6379/0'\n" > "${prefix}/Cubelet/plugin/volume-juicefs.conf"
chmod 600 "${prefix}/Cubelet/plugin/volume-juicefs.conf"
printf 'ONE_CLICK_ENABLE_CUBESTOR=0\n' > "${prefix}/.one-click.env"

backup_dir="$(backup_before_upgrade "${prefix}")"
[[ -f "${backup_dir}/Cubelet/plugin/volume-juicefs.conf" ]] \
  || fail "upgrade backup must include volume-juicefs.conf"

rm -f "${prefix}/Cubelet/plugin/volume-juicefs.conf"
restore_volume_plugin_config_from_upgrade_backup "${prefix}" upgrade "${backup_dir}"
[[ -f "${prefix}/Cubelet/plugin/volume-juicefs.conf" ]] \
  || fail "upgrade must restore volume-juicefs.conf"
grep -Fq "redis://metadata:6379/0" "${prefix}/Cubelet/plugin/volume-juicefs.conf" \
  || fail "restored conf content changed"
[[ "$(stat -c '%a' "${prefix}/Cubelet/plugin/volume-juicefs.conf")" == "600" ]] \
  || fail "restored conf must be mode 600"

echo "juicefs volume plugin install tests passed"
