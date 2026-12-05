#!/bin/sh
# Guard: compute Pod templates are published for the operator, not as DaemonSets.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

helm template pvm-gvk-guard "$CHART_DIR" \
  --set-string mysql.password=test \
  --set-string mysql.rootPassword=test \
  --set-string redis.password=test \
  > "$TMP_DIR/rendered.yaml"

python3 - "$TMP_DIR/rendered.yaml" <<'PY'
import pathlib
import re
import sys

text = pathlib.Path(sys.argv[1]).read_text()
docs = [d for d in text.split("\n---\n") if d.strip()]

template, = [doc for doc in docs if "  template-cube-node.yaml: |" in doc]
for component in ("cube-node-bootstrap", "cube-node-installer", "cube-node-pvm", "cube-node"):
    if any("\nkind: DaemonSet\n" in doc and f"app.kubernetes.io/component: {component}\n" in doc for doc in docs):
        raise SystemExit(f"unexpected DaemonSet for {component}")
    if f"  template-{component}.yaml: |" not in template:
        raise SystemExit(f"missing {component} workload template")
node = template.split("  template-cube-node.yaml: |", 1)[1].split("\n  template-", 1)[0]
if "initContainers:" not in node or "name: wait-node-prep" not in node:
    raise SystemExit("cube-node must have wait-node-prep as initContainer")
# wait must not appear as a long-running container alongside cubelet runtime
containers_idx = node.find("\n      containers:")
init_idx = node.find("\n      initContainers:")
if containers_idx < 0 or init_idx < 0 or containers_idx < init_idx:
    raise SystemExit("cube-node initContainers must precede containers")
run_section = node[containers_idx:]
if re.search(r"(?m)^\s+- name: wait-node-prep\s*$", run_section):
    raise SystemExit("wait-node-prep must not be a run container")

print("ok: compute workloads are operator-managed templates")
print("ok: wait-node-prep is initContainer only")
PY

# Stale per-component update strategies must fail validation.
for key in cubeNode cubeNodeBootstrap cubeNodeInstaller cubeNodePvm; do
  if helm template pvm-gvk-guard "$CHART_DIR" \
    --set-string mysql.password=test \
    --set-string mysql.rootPassword=test \
    --set-string redis.password=test \
    --set-string "${key}.updateStrategy.rollingUpdate.rollingUpdateType=Standard" \
    >"$TMP_DIR/bad.yaml" 2>"$TMP_DIR/bad.err"; then
    echo "FAIL: expected validate failure for ${key} rollingUpdateType" >&2
    exit 1
  fi
  grep -Fq "${key}.updateStrategy was removed" "$TMP_DIR/bad.err" \
    || { echo "FAIL: missing validate message for ${key}"; cat "$TMP_DIR/bad.err" >&2; exit 1; }
  echo "ok: validate rejects ${key} rollingUpdateType"
done

echo "Compute workload guards passed"
