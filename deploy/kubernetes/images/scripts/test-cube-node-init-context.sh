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
