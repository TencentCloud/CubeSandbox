#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

scripts="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
packaged="${scripts}/../../../../Cubelet/config/config.toml"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
log() { printf '%s\n' "$*"; }

# Source only the patch function so the test runs without a compute node.
# shellcheck disable=SC1090
source <(sed -n '/^patch_extra_volume_plugins()/,/^)$/p' "${scripts}/component-entrypoint.sh")

cfg="${tmp}/config.toml"
cp "${packaged}" "${cfg}"
patch_extra_volume_plugins "${cfg}" ""
cmp "${cfg}" "${packaged}"

rpc='my-fs|rpc|unix:///data/cube-shared/my-fs/socket $(POD_IP)'
binary="archive_fs|binary|/data/cube-shared/archivé's tool"
patch_extra_volume_plugins "${cfg}" "${rpc};${binary}"
cp "${cfg}" "${tmp}/expected"
patch_extra_volume_plugins "${cfg}" "${rpc};${binary}"
cmp "${cfg}" "${tmp}/expected"

python3 - "${cfg}" "${packaged}" <<'PY'
import sys
import tomllib

with open(sys.argv[1], "rb") as current, open(sys.argv[2], "rb") as packaged:
    actual = tomllib.load(current)
    expected = tomllib.load(packaged)

plugins = expected["plugins"]["io.cubelet.internal.v1.storage"]["volume_plugins"]
assert [p["name"] for p in plugins] == ["s3", "cos", "juicefs"]
plugins.extend([
    {"name": "my-fs", "type": "rpc", "socket_path": "unix:///data/cube-shared/my-fs/socket $(POD_IP)"},
    {"name": "archive_fs", "type": "binary", "binary_path": "/data/cube-shared/archivé's tool"},
])
assert actual == expected
PY

for bad in \
  'invalid.name|rpc|/sock' 'plugin|builtin|/bin/x' 'plugin|rpc|' \
  'plugin|rpc|/a|b' 'plugin|rpc|/a|' 'plugin|rpc|/a;' 'plugin|rpc|/a;;other|rpc|/b' \
  'plugin|rpc|/a;plugin|binary|/b' 's3|rpc|/a' 'cos|rpc|/a' 'juicefs|rpc|/a' \
  'plugin|rpc|/a"b' 'plugin|rpc|/a\f' 'plugin|rpc|/a\t' 'plugin|rpc|/a\q' 'plugin|rpc|/a\' \
  $'plugin|rpc|/a\nother|rpc|/b' $'plugin|rpc|/a\r' $'plugin|rpc|/a\t' $'plugin|rpc|/a\x7f' \
  'plugin|rpc| /a' 'plugin|rpc|/a '; do
  if patch_extra_volume_plugins "${cfg}" "${bad}" >"${tmp}/stderr" 2>&1; then
    printf 'unexpected acceptance of invalid input %q\n' "${bad}" >&2
    exit 1
  fi
  cmp "${cfg}" "${tmp}/expected"
done

# A missing temp file must leave the current configuration intact.
if (mktemp() { return 1; }; patch_extra_volume_plugins "${cfg}" "${rpc}") >"${tmp}/stderr" 2>&1; then
  fail "patch succeeded when mktemp failed"
fi
cmp "${cfg}" "${tmp}/expected"

patch_extra_volume_plugins "${cfg}" "${rpc}"
grep -Fq 'name = "my-fs"' "${cfg}"
if grep -Fq 'name = "archive_fs"' "${cfg}"; then
  fail "removed entry still appears in Cubelet config"
fi
patch_extra_volume_plugins "${cfg}" ""
cmp "${cfg}" "${packaged}"
echo 'extra volume plugin entrypoint checks passed'
