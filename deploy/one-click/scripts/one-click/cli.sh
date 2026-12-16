#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
set -e

root="$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd)"
cmd="${0##*/}"
case "${cmd}" in
  cubemastercli) component=CubeMaster; key=CUBE_CONTROL_PLANE_TOKEN; file=cube-control-plane-token ;;
  cubeopscli)    component=CubeOps;    key=CUBE_CONTROL_PLANE_TOKEN; file=cube-control-plane-token ;;
  cubecli)       component=Cubelet;    key=CUBE_NODE_TOKEN;          file=cube-node-token ;;
  *) exit 1 ;;
esac

file_key="${key}_FILE"
if [[ -z "${!key:-}" && -z "${!file_key:-}" ]]; then
  if [[ -r "${root}/.internal-auth/${file}" ]]; then
    export "${file_key}=${root}/.internal-auth/${file}"
  elif [[ -r "${root}/.one-click.env" ]]; then
    # Load only this CLI's token without evaluating shell syntax.
    line="$(grep -E "^[[:blank:]]*(export[[:blank:]]+)?${key}=" "${root}/.one-click.env" | tail -n 1 || true)"
    if [[ -n "${line}" ]]; then
      val="${line#*=}"
      if [[ "${val}" == \"*\" && ${#val} -ge 2 ]]; then
        raw="${val:1:${#val}-2}"
        val=""
        i=0
        while (( i < ${#raw} )); do
          ch="${raw:i:1}"
          if [[ "${ch}" == '\' && $((i + 1)) -lt ${#raw} ]]; then
            next="${raw:i+1:1}"
            case "${next}" in
              \\|\"|\$|\`) ch="${next}"; i=$((i + 1)) ;;
            esac
          fi
          val+="${ch}"
          i=$((i + 1))
        done
      elif [[ "${val}" == \'*\' && ${#val} -ge 2 ]]; then
        val="${val:1:${#val}-2}"
      fi
      export "${key}=${val}"
    fi
  fi
fi
exec "${root}/${component}/bin/${cmd}" "$@"
