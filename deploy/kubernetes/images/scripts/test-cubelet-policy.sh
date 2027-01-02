#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Exercise both hostPath replacement paths without starting Cubelet. Set
# CUBECLI to a built binary to run with the real YAML merger.
set -euo pipefail

scripts="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
IMAGE_ROOT="${tmp}/image"
CUBE_COMPONENT=cubelet
source <(sed '/^main "$@"/d' "${scripts}/component-entrypoint.sh")
mkdir -p "${IMAGE_ROOT}/Cubelet/"{bin,dynamicconf} "${IMAGE_ROOT}/cube-shim/bin"
touch "${IMAGE_ROOT}/Cubelet/bin/cubelet" "${IMAGE_ROOT}/cube-shim/bin/"{cube-runtime,containerd-shim-cube-rs}
conf=Cubelet/dynamicconf/conf.yaml
cp "${scripts}/../../../../Cubelet/dynamicconf/conf.yaml" "${IMAGE_ROOT}/${conf}"
if [[ -n "${CUBECLI:-}" ]]; then
  cp "${CUBECLI}" "${IMAGE_ROOT}/Cubelet/bin/cubecli"
else
  # Check the staging contract without a Go build. The Go command tests
  # cover the YAML merge itself.
  cat >"${IMAGE_ROOT}/Cubelet/bin/cubecli" <<'EOF'
#!/usr/bin/env bash
set -eu
[[ $# == 4 && "$1 $2" == "config stage" && "$3" == --staged=* && "$4" == "--installed=${HOST_CONF}" ]]
grep -q '^    deny_enabled: true' "${HOST_CONF}"
grep -q 'sandbox_exec_cmd_time_out' "${3#--staged=}"
printf 'common:\n  sandbox_exec_cmd_time_out: 5s\n  default_dns_servers: [10.0.0.53]\n  operator_allow_out: [10.1.0.0/16]\n  global_egress_policy:\n    deny_enabled: true\nhost:\n  scheduler_label: pool-a\n  quota:\n    mcpu_limit: 8000\n    mem_limit: "9445Mi"\n    mvm_limit: 18\n    paused_resource_release_ratio: 0.8\n' >"${3#--staged=}"
EOF
  chmod +x "${IMAGE_ROOT}/Cubelet/bin/cubecli"
fi

stage() {
  if [[ "$layout" == component ]]; then
    stage_component Cubelet
  else
    IMAGE_TOOLBOX_ROOT="${IMAGE_ROOT}" HOST_TOOLBOX_ROOT="${TOOLBOX_ROOT}" bash "${scripts}/stage-toolbox.sh"
  fi
}

for layout in component toolbox; do
  TOOLBOX_ROOT="${tmp}/${layout}"
  export HOST_CONF="${TOOLBOX_ROOT}/${conf}"
  stage
  cmp "${IMAGE_ROOT}/${conf}" "${HOST_CONF}"
  grep -q '^    deny_enabled: true' "${HOST_CONF}"
  rm "${HOST_CONF}"
  if (stage) 2>"${tmp}/error"; then
    fail "${layout} applied fresh defaults after losing the installed config"
  fi
  if [[ -n "${CUBECLI:-}" ]]; then
    printf 'common: {}\n' >"${HOST_CONF}"
    stage
    if grep -q '^  global_egress_policy:' "${HOST_CONF}"; then
      fail "${layout} added a missing policy on upgrade"
    fi
    printf 'common:\n  global_egress_policy:\n    deny_enabled: false\n' >"${HOST_CONF}"
    stage
    grep -q '^    deny_enabled: false' "${HOST_CONF}"
  fi
  printf 'common:\n  default_dns_servers: [10.0.0.53]\n  operator_allow_out: [10.1.0.0/16]\n  global_egress_policy:\n    deny_enabled: true\nhost:\n  scheduler_label: pool-a\n  quota:\n    mcpu_limit: 8000\n    mem_limit: "9445Mi"\n    mvm_limit: 18\n    paused_resource_release_ratio: 0.8\n' >"${HOST_CONF}"
  chmod -x "${IMAGE_ROOT}/Cubelet/bin/cubecli"
  for run in 1 2; do
    stage
    grep -q '^    deny_enabled: true' "${HOST_CONF}"
    grep -q '10.0.0.53' "${HOST_CONF}"
    grep -q '10.1.0.0/16' "${HOST_CONF}"
    grep -q 'sandbox_exec_cmd_time_out' "${HOST_CONF}"
    grep -q 'scheduler_label: pool-a' "${HOST_CONF}"
    grep -q '^    mcpu_limit: 8000' "${HOST_CONF}"
    grep -q '^    paused_resource_release_ratio: 0.8' "${HOST_CONF}"
    if grep -q '^    deny_out:' "${HOST_CONF}"; then
      fail "${layout} backfilled an omitted list on run ${run}"
    fi
  done
  printf 'common: [\n' >"${HOST_CONF}"
  if (stage) 2>"${tmp}/error"; then
    fail "${layout} replaced invalid node config"
  fi
  grep -Fxq 'common: [' "${HOST_CONF}"
  shopt -s nullglob
  leftovers=("${TOOLBOX_ROOT}"/Cubelet.new* "${TOOLBOX_ROOT}"/Cubelet.legacy*)
  shopt -u nullglob
  if ((${#leftovers[@]} > 0)); then
    fail "${layout} left staging artifacts after failure: ${leftovers[*]}"
  fi

  # Inject mv failures by target pattern so both `mv -T` and fallback `mv` fail:
  # - rename-aside: moving Cubelet -> Cubelet.legacy*
  # - promote: moving Cubelet.new* -> Cubelet (triggers rollback from legacy)
  printf 'common:\n  default_dns_servers: [10.0.0.53]\n  global_egress_policy:\n    deny_enabled: true\n' >"${HOST_CONF}"
  real_mv="$(command -v mv)"
  shim_dir="${tmp}/mv-shim-${layout}"
  mkdir -p "${shim_dir}"
  cat >"${shim_dir}/mv" <<EOF
#!/usr/bin/env bash
set -eu
args=("\$@")
src="\${args[\${#args[@]}-2]:-}"
dst="\${args[\${#args[@]}-1]:-}"
case "\${MV_FAIL_PHASE:-}" in
  rename-aside)
    [[ "\${dst}" == *.legacy* ]] && exit 1
    ;;
  promote)
    [[ "\${src}" == *.new* && "\${dst}" == */Cubelet ]] && exit 1
    ;;
esac
exec "${real_mv}" "\$@"
EOF
  chmod +x "${shim_dir}/mv"
  for fail_phase in rename-aside promote; do
    if (PATH="${shim_dir}:${PATH}" MV_FAIL_PHASE="${fail_phase}" stage) 2>"${tmp}/error"; then
      fail "${layout} succeeded despite mv failure (${fail_phase})"
    fi
    grep -q '^    deny_enabled: true' "${HOST_CONF}"
    grep -q '10.0.0.53' "${HOST_CONF}"
    shopt -s nullglob
    leftovers=("${TOOLBOX_ROOT}"/Cubelet.new* "${TOOLBOX_ROOT}"/Cubelet.legacy*)
    shopt -u nullglob
    if ((${#leftovers[@]} > 0)); then
      fail "${layout} left staging artifacts after mv failure (${fail_phase}): ${leftovers[*]}"
    fi
  done
done
echo "PASS: Cubelet config survives repeated staging"
