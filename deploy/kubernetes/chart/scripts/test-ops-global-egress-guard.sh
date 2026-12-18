#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Check the CubeOps bootstrap inputs and the removal of node-local allowances.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON_ARGS=(
  --set mysql.password=testpass
  --set mysql.rootPassword=testpass
  --set redis.password=testpass
  --set-string cubeProxy.adminToken=test-admin-token-16ch
  --set cubeOps.auth.jwtSecret=testjwtsecret123456
  --set cubeOps.auth.adminPassword=testadminpass
  --set s3.accessKeyId=testak
  --set s3.secretAccessKey=testsk
)

render() {
  out="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" "$@")"
  if grep -q 'CUBE_SANDBOX_OPERATOR_ALLOW_OUT' <<< "${out}"; then
    echo "FAIL: rendered the legacy Cubelet operator allowlist" >&2
    exit 1
  fi
}

expect() {
  local key="CUBE_OPS_GLOBAL_EGRESS_$1" value
  value="$(awk -v key="$key" '$3 == key { getline; print $2 }' <<< "${out}")"
  if [[ $value != "\"$2\"" ]]; then
    echo "FAIL: $key: expected \"$2\", got $value" >&2
    exit 1
  fi
}

expect_invalid() {
  local field="$1" error
  shift
  if error="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" "$@" 2>&1)"; then
    echo "FAIL: accepted invalid $field: $*" >&2
    exit 1
  fi
  if [[ "$error" != *"$field"* ]]; then
    echo "FAIL: expected validation error for $field, got: $error" >&2
    exit 1
  fi
}

policy=cubeNode.network.globalEgressPolicy
render
expect DENY_OUT_ENABLED false
expect INITIAL_DENY_OUT ""
expect INITIAL_ALLOW_OUT ""
expect INITIAL_ALLOW_FOLLOW_DNS true

render --set "${policy}=null" --set cubeNode.dns.sandbox.followNodeDns=false
expect DENY_OUT_ENABLED false
expect INITIAL_DENY_OUT ""
default_dns="$(awk '/^  default_dns_servers:/ { getline; print $2 }' "${CHART_DIR}/../../../Cubelet/dynamicconf/conf.yaml")"
expect INITIAL_ALLOW_OUT "${default_dns}:53:udp,${default_dns}:53:tcp"
expect INITIAL_ALLOW_FOLLOW_DNS false

render --set "${policy}.denyEnabled=true" --set-json "${policy}.initialDenyOut=[]" \
  --set 'cubeNode.operatorAllowOut={10.1.0.0/16}'
expect DENY_OUT_ENABLED true
expect INITIAL_DENY_OUT "[]"
expect INITIAL_ALLOW_OUT ""

render --is-upgrade --set-string "${policy}.denyEnabled=false" \
  --set "${policy}.initialDenyOut={10.0.0.0/8,192.168.0.0/16}" \
  --set 'cubeNode.operatorAllowOut={10.1.0.0/16,10.2.2.2/32}' \
  --set 'cubeNode.dns.sandbox.nameservers={10.96.0.10,2001:db8::1,10.96.0.10,1.1.1.1}'
expect DENY_OUT_ENABLED false
expect INITIAL_DENY_OUT "10.0.0.0/8,192.168.0.0/16"
expect INITIAL_ALLOW_OUT "10.1.0.0/16,10.2.2.2/32,10.96.0.10:53:udp,10.96.0.10:53:tcp,1.1.1.1:53:udp,1.1.1.1:53:tcp"
expect INITIAL_ALLOW_FOLLOW_DNS false

render --is-upgrade --set 'cubeNode.operatorAllowOut={10.1.0.0/16}'
expect INITIAL_ALLOW_OUT "10.1.0.0/16"
expect INITIAL_ALLOW_FOLLOW_DNS true

render --set "${policy}.initialDenyOut={0.0.0.0/0,255.255.255.255/32}"
expect INITIAL_DENY_OUT "0.0.0.0/0,255.255.255.255/32"

# Custom grants work with both discovered and explicit DNS. Legacy grants
# only apply on upgrade, and overlapping entries are emitted once.
render --set-json "${policy}.initialAllowOut=[\"10.0.0.1/32:1:TCP\",\"10.0.0.2:65535:udp\",\"10.0.0.3:icmp\",\"10.1.0.0/16\"]"
expect INITIAL_ALLOW_OUT "10.0.0.1/32:1:TCP,10.0.0.2:65535:udp,10.0.0.3:icmp,10.1.0.0/16"
expect INITIAL_ALLOW_FOLLOW_DNS true

grants=(
  --set "${policy}.initialAllowOut={10.0.0.123:123:udp,10.96.0.10:53:tcp,10.0.0.123:123:udp,10.1.0.0/16}"
  --set 'cubeNode.operatorAllowOut={10.1.0.0/16,10.2.2.2/32}'
  --set 'cubeNode.dns.sandbox.nameservers={10.96.0.10}'
)
render "${grants[@]}"
expect INITIAL_ALLOW_OUT "10.0.0.123:123:udp,10.96.0.10:53:tcp,10.1.0.0/16,10.96.0.10:53:udp"
expect INITIAL_ALLOW_FOLLOW_DNS false
render --is-upgrade "${grants[@]}"
expect INITIAL_ALLOW_OUT "10.0.0.123:123:udp,10.96.0.10:53:tcp,10.1.0.0/16,10.2.2.2/32,10.96.0.10:53:udp"

expect_invalid nameservers --is-upgrade --set 'cubeNode.dns.sandbox.nameservers={10.96.0.10,999.1.2.3}'
expect_invalid nameservers --set 'cubeNode.dns.sandbox.nameservers={2001:db8:::1}'
expect_invalid nameservers --set-json 'cubeNode.dns.sandbox.nameservers=[""]'
expect_invalid followNodeDns --set cubeNode.dns.sandbox.followNodeDns=invalid
expect_invalid denyEnabled --set "${policy}.denyEnabled=invalid"
for invalid in '[""]' '[" "]' '["10.0.0.0/33"]' '["999.0.0.0/8"]' '["10.0.0.1"]' '"10.0.0.0/8"'; do
  expect_invalid initialDenyOut --set-json "${policy}.initialDenyOut=${invalid}"
  expect_invalid initialAllowOut --set-json "${policy}.initialAllowOut=${invalid}"
done
for invalid in '10.0.0.0/24:53:udp' '10.0.0.1:0:tcp' '10.0.0.1:65536:tcp' '10.0.0.1:053:udp' \
  '10.0.0.1:53:icmp' '10.0.0.1:53' 'example.com:443:tcp' '10.0.0.1:icmp,10.0.0.2:icmp'; do
  expect_invalid initialAllowOut --is-upgrade --set-json "${policy}.initialAllowOut=[\"${invalid}\"]"
done

# DNS counts towards CubeOps' 512-entry limit.
many="$(printf '10.0.0.1:%d:tcp,' {1..511})"
expect_invalid initialAllowOut --set "${policy}.initialAllowOut={${many%,}}" \
  --set 'cubeNode.dns.sandbox.nameservers={10.96.0.10}'

echo "PASS: ops globalEgressPolicy guard tests OK"
