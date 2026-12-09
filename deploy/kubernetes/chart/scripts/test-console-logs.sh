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

render master-config-secret.yaml > "$TMP_DIR/master.yaml"
grep -Fq 'console: true' "$TMP_DIR/master.yaml"
render templatecenter-config-secret.yaml > "$TMP_DIR/templatecenter.yaml"
grep -Fq 'console: true' "$TMP_DIR/templatecenter.yaml"
render api.yaml > "$TMP_DIR/api.yaml"
assert_env "$TMP_DIR/api.yaml" CUBE_API_LOG_CONSOLE '"true"'
render ops.yaml > "$TMP_DIR/ops.yaml"
assert_env "$TMP_DIR/ops.yaml" CUBE_OPS_LOG_CONSOLE '"true"'
render proxy.yaml > "$TMP_DIR/proxy.yaml"
assert_env "$TMP_DIR/proxy.yaml" CUBE_PROXY_LOG_CONSOLE '"true"'

render master-config-secret.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/master-off.yaml"
grep -Fq 'console: false' "$TMP_DIR/master-off.yaml"
render templatecenter-config-secret.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/templatecenter-off.yaml"
grep -Fq 'console: false' "$TMP_DIR/templatecenter-off.yaml"
render api.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/api-off.yaml"
assert_env "$TMP_DIR/api-off.yaml" CUBE_API_LOG_CONSOLE '"false"'
render ops.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/ops-off.yaml"
assert_env "$TMP_DIR/ops-off.yaml" CUBE_OPS_LOG_CONSOLE '"false"'
render proxy.yaml --set controlPlane.logs.console.enabled=false > "$TMP_DIR/proxy-off.yaml"
assert_env "$TMP_DIR/proxy-off.yaml" CUBE_PROXY_LOG_CONSOLE '"false"'

echo "OK control-plane console log wiring"
