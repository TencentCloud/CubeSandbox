#!/bin/sh
# Guard: controlPlane.master.defaultRestartPolicy renders into CubeMaster's
# cubelet_conf, rejects unsupported policies, defaults safely, and rolls the
# master Deployment when changed.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

COMMON_SETS="--set-string mysql.password=test --set-string mysql.rootPassword=test --set-string redis.password=test"

render_master_conf() {
  helm template default-restart-policy "$CHART_DIR" $COMMON_SETS \
    -s templates/master-config-secret.yaml "$@" > "$TMP_DIR/conf.yaml"
}

assert_policy() {
  want="$1"
  shift
  render_master_conf "$@"
  got="$(grep -E '^[[:space:]]+default_restart_policy:[[:space:]]' "$TMP_DIR/conf.yaml" \
    | head -1 | sed -E 's/.*default_restart_policy:[[:space:]]*//')"
  want_rendered="\"$want\""
  [ "$got" = "$want_rendered" ] || {
    echo "expected default_restart_policy ${want_rendered}, got ${got:-<missing>}" >&2
    exit 1
  }
}

assert_policy OnFailure
assert_policy Never --set controlPlane.master.defaultRestartPolicy=Never
assert_policy Always --set controlPlane.master.defaultRestartPolicy=Always
assert_policy OnFailure --set controlPlane.master.defaultRestartPolicy=null
assert_policy OnFailure --set-string controlPlane.master.defaultRestartPolicy=

if render_master_conf --set controlPlane.master.defaultRestartPolicy=Sometimes >/dev/null 2>"$TMP_DIR/invalid.err"; then
  echo "expected unsupported defaultRestartPolicy to fail render" >&2
  exit 1
fi
grep -Fq 'controlPlane.master.defaultRestartPolicy' "$TMP_DIR/invalid.err" || {
  echo "unexpected validation error: $(cat "$TMP_DIR/invalid.err")" >&2
  exit 1
}

# A compute-only release does not render CubeMaster config and ignores the value.
helm template default-restart-policy "$CHART_DIR" $COMMON_SETS \
  --set controlPlane.enabled=false \
  --set cubeNode.enabled=false \
  --set cubeProxy.enabled=false \
  --set cubeOps.enabled=false \
  --set webui.enabled=false \
  --set controlPlane.master.defaultRestartPolicy=Sometimes > "$TMP_DIR/compute-only.yaml"

master_checksum() {
  helm template default-restart-policy "$CHART_DIR" $COMMON_SETS \
    -s templates/master.yaml "$@" \
    | awk '/checksum\/config:/ {print $2; exit}' | tr -d '"'
}
default_sum="$(master_checksum)"
never_sum="$(master_checksum --set controlPlane.master.defaultRestartPolicy=Never)"
[ -n "$default_sum" ] && [ -n "$never_sum" ] || {
  echo "checksum/config missing from master Deployment" >&2
  exit 1
}
[ "$default_sum" != "$never_sum" ] || {
  echo "changing defaultRestartPolicy must roll cube-master (checksum unchanged)" >&2
  exit 1
}

echo "default-restart-policy: all checks passed"
