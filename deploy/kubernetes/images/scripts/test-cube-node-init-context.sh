#!/bin/sh
# Release image builds stage cube-node-init from a hand-copied context.
# Keep that list, the local build script, and the Dockerfile COPY lines aligned.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
REPO_ROOT="$(CDPATH= cd -- "$SCRIPT_DIR/../../../.." && pwd)"
DOCKERFILE="$REPO_ROOT/deploy/kubernetes/images/cube-node-init/Dockerfile"
BUILD_SCRIPT="$REPO_ROOT/deploy/kubernetes/images/build-cube-images.sh"
WORKFLOW="$REPO_ROOT/.github/workflows/release-docker-images.yml"

fail() {
  printf 'cube-node-init context: %s\n' "$*" >&2
  exit 1
}

copies="$(sed -n 's|^COPY scripts/\([^ ][^ ]*\.sh\) .*|\1|p' "$DOCKERFILE")"
[ -n "$copies" ] || fail "Dockerfile has no COPY scripts/*.sh lines"

copy_line="$(grep -F 'copy_scripts "${ctx}" cube-node-init.sh' "$BUILD_SCRIPT" || true)"
[ -n "$copy_line" ] || fail "build-cube-images.sh is missing the cube-node-init copy_scripts line"
match_count="$(printf '%s\n' "$copy_line" | grep -c . || true)"
[ "$match_count" = 1 ] || fail "expected one cube-node-init copy_scripts line, found ${match_count}"

stage_list="$(awk '
  /- name: Stage cube-node-init context/ { in_stage = 1; next }
  in_stage && /for s in / {
    line = $0
    sub(/.*for s in /, "", line)
    sub(/;.*$/, "", line)
    print line
    found = 1
    exit
  }
  in_stage && /^      - name: / { exit }
  END { if (!found) exit 1 }
' "$WORKFLOW")" || fail "release workflow is missing the cube-node-init for-loop"
[ -n "$stage_list" ] || fail "cube-node-init stage list is empty"

for script in $copies; do
  case " $copy_line " in
    *" ${script} "*) ;;
    *) fail "build-cube-images.sh copy_scripts is missing ${script}" ;;
  esac
  case " ${stage_list} " in
    *" ${script} "*) ;;
    *) fail "release workflow stage is missing ${script}" ;;
  esac
done

echo "ok: cube-node-init image context scripts match Dockerfile COPY"

# Simulate an upgrade with the previous node-prep-ready fingerprint intact.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
export HOST_ROOT="$tmp/host" STATE_DIR=/state NODE_INIT_ENABLED=1 PVM_ENABLED=0
export PREP_GENERATION=2 SKIP_IF_NODE_PREP_READY=true
export TEST_HELPER="$SCRIPT_DIR/cubestor-nvme-udev.sh" TEST_CALLS="$tmp/calls"
. "$SCRIPT_DIR/node-prep-lib.sh"
(write_node_prep_ready)
cat > "$tmp/nsenter" <<'MOCK'
#!/bin/sh
set -eu
echo attempted >> "$TEST_CALLS"
case " $* " in
  *" --mount "*) ;;
  *) exit 1 ;;
esac
cmp -s "$TEST_HELPER" -
echo installed >> "$TEST_CALLS"
MOCK
chmod +x "$tmp/nsenter"
export PATH="$tmp:$PATH"
WRITE_UDEV_RULE=false sh "$SCRIPT_DIR/cube-node-init.sh" > "$tmp/output"
grep -Fq 'skipping node-init' "$tmp/output"
test ! -e "$TEST_CALLS"
WRITE_UDEV_RULE=true sh "$SCRIPT_DIR/cube-node-init.sh" > "$tmp/output"
grep -Fq 'skipping node-init' "$tmp/output"
grep -Fxq installed "$TEST_CALLS"
echo "ok: ready nodes apply Cubestor rules in the host mount namespace"
