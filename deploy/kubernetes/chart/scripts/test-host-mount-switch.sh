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

setup_helper_chart() {
  rm -rf "$TMP_DIR/helper"
  mkdir -p "$TMP_DIR/helper/templates" "$TMP_DIR/helper/files"
  cat > "$TMP_DIR/helper/Chart.yaml" <<'EOF'
apiVersion: v2
name: host-mount-helper
version: 0.1.0
EOF
  cp "$CHART_DIR/templates/_helpers.tpl" "$TMP_DIR/helper/templates/_helpers.tpl"
  cat > "$TMP_DIR/helper/templates/cm.yaml" <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: host-mount-helper
data:
  value: {{ include "cube.hostMountValueFromConf" (dict "conf" (.Files.Get "files/conf.yaml")) | quote }}
EOF
}

assert_helper_value() {
  label="$1"
  want="$2"
  setup_helper_chart
  printf '%s' "$3" > "$TMP_DIR/helper/files/conf.yaml"
  helm template helper "$TMP_DIR/helper" > "$TMP_DIR/helper.out" 2> "$TMP_DIR/helper.err" || {
    echo "helper ${label} unexpectedly failed: $(cat "$TMP_DIR/helper.err")" >&2
    exit 1
  }
  got="$(awk '$1 == "value:" { gsub(/"/, "", $2); print $2; found=1 } END { exit !found }' "$TMP_DIR/helper.out")"
  [ "$got" = "$want" ] || {
    echo "helper ${label}: expected ${want}, got ${got}" >&2
    exit 1
  }
}

assert_helper_fails() {
  label="$1"
  needle="$2"
  setup_helper_chart
  printf '%s' "$3" > "$TMP_DIR/helper/files/conf.yaml"
  if helm template helper "$TMP_DIR/helper" > "$TMP_DIR/helper.out" 2> "$TMP_DIR/helper.err"; then
    echo "helper ${label} unexpectedly succeeded" >&2
    exit 1
  fi
  grep -Fq "$needle" "$TMP_DIR/helper.err" || {
    echo "helper ${label}: expected error containing '${needle}', got: $(cat "$TMP_DIR/helper.err")" >&2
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

# Offline `helm template --is-upgrade` cannot read the live Secret and must ask
# for an explicit switch instead of silently rendering false; explicit values
# render normally.
if render --is-upgrade > "$TMP_DIR/upgrade.yaml" 2> "$TMP_DIR/upgrade.err"; then
  echo "expected offline --is-upgrade without hostMount.enabled to fail" >&2
  exit 1
fi
grep -Fq 'hostMount.enabled is unset' "$TMP_DIR/upgrade.err" || {
  echo "unexpected --is-upgrade error: $(cat "$TMP_DIR/upgrade.err")" >&2
  exit 1
}
render --is-upgrade --set hostMount.enabled=false > "$TMP_DIR/upgrade-off.yaml"
assert_enable_host_mount "$TMP_DIR/upgrade-off.yaml" false
render --is-upgrade --set hostMount.enabled=true > "$TMP_DIR/upgrade-on.yaml"
assert_enable_host_mount "$TMP_DIR/upgrade-on.yaml" true

# Pure helper: preserve explicit booleans (including YAML comments/case), keep
# a missing/null key absent (empty string), and fail on malformed/non-boolean.
assert_helper_value absent '' 'common:
  http_port: 8089
'
assert_helper_value false_with_comment false 'extra_conf:
  enable_host_mount: false  # keep host binds off
'
assert_helper_value true_upper true 'extra_conf:
  enable_host_mount: True
'
assert_helper_value false 'false' 'extra_conf:
  enable_host_mount: false
'
assert_helper_value null '' 'extra_conf:
  enable_host_mount: null
'
assert_helper_fails quoted-string 'must be a boolean' 'extra_conf:
  enable_host_mount: "false"
'
assert_helper_fails malformed-yaml 'cannot parse live cube-master-config' 'extra_conf: [
'
assert_helper_fails extra-conf-scalar 'extra_conf must be a mapping' 'extra_conf: nope
'

# Guard: upgrade preserves the live cube-master-config value unless the
# operator sets hostMount.enabled explicitly, and the default values file must
# not pin enabled=false (otherwise explicit false cannot be told from omitted).
python3 - "$CHART_DIR/templates/_helpers.tpl" "$CHART_DIR/values.yaml" <<'PY'
import pathlib, re, sys
helpers = pathlib.Path(sys.argv[1]).read_text()
values = pathlib.Path(sys.argv[2]).read_text()
for name, needles in {
    "cube.hostMountEnabled": (".Release.IsUpgrade", 'lookup "v1" "Secret"', "cube.masterConfigSecretName", "cube.hostMountValueFromConf", "fail"),
    "cube.hostMountValueFromConf": ("fromYaml", "extra_conf", "enable_host_mount", "must be a boolean"),
}.items():
    m = re.search(r'\{\{- define "' + re.escape(name) + r'" -\}\}(.*?)(?=\{\{- define |\Z)', helpers, re.S)
    if not m:
        raise SystemExit(f"{name} helper not found")
    body = m.group(1)
    for needle in needles:
        if needle not in body:
            raise SystemExit(f"{name} missing required guard: {needle}")
if re.search(r'(?m)^hostMount:\s*$\n(?:\s+#.*\n)*\s+enabled:\s*false', values):
    raise SystemExit("values.yaml must not pin hostMount.enabled=false; default lives in the helper")
print("ok: hostMount helper preserves the live value on upgrade")
PY

echo "OK host-mount Helm switch"
