#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
release_a=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
release_b=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaab

render() {
  release="$1"
  namespace="$2"
  output="$3"
  shift 3
  helm template "$release" "$CHART_DIR" -n "$namespace" \
    --set-string mysql.password=test \
    --set-string mysql.rootPassword=test \
    --set-string redis.password=test "$@" > "$output"
}

cluster_names() {
  awk '
    /^kind: (PriorityClass|ClusterRole|ClusterRoleBinding)$/ {kind=$2; cluster=1; next}
    cluster && /^  name: / {print kind "/" $2; cluster=0}
    /^---$/ {cluster=0}
  ' "$1" | sort
}

render "$release_a" namespace-a "$TMP_DIR/a.yaml"
render "$release_a" namespace-b "$TMP_DIR/b.yaml"
render "$release_b" namespace-a "$TMP_DIR/c.yaml"
cluster_names "$TMP_DIR/a.yaml" > "$TMP_DIR/a.names"
cluster_names "$TMP_DIR/b.yaml" > "$TMP_DIR/b.names"
cluster_names "$TMP_DIR/c.yaml" > "$TMP_DIR/c.names"

[ ! -s "$TMP_DIR/a.names" ] && { echo "no cluster-scoped resources found" >&2; exit 1; }
[ -z "$(uniq -d "$TMP_DIR/a.names")" ] || {
  echo "cluster-scoped names collide within one release" >&2
  exit 1
}
[ -z "$(comm -12 "$TMP_DIR/a.names" "$TMP_DIR/b.names")" ] || {
  echo "same long release name collides across namespaces" >&2
  exit 1
}
[ -z "$(comm -12 "$TMP_DIR/a.names" "$TMP_DIR/c.names")" ] || {
  echo "different long release names collide within one namespace" >&2
  exit 1
}
headless_name() {
  awk '
    /^---$/ { service=0 }
    /^kind: Service$/ { service=1 }
    service && /^  name: / { print $2; exit }
  ' "$1"
}

render "$release_a" namespace-a "$TMP_DIR/long.yaml" -s templates/node-operator.yaml
render "$release_b" namespace-a "$TMP_DIR/long-other.yaml" -s templates/node-operator.yaml
render cube namespace-a "$TMP_DIR/short.yaml" -s templates/node-operator.yaml
long_name=$(headless_name "$TMP_DIR/long.yaml")
[ -n "$long_name" ] && [ "${#long_name}" -le 63 ]
[ "$long_name" != "$(headless_name "$TMP_DIR/long-other.yaml")" ]
[ "$(headless_name "$TMP_DIR/short.yaml")" = cube-node-headless ]
grep -Fq "\"serviceName\":\"$long_name\"" "$TMP_DIR/long.yaml"

render first namespace-a "$TMP_DIR/override-a.yaml" -s templates/node-operator.yaml --set-string fullnameOverride=shared
render second namespace-a "$TMP_DIR/override-b.yaml" -s templates/node-operator.yaml --set-string fullnameOverride=shared
cluster_names "$TMP_DIR/override-a.yaml" > "$TMP_DIR/override-a.names"
cluster_names "$TMP_DIR/override-b.yaml" > "$TMP_DIR/override-b.names"
[ -z "$(comm -12 "$TMP_DIR/override-a.names" "$TMP_DIR/override-b.names")" ] || {
  echo "operator cluster-scoped names collide with a shared fullnameOverride" >&2
  exit 1
}
echo "Cluster-scoped resource name guard passed"
