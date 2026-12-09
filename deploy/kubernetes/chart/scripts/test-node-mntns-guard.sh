#!/usr/bin/env bash
# Guard that the cube-node Big Pod configures anchor-backed mount propagation:
# - cubelet sets CUBELET_DEPLOYED_IN_BIG_POD="true" and CUBELET_SHARED_MNT_PATHS
# - cubelet omits mountPropagation: Bidirectional on dataplane volumes so
#   per-sandbox mounts never propagate into host PID 1 / systemd
# - cube-juicefs retains Bidirectional when enabled so its single static FUSE
#   mount propagates from host into the anchor (H -> C)
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

render() {
  output="$1"
  shift
  helm template node-mntns "$CHART_DIR" \
    --set-string mysql.password=test \
    --set-string mysql.rootPassword=test \
    --set-string redis.password=test \
    "$@" > "$output"
}

assert_big_pod_mntns() {
  input="$1"
  label="$2"
  expected_paths="$3"
  python3 - "$input" "$label" "$expected_paths" <<'PY'
import pathlib
import re
import sys

documents = pathlib.Path(sys.argv[1]).read_text().split("\n---\n")
label = sys.argv[2]
expected_paths = sys.argv[3]
matches = [
    doc for doc in documents
    if "  template-cube-node.yaml: |" in doc
    and re.search(r"(?m)^\s*app\.kubernetes\.io/component: cube-node\s*$", doc)
]
if len(matches) != 1:
    raise SystemExit(f"{label}: expected one cube-node Pod template, found {len(matches)}")

doc = matches[0].split("  template-cube-node.yaml: |", 1)[1]
if not re.search(r"(?m)^\s*hostPID:\s*true\s*$", doc):
    raise SystemExit(f"{label}: cube-node must run with hostPID: true")

containers_section = re.search(
    r"(?m)^      containers:\n(.*?)(?=^      volumes:|\Z)", doc, re.S
)
if not containers_section:
    raise SystemExit(f"{label}: containers section not found")

blocks = re.split(r"(?m)^        - name: ", containers_section.group(1))[1:]
seen_cubelet = False
for block in blocks:
    name = block.splitlines()[0].strip()
    has_big_pod = re.search(
        r'(?m)^\s+- name: CUBELET_DEPLOYED_IN_BIG_POD\n\s+value: "true"$',
        block,
    ) is not None
    shared_paths_match = re.search(
        r'(?m)^\s+- name: CUBELET_SHARED_MNT_PATHS\n\s+value: "([^"]+)"$',
        block,
    )
    has_bidirectional = re.search(r"(?m)^\s+mountPropagation:\s*Bidirectional\s*$", block) is not None
    if name == "cubelet":
        seen_cubelet = True
        if not has_big_pod:
            raise SystemExit(
                f'{label}: cubelet container must set CUBELET_DEPLOYED_IN_BIG_POD="true"'
            )
        if not shared_paths_match or shared_paths_match.group(1) != expected_paths:
            got = shared_paths_match.group(1) if shared_paths_match else "<missing>"
            raise SystemExit(
                f"{label}: cubelet CUBELET_SHARED_MNT_PATHS={got!r}, want {expected_paths!r}"
            )
        if has_bidirectional:
            raise SystemExit(
                f"{label}: cubelet container must not set mountPropagation: Bidirectional"
            )
    else:
        if has_big_pod:
            raise SystemExit(
                f"{label}: non-cubelet container {name!r} must not set CUBELET_DEPLOYED_IN_BIG_POD"
            )
        if shared_paths_match:
            raise SystemExit(
                f"{label}: non-cubelet container {name!r} must not set CUBELET_SHARED_MNT_PATHS"
            )

if not seen_cubelet:
    raise SystemExit(f"{label}: cubelet container not found")
print(f"ok: {label} configures anchor-backed Big Pod mntns on cubelet without Bidirectional")
PY
}

