#!/usr/bin/env bash
# Guard: default chart values enable S3-backed template artifacts and run
# control-plane + proxy workloads at 2 replicas (cubemastercli stays 1), while
# gating existing local/non-S3 releases against silent storage detachment.
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

COMMON_SETS=(
  --set-string mysql.password=test
  --set-string mysql.rootPassword=test
  --set-string redis.password=test
  --set hostMount.enabled=false
)

helm template ha-defaults "$CHART_DIR" "${COMMON_SETS[@]}" > "$TMP_DIR/default.yaml"
helm template ha-defaults-upgrade "$CHART_DIR" "${COMMON_SETS[@]}" --is-upgrade > "$TMP_DIR/upgrade.yaml"
helm template ha-defaults-tke "$CHART_DIR" "${COMMON_SETS[@]}" \
  -f "$CHART_DIR/values-tke.yaml" \
  --set-string 'cubeProxy.service.annotations.service\.cloud\.tencent\.com/security-groups=sg-test' \
  > "$TMP_DIR/tke.yaml"
helm template ha-defaults-local-pvc "$CHART_DIR" "${COMMON_SETS[@]}" \
  --set controlPlane.artifactStore.s3Backed=false \
  --set controlPlane.master.persistence.enabled=true \
  --set controlPlane.master.replicas=1 \
  --set controlPlane.templateCenter.replicas=1 \
  > "$TMP_DIR/local-pvc.yaml"
helm template ha-defaults-no-scratch "$CHART_DIR" "${COMMON_SETS[@]}" \
  --set controlPlane.templateCenter.scratch.enabled=false \
  --set-string controlPlane.templateCenter.scratch.hostPath=/mnt/ssd/template-builds \
  > "$TMP_DIR/no-scratch.yaml"
HOST_SCRATCH=(
  --set-string controlPlane.templateCenter.scratch.hostPath=/mnt/ssd/template-builds
  --set-string controlPlane.templateCenter.scratch.size=""
)
helm template ha-host "$CHART_DIR" "${COMMON_SETS[@]}" "${HOST_SCRATCH[@]}" > "$TMP_DIR/host.yaml"
helm template ha-host-pvc "$CHART_DIR" "${COMMON_SETS[@]}" "${HOST_SCRATCH[@]}" \
  --set controlPlane.master.persistence.enabled=true \
  --set controlPlane.master.replicas=1 --set controlPlane.templateCenter.replicas=1 \
  > "$TMP_DIR/host-pvc.yaml"
helm template ha-defaults-no-cp "$CHART_DIR" "${COMMON_SETS[@]}" \
  --set controlPlane.enabled=false \
  --set cubeCubestor.enabled=false \
  --set externalControlPlane.enabled=true \
  --set-string externalControlPlane.masterEndpoint=http://10.0.0.1:8089 \
  --set-string externalControlPlane.opsEndpoint=http://10.0.0.1:3010 \
  > "$TMP_DIR/no-cp.yaml"

if helm template ha-defaults-empty-scratch-size "$CHART_DIR" "${COMMON_SETS[@]}" \
  --set-string controlPlane.templateCenter.scratch.size="" >/dev/null 2>"$TMP_DIR/empty-size.err"; then
  echo "expected empty scratch.size to fail" >&2
  exit 1
fi
grep -q "controlPlane.templateCenter.scratch.size is required" "$TMP_DIR/empty-size.err"

for invalid in / relative/path /mnt/../scratch /mnt//scratch /mnt/./scratch true; do
  if helm template ha-invalid "$CHART_DIR" "${COMMON_SETS[@]}" \
    --set "controlPlane.templateCenter.scratch.hostPath=$invalid" >/dev/null 2>"$TMP_DIR/invalid.err"; then
    echo "expected invalid scratch.hostPath=$invalid to fail" >&2
    exit 1
  fi
  grep -q "controlPlane.templateCenter.scratch.hostPath must be" "$TMP_DIR/invalid.err"
done

if helm template ha-uid "$CHART_DIR" "${COMMON_SETS[@]}" "${HOST_SCRATCH[@]}" \
  --set-string 'global.env[0].name=CUBE_TEMPLATE_CENTER_SCRATCH_POD_UID' >/dev/null 2>"$TMP_DIR/uid.err"; then
  echo "expected scratch Pod UID override to fail" >&2
  exit 1
fi
grep -q "CUBE_TEMPLATE_CENTER_SCRATCH_POD_UID is reserved" "$TMP_DIR/uid.err"

python3 - "$TMP_DIR/default.yaml" "$TMP_DIR/upgrade.yaml" "$TMP_DIR/no-cp.yaml" "$TMP_DIR/tke.yaml" \
  "$TMP_DIR/local-pvc.yaml" "$TMP_DIR/no-scratch.yaml" "$TMP_DIR/host.yaml" "$TMP_DIR/host-pvc.yaml" <<'PY'
import pathlib
import re
import sys

def load_docs(path: str):
    return [d for d in pathlib.Path(path).read_text().split("\n---\n") if d.strip()]

