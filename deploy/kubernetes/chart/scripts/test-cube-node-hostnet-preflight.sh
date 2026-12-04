#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
CUBE_NODE_HOSTNET_PREFLIGHT_SOURCE_ONLY=1
. "$CHART_DIR/files/cube-node-hostnet-preflight.sh"

assert_migration() (
  local install="$1" ack="$2" legacy="$3" template="$4" expected="$5" output
  RELEASE_NAMESPACE=cube-system
  CUBE_RELEASE_INSTANCE=cube
  CUBE_NODE_DS_NAME=cube-node
  CUBE_OPS_AGENT_DS_NAME=cube-ops-agent
  CUBE_NODE_TEMPLATE_NAME=cube-node-template
  CUBE_RELEASE_IS_INSTALL="$install"
  CUBE_NODE_HOSTNETWORK_CHANGE_ACK="$ack"
  kubectl() {
    case "$*" in
      *'get daemonset cube-node cube-ops-agent '*)
        case "$legacy" in
          node) echo 'daemonset.apps/cube-node' ;;
          agent) echo 'daemonset.apps/cube-ops-agent' ;;
          forbidden) return 1 ;;
        esac ;;
      *'get pods -l app.kubernetes.io/instance=cube,'*'!cube.tencent.com/node-key'*)
        if [[ "$legacy" == pod ]]; then echo 'pod/old-cube-node'; fi ;;
      *'get configmap cube-node-template '*)
        if [[ "$template" == true ]]; then echo 'configmap/cube-node-template'; fi ;;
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

assert_migration true false none false pass
assert_migration false false none true pass
assert_migration false false none false 'hostNetworkChangeAck: true'
assert_migration false true node false 'legacy DaemonSets or Pods still exist'
assert_migration false true agent false 'legacy DaemonSets or Pods still exist'
assert_migration false true pod false 'legacy DaemonSets or Pods still exist'
assert_migration false true forbidden true 'cannot check the legacy DaemonSets'
assert_migration false true none false pass

assert_network_mode() (
  local desired="$1" fixture_sets="$2" fixture_pods="$3" expected="$4" output
  CUBE_RELEASE_INSTANCE=cube
  kubectl() {
    case "$*" in
      *'get statefulsets -l app.kubernetes.io/instance=cube,cube.tencent.com/managed-by=cube-node-operator '*)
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

assert_juicefs() {
  local expected="$1"
  shift
  [[ "$(juicefs_change_decision "$@")" == "$expected" ]]
}

assert_juicefs keep absent '' false desired false false
assert_juicefs keep absent '' true desired false true
assert_juicefs block absent '' true desired false false
assert_juicefs ack-ok absent '' true desired true false
assert_juicefs keep present same true same false false
assert_juicefs block present old true new false false
assert_juicefs ack-ok present old true new true false
assert_juicefs block present old false disabled false true
assert_juicefs ack-ok present old false disabled true false

TEMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TEMP_DIR"' EXIT
render() {
  helm template migration "$CHART_DIR" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test "$@"
}
render --is-upgrade --set cubeNode.hostNetworkChangeAck=true > "$TEMP_DIR/upgrade.yaml"
render --set cubeNode.enabled=false > "$TEMP_DIR/disabled.yaml"
grep -q 'helm.sh/hook: pre-install,pre-upgrade,pre-rollback' "$TEMP_DIR/upgrade.yaml"
grep -A1 'name: CUBE_RELEASE_IS_INSTALL' "$TEMP_DIR/upgrade.yaml" | grep -q 'value: "false"'
grep -A1 'name: CUBE_NODE_HOSTNETWORK_CHANGE_ACK' "$TEMP_DIR/upgrade.yaml" | grep -q 'value: "true"'
grep -A1 'name: CUBE_OPS_AGENT_DS_NAME' "$TEMP_DIR/upgrade.yaml" | grep -q 'value: "migration-cube-ops-agent"'
if grep -q 'app.kubernetes.io/component: cube-node-hostnet-preflight' "$TEMP_DIR/disabled.yaml"; then
  echo 'migration hook must not render with cube-node disabled' >&2
  exit 1
fi
echo 'cube-node network mode, legacy migration and JuiceFS preflight passed'
