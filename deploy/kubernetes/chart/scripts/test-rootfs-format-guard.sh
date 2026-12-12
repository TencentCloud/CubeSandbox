#!/bin/sh
# Guard: controlPlane.artifactStore.rootfsFormat renders CUBE_ROOTFS_FORMAT
# only for erofs, only on the cube-master Deployment, and rejects anything
# other than ext4/erofs.
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

helm_template() {
  helm template rootfs-format "$CHART_DIR" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test --set-string minio.rootPassword=test-minio-password "$@"
}

render() {
  name="$1"
  shift
  helm_template "$@" > "$TMP_DIR/$name.yaml"
}

expect_fail() {
  setting="$1"
  shift
  if helm_template "$@" > /dev/null 2> "$TMP_DIR/invalid.err"; then
    echo "expected invalid $setting to fail" >&2
    exit 1
  fi
  grep -Fq "controlPlane.artifactStore.rootfsFormat must be ext4 or erofs" "$TMP_DIR/invalid.err" || {
    cat "$TMP_DIR/invalid.err" >&2
    exit 1
  }
}

render default
render ext4 --set-string controlPlane.artifactStore.rootfsFormat=ext4
render null --set controlPlane.artifactStore.rootfsFormat=null
render erofs --set-string controlPlane.artifactStore.rootfsFormat=erofs
render upper --set-string controlPlane.artifactStore.rootfsFormat=EROFS

python3 - "$TMP_DIR" <<'PY'
import pathlib
import re
import sys

root = pathlib.Path(sys.argv[1])

def text(name):
    return (root / (name + ".yaml")).read_text()

def docs(name):
    return text(name).split("\n---\n")

def component(name, label, kind="Deployment"):
    matches = [doc for doc in docs(name)
               if re.search(r"(?m)^kind: " + kind + r"\s*$", doc)
               and re.search(r"(?m)^    app.kubernetes.io/component: " + label + r"\s*$", doc)]
    if len(matches) != 1:
        raise SystemExit(f"{name}: expected one {kind} for {label}, got {len(matches)}")
    return matches[0]

def count(haystack, needle):
    return len(re.findall(re.escape(needle), haystack))

def env(doc, key):
    return [value.strip().strip("\"'") for value in re.findall(
        r"name: " + re.escape(key) + r'\n\s+value: ([^\n]*)', doc)]

for name in ("default", "ext4", "null"):
    whole = text(name)
    if "CUBE_ROOTFS_FORMAT" in whole:
        raise SystemExit(f"{name}: unexpected CUBE_ROOTFS_FORMAT in render")
print("ok: default / ext4 / null render with no CUBE_ROOTFS_FORMAT")

for name in ("erofs", "upper"):
    whole = text(name)
    if count(whole, "CUBE_ROOTFS_FORMAT") != 1:
        raise SystemExit(f"{name}: expected exactly one CUBE_ROOTFS_FORMAT occurrence, got {count(whole, 'CUBE_ROOTFS_FORMAT')}")
    master = component(name, "master")
    if env(master, "CUBE_ROOTFS_FORMAT") != ["erofs"]:
        raise SystemExit(f"{name}: master CUBE_ROOTFS_FORMAT={env(master, 'CUBE_ROOTFS_FORMAT')!r}, want ['erofs']")
    tc = component(name, "templatecenter")
    if "CUBE_ROOTFS_FORMAT" in tc:
        raise SystemExit(f"{name}: CUBE_ROOTFS_FORMAT leaked into templatecenter")
print("ok: erofs (and EROFS, case-insensitively) renders exactly one CUBE_ROOTFS_FORMAT=erofs, only on master")
PY

expect_fail controlPlane.artifactStore.rootfsFormat --set-string controlPlane.artifactStore.rootfsFormat=xfs

echo "All rootfs format guard tests passed"
