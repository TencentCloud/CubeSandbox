#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

root="$(mktemp -d)"
trap 'rm -rf "${root}"' EXIT
unset CUBE_CONTROL_PLANE_TOKEN CUBE_CONTROL_PLANE_TOKEN_FILE CUBE_NODE_TOKEN CUBE_NODE_TOKEN_FILE
mkdir -p "${root}"/{scripts/one-click,CubeMaster/bin,CubeOps/bin,Cubelet/bin}
cp "$(dirname "$0")/../scripts/one-click/cli.sh" "${root}/scripts/one-click/"
chmod +x "${root}/scripts/one-click/cli.sh"
cd "${root}"

for path in CubeMaster/bin/cubemastercli CubeOps/bin/cubeopscli Cubelet/bin/cubecli; do
  ln -s scripts/one-click/cli.sh "${path##*/}"
  cat > "${path}" <<'EOF'
#!/usr/bin/env bash
echo "${CUBE_CONTROL_PLANE_TOKEN:-}:${CUBE_NODE_TOKEN:-}:$#:${1:-}"
EOF
  chmod +x "${path}"
done

assert_eq() {
  if [[ "$1" != "$2" ]]; then
    echo "FAIL: got '$1', want '$2'" >&2
    exit 1
  fi
}

assert_eq "$(./cubecli --help)" '::1:--help'
printf '%s\n' 'OTHER=1' > .one-click.env
assert_eq "$(./cubecli)" '::0:'
printf '%s\n' 'CUBE_CONTROL_PLANE_TOKEN="new, old"' '  export CUBE_NODE_TOKEN=$(echo literal)' > .one-click.env
assert_eq "$(./cubemastercli 'two words')" 'new, old::1:two words'
assert_eq "$(./cubeopscli)" 'new, old::0:'
assert_eq "$(./cubecli)" ':$(echo literal):0:'
assert_eq "$(CUBE_CONTROL_PLANE_TOKEN=override ./cubeopscli)" 'override::0:'

# Round-trip double-quoted values containing \, ", $, and ` (as escaped by render_env_assignment_value).
# Also verify \\\" decodes to \" rather than " (no double-unescaping).
printf '%s\n' \
  'CUBE_CONTROL_PLANE_TOKEN="a\\b\"c\$d\`e\\\"f"' \
  'CUBE_NODE_TOKEN="\$(echo nope)"' > .one-click.env
assert_eq "$(./cubeopscli)" 'a\b"c$d`e\"f::0:'
assert_eq "$(./cubecli)" ':$(echo nope):0:'

# Prefer .internal-auth/* via *_FILE when readable, while explicit env still wins.
mkdir -p .internal-auth
printf 'hot-cp\n' > .internal-auth/cube-control-plane-token
printf 'hot-node\n' > .internal-auth/cube-node-token
for path in CubeMaster/bin/cubemastercli CubeOps/bin/cubeopscli Cubelet/bin/cubecli; do
  cat > "${path}" <<'EOF'
#!/usr/bin/env bash
echo "${CUBE_CONTROL_PLANE_TOKEN:-}|${CUBE_CONTROL_PLANE_TOKEN_FILE:-}|${CUBE_NODE_TOKEN:-}|${CUBE_NODE_TOKEN_FILE:-}"
EOF
  chmod +x "${path}"
done
real_root="$(pwd -P)"
assert_eq "$(./cubeopscli)" "|${real_root}/.internal-auth/cube-control-plane-token||"
assert_eq "$(./cubecli)" "|||${real_root}/.internal-auth/cube-node-token"
assert_eq "$(CUBE_CONTROL_PLANE_TOKEN=override ./cubeopscli)" "override|||"
