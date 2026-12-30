#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
CUBE_NODE_HOSTNET_PREFLIGHT_SOURCE_ONLY=1
. "$CHART_DIR/files/cube-node-hostnet-preflight.sh"

assert_migration() (
  local install="$1" ack="$2" legacy="$3" template="$4" full="$5" expected="$6" output
  RELEASE_NAMESPACE=cube-system
  CUBE_RELEASE_INSTANCE=cube
  CUBE_LEGACY_DS_NAMES="cube-node cube-ops-agent cube-node-pvm cube-node-bootstrap cube-node-installer cube-juicefs cube-node-otelcol"
  CUBE_NODE_TEMPLATE_NAME=cube-node-template
  CUBE_RELEASE_IS_INSTALL="$install"
  CUBE_ROLLOUT_ALL_NODES="$full"
  CUBE_NODE_HOSTNETWORK_CHANGE_ACK="$ack"
  kubectl() {
    case "$*" in
      *'get daemonset cube-node cube-ops-agent '*)
        case "$legacy" in
          node) echo 'daemonset.apps/cube-node' ;;
          agent) echo 'daemonset.apps/cube-ops-agent' ;;
          otel) echo 'daemonset.apps/cube-node-otelcol' ;;
          forbidden) return 1 ;;
        esac ;;
      *'get pods -l app.kubernetes.io/instance=cube,'*'!cube.tencent.com/node-key'*)
        if [[ "$legacy" == pod ]]; then echo 'pod/old-cube-node'; fi ;;
      *'get configmap cube-node-template '*)
        if [[ "$*" == *template-cube-node-installer.yaml* ]]; then
          case "$template" in
            old) echo 'cube-node-template' ;;
            unified) echo 'cube-node-template:unified' ;;
          esac
        fi ;;
      *'get statefulsets -l '*|*'get pods -l '*',cube.tencent.com/node-key '*) ;;
      *) return 1 ;;
    esac
  }
  if output="$(main 2>&1)"; then
    [[ "$expected" == pass ]] || { echo "unexpected migration success: $legacy" >&2; exit 1; }
  else
    [[ "$expected" != pass && "$output" == *"$expected"* ]] || { echo "$output" >&2; exit 1; }
  fi
)

assert_migration true false none none false pass
assert_migration false false none unified false pass
assert_migration false false none old true pass
assert_migration false false none none true 'hostNetworkChangeAck: true'
assert_migration false true node none true 'legacy DaemonSets or Pods still exist'
assert_migration false true agent old true 'legacy DaemonSets or Pods still exist'
assert_migration false true otel old true 'legacy DaemonSets or Pods still exist'
assert_migration false true pod none true 'legacy DaemonSets or Pods still exist'
assert_migration false true forbidden old true 'cannot check the legacy DaemonSets'
assert_migration false true none none true pass
assert_migration false true node none false 'requires a full nodeRollout'
assert_migration false true agent old false 'requires a full nodeRollout'

assert_network_mode() (
  local desired="$1" fixture_sets="$2" fixture_pods="$3" expected="$4" output
  CUBE_RELEASE_INSTANCE=cube
  kubectl() {
    case "$*" in
      *'get statefulsets -l app.kubernetes.io/instance=cube,app.kubernetes.io/component=cube-node,cube.tencent.com/managed-by=cube-node-operator '*)
        printf '%s\n' "$fixture_sets" ;;
      *'get pods -l app.kubernetes.io/instance=cube,app.kubernetes.io/component=cube-node,cube.tencent.com/node-key '*)
        [[ "$fixture_pods" != forbidden ]] || return 1
        printf '%s\n' "$fixture_pods" ;;
      *) return 1 ;;
    esac
  }
  if output="$(check_network_mode cube-system "$desired" 2>&1)"; then
    [[ "$expected" == pass ]] || { echo "unexpected network mode success: $desired/$fixture_sets/$fixture_pods" >&2; exit 1; }
  else
    [[ "$expected" != pass && "$output" == *"$expected"* ]] || { echo "$output" >&2; exit 1; }
  fi
)

