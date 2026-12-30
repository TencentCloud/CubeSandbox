#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Helm manages DNS and operator grants, not the node denylist.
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
  --set hostMount.enabled=false
)

render() {
  out="$(helm template test "${CHART_DIR}" "${COMMON_ARGS[@]}" "$@")"
  if [[ "${out}" == *CUBELET_GLOBAL_EGRESS_* ]]; then
    echo "FAIL: Helm rendered a node-local denylist override" >&2
    exit 1
  fi
}

expect_cubelet_env() {
  local key="$1" want="$2" value
  value="$(awk -v key="$key" '$3 == key { getline; print $2; exit }' <<< "${out}")"
  if [[ $value != "\"$want\"" ]]; then
    echo "FAIL: $key: expected \"$want\", got $value" >&2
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

render
expect_cubelet_env CUBE_SANDBOX_OPERATOR_ALLOW_OUT ""
expect_cubelet_env CUBE_SANDBOX_DNS_FOLLOW_NODE true

render --set cubeNode.dns.sandbox.followNodeDns=false
expect_cubelet_env CUBE_SANDBOX_DNS_FOLLOW_NODE false

render --set-json 'cubeNode.operatorAllowOut=["10.1.0.0/16","10.0.0.1/32:1:TCP","10.0.0.2:65535:udp","10.0.0.3:icmp"]'
expect_cubelet_env CUBE_SANDBOX_OPERATOR_ALLOW_OUT "10.1.0.0/16,10.0.0.1/32:1:TCP,10.0.0.2:65535:udp,10.0.0.3:icmp"

render --is-upgrade \
  --set 'cubeNode.operatorAllowOut={10.1.0.0/16,10.2.2.2/32,10.96.0.10:53:udp}' \
  --set 'cubeNode.dns.sandbox.nameservers={10.96.0.10,2001:db8::1,1.1.1.1}'
expect_cubelet_env CUBE_SANDBOX_OPERATOR_ALLOW_OUT "10.1.0.0/16,10.2.2.2/32,10.96.0.10:53:udp"
expect_cubelet_env CUBE_SANDBOX_DNS_SERVERS "10.96.0.10,2001:db8::1,1.1.1.1"
expect_cubelet_env CUBE_SANDBOX_DNS_FOLLOW_NODE false

render --is-upgrade --set-json 'cubeNode.operatorAllowOut=[]'
expect_cubelet_env CUBE_SANDBOX_OPERATOR_ALLOW_OUT ""

expect_invalid nameservers --is-upgrade --set 'cubeNode.dns.sandbox.nameservers={10.96.0.10,999.1.2.3}'
expect_invalid nameservers --set 'cubeNode.dns.sandbox.nameservers={2001:db8:::1}'
expect_invalid nameservers --set-json 'cubeNode.dns.sandbox.nameservers=[""]'
expect_invalid followNodeDns --set cubeNode.dns.sandbox.followNodeDns=invalid
for invalid in '[""]' '[" "]' '["10.0.0.0/33"]' '["999.0.0.0/8"]' '["10.0.0.1"]' '"10.0.0.0/8"'; do
  expect_invalid operatorAllowOut --set-json "cubeNode.operatorAllowOut=${invalid}"
done
for invalid in '10.0.0.0/24:53:udp' '10.0.0.1:0:tcp' '10.0.0.1:65536:tcp' '10.0.0.1:053:udp' \
  '10.0.0.1:53:icmp' '10.0.0.1:53' 'example.com:443:tcp' '10.0.0.1:icmp,10.0.0.2:icmp'; do
  expect_invalid operatorAllowOut --set-json "cubeNode.operatorAllowOut=[\"${invalid}\"]"
done

# Both image layouts must patch the same file that Cubelet opens.
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
for entry in "${CHART_DIR}"/../images/scripts/{component,cube-node}-entrypoint.sh; do
  (
    fail() { echo "$*" >&2; exit 1; }
    log() { :; }
    TOOLBOX_ROOT="${tmp}/unused"
    CUBELET_DYNAMICCONF="${tmp}/custom.yaml"
    # Load only the helpers, without starting the image.
    source <(sed -n '/^configure_sandbox_dns()/,/^}/p; /^patch_common_yaml_list()/,/^}/p' "${entry}")
    printf 'common: # node\n  default_dns_servers: []\n  operator_allow_out: []\n  global_egress_policy:\n    deny_enabled: true\n    deny_out: [10.0.0.0/8]\nhost:\n  operator_allow_out: [192.0.2.0/24]\n  scheduler_label: test\n' > "${CUBELET_DYNAMICCONF}"
    unset CUBE_SANDBOX_OPERATOR_ALLOW_OUT CUBE_SANDBOX_DNS_FOLLOW_NODE
    # An omitted operator allowlist leaves conf.yaml intact.
    patch_common_yaml_list operator_allow_out ""
    grep -q '  operator_allow_out: \[\]' "${CUBELET_DYNAMICCONF}"
    # Non-empty operator_allow_out patches under common: without touching host:.
    patch_common_yaml_list operator_allow_out "10.1.0.0/16,10.2.2.2:443:tcp,10.2.2.2:icmp"
    grep -q '10.1.0.0/16' "${CUBELET_DYNAMICCONF}"
    grep -q '10.2.2.2:443:tcp' "${CUBELET_DYNAMICCONF}"
    grep -q '10.2.2.2:icmp' "${CUBELET_DYNAMICCONF}"
    grep -q '192.0.2.0/24' "${CUBELET_DYNAMICCONF}"
    # Explicit "[]" clears operator_allow_out under common: without touching host:.
    patch_common_yaml_list operator_allow_out "[]"
    grep -q '  operator_allow_out: \[\]' "${CUBELET_DYNAMICCONF}"
    grep -q '192.0.2.0/24' "${CUBELET_DYNAMICCONF}"
    CUBE_SANDBOX_DNS_SERVERS=10.0.0.53 configure_sandbox_dns
    grep -q '10.0.0.53' "${CUBELET_DYNAMICCONF}"
    grep -q '    deny_enabled: true' "${CUBELET_DYNAMICCONF}"
    grep -Fq '    deny_out: [10.0.0.0/8]' "${CUBELET_DYNAMICCONF}"
    grep -q 'scheduler_label: test' "${CUBELET_DYNAMICCONF}"
    # Unset CUBE_SANDBOX_OPERATOR_ALLOW_OUT preserves existing entries; empty "" clears to [].
    patch_common_yaml_list operator_allow_out "10.1.0.0/16"
    CUBE_SANDBOX_DNS_SERVERS=10.0.0.53 configure_sandbox_dns
    grep -q '10.1.0.0/16' "${CUBELET_DYNAMICCONF}"
    CUBE_SANDBOX_OPERATOR_ALLOW_OUT="" configure_sandbox_dns
    grep -q '^  operator_allow_out: \[\]$' "${CUBELET_DYNAMICCONF}"
    if grep -q '10\.1\.0\.0/16' "${CUBELET_DYNAMICCONF}"; then
      fail "empty CUBE_SANDBOX_OPERATOR_ALLOW_OUT did not clear operator_allow_out"
    fi
    grep -q '192.0.2.0/24' "${CUBELET_DYNAMICCONF}"
    # Comments and blank lines inside a list must be cleared with the list,
    # while comments before the next sibling key stay intact.
    printf 'common:\n  operator_allow_out:\n    # internal note\n    - "10.1.0.0/16"\n\n    - "10.2.0.0/16"\n  # sibling comment\n  global_egress_policy:\n    deny_enabled: true\n' > "${CUBELET_DYNAMICCONF}"
    patch_common_yaml_list operator_allow_out " [] "
    grep -q '^  operator_allow_out: \[\]$' "${CUBELET_DYNAMICCONF}"
    if grep -q '10\.1\.0\.0/16\|10\.2\.0\.0/16\|internal note' "${CUBELET_DYNAMICCONF}"; then
      fail "stale list items or inner comments remained after clearing"
    fi
    grep -q '^  # sibling comment$' "${CUBELET_DYNAMICCONF}"
    grep -q '^  global_egress_policy:$' "${CUBELET_DYNAMICCONF}"
    # Empty inline mapping/null under common: and 4-space indentation must also produce valid YAML.
    printf 'common: {}\nhost:\n  scheduler_label: test\n' > "${CUBELET_DYNAMICCONF}"
    patch_common_yaml_list operator_allow_out "10.3.0.0/16"
    grep -q '^common:$' "${CUBELET_DYNAMICCONF}"
    grep -q '^  operator_allow_out:$' "${CUBELET_DYNAMICCONF}"
    grep -q '^    - "10.3.0.0/16"$' "${CUBELET_DYNAMICCONF}"
    printf 'common:\n    default_dns_servers: []\nhost:\n    scheduler_label: test\n' > "${CUBELET_DYNAMICCONF}"
    patch_common_yaml_list operator_allow_out "10.4.0.0/16"
    grep -q '^    operator_allow_out:$' "${CUBELET_DYNAMICCONF}"
    grep -q '^      - "10.4.0.0/16"$' "${CUBELET_DYNAMICCONF}"
  )
done

echo "PASS: Cubelet network settings and node policy isolation"
