#!/bin/sh
# Guard: helm test pods schedule across topologies, proxy probes admin
# healthz, DNS uses getent ahostsv4, and node-runtime-test runs as root
# against read-only hostPaths.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

COMMON_SETS="--set-string mysql.password=test --set-string mysql.rootPassword=test --set-string redis.password=test"

render() {
  output="$1"
  shift
  helm template helm-guard "$CHART_DIR" $COMMON_SETS "$@" > "$output"
}

python_check() {
  python3 - "$1" <<'PY'
import pathlib
import re
import sys

text = pathlib.Path(sys.argv[1]).read_text()
docs = text.split("\n---\n")

TEST_PLACEMENT_PODS = (
    "helm-guard-cube-health-test",
    "helm-guard-cube-cubemastercli-test",
    "helm-guard-cube-cubeopscli-test",
    "helm-guard-cube-mysql-test",
    "helm-guard-cube-redis-test",
    "helm-guard-cube-proxy-control-test",
    "helm-guard-cube-dns-test",
    "helm-guard-cube-node-image-test",
)

RUNTIME_TEST_POD = "helm-guard-cube-node-runtime-test"


def pod_name(doc):
    m = re.search(r"^  name: (.+)$", doc, re.M)
    return m.group(1).strip() if m else None


def is_hook_test_pod(doc):
    return bool(
        re.search(r"^kind: Pod$", doc, re.M)
        and re.search(r'(?m)^\s+"helm\.sh/hook": test\s*$', doc)
    )


def hook_test_pods():
    names = []
    for d in docs:
        if not is_hook_test_pod(d):
            continue
        name = pod_name(d)
        if name:
            names.append(name)
    return names


def pod_doc(name, required=True):
    for d in docs:
        if re.search(r"^kind: Pod$", d, re.M) and re.search(
            rf"^  name: {re.escape(name)}$", d, re.M
        ):
            return d
    if required:
        raise SystemExit(f"pod {name} not found")
    return None


def spec_top_level_key(doc, key):
    return bool(re.search(rf"(?m)^  {re.escape(key)}:", doc))


def spec_toleration_keys(doc):
    m = re.search(r"(?ms)^  tolerations:\n((?:    .+\n)*)", doc)
    if not m:
        return set()
    keys = set()
    for line in m.group(1).splitlines():
        mm = re.match(r"^\s+-?\s*key:\s*[\"']?([^\"'\s]+)[\"']?\s*$", line)
        if mm:
            keys.add(mm.group(1))
    return keys


def has_node_selector_label(doc, label):
    return bool(
        re.search(rf"(?m)^  nodeSelector:\n(?:    .+\n)*    {re.escape(label)}:", doc)
    )


def uncommented_has(doc, needle):
    return any(
        needle in line and not line.lstrip().startswith("#")
        for line in doc.splitlines()
    )


def check_test_placement(name):
    d = pod_doc(name)
    if spec_top_level_key(d, "nodeSelector"):
        raise SystemExit(f"{name}: testPlacement must not set nodeSelector")
    if spec_top_level_key(d, "affinity"):
        raise SystemExit(f"{name}: testPlacement must not set affinity")
    keys = spec_toleration_keys(d)
    for want in ("cube.tencent.com/control", "cube.tencent.com/compute"):
        if want not in keys:
            raise SystemExit(f"{name}: missing toleration key {want} (have {sorted(keys)})")
    print(f"OK {name} (testPlacement)")


def check_compute_placement(name, require_control_taint=False):
    d = pod_doc(name)
    if not has_node_selector_label(d, "cube.tencent.com/cube-node"):
        raise SystemExit(f"{name}: expected computePlacement nodeSelector")
    if has_node_selector_label(d, "cube.tencent.com/cube-control"):
        raise SystemExit(f"{name}: computePlacement must not pin cube-control")
    keys = spec_toleration_keys(d)
    if "cube.tencent.com/compute" not in keys:
        raise SystemExit(
            f"{name}: missing compute taint toleration (have {sorted(keys)})"
        )
    if require_control_taint and "cube.tencent.com/control" not in keys:
        raise SystemExit(
            f"{name}: single-node computePlacement missing control taint "
            f"(have {sorted(keys)})"
        )
    print(f"OK {name} (computePlacement)")


def check_image(name, container, needle):
    d = pod_doc(name)
    m = re.search(rf"- name: {container}\s*\n\s+image: (\S+)", d)
    if not m:
        raise SystemExit(f"{name}: container {container} missing")
    if needle not in m.group(1):
        raise SystemExit(
            f"{name}: container {container} image {m.group(1)} "
            f"does not contain {needle}"
        )


def check_readonly_mounts(name):
    d = pod_doc(name)
    m = re.search(r"(?ms)^      volumeMounts:\n((?:        .+\n)*)", d)
    if not m:
        raise SystemExit(f"{name}: no volumeMounts")
    entries = [e for e in re.split(r"(?m)^        - name:", m.group(1)) if e.strip()]
    if not entries:
        raise SystemExit(f"{name}: empty volumeMounts")
    for entry in entries:
        if "readOnly: true" not in entry:
            raise SystemExit(f"{name}: volumeMount missing readOnly: true:\n{entry}")


def assert_absent(name):
    if pod_doc(name, required=False) is not None:
        raise SystemExit(f"{name} must be omitted")


def assert_no_test_pods():
    found = hook_test_pods()
    if found:
        raise SystemExit(
            "test pods must be omitted when helmTest.enabled=false: "
            + ", ".join(found)
        )


def check_rendered_test_placements(require_control_taint_for_runtime=False):
    names = hook_test_pods()
    if not names:
        raise SystemExit("no helm test pods rendered")
    for name in names:
        if name.endswith("node-runtime-test"):
            check_compute_placement(
                name, require_control_taint=require_control_taint_for_runtime
            )
        else:
            check_test_placement(name)


def check_concat_custom_taints(name):
    d = pod_doc(name)
    if spec_top_level_key(d, "nodeSelector"):
        raise SystemExit(f"{name}: testPlacement must not set nodeSelector")
    if spec_top_level_key(d, "affinity"):
        raise SystemExit(f"{name}: testPlacement must not set affinity")
    keys = spec_toleration_keys(d)
    for want in ("custom/control", "custom/compute"):
        if want not in keys:
            raise SystemExit(
                f"{name}: concat missing {want} (have {sorted(keys)})"
            )
    print(f"OK {name} (custom taint concat)")


mode = pathlib.Path(sys.argv[1]).name

health = pod_doc("helm-guard-cube-health-test", required=False)
if health and ("/internal/v1/nodes" in health) != ("key: cube-control-plane-token" in health):
    raise SystemExit("health-test must load the control-plane token exactly when checking nodes")
if health and "/internal/v1/nodes" in health and '-H @- "${ops_base%/}/internal/v1/nodes"' not in health:
    raise SystemExit("node health check must pass the auth header on stdin")

if mode == "default.yaml":
    for name in TEST_PLACEMENT_PODS:
        check_test_placement(name)
    check_compute_placement(RUNTIME_TEST_POD)
    check_rendered_test_placements()

    check_image("helm-guard-cube-health-test", "curl", "curlimages/curl")
    check_image("helm-guard-cube-dns-test", "dns", "curlimages/curl")
    check_image("helm-guard-cube-node-runtime-test", "node-runtime", "busybox")
    check_image("helm-guard-cube-proxy-control-test", "proxy", "curlimages/curl")

    d = pod_doc("helm-guard-cube-proxy-control-test")
    if "/admin/healthz" not in d:
        raise SystemExit("proxy-control-test does not probe admin healthz")
    if "CUBE_PROXY_ADMIN_TOKEN" not in d or "secretKeyRef" not in d or "cube-admin-token" not in d:
        raise SystemExit("proxy-control-test does not source the admin token from the release Secret")
    if not uncommented_has(d, "X-Cube-Admin-Token"):
        raise SystemExit("proxy-control-test missing X-Cube-Admin-Token header")
    if not uncommented_has(d, "curl -4"):
        raise SystemExit("proxy-control-test must pass curl -4")
    if not uncommented_has(d, "--retry-connrefused"):
        raise SystemExit("proxy-control-test must pass --retry-connrefused")
    if uncommented_has(d, "--retry-all-errors"):
        raise SystemExit("proxy-control-test must not pass --retry-all-errors (retries HTTP 4xx)")
    if 'test "$status" = "200"' not in d:
        raise SystemExit("proxy-control-test must assert HTTP 200")

    def doc_named(kind, name):
        for candidate in docs:
            if re.search(rf"^kind: {kind}$", candidate, re.M) and re.search(
                rf"^  name: {re.escape(name)}$", candidate, re.M
            ):
                return candidate
        raise SystemExit(f"{kind} {name} not found")

    # A second randAlphaNum render would diverge from the release Secret on a
    # fresh install, so every resume purge would receive 403 from CubeProxy.
    secret_doc = doc_named("Secret", "helm-guard-cube-secret")
    if not re.search(r'^  cube-admin-token: ".+"$', secret_doc, re.M):
        raise SystemExit("release Secret has no cube-admin-token")
    master_conf = doc_named("Secret", "helm-guard-cube-master-config")
    admin_token = re.search(r'^\s+admin_token: "(.*)"$', master_conf, re.M)
    if admin_token is None or admin_token.group(1) != "":
        raise SystemExit("master config must not render its own admin token")
    admin_env = (
        r"(?ms)^            - name: CUBE_PROXY_ADMIN_TOKEN\n"
        r"              valueFrom:\n"
        r"                secretKeyRef:\n"
        r"                  name: helm-guard-cube-secret\n"
        r"                  key: cube-admin-token$"
    )
    for deployment in ("helm-guard-cube-master", "helm-guard-cube-proxy"):
        if not re.search(admin_env, doc_named("Deployment", deployment)):
            raise SystemExit(
                f"{deployment} does not read the admin token from the release Secret"
            )
    print("master and proxy share one admin token source")

    d = pod_doc("helm-guard-cube-dns-test")
    if "getent ahostsv4" not in d:
        raise SystemExit("dns-test does not use getent ahostsv4")
    if uncommented_has(d, "nslookup"):
        raise SystemExit("dns-test still uses nslookup")
    if not uncommented_has(d, "tries=20"):
        raise SystemExit("dns-test must retry with tries=20")
    if "printf 'could not resolve %s" not in d:
        raise SystemExit("dns-test diagnostics must printf quoted domain names")

    d = pod_doc("helm-guard-cube-health-test")
    if "command curl -4" not in d:
        raise SystemExit("health-test must wrap curl with -4")

    d = pod_doc("helm-guard-cube-node-image-test")
    if "command curl -4" not in d:
        raise SystemExit("node-image-test must wrap curl with -4")

    check_readonly_mounts("helm-guard-cube-node-runtime-test")
    d = pod_doc("helm-guard-cube-node-runtime-test")
    if "runAsUser: 0" not in d or "runAsGroup: 0" not in d:
        raise SystemExit("node-runtime-test must pin runAsUser/runAsGroup 0")
    if "allowPrivilegeEscalation: false" not in d or 'drop: ["ALL"]' not in d:
        raise SystemExit("node-runtime-test securityContext missing privilege hardening")
    if "mountPath: /dev/shm" not in d or "name: dev-shm" not in d:
        raise SystemExit("node-runtime-test must mount host /dev/shm read-only")
    if "test -d /dev/shm/cubelet/network-runtime/state" not in d:
        raise SystemExit("node-runtime-test must check the network runtime state dir")

    print("helm test default placement/image/probe guard passed")

elif mode == "control-only.yaml":
    check_rendered_test_placements()
    assert_absent(RUNTIME_TEST_POD)
    assert_absent("helm-guard-cube-node-image-test")
    print("helm test control-only placement guard passed")

elif mode == "compute-only.yaml":
    check_rendered_test_placements()
    if "/internal/v1/nodes" not in health or 'name: "shared-auth"' not in health:
        raise SystemExit("external CubeOps registration check must use the shared Secret")
    assert_absent("helm-guard-cube-mysql-test")
    assert_absent("helm-guard-cube-redis-test")
    assert_absent("helm-guard-cube-proxy-control-test")
    assert_absent("helm-guard-cube-dns-test")
    print("helm test compute-only placement guard passed")

elif mode == "single-node.yaml":
    check_rendered_test_placements(require_control_taint_for_runtime=True)
    print("helm test single-node placement guard passed")

elif mode == "custom-taint.yaml":
    check_concat_custom_taints("helm-guard-cube-health-test")
    print("helm test custom taint concat guard passed")

elif mode == "disabled.yaml":
    assert_no_test_pods()
    print("helm test disabled omit guard passed")

else:
    raise SystemExit(f"unknown render {mode}")
PY
}

