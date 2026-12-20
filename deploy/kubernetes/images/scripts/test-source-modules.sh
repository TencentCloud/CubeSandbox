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
  local file="$3" context="${!#}" logical="" line src
  local -a words
  while IFS= read -r line || [[ -n "${line}" ]]; do
    if [[ "${line}" == *\\ ]]; then
      logical+="${line%\\} "
      continue
    fi
    logical+="${line}"
    read -r -a words <<< "${logical}"
    logical=""
    [[ "${words[0]:-}" == COPY ]] || continue
    local from_stage=0 i
    local -a sources=()
    for ((i = 1; i < ${#words[@]}; i++)); do
      case "${words[i]}" in
        --from=*) from_stage=1 ;;
        --*) ;;
        *) sources+=("${words[i]}") ;;
      esac
    done
    [[ "${from_stage}" -eq 0 ]] || continue
    # The last non-flag token is the destination; every earlier one is a source.
    for src in "${sources[@]:0:${#sources[@]}-1}"; do
      if [[ ! -e "${context}/${src}" ]]; then
        echo "${file}: missing ${src} at ${SOURCE_REF}" >&2
        return 1
      fi
    done
  done < "${file}"
}
export -f docker

for image in cube-master cubemastercli cube-templatecenter cubelet cube-volume-juicefs-controller; do
  bash "${script_dir}/../build-cube-images.sh" "${image}" >/dev/null
  echo "ok ${image} source modules at ${SOURCE_REF}"
done
