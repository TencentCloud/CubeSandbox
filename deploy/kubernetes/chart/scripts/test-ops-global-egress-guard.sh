#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Guardrail test for cubeNode.network.globalEgressPolicy rendering in templates/ops.yaml
# and validation in templates/validate.yaml.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON_ARGS=(
  --set mysql.password=testpass
  --set redis.password=testpass
  --set cubeProxy.adminToken=testtoken
  --set cubeOps.auth.jwtSecret=testjwtsecret123456
  --set cubeOps.auth.adminPassword=testadminpass
  --set s3.accessKeyId=testak
  --set s3.secretAccessKey=testsk
)

# 1. Default values render cleanly and omit CUBE_OPS_GLOBAL_EGRESS_DENY_OUT (denyOut=null).
out="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" -s templates/ops.yaml)"
if grep -q "CUBE_OPS_GLOBAL_EGRESS_DENY_OUT" <<< "${out}"; then
  echo "FAIL: default denyOut=null must not render CUBE_OPS_GLOBAL_EGRESS_DENY_OUT" >&2
  exit 1
fi

# 2. --set-string enabled=false, autoAllowDefaultDns=false, and autoDenyNodeLocal=false MUST render "false".
out_false="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" \
  --set-string cubeNode.network.globalEgressPolicy.enabled=false \
  --set-string cubeNode.network.globalEgressPolicy.autoAllowDefaultDns=false \
  --set-string cubeNode.network.globalEgressPolicy.autoDenyNodeLocal=false \
  -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out_false}" | grep -q '"false"'; then
  echo "FAIL: --set-string enabled=false did not render false" >&2
  exit 1
fi
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_AUTO_ALLOW_DEFAULT_DNS" <<< "${out_false}" | grep -q '"false"'; then
  echo "FAIL: --set-string autoAllowDefaultDns=false did not render false" >&2
  exit 1
fi
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_AUTO_DENY_NODE_LOCAL" <<< "${out_false}" | grep -q '"false"'; then
  echo "FAIL: --set-string autoDenyNodeLocal=false did not render false" >&2
  exit 1
fi

# 3. cubeNode.network=null must not crash template rendering (dig guard).
helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" --set cubeNode.network=null -s templates/ops.yaml >/dev/null

# 4. Non-list denyOut must be rejected by validate.yaml.
if helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" --set cubeNode.network.globalEgressPolicy.denyOut="10.0.0.0/8" >/dev/null 2>&1; then
  echo "FAIL: non-list denyOut must be rejected by validate.yaml" >&2
  exit 1
fi

echo "PASS: ops globalEgressPolicy guard tests OK"