render "$TMP_DIR/default.yaml"
python_check "$TMP_DIR/default.yaml"
python3 - "$TMP_DIR/default.yaml" <<'PY'
import pathlib, re, sys
docs = pathlib.Path(sys.argv[1]).read_text().split("\n---\n")
tc = [d for d in docs if re.search(r"^kind: Deployment$", d, re.M) and re.search(r"^    app\.kubernetes\.io/component: templatecenter$", d, re.M)]
if len(tc) != 1:
    sys.exit(f"expected 1 templatecenter Deployment, got {len(tc)}")
for needle in ("name: CUBE_INTERNAL_AUTH_MODE_FILE", "name: CUBE_CONTROL_PLANE_TOKEN_FILE", "key: cube-control-plane-token",
               "name: CUBE_NODE_TOKEN_FILE", "key: cube-node-token"):
    if needle not in tc[0]:
        sys.exit(f"templatecenter Deployment missing {needle!r}")
cm = [d for d in docs if re.search(r"^kind: ConfigMap$", d, re.M) and re.search(r"^  name: helm-guard-cube-internal-auth-mode$", d, re.M)]
if len(cm) != 1 or 'mode: "warn"' not in cm[0]:
    sys.exit("expected internal-auth-mode ConfigMap with mode: warn")
node_cm = [d for d in docs if re.search(r"^kind: ConfigMap$", d, re.M) and re.search(r"^  name: helm-guard-cube-node-template$", d, re.M)]
if len(node_cm) != 1 or "cube-control-plane-token" in node_cm[0]:
    sys.exit("cube-node template must not reference cube-control-plane-token")
