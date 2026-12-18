#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
set -euo pipefail

# Exercise the real git archive path for each image in isolation. A combined
# build can hide a missing module by exporting it for a different image.
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export BUILD_ROOT
BUILD_ROOT="$(mktemp -d)"
trap 'rm -rf "${BUILD_ROOT}"' EXIT
export SOURCE_REF="${1:-HEAD}" PUSH=0 NO_CACHE=0 LOCAL_BIN=0

# Stop at the Docker boundary and check COPY sources in the pinned context.
docker() {
  [[ "$1" == build && "$2" == -f ]] || return 1
  local file="$3" context="${!#}" src
  local -a words
  while read -r -a words; do
    [[ "${words[0]:-}" == COPY && "${words[1]:-}" == pkgs/* ]] || continue
    for src in "${words[@]:1:${#words[@]}-2}"; do
      if [[ ! -e "${context}/${src}" ]]; then
        echo "${file}: missing ${src} at ${SOURCE_REF}" >&2
        return 1
      fi
    done
  done < "${file}"
}
export -f docker

for image in cube-master cubemastercli cube-templatecenter cubelet; do
  bash "${script_dir}/../build-cube-images.sh" "${image}" >/dev/null
  echo "ok ${image} source modules at ${SOURCE_REF}"
done
