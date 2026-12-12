#!/usr/bin/env bash
set -euo pipefail

chart_dir=$(cd "$(dirname "$0")/.." && pwd)
scope=nodeRollout
render() {
  helm template cube "$chart_dir" --show-only templates/node-operator.yaml \
    --set-string mysql.password=test,mysql.rootPassword=test,redis.password=test "$@"
}

settings() {
  render "$@" | sed -n '/^  settings.json: |/{n;p;}' | jq -c .rollout
}

reject() {
  local expected=$1 output
  shift
  if output=$(render "$@" 2>&1) || [[ $output != *"$expected"* ]]; then
    printf 'Expected %s, got:\n%s\n' "$expected" "$output" >&2
    exit 1
  fi
}

[[ $(settings) == '{"enabled":true,"excludeNodes":[],"nodeSelector":{},"nodes":[]}' ]]
render | grep -F -A 1 'resourceNames: ["cube-node-template"]' | grep -Fx '    verbs: ["watch"]' >/dev/null
[[ $(render | sed -n '/^  settings.json: |/{n;p;}' | jq .releaseRevision) == 1 ]]
[[ $(settings --set "$scope.enabled=false") == '{"enabled":false,"excludeNodes":[],"nodeSelector":{},"nodes":[]}' ]]
[[ $(settings --set "$scope.nodes={worker,192.0.2.1}" --set "$scope.excludeNodes={skip}" --set "$scope.nodeSelector.ring=canary") == '{"enabled":true,"excludeNodes":["skip"],"nodeSelector":{"ring":"canary"},"nodes":["worker","192.0.2.1"]}' ]]
[[ $(settings --set "$scope.nodes={},$scope.excludeNodes={},$scope.nodeSelector=null") == "$(settings)" ]]
[[ $(settings --set "$scope.nodes=null,$scope.excludeNodes=null" --set-json "$scope.nodeSelector={}") == "$(settings)" ]]
features=(--set cubeJuiceFS.enabled=true,observability.enabled=true)
cmp <(render "${features[@]}" | sed -n '/^  template-/,$p') <(render "${features[@]}" --set "$scope.nodes={worker}" | sed -n '/^  template-/,$p')
pause="$scope.upgradeStrategy.pauseResume"
upload_templates=$(render "${features[@]}" --set "$pause.uploadPolicy=upload,$pause.uploadTimeoutSeconds=1800" | sed -n '/^  template-/,$p')
grep -q 'timeout 2405' <<<"$upload_templates"
grep -q 'timeout 605' <<<"$(render "${features[@]}" | sed -n '/^  template-/,$p')"
render | sed -n '/^  settings.json: |/{n;p;}' | jq -e '.upgradeStrategy.pauseResume | .uploadPolicy == "local" and .uploadTimeoutSeconds == 600' >/dev/null
render "${features[@]}" --set "$pause.uploadPolicy=upload,$pause.uploadTimeoutSeconds=1800" | sed -n '/^  settings.json: |/{n;p;}' | jq -e '
  (.upgradeStrategy.pauseResume | .uploadPolicy == "upload" and .uploadTimeoutSeconds == 1800) and
  (.workloads[] | select(.name == "cube-juicefs") | .storageBackend == "jfs")
' >/dev/null
reject 'uploadPolicy must be local or upload' --set "$pause.uploadPolicy=true"
reject 'uploadPolicy must be local or upload' --set "$pause.uploadPolicy=invalid"
reject 'uploadTimeoutSeconds must be a positive integer' --set "$pause.uploadTimeoutSeconds=0"
reject 'uploadTimeoutSeconds must be a positive integer' --set-json "$pause.uploadTimeoutSeconds=1.5"
reject 'must be under nodeRollout.upgradeStrategy.pauseResume' --set "$scope.upgradeStrategy.uploadPolicy=upload"
reject 'must be under nodeRollout.upgradeStrategy.pauseResume' --set "$scope.upgradeStrategy.uploadTimeoutSeconds=900"
render "${features[@]}" | sed -n '/^  settings.json: |/{n;p;}' | jq -e '
  [.workloads[].name] == ["cube-node-pvm", "cube-node-bootstrap", "cube-node-installer", "cube-juicefs", "cube-cubestor", "cube-node", "node-otelcol"]
' >/dev/null
render "${features[@]}" --set cubeCubestor.enabled=true | sed -n '/^  settings.json: |/{n;p;}' | jq -e '
  [.workloads[].name] == ["cube-node-pvm", "cube-node-bootstrap", "cube-node-installer", "cube-juicefs", "cube-cubestor", "cube-node", "node-otelcol"] and
  (.workloads[] | select(.name == "cube-cubestor") | .storageBackend == "cubestor")
' >/dev/null
priority=$(helm template cube "$chart_dir" --show-only templates/priorityclass.yaml \
  --set-string mysql.password=test,mysql.rootPassword=test,redis.password=test)
compute_class=$(awk '/^  name: cube-compute-/ {print $2}' <<<"$priority")
grep -Fxq 'value: 500000' <<<"$priority"
[[ $(render "${features[@]}" --set "$scope.enabled=false" | grep -Fc "priorityClassName: $compute_class") == 5 ]]

for filter in 'nodes={worker}' 'excludeNodes={worker}' 'nodeSelector.ring=canary'; do
  reject 'enabled=false cannot be combined' --set "$scope.enabled=false,$scope.$filter"
done
reject 'nodes and excludeNodes overlap' --set "$scope.nodes={worker},$scope.excludeNodes={worker}"
reject 'enabled must be a boolean' --set-string "$scope.enabled=false"
reject 'nodes must be a list' --set "$scope.nodes=worker"
reject 'nodes must be a list' --set "$scope.nodes={worker,}"
reject 'excludeNodes must be a list' --set "$scope.excludeNodes={123}"
reject 'nodeSelector must map' --set "$scope.nodeSelector.ring=true"
reject 'nodeSelector must be a map' --set "$scope.nodeSelector=canary"
reject 'cubeNode.statefulSet was moved to nodeRollout' --set cubeNode.statefulSet.maxUnavailable=2

echo 'Compute rollout guard passed.'
