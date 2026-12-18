#!/bin/sh
# Guard: cubeNode.dynamicconf.overrides renders CUBE_DYNAMICCONF_OVERRIDES on
# the cubelet container only when set, records are newline-separated
# "key=value" with JSON-quoted string values, and invalid keys / non-scalar
# values are rejected at render time. The entrypoint-side replay is covered by
# deploy/kubernetes/images/scripts/test-dynamicconf-overrides.sh.
#
# The cubelet pod template renders through the node-operator ConfigMap, so the
# env is matched on the full rendered output, not on a workload document.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

COMMON_SETS="--set-string mysql.password=test --set-string mysql.rootPassword=test --set-string redis.password=test"

# assert_override_env <name> [--absent | <record>...] -- [extra helm args...]
# Each record argument is the decoded record, e.g. 'host.quota.mem_limit="2Gi"'.
assert_override_env() {
  name="$1"
  shift
  want_file="$TMP_DIR/$name.want"
  : > "$want_file"
  while [ $# -gt 0 ]; do
    case "$1" in
      --absent) shift ;;
      --) shift; break ;;
      *) printf '%s\n' "$1" >> "$want_file"; shift ;;
    esac
  done
  helm template "$name" "$CHART_DIR" $COMMON_SETS "$@" > "$TMP_DIR/$name.yaml"
  python3 - "$TMP_DIR/$name.yaml" "$want_file" "$name" <<'PY'
import json, pathlib, re, sys
doc = pathlib.Path(sys.argv[1]).read_text()
want = [l for l in pathlib.Path(sys.argv[2]).read_text().splitlines() if l]
name = sys.argv[3]
# Greedy to the line's closing quote: the escaped \" inside JSON-quoted
# string values would otherwise truncate the capture.
m = re.search(r'name: CUBE_DYNAMICCONF_OVERRIDES\n\s+value: "(.*)"', doc)
if not want:
    if m is not None:
        raise SystemExit(f"{name}: expected no CUBE_DYNAMICCONF_OVERRIDES, got {m.group(1)!r}")
    print(f"ok: {name} (absent)")
    raise SystemExit(0)
if m is None:
    raise SystemExit(f"{name}: expected CUBE_DYNAMICCONF_OVERRIDES, none found")
got = json.loads('"' + m.group(1) + '"').split("\n")
# Helm ranges maps in key order; apply order does not matter to the
# entrypoint, so compare sorted.
if sorted(got) != sorted(want):
    raise SystemExit(f"{name}: records {got!r} != want {want!r}")
print(f"ok: {name} -> {len(got)} record(s)")
PY
}

expect_fail() { # <name> <needle> [extra helm args...]
  name="$1"
  needle="$2"
  shift 2
  if helm template "$name" "$CHART_DIR" $COMMON_SETS "$@" >/dev/null 2>"$TMP_DIR/$name.err"; then
    echo "expected fail: $name" >&2
    exit 1
  fi
  grep -qi "$needle" "$TMP_DIR/$name.err" || {
    echo "unexpected error for $name (wanted /$needle/):" >&2
    cat "$TMP_DIR/$name.err" >&2
    exit 1
  }
  echo "ok: $name rejected"
}

# Default: no overrides, no env.
assert_override_env default --absent --

# Scalar overrides across sections; string values arrive JSON-quoted.
assert_override_env mixed \
  "host.quota.paused_resource_release_ratio=0.5" \
  'host.quota.mem_limit="2Gi"' \
  "common.enable_pf_mode=false" \
  -- \
  --set 'cubeNode.dynamicconf.overrides.host\.quota\.paused_resource_release_ratio=0.5' \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.mem_limit=2Gi' \
  --set 'cubeNode.dynamicconf.overrides.common\.enable_pf_mode=false'

# Key with dots in a deeper section is accepted.
assert_override_env deep \
  'host.gc.code_expiration_time="96h"' \
  -- \
  --set-string 'cubeNode.dynamicconf.overrides.host\.gc\.code_expiration_time=96h'

# Invalid key charset (space) rejected at render time.
expect_fail bad-key "invalid key" \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.bad key=1'

# Leading dot (empty path segment) rejected. Passed via a values file: --set
# cannot deliver a dotted key at all (it fails at helm's own parsing layer).
cat > "$TMP_DIR/dot.values.yaml" <<'EOF'
cubeNode:
  dynamicconf:
    overrides:
      ".host": 1
EOF
expect_fail dot-key "invalid key" -f "$TMP_DIR/dot.values.yaml"

# Non-scalar value (list) rejected. The separators are escaped so the dotted
# key stays literal and the value reaches the helper as a list.
expect_fail list-value "must be a scalar" \
  --set 'cubeNode.dynamicconf.overrides.host\.quota\.mcpu_limit={1,2}'

# Numeric literal forms helm --set delivers render bare (no quoting): a bare
# ".5"/"1e-3" unmarshals into cubelet's float64 fields, a quoted one crashes.
# Integers, zero and negatives lock the numeric branches too.
assert_override_env dot-float \
  "host.quota.paused_resource_release_ratio=.5" \
  -- \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.paused_resource_release_ratio=.5'
assert_override_env exp-float \
  "host.quota.paused_resource_release_ratio=1e-3" \
  -- \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.paused_resource_release_ratio=1e-3'
assert_override_env int-and-neg \
  "host.quota.mcpu_limit=20" \
  "host.quota.paused_resource_release_ratio=-0.5" \
  -- \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.mcpu_limit=20' \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.paused_resource_release_ratio=-0.5'
assert_override_env zero \
  "host.quota.mcpu_limit=0" \
  -- \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.mcpu_limit=0'

# Leading-zero numerics ("010") are rejected: yaml.v3 would resolve the bare
# form as legacy octal 8.
expect_fail leading-zero "leading zero" \
  --set-string 'cubeNode.dynamicconf.overrides.host\.quota\.mcpu_limit=010'

printf 'all node dynamicconf override render tests passed\n'
