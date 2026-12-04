#!/bin/sh
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
# Check the live lifecycle wiring and drain guards.
set -eu

chart=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

render() {
  helm template wiring "$chart" --set-string mysql.password=test \
    --set-string mysql.rootPassword=test --set-string redis.password=test "$@"
}
reject() {
  needle=$1; shift
  if render "$@" >/dev/null 2>"$tmp/error"; then
    echo "unexpectedly accepted $*" >&2; exit 1
  fi
  grep -F "$needle" "$tmp/error" >/dev/null || { cat "$tmp/error" >&2; exit 1; }
}
reject 'host:port without a scheme' --set externalControlPlane.enabled=true \
  --set-string externalControlPlane.masterEndpoint=http://outside.example:8089
reject 'must not override CUBE_IDLE_MASTER_ADDR' --set-string 'global.env[0].name=CUBE_IDLE_MASTER_ADDR' \
  --set-string 'global.env[0].value=invalid'

# Offline template can't query Kubernetes. Exercise the production drain check
# with fixture objects in a separate chart, without a bypass in release values.
mkdir -p "$tmp/guard/templates"
cp "$chart/Chart.yaml" "$tmp/guard/"
cp "$chart/templates/_helpers.tpl" "$tmp/guard/templates/"
cat >"$tmp/guard/templates/guard.yaml" <<'EOF'
{{- include "cube.requireLifecycleDrain" (dict "release" .Release "kind" .Values.kind "items" .Values.items) }}
EOF
guard() {
  helm template wiring "$tmp/guard" --is-upgrade --namespace drain-test --set-string "kind=$1" --set-json "items=$2"
}
labels='"app.kubernetes.io/component":"lifecycle-manager","app.kubernetes.io/instance":"wiring"'
for kind in Deployment ReplicaSet Pod; do
  # Zero-replica controllers and terminating, unready pods must still block.
  if guard "$kind" "[{\"metadata\":{\"name\":\"previous\",\"labels\":{$labels},\"deletionTimestamp\":\"2026-01-01T00:00:00Z\"},\"spec\":{\"replicas\":0}}]" > /dev/null 2>"$tmp/error"; then
    echo "upgrade unexpectedly accepted leftover $kind" >&2; exit 1
  fi
  grep -F "upgrade blocked: $kind/previous still exists in namespace drain-test" "$tmp/error" >/dev/null
  guard "$kind" '[{"metadata":{"labels":{"app.kubernetes.io/instance":"other","app.kubernetes.io/component":"lifecycle-manager"}}},{"metadata":{"labels":{"app.kubernetes.io/instance":"wiring","app.kubernetes.io/component":"master"}}},{"metadata":{}}]' >/dev/null
done

render --is-upgrade >/dev/null
render >"$tmp/default"

python3 - "$tmp" <<'PY'
from pathlib import Path
import re
import sys

docs = Path(sys.argv[1], 'default').read_text().split('\n---\n')
def workload(kind, component):
    (doc,) = [d for d in docs if f'\nkind: {kind}\n' in d and
              f'\n    app.kubernetes.io/component: {component}\n' in d]
    return doc
def value(doc, name):
    match = re.search(r'^\s*- name: ' + name + r'\n\s+value: "([^"\n]*)"$', doc, re.M)
    return match[1] if match else None
def has_ref(doc, name, key, source):
    return re.search(r'\n\s+- name: ' + name + r'\n\s+valueFrom:\n\s+secretKeyRef:\n'
                     r'\s+name: "?' + re.escape(source) + r'"?\n\s+key: ' + key + r'\n', doc)

master = workload('Deployment', 'master')
proxy = workload('Deployment', 'cube-proxy')
# The operator consumes the Big Pod template from a ConfigMap and creates
# the per-node StatefulSets at runtime; no compute DaemonSet is rendered.
node, = [d for d in docs if '\nkind: ConfigMap\n' in d and '\n  template-cube-node.yaml: |\n' in d
         and '\n        app.kubernetes.io/component: cube-node\n' in d]
assert 'CUBE_IDLE_NODE_TOKENS' not in master and 'CUBE_IDLE_PROXY_TOKEN' not in master
assert 'CUBE_IDLE_PROXY_TOKEN' not in proxy and 'proxy-token' not in proxy
assert value(proxy, 'CUBE_IDLE_MASTER_ADDR') == 'wiring-cube-master.default.svc.cluster.local:8089'
assert value(proxy, 'CUBE_PROXY_REGISTRY_ENABLE') == '1'
assert value(proxy, 'CUBE_PROXY_ADMIN_URL') == 'http://$(POD_IP):8082'
for pod in (master, proxy):
    assert has_ref(pod, 'CUBE_PROXY_ADMIN_TOKEN', 'cube-admin-token', 'wiring-cube-secret')
assert 'CUBE_IDLE_' not in workload('Deployment', 'api')
assert 'proxy-token' not in node and 'node-tokens' not in node
assert 'CUBE_IDLE_OBSERVATION_READY' not in node
assert 'CUBE_IDLE_NODE_TOKEN' not in node and 'idle-node-token' not in node
for retired in ('cube-lifecycle-manager', 'CUBE_LIFECYCLE_MODE', 'CUBE_SIDECAR_LISTEN_ADDR', 'CUBE_PROXY_RESUME_URL'):
    assert not any(retired in doc for doc in docs), retired
PY

echo 'ok: Master wake wiring and drain guards'
