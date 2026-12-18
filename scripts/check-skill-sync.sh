#!/usr/bin/env bash
# Keep .claude/skills/run-dev in sync with the canonical plugin copy.
# plugins/cubesandbox/skills/run-dev is the source of truth for marketplace
# installs; the .claude copy exists so in-repo skill discovery works when
# core.symlinks=false (e.g. Git for Windows without Developer Mode).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CANONICAL="${ROOT}/plugins/cubesandbox/skills/run-dev"
MIRROR="${ROOT}/.claude/skills/run-dev"

if [[ ! -d "${CANONICAL}" ]]; then
  echo "error: missing canonical skill dir: ${CANONICAL}" >&2
  exit 1
fi
if [[ -L "${MIRROR}" ]]; then
  echo "error: ${MIRROR} must be a real directory, not a symlink" >&2
  exit 1
fi
if [[ ! -d "${MIRROR}" ]]; then
  echo "error: missing mirror skill dir: ${MIRROR}" >&2
  exit 1
fi

if ! diff -rq "${CANONICAL}" "${MIRROR}"; then
  echo "error: run-dev skill copies drifted; update both or copy from ${CANONICAL}" >&2
  exit 1
fi

echo "ok: .claude/skills/run-dev matches plugins/cubesandbox/skills/run-dev"
