#!/bin/sh
# Guard: cube-master uses RollingUpdate under default S3/emptyDir mode and
# automatically falls back to Recreate when mounting an RWO artifact PVC.
# Stateless control-plane Deployments keep RollingUpdate with maxSurge.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

helm template master-strategy-guard "$CHART_DIR" \
  --set-string mysql.password=test \
  --set-string mysql.rootPassword=test \
  --set-string redis.password=test \
  > "$TMP_DIR/default.yaml"

helm template master-strategy-rwo "$CHART_DIR" \
  --set-string mysql.password=test \
  --set-string mysql.rootPassword=test \
  --set-string redis.password=test \
  --set controlPlane.artifactStore.s3Backed=false \
  --set controlPlane.master.persistence.enabled=true \
  --set controlPlane.master.replicas=1 \
  --set controlPlane.templateCenter.replicas=1 \
  > "$TMP_DIR/rwo.yaml"

python3 - "$TMP_DIR/default.yaml" "$TMP_DIR/rwo.yaml" <<'PY'
import pathlib
import re
import sys

def load_docs(path: str):
    return [d for d in pathlib.Path(path).read_text().split("\n---\n") if d.strip()]

def find_deploy(docs, component: str) -> str:
    matches = []
    for doc in docs:
        body = f"\n{doc}\n"
        if "\nkind: Deployment\n" not in body:
            continue
        if f"\n    app.kubernetes.io/component: {component}\n" not in body:
            continue
        matches.append(doc)
    if len(matches) != 1:
        raise SystemExit(f"expected one Deployment for {component}, found {len(matches)}")
    return matches[0]


def strategy_type(doc: str) -> str:
    m = re.search(r"(?m)^  strategy:\n(?:    .*\n)*?    type:\s*(\S+)\s*$", doc)
    if not m:
        # Fallback: type directly under strategy
        m = re.search(r"(?m)^  strategy:\n    type:\s*(\S+)\s*$", doc)
    if not m:
        raise SystemExit("missing strategy.type")
    return m.group(1)


def has_max_surge(doc: str, value: str) -> bool:
    return re.search(rf"(?m)^\s+maxSurge:\s*{re.escape(value)}\s*$", doc) is not None


default_docs = load_docs(sys.argv[1])
rwo_docs = load_docs(sys.argv[2])

default_master = find_deploy(default_docs, "master")
if strategy_type(default_master) != "RollingUpdate":
    raise SystemExit(f"default cube-master must use RollingUpdate, got {strategy_type(default_master)!r}")
if not has_max_surge(default_master, "1"):
    raise SystemExit("default cube-master must keep maxSurge: 1 under RollingUpdate")

rwo_master = find_deploy(rwo_docs, "master")
if strategy_type(rwo_master) != "Recreate":
    raise SystemExit(f"RWO cube-master strategy.type must be Recreate, got {strategy_type(rwo_master)!r}")
if has_max_surge(rwo_master, "1") or "maxSurge:" in rwo_master:
    raise SystemExit("RWO cube-master must not render maxSurge (Recreate omits rollingUpdate)")

api = find_deploy(default_docs, "api")
api_type = strategy_type(api)
if api_type != "RollingUpdate":
    raise SystemExit(f"cube-api strategy.type must remain RollingUpdate, got {api_type!r}")
if not has_max_surge(api, "1"):
    raise SystemExit("cube-api must keep maxSurge: 1 under shared RollingUpdate")

print("ok: default cube-master uses RollingUpdate maxSurge: 1")
print("ok: RWO cube-master automatically uses Recreate without maxSurge")
print("ok: cube-api keeps RollingUpdate maxSurge: 1")
PY

echo "All master strategy guard tests passed"
