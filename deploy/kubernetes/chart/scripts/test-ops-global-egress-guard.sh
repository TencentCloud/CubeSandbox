#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Guardrail test for cubeNode.network.globalEgressPolicy.enabled rendering in templates/ops.yaml.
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

# 1. Default values render CUBE_OPS_GLOBAL_EGRESS_ENABLED="false".
out="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out}" | grep -q '"false"'; then
  echo "FAIL: default globalEgressPolicy.enabled must render \"false\"" >&2
  exit 1
fi

# 2. --set-string enabled=true renders "true".
out_true="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" \
  --set-string cubeNode.network.globalEgressPolicy.enabled=true \
  -s templates/ops.yaml)"
if ! grep -A1 "CUBE_OPS_GLOBAL_EGRESS_ENABLED" <<< "${out_true}" | grep -q '"true"'; then
  echo "FAIL: --set-string enabled=true did not render \"true\"" >&2
  exit 1
fi

# 3. cubeNode.network=null must not crash template rendering (dig guard).
helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" --set cubeNode.network=null -s templates/ops.yaml >/dev/null

echo "PASS: ops globalEgressPolicy guard tests OK"
