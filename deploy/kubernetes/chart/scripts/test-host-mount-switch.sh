#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

render() {
  helm template host-mount "$CHART_DIR" -n cube-system \
    --set-string mysql.password=render-only \
    --set-string mysql.rootPassword=render-only \
    --set-string redis.password=render-only \
    -s templates/master-config-secret.yaml "$@"
}

assert_enable_host_mount() {
  file="$1"
  want="$2"
  got="$(awk '$1 == "enable_host_mount:" { print $2; found=1 } END { exit !found }' "$file")"
  [ "$got" = "$want" ] || {
    echo "expected enable_host_mount=${want}, got ${got}" >&2
    exit 1
  }
}

assert_invalid_switch() {
  label="$1"
  shift
  if render "$@" > "$TMP_DIR/invalid.yaml" 2> "$TMP_DIR/invalid.err"; then
    echo "expected helm template to fail for ${label}" >&2
    exit 1
  fi
  grep -Fq 'hostMount' "$TMP_DIR/invalid.err" || {
    echo "expected a hostMount error for ${label}, got: $(cat "$TMP_DIR/invalid.err")" >&2
    exit 1
  }
}

render > "$TMP_DIR/default.yaml"
assert_enable_host_mount "$TMP_DIR/default.yaml" false

render --set hostMount.enabled=false > "$TMP_DIR/off.yaml"
assert_enable_host_mount "$TMP_DIR/off.yaml" false

render --set hostMount.enabled=true > "$TMP_DIR/on.yaml"
assert_enable_host_mount "$TMP_DIR/on.yaml" true

assert_invalid_switch 'string hostMount.enabled=false' --set-string hostMount.enabled=false
assert_invalid_switch 'string hostMount.enabled=true' --set-string hostMount.enabled=true
assert_invalid_switch 'hostMount.enabled=1' --set hostMount.enabled=1
assert_invalid_switch 'non-map hostMount' --set hostMount=false
assert_invalid_switch 'unknown hostMount key' --set hostMount.enable=true

# Guard: upgrade preserves the live cube-master-config value unless the
# operator sets hostMount.enabled explicitly, and the default values file must
# not pin enabled=false (otherwise explicit false cannot be told from omitted).
python3 - "$CHART_DIR/templates/_helpers.tpl" "$CHART_DIR/values.yaml" <<'PY'
import pathlib, re, sys
helpers = pathlib.Path(sys.argv[1]).read_text()
values = pathlib.Path(sys.argv[2]).read_text()
m = re.search(r'\{\{- define "cube\.hostMountEnabled" -\}\}(.*?)(?=\{\{- define |\Z)', helpers, re.S)
if not m:
    raise SystemExit("cube.hostMountEnabled helper not found")
body = m.group(1)
for needle in ('.Release.IsUpgrade', 'lookup "v1" "Secret"', 'cube.masterConfigSecretName', 'enable_host_mount'):
    if needle not in body:
        raise SystemExit(f"cube.hostMountEnabled missing upgrade lookup guard: {needle}")
if re.search(r'(?m)^hostMount:\s*$\n(?:\s+#.*\n)*\s+enabled:\s*false', values):
    raise SystemExit("values.yaml must not pin hostMount.enabled=false; default lives in the helper")
print("ok: hostMount helper preserves the live value on upgrade")
PY

echo "OK host-mount Helm switch"
