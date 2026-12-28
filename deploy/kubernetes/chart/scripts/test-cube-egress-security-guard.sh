#!/usr/bin/env bash
# Guard cube-egress capabilities and mounts on the cube-node Pod.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

helm template cube-egress-guard "$CHART_DIR" \
  --set-string mysql.password=test \
  --set-string mysql.rootPassword=test \
  --set-string redis.password=test \
  > "$TMP_DIR/rendered.yaml"

python3 - "$TMP_DIR/rendered.yaml" <<'PY'
import pathlib
import sys

documents = pathlib.Path(sys.argv[1]).read_text().split("\n---\n")
matches = [doc for doc in documents if "  template-cube-node.yaml: |" in doc]
if len(matches) != 1:
    raise SystemExit(f"expected one cube-node Pod template, found {len(matches)}")
template = matches[0].split("  template-cube-node.yaml: |", 1)[1]
start = template.find("        - name: cube-egress\n")
if start < 0:
    raise SystemExit("cube-egress container missing from cube-node template")
rest = template[start:]
end = rest.find("\n        - name: ", 1)
block = rest if end < 0 else rest[:end]

if 'drop: ["ALL"]' not in block and "drop:\n                - ALL" not in block:
    raise SystemExit("cube-egress must drop ALL capabilities")
if "SYS_ADMIN" in block:
    raise SystemExit("cube-egress must not add SYS_ADMIN")
if "/sys/fs/bpf" in block:
    raise SystemExit("cube-egress must not mount bpffs")
if "/data/cubelet/state/l3-fallback" not in block:
    raise SystemExit("cube-egress must mount the Cubelet L3 fallback state directory")
print("cube-egress security guard: PASS")
PY
