#!/usr/bin/env bash
# CubeEgress mounts only the cube-egress bpffs subdirectory.
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
CHART_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

helm template cube-egress-bpf "$CHART_DIR" \
  --set-string mysql.password=test \
  --set-string mysql.rootPassword=test \
  --set-string redis.password=test \
  > "$TMP_DIR/rendered.yaml"

python3 - "$TMP_DIR/rendered.yaml" <<'PY'
import pathlib
import re
import sys

documents = pathlib.Path(sys.argv[1]).read_text().split("\n---\n")
matches = [
    doc for doc in documents
    if "  template-cube-node.yaml: |" in doc
    and re.search(r"(?m)^\s*app\.kubernetes\.io/component: cube-node\s*$", doc)
]
if len(matches) != 1:
    raise SystemExit(f"expected one cube-node Pod template, found {len(matches)}")
pod = matches[0]

volume = re.search(
    r"(?m)^[ ]+- name: cube-bpf\n[ ]+hostPath:\n[ ]+path: (\S+)\n[ ]+type: (\S+)$",
    pod,
)
if volume is None:
    raise SystemExit("cube-bpf hostPath volume is missing")
path = volume.group(1).strip().strip('"')
kind = volume.group(2).strip().strip('"')
if path != "/sys/fs/bpf/cube-egress":
    raise SystemExit(f"cube-bpf hostPath is {path!r}, want '/sys/fs/bpf/cube-egress'")
if kind != "DirectoryOrCreate":
    raise SystemExit(f"cube-bpf hostPath type is {kind!r}, want DirectoryOrCreate")

mount = re.search(
    r"(?m)^[ ]+- name: cube-bpf\n[ ]+mountPath: (\S+)\n[ ]+readOnly: true$",
    pod,
)
if mount is None:
    raise SystemExit("cube-egress cube-bpf mount is missing or not read-only")
mount_path = mount.group(1).strip().strip('"')
if mount_path != "/sys/fs/bpf":
    raise SystemExit(f"cube-bpf mountPath is {mount_path!r}, want '/sys/fs/bpf'")

egress = re.search(
    r"(?ms)^[ ]+- name: cube-egress\n.*?^[ ]+securityContext:\n(.*?)(?:^[ ]+env:)",
    pod,
)
if egress is None:
    raise SystemExit("cube-egress securityContext is missing")
ctx = egress.group(1)
if "type: RuntimeDefault" not in ctx:
    raise SystemExit("cube-egress must set seccompProfile RuntimeDefault")
if "- SYS_ADMIN" not in ctx:
    raise SystemExit("cube-egress must keep CAP_SYS_ADMIN for bpf map lookup")
if "- CHOWN" not in ctx:
    raise SystemExit("cube-egress must keep CAP_CHOWN for the audit dir")
if "- SETGID" not in ctx:
    raise SystemExit("nginx initgroups requires CAP_SETGID")
for unused in ("- SETUID", "- DAC_READ_SEARCH"):
    if unused in ctx:
        raise SystemExit(f"cube-egress must not keep unused capability {unused}")
PY