PY

# Switching internalAuth.mode between warn and enforce must NOT change any Pod template.
render "$TMP_DIR/enforce.yaml" --set internalAuth.mode=enforce
python3 - "$TMP_DIR/default.yaml" "$TMP_DIR/enforce.yaml" <<'PY'
import pathlib, re, sys
def pod_templates(path):
    out = {}
    for d in pathlib.Path(path).read_text().split("\n---\n"):
        m_kind = re.search(r"^kind: (\S+)$", d, re.M)
        m_name = re.search(r"^  name: (\S+)$", d, re.M)
        if not (m_kind and m_name):
            continue
        k, n = m_kind.group(1), m_name.group(1)
        if k == "Deployment" or n.endswith("-node-template"):
            # Offline helm template regenerates random adminToken per render.
            out[(k, n)] = re.sub(r"checksum/admin-token:.*", "", d)
    return out
a, b = pod_templates(sys.argv[1]), pod_templates(sys.argv[2])
if a != b:
    diff = [k for k in set(a) | set(b) if a.get(k) != b.get(k)]
    sys.exit(f"internalAuth.mode change modified Pod templates: {diff}")
PY

render "$TMP_DIR/control-only.yaml" --set cubeNode.enabled=false
python_check "$TMP_DIR/control-only.yaml"