def find_docs(docs, kind: str, component: str):
    out = []
    for doc in docs:
        body = f"\n{doc}\n"
        if f"\nkind: {kind}\n" not in body:
            continue
        if f"\n    app.kubernetes.io/component: {component}\n" not in body:
            continue
        out.append(doc)
    return out

def replicas_of(doc: str) -> int:
    m = re.search(r"(?m)^  replicas:\s*(\d+)\s*$", doc)
    if not m:
        raise SystemExit("missing replicas field")
    return int(m.group(1))

default_docs = load_docs(sys.argv[1])
upgrade_docs = load_docs(sys.argv[2])
no_cp_docs = load_docs(sys.argv[3])
tke_docs = load_docs(sys.argv[4])
local_pvc_docs = load_docs(sys.argv[5])
no_scratch_docs = load_docs(sys.argv[6])

want_replicas = {
    "master": 2,
    "templatecenter": 2,
    "api": 2,
    "webui": 2,
    "ops": 2,
    "cube-proxy": 2,
    "cube-node-operator": 2,
    "cubemastercli": 1,
}

for comp, expected in want_replicas.items():
    matches = find_docs(default_docs, "Deployment", comp)
    if len(matches) != 1:
        raise SystemExit(f"expected 1 Deployment for {comp}, found {len(matches)}")
    got = replicas_of(matches[0])
    if got != expected:
        raise SystemExit(f"{comp}: got replicas={got}, want {expected}")

# Default S3 mode omits the master-storage PVC and injects CUBE_S3_ENDPOINT.
master_pvcs = find_docs(default_docs, "PersistentVolumeClaim", "master")
if master_pvcs:
    raise SystemExit(f"default S3 mode must not render master PVC, found {len(master_pvcs)}")

for comp in ("master", "templatecenter"):
    deploy = find_docs(default_docs, "Deployment", comp)[0]
    if "name: CUBE_S3_ENDPOINT" not in deploy:
        raise SystemExit(f"default {comp} must inject CUBE_S3_ENDPOINT")
    if "persistentVolumeClaim:" in deploy:
        raise SystemExit(f"default {comp} must not mount a shared PVC")

# Default templatecenter uses a per-Pod generic ephemeral scratch disk for both store and workDir.
tc_default = find_docs(default_docs, "Deployment", "templatecenter")[0]
if "ephemeral:" not in tc_default or 'storage: "50Gi"' not in tc_default:
    raise SystemExit("default templatecenter must mount a 50Gi generic ephemeral scratch volume")
if 'value: "/data/CubeMaster/storage/.work"' not in tc_default:
    raise SystemExit("default templatecenter must point CUBE_TEMPLATE_CENTER_ARTIFACT_WORK_DIR at scratch volume")

tc_tke = find_docs(tke_docs, "Deployment", "templatecenter")[0]
if 'storageClassName: "cube-cbs-wffc"' not in tc_tke:
    raise SystemExit("TKE preset must bind templatecenter scratch volume to cube-cbs-wffc")

tc_local = find_docs(local_pvc_docs, "Deployment", "templatecenter")[0]
if "persistentVolumeClaim:" not in tc_local or "ephemeral:" not in tc_local:
    raise SystemExit("local PVC mode with scratch enabled must keep shared PVC and mount separate scratch disk")
if 'value: "/var/tmp/cube-templatecenter-scratch"' not in tc_local:
    raise SystemExit("local PVC mode must mount scratch work dir at /var/tmp/cube-templatecenter-scratch")

tc_no_scratch = find_docs(no_scratch_docs, "Deployment", "templatecenter")[0]
if "ephemeral:" in tc_no_scratch or "CUBE_TEMPLATE_CENTER_ARTIFACT_WORK_DIR" in tc_no_scratch:
    raise SystemExit("scratch.enabled=false must omit ephemeral volume and work-dir override")
for tc in (tc_default, tc_no_scratch):
    if "CUBE_TEMPLATE_CENTER_SCRATCH_POD_UID" in tc or "/mnt/ssd/template-builds" in tc:
        raise SystemExit("host scratch must be opt-in and respect scratch.enabled=false")

