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

echo "OK host-mount Helm switch"