render "$TMP_DIR/compute-only.yaml" \
  --set controlPlane.enabled=false \
  --set cubeCubestor.enabled=false \
  --set internalAuth.mode=enforce \
  --set internalAuth.existingSecret=shared-auth \
  --set externalControlPlane.enabled=true \
  --set-string externalControlPlane.masterEndpoint=10.0.0.1:8080 \
  --set-string externalControlPlane.opsEndpoint=http://10.0.0.1:3010 \
  --set mysql.enabled=false \
  --set redis.enabled=false
python_check "$TMP_DIR/compute-only.yaml"

render_cli_only() {
  # Exclude test Pods so only the CLI Deployment can satisfy the reference checks.
  render "$@" --set helmTest.enabled=false \
    --set controlPlane.enabled=false,cubeNode.enabled=false,cubeCubestor.enabled=false \
    --set mysql.enabled=false,redis.enabled=false,externalControlPlane.enabled=true \
    --set-string externalControlPlane.masterEndpoint=10.0.0.1:8080 \
    --set-string externalControlPlane.opsEndpoint=http://10.0.0.1:3010
}
expect_auth_error() {
  expected="$1"
  shift
  if render_cli_only "$TMP_DIR/invalid.yaml" "$@" 2>"$TMP_DIR/error"; then
    echo "expected validation error: $expected" >&2
    exit 1
  fi
  grep -Fq "$expected" "$TMP_DIR/error" || { cat "$TMP_DIR/error" >&2; exit 1; }
}

