#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Guardrail test for cubeNode.network.globalEgressPolicy.enabled rendering in templates/ops.yaml.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON_ARGS=(
  --set mysql.password=testpass
  --set mysql.rootPassword=testpass
  --set redis.password=testpass
  --set cubeProxy.adminToken=testtoken
  --set cubeOps.auth.jwtSecret=testjwtsecret123456
  --set cubeOps.auth.adminPassword=testadminpass
  --set s3.accessKeyId=testak
  --set s3.secretAccessKey=testsk
)

# 1. Default values render CUBE_OPS_GLOBAL_EGRESS_ENABLED="false".
out="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out}" | grep -q '"false"'; then
  echo "FAIL: default globalEgressPolicy.enabled must render \"false\"" >&2
  exit 1
fi

# 2. Boolean --set enabled=true renders "true".
out_bool="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" \
  --set cubeNode.network.globalEgressPolicy.enabled=true \
  -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out_bool}" | grep -q '"true"'; then
  echo "FAIL: --set enabled=true did not render \"true\"" >&2
  exit 1
fi

# 3. --set-string enabled=true renders "true" without string/bool eq type error.
out_true="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" \
  --set-string cubeNode.network.globalEgressPolicy.enabled=true \
  -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out_true}" | grep -q '"true"'; then
  echo "FAIL: --set-string enabled=true did not render \"true\"" >&2
  exit 1
fi

# 4. --set-string enabled=false renders "false".
out_false="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" \
  --set-string cubeNode.network.globalEgressPolicy.enabled=false \
  -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out_false}" | grep -q '"false"'; then
  echo "FAIL: --set-string enabled=false did not render \"false\"" >&2
  exit 1
fi

# 5. cubeNode.network=null must not crash template rendering (dig guard).
helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" --set cubeNode.network=null -s templates/ops.yaml >/dev/null

echo "PASS: ops globalEgressPolicy guard tests OK"