assert_bootstrap_prepare() {
  input="$1"
  label="$2"
  expected_paths="$3"
  python3 - "$input" "$label" "$expected_paths" <<'PY'
import pathlib
import re
import sys

documents = pathlib.Path(sys.argv[1]).read_text().split("\n---\n")
label = sys.argv[2]
expected_paths = sys.argv[3]
matches = [doc for doc in documents if "  template-cube-node-bootstrap.yaml: |" in doc]
if len(matches) != 1:
    raise SystemExit(f"{label}: expected one bootstrap template document, found {len(matches)}")
doc = matches[0].split("  template-cube-node-bootstrap.yaml: |", 1)[1]
doc = doc.split("  template-", 1)[0]
if "name: prepare-shared-mounts" not in doc:
    raise SystemExit(f"{label}: bootstrap must run prepare-shared-mounts before juicefs/cubestor")
if "/scripts/prepare-shared-mounts.sh" not in doc:
    raise SystemExit(f"{label}: prepare-shared-mounts must exec the host mount script")
match = re.search(
    r'(?m)^\s+- name: CUBELET_SHARED_MNT_PATHS\n\s+value: "([^"]+)"$',
    doc,
)
got = match.group(1) if match else "<missing>"
if got != expected_paths:
    raise SystemExit(f"{label}: bootstrap CUBELET_SHARED_MNT_PATHS={got!r}, want {expected_paths!r}")
node_docs = [item for item in documents if "  template-cube-node.yaml: |" in item]
if len(node_docs) != 1:
    raise SystemExit(f"{label}: expected one cube-node template document, found {len(node_docs)}")
node = node_docs[0].split("  template-cube-node.yaml: |", 1)[1]
node_match = re.search(
    r'(?m)^\s+- name: CUBELET_SHARED_MNT_PATHS\n\s+value: "([^"]+)"$',
    node,
)
node_got = node_match.group(1) if node_match else "<missing>"
if node_got != expected_paths:
    raise SystemExit(
        f"{label}: cubelet CUBELET_SHARED_MNT_PATHS={node_got!r} drifted from bootstrap {expected_paths!r}"
    )

def container(text, name):
    match = re.search(
        rf"(?m)^        - name: {re.escape(name)}\n.*?(?=^        - name: |\Z)",
        text,
        re.S,
    )
    return match.group(0) if match else ""

def template_body(key):
    marker = f"  template-{key}.yaml: |"
    found = [item for item in documents if marker in item]
    if len(found) != 1:
        return None
    body = found[0].split(marker, 1)[1]
    return body.split("  template-", 1)[0]

prep = container(doc, "prepare-shared-mounts")
if "name: STATE_DIR" not in prep or "name: bootstrap-state" not in prep:
    raise SystemExit(f"{label}: prepare-shared-mounts must mount bootstrap-state and set STATE_DIR")

for workload in ("cube-node", "cube-cubestor", "cube-juicefs"):
    body = template_body(workload)
    if body is None:
        continue
    waiter = container(body, "wait-node-prep")
    if not waiter:
        raise SystemExit(f"{label}: {workload} is missing wait-node-prep")
    waiter_paths = re.search(
        r'(?m)^\s+- name: CUBELET_SHARED_MNT_PATHS\n\s+value: "([^"]+)"$',
        waiter,
    )
    got_paths = waiter_paths.group(1) if waiter_paths else "<missing>"
    if got_paths != expected_paths:
        raise SystemExit(
            f"{label}: {workload} wait-node-prep CUBELET_SHARED_MNT_PATHS={got_paths!r}, want {expected_paths!r}"
        )
print(f"ok: {label} prepares shared mountpoints in bootstrap before cubelet")
PY
}

DEFAULT_PATHS="/data/cubelet:/data/cube-shared:/data/shared:/data/cube-shim:/tmp/cube"

render "$TMP_DIR/default.yaml"
assert_big_pod_mntns "$TMP_DIR/default.yaml" default "$DEFAULT_PATHS"
assert_bootstrap_prepare "$TMP_DIR/default.yaml" default "$DEFAULT_PATHS"