expect_auth_error "internalAuth.nodeToken must be a string" \
  --set internalAuth.nodeToken=123456
expect_auth_error "internalAuth.nodeToken must be a string" \
  --set internalAuth.nodeToken=false,internalAuth.existingSecret=shared-auth
expect_auth_error "internalAuth.controlPlaneToken must be a string" --set internalAuth.controlPlaneToken=0
expect_auth_error "internalAuth.existingSecret must be a string" --set internalAuth.existingSecret=false
expect_auth_error "internalAuth.mode must be a string" --set internalAuth.mode=false
render_cli_only "$TMP_DIR/string-tokens.yaml" \
  --set-string internalAuth.nodeToken=123456,internalAuth.controlPlaneToken=false
grep -Fq 'cube-node-token: "123456"' "$TMP_DIR/string-tokens.yaml"
grep -Fq 'cube-control-plane-token: "false"' "$TMP_DIR/string-tokens.yaml"
for mode in warn enforce; do
  expect_auth_error "internalAuth.existingSecret cannot be combined" \
    --set internalAuth.mode="$mode",internalAuth.existingSecret=shared-auth,internalAuth.nodeToken=worker
done
expect_auth_error "internalAuth.nodeToken must contain a non-empty token" \
  --set-string 'internalAuth.nodeToken= \, \, '
expect_auth_error "internalAuth.controlPlaneToken must contain a non-empty token" \
  --set-string 'internalAuth.controlPlaneToken=   '
expect_auth_error "requires internalAuth.existingSecret or both tokens" --set internalAuth.mode=enforce
expect_auth_error "missing internalAuth.controlPlaneToken" \
  --set internalAuth.mode=enforce,internalAuth.nodeToken=worker
expect_auth_error "global.env must not set CUBE_INTERNAL_AUTH_MODE" \
  --set-json 'global.env=[{"name":"CUBE_INTERNAL_AUTH_MODE","value":"warn"}]'
expect_auth_error "opsAgent.extraEnv must not set CUBE_NODE_TOKEN" \
  --set-json 'opsAgent.extraEnv=[{"name":"CUBE_NODE_TOKEN","value":"override"}]'
expect_auth_error "controlPlane.templateCenter.env must not set CUBE_CONTROL_PLANE_TOKEN" \
  --set-json 'controlPlane.templateCenter.env=[{"name":"CUBE_CONTROL_PLANE_TOKEN","value":"override"}]'
render_cli_only "$TMP_DIR/inline.yaml" \
  --set internalAuth.mode=enforce,internalAuth.nodeToken=worker \
  --set-string 'internalAuth.controlPlaneToken=\, \, new \,old'
