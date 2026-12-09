#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# Render one template at a time so a regression in one Secret or a misplaced
# env var cannot be masked by another template's output.
render() {
  template="$1"
  shift
  helm template console-logs "$CHART_DIR" -n cube-system \
    --set-string mysql.password=render-only \
    --set-string mysql.rootPassword=render-only \
    --set-string redis.password=render-only \
    -s "templates/${template}" "$@"
}

assert_env() {
  file="$1"
  name="$2"
  want="$3"
  got="$(grep -A1 "name: ${name}$" "$file" | grep -F 'value:' | sed 's/.*value: //')"
  [ "$got" = "$want" ] || {
    echo "expected ${name}=${want}, got ${got}" >&2
    exit 1
  }
}

# Verify "console: <want>" appears under the log: mapping, not anywhere in the
# Secret. Track the log: indentation so an unrelated console: elsewhere (or a
# sibling top-level key) does not satisfy the check.
assert_console_under_log() {
  file="$1"
  want="$2"
  awk -v want="$want" '
    $1 == "log:" { in_log = 1; log_indent = index($0, "log:") - 1; next }
    in_log && $1 ~ /^[A-Za-z_]+:$/ && index($0, $1) - 1 <= log_indent { in_log = 0 }
    in_log && $1 == "console:" && $2 == want { found = 1 }
    END { exit !found }
  ' "$file"
}

assert_checksum_differs() {
  key="$1"
  on_file="$2"
  off_file="$3"
  on="$(grep -F "$key" "$on_file" | awk '{print $2}')"
  off="$(grep -F "$key" "$off_file" | awk '{print $2}')"
  [ -n "$on" ] && [ -n "$off" ] && [ "$on" != "$off" ] || {
    echo "expected ${key} to differ between console=true and console=false (${on:-empty} vs ${off:-empty})" >&2
    exit 1
  }
}

render master-config-secret.yaml > "$TMP_DIR/master.yaml"
assert_console_under_log "$TMP_DIR/master.yaml" true
render templatecenter-config-secret.yaml > "$TMP_DIR/templatecenter.yaml"
assert_console_under_log "$TMP_DIR/templatecenter.yaml" true
render api.yaml > "$TMP_DIR/api.yaml"
assert_env "$TMP_DIR/api.yaml" CUBE_API_LOG_CONSOLE '"true"'
render ops.yaml > "$TMP_DIR/ops.yaml"
assert_env "$TMP_DIR/ops.yaml" CUBE_OPS_LOG_CONSOLE '"true"'
render proxy.yaml > "$TMP_DIR/proxy.yaml"
assert_env "$TMP_DIR/proxy.yaml" CUBE_PROXY_LOG_CONSOLE '"true"'

render master-config-secret.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/master-off.yaml"
assert_console_under_log "$TMP_DIR/master-off.yaml" false
render templatecenter-config-secret.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/templatecenter-off.yaml"
assert_console_under_log "$TMP_DIR/templatecenter-off.yaml" false
render api.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/api-off.yaml"
assert_env "$TMP_DIR/api-off.yaml" CUBE_API_LOG_CONSOLE '"false"'
render ops.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/ops-off.yaml"
assert_env "$TMP_DIR/ops-off.yaml" CUBE_OPS_LOG_CONSOLE '"false"'
render proxy.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/proxy-off.yaml"
assert_env "$TMP_DIR/proxy-off.yaml" CUBE_PROXY_LOG_CONSOLE '"false"'

# controlPlane.logs=null must fall back to the default (true) instead of
# dereferencing nil.
render master-config-secret.yaml --set controlPlane.logs=null > "$TMP_DIR/master-null.yaml"
assert_console_under_log "$TMP_DIR/master-null.yaml" true

# Toggling console mode must roll each workload (config checksum changes).
render master.yaml > "$TMP_DIR/master-checksum-on.yaml"
render master.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/master-checksum-off.yaml"
assert_checksum_differs 'checksum/config:' "$TMP_DIR/master-checksum-on.yaml" "$TMP_DIR/master-checksum-off.yaml"
render templatecenter.yaml > "$TMP_DIR/templatecenter-checksum-on.yaml"
render templatecenter.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/templatecenter-checksum-off.yaml"
assert_checksum_differs 'checksum/runtime-config:' "$TMP_DIR/templatecenter-checksum-on.yaml" "$TMP_DIR/templatecenter-checksum-off.yaml"
render observability.yaml --set observability.enabled=true --set observability.logs.components.enabled=true > "$TMP_DIR/obs-checksum-on.yaml"
render observability.yaml --set observability.enabled=true --set observability.logs.components.enabled=true \
  --set controlPlane.logs.console.enabled=false > "$TMP_DIR/obs-checksum-off.yaml"
assert_checksum_differs 'checksum/config:' "$TMP_DIR/obs-checksum-on.yaml" "$TMP_DIR/obs-checksum-off.yaml"

# Console mode writes business logs to stdout, so the collector must not also
# tail CubeProxy hostPath files. File collection returns when console mode is
# off.
render observability.yaml --set observability.enabled=true --set observability.logs.components.enabled=true \
  > "$TMP_DIR/obs-console-on.yaml"
if grep -Fq 'filelog/component_file_cube_proxy' "$TMP_DIR/obs-console-on.yaml" ||
   grep -Fq 'cube-proxy-log-files' "$TMP_DIR/obs-console-on.yaml"; then
  echo "CubeProxy hostPath log files must not be collected while console mode is enabled" >&2
  exit 1
fi
render observability.yaml --set observability.enabled=true --set observability.logs.components.enabled=true \
  --set controlPlane.logs.console.enabled=false > "$TMP_DIR/obs-console-off.yaml"
grep -Fq 'filelog/component_file_cube_proxy' "$TMP_DIR/obs-console-off.yaml"
grep -Fq 'cube-proxy-log-files' "$TMP_DIR/obs-console-off.yaml"

echo "OK control-plane console log wiring"