render "$TMP_DIR/podnet.yaml" \
  --set cubeNode.hostNetwork=false \
  --set bootstrap.nodeInit.checkHostPorts=false
assert_big_pod_mntns "$TMP_DIR/podnet.yaml" pod-network "$DEFAULT_PATHS"

render "$TMP_DIR/hostnet.yaml" --set cubeNode.hostNetwork=true
assert_big_pod_mntns "$TMP_DIR/hostnet.yaml" host-network "$DEFAULT_PATHS"

render "$TMP_DIR/s3lvol.yaml" --set cubeS3lvol.enabled=true --set cubeCubestor.enabled=false
assert_big_pod_mntns "$TMP_DIR/s3lvol.yaml" s3lvol "$DEFAULT_PATHS"

render "$TMP_DIR/custom-paths.yaml" \
  --set hostPaths.dataCubelet=/mnt/ssd/cubelet \
  --set cubeCubestor.enabled=false \
  --set hostPaths.dataCubeShared=/mnt/ssd/cube-shared
assert_big_pod_mntns "$TMP_DIR/custom-paths.yaml" custom-paths \
  "/mnt/ssd/cubelet:/mnt/ssd/cube-shared:/data/shared:/data/cube-shim:/tmp/cube"
assert_bootstrap_prepare "$TMP_DIR/custom-paths.yaml" custom-paths \
  "/mnt/ssd/cubelet:/mnt/ssd/cube-shared:/data/shared:/data/cube-shim:/tmp/cube"

render "$TMP_DIR/nodeinit-off.yaml" --set bootstrap.nodeInit.enabled=false
assert_bootstrap_prepare "$TMP_DIR/nodeinit-off.yaml" nodeinit-off "$DEFAULT_PATHS"

render "$TMP_DIR/juicefs.yaml" --set cubeJuiceFS.enabled=true
assert_bootstrap_prepare "$TMP_DIR/juicefs.yaml" juicefs "$DEFAULT_PATHS"

REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
grep -Fq 'ENTRYPOINT ["/usr/local/bin/cube-mntns-init", "--", "/usr/bin/tini", "--", "/usr/local/bin/component-entrypoint.sh"]' \
  "$REPO_ROOT/Cubelet/Dockerfile" || {
  echo "FAIL: Cubelet/Dockerfile must run cube-mntns-init ahead of tini so container PID 1 enters M_cubelet" >&2
  exit 1
}

if helm template hostpid-false "$CHART_DIR" \
  --set-string mysql.password=test \
  --set-string mysql.rootPassword=test \
  --set-string redis.password=test \
  --set security.hostPID=false >"$TMP_DIR/hostpid-false.out" 2>"$TMP_DIR/hostpid-false.err"; then
  echo "FAIL: security.hostPID=false with cubeNode.enabled=true must be rejected by validate.yaml" >&2
  exit 1
fi
grep -Fq "security.hostPID=true" "$TMP_DIR/hostpid-false.err" || {
  echo "FAIL: unexpected error for security.hostPID=false:" >&2
  cat "$TMP_DIR/hostpid-false.err" >&2
  exit 1
}
echo "ok: security.hostPID=false rejected when cubeNode.enabled=true"

bash -n "$SCRIPT_DIR/cleanup-node-host.sh"

render "$TMP_DIR/statefulset.yaml" \
  -f "$CHART_DIR/values-tke.yaml" \
  --set cubeOps.enabled=true \
  --set-string 'cubeProxy.service.annotations.service\.cloud\.tencent\.com/security-groups='
python3 - "$TMP_DIR/statefulset.yaml" "$TMP_DIR/default.yaml" <<'PY'
import pathlib
import re
import sys

