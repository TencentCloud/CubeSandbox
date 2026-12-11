#!/bin/sh
# Guard: CubeOps CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO links to shared storage
# (Cubestor / JuiceFS -> "1", local XFS -> "0"), respects explicit overrides
# including numeric 0, and rejects out-of-range or non-numeric values.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

COMMON_SETS="--set-string mysql.password=test --set-string mysql.rootPassword=test --set-string redis.password=test"

extract_ops_doc() {
  input="$1"
  output="$2"
  awk '
    BEGIN { RS="\n---\n"; ORS="\n---\n" }
    index($0, "app.kubernetes.io/component: ops") && index($0, "kind: Deployment") { print; found=1 }
    END { exit found ? 0 : 1 }
  ' "$input" > "$output"
}

assert_ops_ratio() {
  name="$1"
  want="$2"
  shift 2
  helm template "$name" "$CHART_DIR" $COMMON_SETS "$@" > "$TMP_DIR/${name}.yaml"
  extract_ops_doc "$TMP_DIR/${name}.yaml" "$TMP_DIR/${name}-ops.yaml"
  python3 - "$TMP_DIR/${name}-ops.yaml" "$want" "$name" <<'PY'
import pathlib, re, sys
ops, want, name = pathlib.Path(sys.argv[1]).read_text(), sys.argv[2], sys.argv[3]
m = re.search(r"name: CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO\n\s+value:\s*\"([^\"]*)\"", ops)
if not m:
    raise SystemExit(f"{name}: CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO not found in ops Deployment")
if m.group(1) != want:
    raise SystemExit(f"{name}: CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO={m.group(1)!r}, want {want!r}")
print(f"ok: {name} -> {want}")
PY
}

expect_fail() {
  name="$1"
  needle="$2"
  shift 2
  if helm template "$name" "$CHART_DIR" $COMMON_SETS "$@" >/dev/null 2>"$TMP_DIR/${name}.err"; then
    echo "expected fail: $name" >&2
    exit 1
  fi
  grep -qi "$needle" "$TMP_DIR/${name}.err" || {
    echo "unexpected error for $name (wanted /$needle/):" >&2
    cat "$TMP_DIR/${name}.err" >&2
    exit 1
  }
  echo "ok: $name rejected"
}

# Default chart enables cubeCubestor -> "1".
assert_ops_ratio default-cubestor "1"

# Cubestor off + JuiceFS on -> "1".
assert_ops_ratio juicefs-only "1" \
  --set cubeCubestor.enabled=false \
  --set cubeJuiceFS.enabled=true

# Both shared storage backends off (local XFS) -> "0".
assert_ops_ratio xfs-only "0" \
  --set cubeCubestor.enabled=false \
  --set cubeJuiceFS.enabled=false

# Explicit numeric 0 must not be treated as empty/falsy.
assert_ops_ratio override-zero "0" \
  --set cubeOps.defaultPausedReleaseRatio=0

# Explicit fractional override.
assert_ops_ratio override-fraction "0.8" \
  --set cubeOps.defaultPausedReleaseRatio=0.8

# Explicit override when XFS only.
assert_ops_ratio override-xfs-one "1" \
  --set cubeCubestor.enabled=false \
  --set cubeJuiceFS.enabled=false \
  --set cubeOps.defaultPausedReleaseRatio=1

# Out-of-range and non-numeric values fail render-time validation.
expect_fail bad-gt-one "cubeOps.defaultPausedReleaseRatio" \
  --set cubeOps.defaultPausedReleaseRatio=1.5
expect_fail bad-negative "cubeOps.defaultPausedReleaseRatio" \
  --set cubeOps.defaultPausedReleaseRatio=-0.1
expect_fail bad-string "cubeOps.defaultPausedReleaseRatio" \
  --set-string cubeOps.defaultPausedReleaseRatio=abc

# Disabled cubeOps or controlPlane skips both env injection and validation.
helm template ops-disabled "$CHART_DIR" $COMMON_SETS \
  --set cubeOps.enabled=false \
  --set cubeNode.enabled=false \
  --set webui.enabled=false \
  --set-string cubeOps.defaultPausedReleaseRatio=invalid \
  > "$TMP_DIR/ops-disabled.yaml"
if grep -q "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" "$TMP_DIR/ops-disabled.yaml"; then
  echo "cubeOps.enabled=false must not render CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" >&2
  exit 1
fi
echo "ok: ops-disabled skips ratio rendering and validation"

helm template cp-disabled "$CHART_DIR" $COMMON_SETS \
  --set controlPlane.enabled=false \
  --set cubeNode.enabled=false \
  --set cubeProxy.enabled=false \
  --set webui.enabled=false \
  --set-string cubeOps.defaultPausedReleaseRatio=invalid \
  > "$TMP_DIR/cp-disabled.yaml"
if grep -q "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" "$TMP_DIR/cp-disabled.yaml"; then
  echo "controlPlane.enabled=false must not render CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" >&2
  exit 1
fi
echo "ok: cp-disabled skips ratio rendering and validation"

# Guard: helper preserves live Deployment env (or falls back to 0 on legacy upgrades).
python3 - "$CHART_DIR/templates/_helpers.tpl" <<'PY'
import pathlib, re, sys
src = pathlib.Path(sys.argv[1]).read_text()
m = re.search(r'\{\{- define "cube\.opsDefaultPausedReleaseRatio" -\}\}(.*?)(?=\{\{- define |\Z)', src, re.S)
if not m:
    raise SystemExit("cube.opsDefaultPausedReleaseRatio helper not found")
body = m.group(1)
for needle in ('lookup "apps/v1" "Deployment"', 'CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO'):
    if needle not in body:
        raise SystemExit(f"cube.opsDefaultPausedReleaseRatio missing upgrade lookup guard: {needle}")
print("ok: helper includes live Deployment upgrade lookup guard")
PY