assert_network_mode true '' '' pass
assert_network_mode true 'node=true' 'node-0=true' pass
assert_network_mode false 'node=' 'node-0=false' pass
assert_network_mode true 'node=' '' 'cube-system/node still uses hostNetwork=false'
assert_network_mode false '' 'node-0=true' 'cube-system/node-0 still uses hostNetwork=true'
assert_network_mode false 'node=false' 'node-0=true' 'cube-system/node-0 still uses hostNetwork=true'
assert_network_mode true '' forbidden 'cannot check cube-node Pods'

assert_juicefs() (
  local fixture_enabled="$1" desired="$2" ack="$3" full="$4" expected="$5" output
  CUBE_NODE_TEMPLATE_NAME=template
  CUBE_JUICEFS_DESIRED_ENABLED="$desired"
  CUBE_JUICEFS_LIFECYCLE_CHANGE_ACK="$ack"
  CUBE_ROLLOUT_ALL_NODES="$full"
  kubectl() { printf '%s' "$fixture_enabled"; }
  if output="$(check_juicefs_existing_release cube-system 2>&1)"; then
    [[ "$expected" == pass ]] || exit 1
  else
    [[ "$expected" != pass && "$output" == *"$expected"* ]] || { echo "$output" >&2; exit 1; }
  fi
)

assert_juicefs '' true false false pass
assert_juicefs true true false false pass
assert_juicefs false true true false 'requires a full nodeRollout'
assert_juicefs false true false true 'requires draining every compute node'
assert_juicefs true false true true pass

assert_cubestor() (
  local fixture_enabled="$1" desired="$2" ack="$3" full="$4" expected="$5" output
  CUBE_NODE_TEMPLATE_NAME=template
  CUBE_CUBESTOR_DESIRED_ENABLED="$desired"
  CUBE_CUBESTOR_LIFECYCLE_CHANGE_ACK="$ack"
  CUBE_ROLLOUT_ALL_NODES="$full"
  kubectl() { printf '%s' "$fixture_enabled"; }
  if output="$(check_cubestor_existing_release cube-system 2>&1)"; then
    [[ "$expected" == pass ]] || exit 1
  else
    [[ "$expected" != pass && "$output" == *"$expected"* ]] || { echo "$output" >&2; exit 1; }
  fi
)

assert_cubestor '' true false false pass
assert_cubestor 'template:false' false false false pass
assert_cubestor 'template:true' true false false pass
assert_cubestor 'template:false' true true false 'requires a full nodeRollout'
assert_cubestor 'template:false' true false true 'cubeCubestor.lifecycleChangeAck: true'
assert_cubestor 'template:false' true true true pass
assert_cubestor 'template:true' false true true pass

TEMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TEMP_DIR"' EXIT
render() {
  helm template migration "$CHART_DIR" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test --set hostMount.enabled=false "$@"
}
render --is-upgrade --set cubeNode.hostNetworkChangeAck=true > "$TEMP_DIR/upgrade.yaml"
render --set cubeNode.enabled=false > "$TEMP_DIR/disabled.yaml"
grep -q 'helm.sh/hook: pre-install,pre-upgrade,pre-rollback' "$TEMP_DIR/upgrade.yaml"
grep -A1 'name: CUBE_RELEASE_IS_INSTALL' "$TEMP_DIR/upgrade.yaml" | grep -q 'value: "false"'
grep -A1 'name: CUBE_NODE_HOSTNETWORK_CHANGE_ACK' "$TEMP_DIR/upgrade.yaml" | grep -q 'value: "true"'
grep -A1 'name: CUBE_LEGACY_DS_NAMES' "$TEMP_DIR/upgrade.yaml" | grep -q 'migration-cube-ops-agent'
if grep -q 'app.kubernetes.io/component: cube-node-hostnet-preflight' "$TEMP_DIR/disabled.yaml"; then
  echo 'migration hook must not render with cube-node disabled' >&2
  exit 1
fi
echo 'cube-node network mode, legacy migration and JuiceFS preflight passed'
