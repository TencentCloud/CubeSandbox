#!/usr/bin/env bash
# The host RPM settings belong on cube-node-pvm, which the node operator
# starts before the Big Pod. They must not be copied onto cube-node: that
# would roll the Big Pod when only the host kernel package changes.
set -euo pipefail

chart_dir=$(cd "$(dirname "$0")/.." && pwd)
rendered="$(helm template cube "$chart_dir" --show-only templates/node-operator.yaml \
  --set-string mysql.password=test,mysql.rootPassword=test,redis.password=test \
  --set cubeJuiceFS.enabled=true,observability.enabled=true)"

extract() {
  awk -v key="  ${1}: |" '
    $0 == key {on=1; next}
    on && /^  [^ ]/ {on=0}
    on {print}
  '
}

pvm="$(printf '%s\n' "$rendered" | extract template-cube-node-pvm.yaml)"
node="$(printf '%s\n' "$rendered" | extract template-cube-node.yaml)"
[[ -n "$pvm" && -n "$node" ]]

for name in \
  PVM_KERNEL_RPM_PATH \
  PVM_KERNEL_META_RPM_PATH \
  PVM_KERNEL_MODULES_RPM_PATH \
  PVM_KERNEL_DEVEL_RPM_PATH \
  PVM_KERNEL_HEADERS_RPM_PATH \
  PVM_KERNEL_RPM_URL \
  PVM_KERNEL_META_RPM_URL \
  PVM_KERNEL_MODULES_RPM_URL \
  PVM_KERNEL_DEVEL_RPM_URL \
  PVM_KERNEL_HEADERS_RPM_URL \
  PVM_KERNEL_DEV_PACKAGES_ENABLED \
  PVM_KERNEL_UPGRADE_POLICY
do
  grep -Fq "name: ${name}" <<<"$pvm"
  if grep -Fq "name: ${name}" <<<"$node"; then
    printf '%s leaked onto the Big Pod template\n' "$name" >&2
    exit 1
  fi
done

grep -Fq 'value: "IfAbsent"' <<<"$pvm"
grep -Fq 'value: "cubesandbox\\.\\(oc9\\|pvm\\.host\\)"' <<<"$pvm"
awk '/name: PVM_KERNEL_DEV_PACKAGES_ENABLED/{getline; print}' <<<"$pvm" \
  | grep -Fq 'value: "false"'

rendered_dev="$(helm template cube "$chart_dir" --show-only templates/node-operator.yaml \
  --set-string mysql.password=test,mysql.rootPassword=test,redis.password=test \
  --set bootstrap.pvmHostKernel.package.installDevPackages=true)"
pvm_dev="$(printf '%s\n' "$rendered_dev" | extract template-cube-node-pvm.yaml)"
awk '/name: PVM_KERNEL_DEV_PACKAGES_ENABLED/{getline; print}' <<<"$pvm_dev" \
  | grep -Fq 'value: "true"'
printf '%s\n' "$rendered" | sed -n '/^  settings.json: |/{n;p;}' | jq -e '
  [.workloads[].name] == ["cube-node-pvm", "cube-node-bootstrap", "cube-node-installer", "cube-juicefs", "cube-cubestor", "cube-node", "node-otelcol"]
' >/dev/null

reject() {
  local expected=$1 output
  shift
  if output=$(helm template cube "$chart_dir" \
    --set-string mysql.password=test,mysql.rootPassword=test,redis.password=test "$@" 2>&1) \
    || [[ $output != *"$expected"* ]]; then
    printf 'Expected validation error containing %q, got:\n%s\n' "$expected" "$output" >&2
    exit 1
  fi
}

reject 'upgradePolicy must be IfAbsent or Always' \
  --set bootstrap.pvmHostKernel.upgradePolicy=Never
reject 'upgradePolicy=Always requires bootstrap.pvmHostKernel.startupGate.enabled=true' \
  --set bootstrap.pvmHostKernel.upgradePolicy=Always \
  --set bootstrap.pvmHostKernel.startupGate.enabled=false

echo "PVM RPM env guard passed."