# Both scratch mount layouts isolate replicas by Pod UID, including rollout surge Pods.
for path, mount, work, expect_pvc in (
    (sys.argv[7], "/data/CubeMaster/storage", "/data/CubeMaster/storage/.work", False),
    (sys.argv[8], "/var/tmp/cube-templatecenter-scratch", "/var/tmp/cube-templatecenter-scratch", True),
):
    docs = load_docs(path)
    tc = find_docs(docs, "Deployment", "templatecenter")[0]
    if not re.search(r'name: cube-templatecenter-scratch\s+hostPath:\s+path: "/mnt/ssd/template-builds"\s+type: DirectoryOrCreate\b', tc):
        raise SystemExit("host scratch must use DirectoryOrCreate at the configured path")
    if not re.search(r'name: CUBE_TEMPLATE_CENTER_SCRATCH_POD_UID\s+valueFrom:\s+fieldRef:\s+fieldPath: metadata.uid', tc):
        raise SystemExit("host scratch requires the Pod UID from the downward API")
    if not re.search(rf'name: cube-templatecenter-scratch\s+mountPath: {mount}\s+subPathExpr: \$\(CUBE_TEMPLATE_CENTER_SCRATCH_POD_UID\)', tc):
        raise SystemExit(f"missing per-Pod host scratch mount at {mount}")
    if "ephemeral:" in tc or f'value: "{work}"' not in tc or "name: CUBE_S3_ENDPOINT" not in tc:
        raise SystemExit("host scratch must replace only the ephemeral PVC and preserve workDir and S3")
    if "/mnt/ssd/template-builds" in find_docs(docs, "Deployment", "master")[0]:
        raise SystemExit("host scratch must not change CubeMaster storage")
    if ("persistentVolumeClaim:" in tc) != expect_pvc:
        raise SystemExit("host scratch must preserve the configured master persistence mode")

# Pre-upgrade artifact-store gate renders for control-plane releases and not when disabled.
hook_jobs = find_docs(upgrade_docs, "Job", "artifact-store-preflight")
if len(hook_jobs) != 1:
    raise SystemExit(f"expected 1 artifact-store-preflight Job, found {len(hook_jobs)}")
if '"helm.sh/hook": pre-upgrade' not in hook_jobs[0] and "helm.sh/hook: pre-upgrade" not in hook_jobs[0]:
    raise SystemExit("artifact-store-preflight must use helm.sh/hook: pre-upgrade")
if find_docs(no_cp_docs, "Job", "artifact-store-preflight"):
    raise SystemExit("artifact-store-preflight must not render when controlPlane.enabled=false")

print("ok: default HA replicas, S3 artifact store, TC scratch volumes, and preflight Hook verified")
PY

# Unit tests for files/artifact-store-preflight.sh
CUBE_ARTIFACT_STORE_PREFLIGHT_SOURCE_ONLY=1
# shellcheck source=deploy/kubernetes/chart/files/artifact-store-preflight.sh
. "$CHART_DIR/files/artifact-store-preflight.sh"

assert_preflight() (
  local mock_exists="$1" mock_pvc="$2" mock_hostpath="$3" mock_s3="$4"
  local desired_s3="$5" desired_persist="$6" ack="$7" expected="$8"
  local output

  RELEASE_NAMESPACE=cube-system
  CUBE_MASTER_NAME=cube-master
  CUBE_ARTIFACT_DESIRED_S3_BACKED="$desired_s3"
  CUBE_MASTER_DESIRED_PERSISTENCE_ENABLED="$desired_persist"
  CUBE_ARTIFACT_STORAGE_MIGRATION_ACK="$ack"

  kubectl() {
    if [[ "$mock_exists" == "forbidden" ]]; then
      return 1
    fi
    case "$*" in
      *'jsonpath={.metadata.name}'*)
        if [[ "$mock_exists" == "true" ]]; then printf 'cube-master'; fi
        ;;
      *'persistentVolumeClaim.claimName'*)
        printf '%s' "$mock_pvc"
        ;;
      *'hostPath.path'*)
        printf '%s' "$mock_hostpath"
        ;;
      *'CUBE_S3_ENDPOINT'*)
        printf '%s' "$mock_s3"
        ;;
      *)
        return 1
        ;;
    esac
  }

  if output="$(main 2>&1)"; then
    [[ "$expected" == "pass" ]] || { echo "unexpected pass (expected $expected)" >&2; exit 1; }
  else
    [[ "$expected" != "pass" && "$output" == *"$expected"* ]] || {
      echo "unexpected error: $output (wanted $expected)" >&2
      exit 1
    }
  fi
)

# 1. Fresh install (no live Deployment) passes.
assert_preflight false "" "" "" true false false pass
# 2. Existing S3 + emptyDir release passes silently.
assert_preflight true "" "" "CUBE_S3_ENDPOINT" true false false pass
# 3. Existing local RWO PVC release upgrading to new defaults is blocked.
assert_preflight true "cube-master-storage" "" "" true false false "storageMigrationAck=true"
# 4. Existing hostPath release with S3 env still blocked from silently dropping persistence.
assert_preflight true "" "/data/master" "CUBE_S3_ENDPOINT" true false false "storageMigrationAck=true"
# 5. Existing local non-S3 emptyDir release blocked from silently enabling S3.
assert_preflight true "" "" "" true false false "storageMigrationAck=true"
# 6. Existing local PVC release keeping local values upgrades cleanly.
assert_preflight true "cube-master-storage" "" "" false true false pass
# 7. Existing local PVC release with explicit ack passes migration.
assert_preflight true "cube-master-storage" "" "" true false true pass
# 8. API failure fails closed.
assert_preflight forbidden "" "" "" true false false "cannot inspect"

echo "Control-plane HA defaults and artifact-store preflight tests passed"