grep -Fq 'cube-control-plane-token: ", , new ,old"' "$TMP_DIR/inline.yaml"
render_cli_only "$TMP_DIR/cli-only.yaml"
grep -q '^  name: helm-guard-cube-internal-auth$' "$TMP_DIR/cli-only.yaml"
grep -q '^    *secretName: "helm-guard-cube-internal-auth"$' "$TMP_DIR/cli-only.yaml"
grep -q 'key: cube-control-plane-token' "$TMP_DIR/cli-only.yaml"
render_cli_only "$TMP_DIR/cli-existing.yaml" --set-string internalAuth.existingSecret=false
grep -q 'secretName: "false"$' "$TMP_DIR/cli-existing.yaml"
if grep -q 'helm-guard-cube-internal-auth' "$TMP_DIR/cli-existing.yaml"; then
  echo "CLI must reuse the configured internal auth Secret" >&2
  exit 1
fi

render "$TMP_DIR/single-node.yaml" -f "$CHART_DIR/values-single-node.yaml"
python_check "$TMP_DIR/single-node.yaml"

render "$TMP_DIR/custom-taint.yaml" \
  --set-json 'placement.controlPlane.tolerations=[{"key":"custom/control","operator":"Exists","effect":"NoSchedule"}]' \
  --set-json 'placement.compute.tolerations=[{"key":"custom/compute","operator":"Exists","effect":"NoSchedule"}]'
python_check "$TMP_DIR/custom-taint.yaml"

render "$TMP_DIR/disabled.yaml" --set helmTest.enabled=false
python_check "$TMP_DIR/disabled.yaml"

# The admin token reaches every consumer as an env secretKeyRef, which a running
# container resolves only at start. Rotating it must update both pod templates.
render "$TMP_DIR/admin-token-a.yaml" --set-string cubeProxy.adminToken=guard-rotation-token-aaa
render "$TMP_DIR/admin-token-b.yaml" --set-string cubeProxy.adminToken=guard-rotation-token-bbb
for f in "$TMP_DIR/admin-token-a.yaml" "$TMP_DIR/admin-token-b.yaml"; do
  count="$(grep -c 'checksum/admin-token:' "$f" || true)"
  if [ "$count" -ne 2 ]; then
    echo "expected two checksum/admin-token annotations (got $count)" >&2
    exit 1
  fi
  distinct="$(grep 'checksum/admin-token:' "$f" | awk '{print $2}' | sort -u | wc -l | tr -d ' ')"
  if [ "$distinct" -ne 1 ]; then
    echo "checksum/admin-token differs across Master and Proxy" >&2
    exit 1
  fi
done
# The count and the shared value above would still pass if one workload carried
# two annotations and another none, so check where each annotation landed.
for f in "$TMP_DIR/admin-token-a.yaml" "$TMP_DIR/admin-token-b.yaml"; do
  python3 - "$f" <<'PY'
import pathlib
import re
import sys

text = pathlib.Path(sys.argv[1]).read_text()
carriers = []
for doc in text.split("\n---\n"):
    if "checksum/admin-token:" not in doc:
        continue
    if re.search(r"^kind: Deployment$", doc, re.M) is None:
        sys.exit(f"checksum/admin-token sits outside a Deployment: {sys.argv[1]}")
    if doc.count("checksum/admin-token:") != 1:
        sys.exit(f"checksum/admin-token appears more than once on one workload: {sys.argv[1]}")
    component = re.search(r"^    app.kubernetes.io/component: (.+)$", doc, re.M)
    carriers.append(component.group(1) if component else "<unlabelled>")
if sorted(carriers) != ["cube-proxy", "master"]:
    sys.exit(f"checksum/admin-token must be on Master and Proxy, got {carriers}")
PY
done
sum_a="$(grep -m1 'checksum/admin-token:' "$TMP_DIR/admin-token-a.yaml" | awk '{print $2}')"
sum_b="$(grep -m1 'checksum/admin-token:' "$TMP_DIR/admin-token-b.yaml" | awk '{print $2}')"
if [ "$sum_a" = "$sum_b" ]; then
  echo "checksum/admin-token did not change with cubeProxy.adminToken" >&2
  exit 1
fi
echo "admin token rotation rolls Master and Proxy"