docs = pathlib.Path(sys.argv[1]).read_text().split('\n---\n')
assert not any('kind: DaemonSet' in doc and re.search(r'(?m)^\s+app.kubernetes.io/component: (cube-node|ops-agent)$', doc) for doc in docs)
template, = (doc for doc in docs if 'template-cube-node.yaml: |' in doc)
for field in ('hostNetwork: false', 'hostPID: true', 'cube-net-init', 'name: ops-agent',
              'tke.cloud.tencent.com/vpc-ip-claim-delete-policy: Never', 'tke.cloud.tencent.com/eni-ip:'):
    assert field in template, field
assert 'mountPropagation: Bidirectional' not in template.split('template-cube-node.yaml: |', 1)[1]
assert template.count('tke.cloud.tencent.com/eni-ip:') == 2, 'ENI IP must be in requests and limits'
assert '"ipClaimCleanup":"tke-vpcipclaim"' in template
assert any('resources: ["vpcipclaims"]' in doc for doc in docs)
default = pathlib.Path(sys.argv[2]).read_text()
for field in ('tke.cloud.tencent.com/vpc-ip-claim-delete-policy:', 'tke.cloud.tencent.com/eni-ip:',
              'resources: ["vpcipclaims"]'):
    assert field not in default, field
assert '"ipClaimCleanup":"none"' in default
assert any('name: cube-node-statefulsets' in doc for doc in docs)
assert any(re.search(r'image: "[^"\n]*/cube-node-operator:[^"\n]+"', doc) for doc in docs), 'operator image requires a tag'
PY
for mode in daemonset statefulset; do
  if render "$TMP_DIR/invalid.yaml" --set "cubeNode.workloadMode=$mode" 2>"$TMP_DIR/invalid.err"; then
    echo 'FAIL: workloadMode must be rejected' >&2
    exit 1
  fi
  grep -Fq "cubeNode.workloadMode was removed" "$TMP_DIR/invalid.err"
done

assert_shared_mounts_boot_gate() {
  lib="$REPO_ROOT/deploy/kubernetes/images/scripts/node-prep-lib.sh"
  tmp="$(mktemp -d)"
  # shellcheck disable=SC1090
  (
    set -eu
    unset ALWAYS_HOST_PORT_RESERVED_PORTS CUBE_NODE_HOST_NETWORK || true
    STATE_DIR="$tmp/state"
    NODE_PREP_BOOT_ID_FILE="$tmp/boot_id"
    CUBELET_SHARED_MNT_PATHS="/data/cubelet:/data/shared/"
    export STATE_DIR NODE_PREP_BOOT_ID_FILE CUBELET_SHARED_MNT_PATHS
    # shellcheck disable=SC1090
    . "$lib"
    printf 'boot-a\n' > "$NODE_PREP_BOOT_ID_FILE"
    mkdir -p "$STATE_DIR"
    cat > "$(node_prep_ready_path)" <<EOF
version=1
mode=noop
kernel=$(uname -r)
boot_args=
prep_generation=2
pvm_enabled=0
node_init_enabled=0
EOF
    if node_prep_host_sentinel_is_ready; then
      echo "FAIL: missing shared-mounts-ready must block waiters" >&2
      exit 1
    fi
    write_shared_mounts_ready "$CUBELET_SHARED_MNT_PATHS" >/dev/null
    node_prep_host_sentinel_is_ready || {
      echo "FAIL: matching shared-mounts-ready must admit waiters" >&2
      exit 1
    }
    printf 'boot-b\n' > "$NODE_PREP_BOOT_ID_FILE"
    if node_prep_host_sentinel_is_ready; then
      echo "FAIL: boot_id change must block waiters" >&2
      exit 1
    fi
    printf 'boot-a\n' > "$NODE_PREP_BOOT_ID_FILE"
    CUBELET_SHARED_MNT_PATHS="/data/other"
    export CUBELET_SHARED_MNT_PATHS
    if shared_mounts_sentinel_is_ready; then
      echo "FAIL: path change must block waiters" >&2
      exit 1
    fi
  )
  rm -rf "$tmp"
  echo "ok: shared-mounts-ready follows boot_id and paths"
}

assert_shared_mounts_boot_gate

echo "ok: cubelet Big Pod mntns guard passed"
