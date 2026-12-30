#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Lightweight, cloud-free dry run of the one-click release-bundle layout.
# A rename or moved Dockerfile silently breaks the bundle. This test catches
# that drift statically (no docker, no cloud) so it can run on every PR that
# touches the bundle/build inputs.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
ROOT_DIR="$(cd "${ONE_CLICK_DIR}/../.." && pwd)"
BUNDLE_SH="${ONE_CLICK_DIR}/build-release-bundle.sh"
CUBE_PROXY_COMPOSE="${ONE_CLICK_DIR}/cubeproxy/docker-compose.yaml.template"
CUBE_PROXY_SYSTEMD="${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-proxy.service"
CUBE_PROXY_UP="${ONE_CLICK_DIR}/scripts/one-click/up-cube-proxy.sh"
CUBE_DIAG_COLLECTOR="${ONE_CLICK_DIR}/scripts/cube-diag/collect-logs.sh"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

require_file() {
  [[ -f "$1" ]] || fail "${2:-required file} missing: $1"
}

# 1) The component Dockerfiles/contexts that build-release-bundle.sh assembles
#    the package from must exist in the source tree.
test_component_build_inputs_exist() {
  require_file "${ONE_CLICK_DIR}/CubeAPI/Dockerfile" "cube-api Dockerfile"
  require_file "${ONE_CLICK_DIR}/CubeOps/Dockerfile" "cube-ops Dockerfile"
  require_file "${ONE_CLICK_DIR}/CubeMaster/Dockerfile" "cubemaster Dockerfile"
  require_file "${ONE_CLICK_DIR}/webui/Dockerfile.package" "cube-webui Dockerfile"
  require_file "${ONE_CLICK_DIR}/webui/nginx.conf" "webui nginx.conf source"
  # Shared volume-deps installer: must exist and be wired into the CubeMaster
  # package context (Dockerfile COPY expects it beside bin/cubemaster).
  require_file "${ROOT_DIR}/deploy/scripts/docker-install-volume-deps.sh" \
    "volume deps installer (single source)"
  if ! grep -q -F 'docker-install-volume-deps.sh' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must copy deploy/scripts/docker-install-volume-deps.sh into CubeMaster/"
  fi
  # Do not keep a checked-in duplicate under one-click CubeMaster/.
  if [[ -f "${ONE_CLICK_DIR}/CubeMaster/docker-install-volume-deps.sh" ]]; then
    fail "remove duplicate ${ONE_CLICK_DIR}/CubeMaster/docker-install-volume-deps.sh; use deploy/scripts/ only"
  fi
  # Bare-metal COS deps script ships next to the volume plugin binaries.
  require_file "${ROOT_DIR}/examples/volume/cos/install-deps.sh" \
    "COS volume install-deps.sh (examples source)"
  if ! grep -q -F 'examples/volume/cos/install-deps.sh' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must copy examples/volume/cos/install-deps.sh into CubeMaster/plugin and Cubelet/plugin"
  fi
  require_file "${ROOT_DIR}/examples/volume/s3/install-deps.sh" \
    "S3 volume install-deps.sh (examples source)"
  if ! grep -q -F 'install-s3-deps.sh' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must copy the S3 install-deps.sh into CubeMaster/plugin and Cubelet/plugin as install-s3-deps.sh"
  fi
  # The S3 plugin is a Go binary compiled at pack time, not a copied script.
  require_file "${ROOT_DIR}/examples/volume/s3/go.mod" "S3 volume plugin Go module"
  require_file "${ROOT_DIR}/examples/volume/s3/cmd/cube-volume-s3/main.go" \
    "S3 volume plugin entry point"
  if [[ -e "${ROOT_DIR}/examples/volume/s3/binary" ]]; then
    fail "examples/volume/s3/binary must be gone; the plugin is built from cmd/cube-volume-s3"
  fi
  if ! grep -q -F 'build_or_copy_go_binary' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must build Go binaries via build_or_copy_go_binary"
  fi
  if ! grep -q -F 'make -C "${ROOT_DIR}/CubeNet/cubevs" gen' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must regenerate CubeNet/cubevs bpf2go outputs before local cubelet/cubevsmapdump builds"
  fi
  if ! grep -q -F './cmd/cube-volume-s3' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must compile ./cmd/cube-volume-s3"
  fi
  if ! grep -q -F '${PACKAGE_ROOT}/CubeMaster/plugin/cube-volume-s3' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must install cube-volume-s3 into CubeMaster/plugin"
  fi
  if ! grep -q -F '${PACKAGE_ROOT}/Cubelet/plugin/cube-volume-s3' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must install cube-volume-s3 into Cubelet/plugin"
  fi

  # cube-volume-s3 must be statically linked (one-click hosts are Ubuntu 20.04 /
  # glibc 2.31). A global CGO_ENABLED=0 on build_go_binary would compile cubelet
  # without cubecow / nsenter.
  local helper
  helper="$(awk '/^build_go_binary\(\)/ {flag=1} flag {print} /^}$/ && flag {exit}' "${BUNDLE_SH}")"
  if ! printf '%s\n' "${helper}" | grep -E 'go build -trimpath' | grep -v 'CGO_ENABLED=0' >/dev/null; then
    fail "build_go_binary default path must not set CGO_ENABLED=0 (cubelet needs cgo)"
  fi
  if ! printf '%s\n' "${helper}" | grep -q 'CGO_ENABLED=0'; then
    fail "build_go_binary static_linux path must set CGO_ENABLED=0"
  fi
  if ! grep -A12 './cmd/cube-volume-s3' "${BUNDLE_SH}" | grep -q 'static_linux'; then
    fail "cube-volume-s3 must be built with static_linux (CGO_ENABLED=0)"
  fi
  if ! grep -q 'CGO_ENABLED=0.*go build' "${BUNDLE_SH}"; then
    fail "cube-volume-s3 compile must use CGO_ENABLED=0 (build_go_binary static_linux branch)"
  fi
  if ! grep -B2 './cmd/cube-volume-s3' \
        "${ROOT_DIR}/CubeMaster/docker/Dockerfile" | grep -q 'CGO_ENABLED=0'; then
    fail "CubeMaster Dockerfile must compile cube-volume-s3 with CGO_ENABLED=0"
  fi
  if ! grep -B2 './cmd/cube-volume-s3' \
        "${ROOT_DIR}/Cubelet/Dockerfile" | grep -q 'CGO_ENABLED=0'; then
    fail "Cubelet Dockerfile must compile cube-volume-s3 with CGO_ENABLED=0"
  fi

  # The plugin has a built-in S3 client, so nothing may reintroduce the AWS CLI:
  # it was ~100MB installed and ~60MB of zip inside the release bundle.
  if [[ -e "${ONE_CLICK_DIR}/lib/awscli-bundle.sh" ]]; then
    fail "lib/awscli-bundle.sh must be gone; the S3 plugin no longer needs the AWS CLI"
  fi
  if [[ -e "${ONE_CLICK_DIR}/assets/vendor/awscli" ]]; then
    fail "assets/vendor/awscli must be gone; the S3 plugin no longer needs the AWS CLI"
  fi
  if grep -qi 'awscli' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must not reference the AWS CLI"
  fi
  if grep -qi 'awscli' "${ROOT_DIR}/deploy/scripts/docker-install-volume-deps.sh"; then
    fail "docker-install-volume-deps.sh must not install the AWS CLI"
  fi
  if grep -q -- '--aws' "${ROOT_DIR}/examples/volume/s3/install-deps.sh"; then
    fail "S3 install-deps.sh must not offer --aws"
  fi

  # Observability must be present in both the nested sandbox package and the
  # top-level release bundle. Keep the selectable log backends and both
  # dashboard variants together so online/compute installs cannot be partial.
  local observability_file deployment_copy_count asset_copy_count
  for observability_file in \
    common.sh \
    install.sh \
    otelcol/install.sh \
    prometheus/install.sh \
    alertmanager/install.sh \
    loki/install.sh \
    elasticsearch/install.sh \
    tempo/install.sh \
    grafana/install.sh; do
    require_file "${ROOT_DIR}/deploy/one-click/observability/${observability_file}" \
      "observability deployment file"
    grep -q -F "  ${observability_file}" "${BUNDLE_SH}" || \
      fail "build-release-bundle.sh must list observability/${observability_file}"
  done
  for observability_file in \
    Dockerfile \
    grafana/dashboards/cubesandbox-cluster.json \
    grafana/dashboards/cubesandbox-node.json \
    grafana/dashboards/cubesandbox-sandbox.json \
    grafana/dashboards/cubesandbox-components.json \
    grafana/dashboards/cubesandbox-network.json \
    grafana/dashboards/cubesandbox-traces.json \
    grafana/dashboards/cubesandbox-logs.json \
    grafana/dashboards/cubesandbox-logs-elasticsearch.json \
    prometheus/alerts.yml; do
    require_file "${ROOT_DIR}/CubeObservability/${observability_file}" \
      "CubeObservability component asset"
    grep -q -F "  ${observability_file}" "${BUNDLE_SH}" || \
      fail "build-release-bundle.sh must list CubeObservability/${observability_file}"
  done
  grep -q -F 'ensure_file "${PACKAGE_ROOT}/observability/${_mf}"' "${BUNDLE_SH}" || \
    fail "build-release-bundle.sh must verify nested observability deployment files"
  grep -q -F 'ensure_file "${PACKAGE_ROOT}/CubeObservability/${_asset}"' "${BUNDLE_SH}" || \
    fail "build-release-bundle.sh must verify nested CubeObservability assets"
  grep -q -F 'ensure_file "${DIST_ROOT}/observability/${_mf}"' "${BUNDLE_SH}" || \
    fail "build-release-bundle.sh must verify top-level observability deployment files"
  grep -q -F 'ensure_file "${DIST_ROOT}/CubeObservability/${_asset}"' "${BUNDLE_SH}" || \
    fail "build-release-bundle.sh must verify top-level CubeObservability assets"
  deployment_copy_count="$(grep -c -F 'copy_dir_contents "${SCRIPT_DIR}/observability"' "${BUNDLE_SH}" || true)"
  asset_copy_count="$(grep -c -F 'copy_dir_contents "${ROOT_DIR}/CubeObservability"' "${BUNDLE_SH}" || true)"
  if [[ "${deployment_copy_count}" -lt 2 || "${asset_copy_count}" -lt 2 ]]; then
    fail "build-release-bundle.sh must copy observability deployment files and component assets into both package layers"
  fi
}

# 3b) The cube-webui nginx config is rendered by up-webui.sh (systemd) and
#     webui/Dockerfile.package; a renamed placeholder would leave a literal
#     token and nginx would reject the config at runtime ("invalid URL prefix").
test_webui_nginx_placeholders() {
  local f="${ONE_CLICK_DIR}/webui/nginx.conf" t
  [[ -f "${f}" ]] || { fail "webui nginx.conf missing: ${f}"; return; }
  for t in __WEB_UI_UPSTREAM__ __SANDBOX_PROXY_UPSTREAM__ __CUBE_OPS_UPSTREAM__; do
    grep -q -F "${t}" "${f}" || fail "webui/nginx.conf is missing placeholder ${t} (up-webui.sh expects it)"
  done
}

# 3c) one-click renders a placeholder copy of CubeProxy/nginx.conf.
#     Guard the sed-based template generation so an upstream
#     listen/cert path format change fails in CI instead of leaving the admin
#     listener on 127.0.0.1 or a literal placeholder in the rendered config.
test_cubeproxy_nginx_template_generation() {
  local src="${ROOT_DIR}/CubeProxy/nginx.conf"
  local tmp token
  [[ -f "${src}" ]] || { fail "CubeProxy nginx.conf missing: ${src}"; return; }

  tmp="$(mktemp)"
  sed \
    -e 's|^worker_processes [0-9]\+;|worker_processes __CUBE_PROXY_WORKER_PROCESSES__;|' \
    -e 's|^\(\s*listen \)8081\( reuseport;\)|\1__CUBE_PROXY_HTTP_PORT__\2|' \
    -e 's|^\(\s*listen \)8080\( ssl reuseport;\)|\1__CUBE_PROXY_HTTPS_PORT__\2|' \
    -e 's|^\(\s*listen \)9090\( http2 reuseport;\)|\1__CUBE_PROXY_GRPC_PORT__\2|' \
    -e 's|^\(\s*set \$host_proxy_port \)8081;|\1__CUBE_PROXY_HTTP_PORT__;|' \
    -e 's|^\(\s*set \$host_proxy_port \)8080;|\1__CUBE_PROXY_HTTPS_PORT__;|' \
    -e 's|^\(\s*listen \)127\.0\.0\.1:8082;|\1__CUBE_PROXY_ADMIN_LISTEN__:__CUBE_PROXY_ADMIN_PORT__;|' \
    -e 's|/usr/local/openresty/nginx/certs/cube\.app+3\.pem|/usr/local/openresty/nginx/certs/__CUBE_PROXY_SSL_CERT__|' \
    -e 's|/usr/local/openresty/nginx/certs/cube\.app+3-key\.pem|/usr/local/openresty/nginx/certs/__CUBE_PROXY_SSL_KEY__|' \
    -e 's|^include /usr/local/openresty/nginx/conf/includes/log_main\.inc;|error_log /data/log/cube-proxy/error.log notice;|' \
    -e 's|^\(\s*\)include /usr/local/openresty/nginx/conf/includes/log_http\.inc;|\1access_log /data/log/cube-proxy/access.log access;|' \
    "${src}" >"${tmp}"

  for token in __CUBE_PROXY_WORKER_PROCESSES__ __CUBE_PROXY_HTTP_PORT__ __CUBE_PROXY_HTTPS_PORT__ __CUBE_PROXY_GRPC_PORT__ __CUBE_PROXY_ADMIN_LISTEN__ __CUBE_PROXY_ADMIN_PORT__ __CUBE_PROXY_SSL_CERT__ __CUBE_PROXY_SSL_KEY__; do
    grep -q -F "${token}" "${tmp}" || fail "cube-proxy nginx template generation is missing ${token}; CubeProxy/nginx.conf may have changed"
  done
  grep -q -F 'worker_processes __CUBE_PROXY_WORKER_PROCESSES__;' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must parameterize cube-proxy worker_processes instead of hardcoding auto"
  grep -q -F 'error_log /data/log/cube-proxy/error.log notice;' "${tmp}" || fail "cube-proxy nginx template generation did not inline error_log"
  grep -q -F 'access_log /data/log/cube-proxy/access.log access;' "${tmp}" || fail "cube-proxy nginx template generation did not inline access_log"
  if grep -q -E 'log_(main|http)\.inc' "${tmp}"; then
    fail "cube-proxy nginx template generation still references log_main.inc/log_http.inc"
  fi
  rm -f "${tmp}"
}

# 3d) one-click cube-proxy logs must use the same host-visible /data/log
#     contract as the Kubernetes deployment and the other runtime components.
test_cubeproxy_host_log_wiring() {
  grep -q -F -- '- /data/log/cube-proxy:/data/log/cube-proxy' "${CUBE_PROXY_COMPOSE}" \
    || fail "cube-proxy compose template does not bind-mount the host log directory"
  grep -q -F 'CUBE_PROXY_LOG_DIR="/data/log/cube-proxy"' "${CUBE_PROXY_UP}" \
    || fail "up-cube-proxy.sh does not define the host log directory"
  grep -q -F 'mkdir -p "${CUBE_PROXY_LOG_DIR}"' "${CUBE_PROXY_UP}" \
    || fail "up-cube-proxy.sh does not create the host log directory"
  grep -q -F '_collect_data_log_dir "${DATA_LOG_DIR}/cube-proxy"' "${CUBE_DIAG_COLLECTOR}" \
    || fail "diagnostic collector does not read cube-proxy logs from the host"
}

# 3e) cube-proxy container nofile limits and worker_processes wiring:
#     The container is spawned by dockerd (not inherited from the systemd
#     Compose client unit), so ulimits.nofile must live under
#     services.cube-proxy in docker-compose.yaml.template and be rendered from
#     host-clamped values by up-cube-proxy.sh.
test_cubeproxy_nofile_limits() {
  require_file "${CUBE_PROXY_COMPOSE}" "cube-proxy compose template"
  require_file "${CUBE_PROXY_SYSTEMD}" "cube-proxy systemd unit"

  if python3 -c 'import yaml' 2>/dev/null; then
    python3 - "${CUBE_PROXY_COMPOSE}" <<'PY' || fail "cube-proxy compose template ulimits.nofile structure check failed"
import sys, yaml
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = yaml.safe_load(fh)
nofile = doc["services"]["cube-proxy"]["ulimits"]["nofile"]
if nofile != {
    "soft": "__CUBE_PROXY_NOFILE_SOFT__",
    "hard": "__CUBE_PROXY_NOFILE_HARD__",
}:
    raise SystemExit(f"unexpected services.cube-proxy.ulimits.nofile: {nofile!r}")
PY
  else
    awk '
      /^  cube-proxy:[[:space:]]*$/ { in_svc=1; next }
      in_svc && /^  [^[:space:]]/ { in_svc=0 }
      in_svc && /^    ulimits:[[:space:]]*$/ { in_ul=1; next }
      in_ul && /^    [^[:space:]]/ { in_ul=0 }
      in_ul && /^      nofile:[[:space:]]*$/ { in_nf=1; next }
      in_nf && /^      [^[:space:]]/ { in_nf=0 }
      in_nf && /^        soft:[[:space:]]+__CUBE_PROXY_NOFILE_SOFT__[[:space:]]*$/ { has_soft=1 }
      in_nf && /^        hard:[[:space:]]+__CUBE_PROXY_NOFILE_HARD__[[:space:]]*$/ { has_hard=1 }
      END { exit !(has_soft && has_hard) }
    ' "${CUBE_PROXY_COMPOSE}" \
      || fail "cube-proxy compose template must set services.cube-proxy.ulimits.nofile placeholders"
  fi

  local token
  for token in __CUBE_PROXY_WORKER_PROCESSES__ __CUBE_PROXY_NOFILE_SOFT__ __CUBE_PROXY_NOFILE_HARD__; do
    grep -q -F "${token}" "${CUBE_PROXY_UP}" \
      || fail "up-cube-proxy.sh must render ${token}"
  done

  if awk '
    /^\[Service\][[:space:]]*$/ { in_svc=1; next }
    /^\[/ { in_svc=0 }
    in_svc && /^[[:space:]]*LimitNOFILE=/ { found=1 }
    END { exit !found }
  ' "${CUBE_PROXY_SYSTEMD}"; then
    fail "cube-proxy systemd unit must not set LimitNOFILE= (container limits come from Compose ulimits)"
  fi
}

# 3f) Reinstall first removes packaged component directories, then lays the new
#     package down. Guard that list against drifting when build-release-bundle.sh
#     adds a new top-level package component.
extract_package_root_dirs() {
  { grep -oE '\$\{PACKAGE_ROOT\}/[^"[:space:]]+' "${BUNDLE_SH}" |
    sed -E 's#.*\$\{PACKAGE_ROOT\}/([^/"]+).*#\1#' |
    sort -u; } || true
}

extract_reinstall_cleanup_dirs() {
  { sed -n '/^rm -rf \\/,/^$/p' "${ONE_CLICK_DIR}/install.sh" |
    grep -oE '\$\{INSTALL_PREFIX\}/[^"[:space:]]+' |
    sed -E 's#.*\$\{INSTALL_PREFIX\}/([^/"]+).*#\1#' |
    sort -u; } || true
}

is_reinstall_cleanup_exception() {
  case "$1" in
    # Runtime data/object directories are intentionally preserved across reinstall.
    cube-snapshot|cube-vs)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

test_reinstall_cleanup_tracks_packaged_components() {
  local packaged cleaned dir
  local missing=()
  packaged="$(extract_package_root_dirs)"
  cleaned="$(extract_reinstall_cleanup_dirs)"

  if [[ -z "${packaged}" ]]; then
    fail "could not extract package-root directories from build-release-bundle.sh"
  fi
  if [[ -z "${cleaned}" ]]; then
    fail "could not extract reinstall cleanup directories from install.sh"
  fi

  while IFS= read -r dir; do
    [[ -n "${dir}" ]] || continue
    is_reinstall_cleanup_exception "${dir}" && continue
    if ! grep -qxF "${dir}" <<<"${cleaned}"; then
      missing+=("${dir}")
    fi
  done <<<"${packaged}"

  if [[ "${#missing[@]}" -gt 0 ]]; then
    fail "install.sh reinstall cleanup is missing packaged component dir(s): ${missing[*]}"
  fi
}

# 3g) Build-machine knobs live in build.env.example; the shipped env.example is
#     deploy-only. The release bundle must copy env.example and must not ship
#     build.env.example.
test_env_templates_are_split() {
  local env_example="${ONE_CLICK_DIR}/env.example"
  local build_example="${ONE_CLICK_DIR}/build.env.example"
  require_file "${env_example}" "deploy env.example"
  require_file "${build_example}" "build.env.example"

  if grep -E '^[[:space:]]*(#[[:space:]]*)?ONE_CLICK_[A-Z0-9_]+_BUILD_MODE=' "${env_example}" >/dev/null; then
    fail "env.example must not contain ONE_CLICK_*_BUILD_MODE keys"
  fi
  # logrotate is a host runtime dependency, not a component build input.
  if grep -E '^[[:space:]]*(#[[:space:]]*)?ONE_CLICK_[A-Z0-9_]+_BIN=' "${env_example}" |
      grep -vE '^[[:space:]]*(#[[:space:]]*)?ONE_CLICK_LOGROTATE_BIN=' >/dev/null; then
    fail "env.example must not contain component ONE_CLICK_*_BIN keys"
  fi

  grep -q '^ONE_CLICK_CUBEMASTER_BUILD_MODE=' "${build_example}" \
    || fail "build.env.example missing ONE_CLICK_CUBEMASTER_BUILD_MODE"
  grep -q 'ONE_CLICK_CUBEMASTER_BIN=' "${build_example}" \
    || fail "build.env.example missing ONE_CLICK_CUBEMASTER_BIN"
  grep -q 'ONE_CLICK_TEMPLATECENTER_BIN=' "${build_example}" \
    || fail "build.env.example missing ONE_CLICK_TEMPLATECENTER_BIN"
  grep -q 'ONE_CLICK_MKCERT_BIN=' "${build_example}" \
    || fail "build.env.example missing ONE_CLICK_MKCERT_BIN"
  grep -q 'ONE_CLICK_VOLUME_S3_BIN=' "${build_example}" \
    || fail "build.env.example missing ONE_CLICK_VOLUME_S3_BIN"
  grep -q 'ONE_CLICK_WEB_DIST_DIR=' "${build_example}" \
    || fail "build.env.example missing ONE_CLICK_WEB_DIST_DIR"
  if grep -qi 'awscli' "${build_example}"; then
    fail "build.env.example must not reference the AWS CLI"
  fi

  grep -q 'copy_file "${SCRIPT_DIR}/env.example"' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must copy env.example into DIST_ROOT"
  if grep -q 'build.env.example' "${BUNDLE_SH}"; then
    fail "build-release-bundle.sh must not ship build.env.example"
  fi
}

# 4) The build entrypoints must at least be syntactically valid — a cheap,
#    cloud-free guard so a broken script fails here instead of only when a
#    user runs it from the bundle.


test_build_scripts_parse() {
  local f
  for f in "${BUNDLE_SH}" \
    "${ROOT_DIR}/examples/volume/s3/install-deps.sh"; do
    bash -n "${f}" || fail "syntax error in ${f}"
  done
}

# JuiceFS volume plugin delivery. Kept in one function (and appended after the
# Terraform assertions above) so the Terraform-removal PR conflicts at most on
# the call list.
test_volume_juicefs_packaging() {
  local jfs_dir="${ROOT_DIR}/examples/volume/juicefs"
  local client_version

  require_file "${jfs_dir}/cube-volume-juicefs.sh" "JuiceFS plugin script"
  require_file "${jfs_dir}/install-deps.sh" "JuiceFS install-deps.sh"
  require_file "${jfs_dir}/volume-juicefs.conf.example" "JuiceFS conf example"
  require_file "${jfs_dir}/LICENSE.juicefs" "JuiceFS LICENSE"

  # One client binary in the bundle, installed to /usr/local/bin by install.sh.
  grep -q -F 'fetch_juicefs_bin' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must fetch the JuiceFS client"
  grep -q -F '${PACKAGE_ROOT}/support/bin/juicefs' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must install the JuiceFS client under support/bin"
  grep -q -F '${PACKAGE_ROOT}/support/bin/LICENSE.juicefs' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must ship LICENSE.juicefs next to the client"
  if grep -q -F 'plugin/juicefs' "${BUNDLE_SH}"; then
    fail "the JuiceFS client must be bundled once (support/bin), not in each plugin dir"
  fi

  # Plugin payload in both trees; the binary is intentionally absent there.
  grep -q -F '${PACKAGE_ROOT}/CubeMaster/plugin' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must target CubeMaster/plugin"
  grep -q -F '${PACKAGE_ROOT}/Cubelet/plugin' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must target Cubelet/plugin"
  grep -q -F '${plugin_dir}/cube-volume-juicefs' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must install cube-volume-juicefs into both plugin dirs"
  grep -q -F '${plugin_dir}/volume-juicefs.conf.example' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must ship volume-juicefs.conf.example into both plugin dirs"
  grep -q -F '${plugin_dir}/install-juicefs-deps.sh' "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must ship install-juicefs-deps.sh into both plugin dirs"

  grep -q -F 'install_juicefs_volume_client' "${ROOT_DIR}/deploy/one-click/lib/common.sh" \
    || fail "lib/common.sh must install the bundled JuiceFS client"
  grep -q -F 'CUBE_JUICEFS_INSTALL_BIN:-/usr/local/bin/juicefs' "${ROOT_DIR}/deploy/one-click/lib/common.sh" \
    || fail "JuiceFS client must default to /usr/local/bin/juicefs"
  grep -q -F '"${dest}" version' "${ROOT_DIR}/deploy/one-click/lib/common.sh" \
    || fail "JuiceFS client self-check must run the installed absolute path"
  grep -q -F '"${PKG_ROOT}"' "${ROOT_DIR}/deploy/one-click/install.sh" \
    || fail "install.sh must pass PKG_ROOT to prepare_volume_plugin_install"
  grep -q -F 'Cubelet/plugin/volume-juicefs.conf' "${ROOT_DIR}/deploy/one-click/lib/common.sh" \
    || fail "lib/common.sh must back up and restore volume-juicefs.conf"

  # Version: keep every distributed pin aligned with install-deps.sh.
  client_version="$(sed -n 's/^JUICEFS_DEFAULT_VERSION="\(.*\)"/\1/p' "${jfs_dir}/install-deps.sh")"
  [[ "${client_version}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] \
    || fail "examples/volume/juicefs/install-deps.sh must pin JUICEFS_DEFAULT_VERSION (got '${client_version}')"
  grep -q -F "JUICEFS_VERSION=\"\${JUICEFS_VERSION:-${client_version}}\"" \
    "${ROOT_DIR}/deploy/scripts/docker-install-volume-deps.sh" \
    || fail "docker-install-volume-deps.sh must default JUICEFS_VERSION to ${client_version}"
  grep -q -F "VOLUME_JUICEFS_VERSION=\"${client_version}\"" "${BUNDLE_SH}" \
    || fail "build-release-bundle.sh must pin VOLUME_JUICEFS_VERSION to ${client_version}"
  local chart_jfs_tag
  chart_jfs_tag="$(awk '
    /^  juicefs:[[:space:]]*$/ { in_block=1; next }
    in_block && /^[[:space:]]+tag:[[:space:]]+/ { print $2; exit }
    in_block && /^  [A-Za-z0-9_-]+:/ { exit }
  ' "${ROOT_DIR}/deploy/kubernetes/chart/values.yaml")"
  [[ "${chart_jfs_tag}" == "ce-v${client_version}" ]] \
    || fail "chart images.juicefs.tag must be ce-v${client_version} (got '${chart_jfs_tag}')"
  local tags
  tags="$(
    {
      grep -rhoE --exclude-dir=tests --exclude-dir=.work --exclude-dir=dist 'juicefs:ce-v[0-9.]+' "${ROOT_DIR}/deploy" 2>/dev/null || true
      grep -hoE 'juicefs:ce-v[0-9.]+' \
        "${ROOT_DIR}/examples/volume/juicefs/controller/Dockerfile" \
        "${ROOT_DIR}/.github/workflows/release-docker-images.yml" 2>/dev/null || true
    } | sort -u
  )"
  if [[ -n "${tags}" ]]; then
    [[ "$(printf '%s\n' "${tags}" | sed 's/^juicefs:ce-v//' | sort -u)" == "${client_version}" ]] \
      || fail "all juicefs:ce-v* image pins must match ${client_version} (got: ${tags})"
  fi

  # Node-side image: the cubelet image runs the binary plugin script (FUSE
  # mount), so it carries the script + license and installs the JuiceFS client.
  # The cube-master image no longer needs any JuiceFS payload: its controller
  # hooks are served by the RPC controller Deployment based on images.juicefs.
  local node_df="${ROOT_DIR}/Cubelet/Dockerfile"
  grep -q -F 'cube-volume-juicefs.sh' "${node_df}" \
    || fail "${node_df} must COPY the JuiceFS plugin script"
  # The image must install it as `cube-volume-juicefs` (no .sh), matching the
  # registered binary_path; COPY does not rename by itself.
  grep -q -F '/plugin/cube-volume-juicefs' "${node_df}" \
    || fail "${node_df} must install the script as plugin/cube-volume-juicefs"
  grep -q -F 'LICENSE.juicefs' "${node_df}" \
    || fail "${node_df} must COPY LICENSE.juicefs"
  if grep -q -F 'cube-volume-juicefs.sh' "${ROOT_DIR}/CubeMaster/docker/Dockerfile"; then
    fail "CubeMaster image should not carry the JuiceFS plugin script; controller is an rpc sidecar Deployment"
  fi
  grep -q -F 'VOLUME_DEPS_SKIP_JUICEFS=1' "${ROOT_DIR}/CubeMaster/docker/Dockerfile" \
    || fail "CubeMaster image must skip installing the JuiceFS client"
  if grep -Eq 'apt-get install[^#]*fuse3' "${ROOT_DIR}/deploy/scripts/docker-install-volume-deps.sh"; then
    fail "docker-install-volume-deps.sh must not install fuse3 (conflicts with cosfs's fuse)"
  fi
  local node_ignore="${ROOT_DIR}/Cubelet/Dockerfile.dockerignore"
  grep -q -F '!examples/volume/juicefs/cube-volume-juicefs.sh' "${node_ignore}" \
    || fail "${node_ignore} must allow the JuiceFS plugin script"
  grep -q -F '!examples/volume/juicefs/LICENSE.juicefs' "${node_ignore}" \
    || fail "${node_ignore} must allow LICENSE.juicefs"

  # Controller build inputs (rpc sidecar Deployment derived from images.juicefs).
  require_file "${jfs_dir}/controller/go.mod" "JuiceFS controller Go module"
  require_file "${jfs_dir}/controller/cmd/cube-volume-juicefs-controller/main.go" "JuiceFS controller main"
  require_file "${jfs_dir}/controller/Dockerfile" "JuiceFS controller Dockerfile"
  grep -q -F 'FROM ${JUICEFS_IMAGE}' "${jfs_dir}/controller/Dockerfile" \
    || fail "controller Dockerfile must be based on the JuiceFS image"

  # Registration in all config sources: one-click keeps the binary plugin;
  # the chart registers the rpc controller with a network socket_path.
  grep -q -F 'name: juicefs' "${ROOT_DIR}/configs/single-node/cubemaster.yaml" \
    || fail "configs/single-node/cubemaster.yaml must register the juicefs driver"
  grep -q -F 'name        = "juicefs"' "${ROOT_DIR}/Cubelet/config/config.toml" \
    || fail "Cubelet/config/config.toml must register the juicefs driver"
  grep -q -F 'name: juicefs' "${ROOT_DIR}/deploy/kubernetes/chart/files/cube-master/conf.yaml" \
    || fail "chart cube-master conf.yaml must register the juicefs driver"
  grep -q -F 'type: rpc' "${ROOT_DIR}/deploy/kubernetes/chart/files/cube-master/conf.yaml" \
    || fail "chart cube-master conf.yaml must register juicefs as an rpc plugin"
  require_file "${ROOT_DIR}/deploy/kubernetes/chart/templates/volume-juicefs-controller.yaml" "chart controller template"
  require_file "${ROOT_DIR}/deploy/kubernetes/chart/templates/volume-juicefs-networkpolicy.yaml" "chart networkpolicy template"

  # The optional package CubeMaster image must carry the plugins the package
  # conf.yaml registers.
  local one_click_master_df="${ROOT_DIR}/deploy/one-click/CubeMaster/Dockerfile"
  grep -q -F 'plugin/cube-volume-juicefs' "${one_click_master_df}" \
    || fail "${one_click_master_df} must COPY the JuiceFS plugin script"
  grep -q -F 'plugin/volume-juicefs.conf.example' "${one_click_master_df}" \
    || fail "${one_click_master_df} must COPY volume-juicefs.conf.example"
  grep -q -F 'plugin/LICENSE.juicefs' "${one_click_master_df}" \
    || fail "${one_click_master_df} must COPY LICENSE.juicefs"

  local f
  for f in "${jfs_dir}/cube-volume-juicefs.sh" "${jfs_dir}/install-deps.sh" \
    "${ROOT_DIR}/deploy/scripts/docker-install-volume-deps.sh"; do
    bash -n "${f}" || fail "syntax error in ${f}"
  done
  grep -q -F 'ADMIN_CACHE_DIR="${CUBE_JUICEFS_ADMIN_CACHE_DIR:-/var/cache/cube-volume-juicefs/admin}"' \
    "${jfs_dir}/cube-volume-juicefs.sh" \
    || fail "admin mount cache must default under /var/cache, not /tmp"
  grep -q -F 'install -d -m 0700 "$ADMIN_CACHE_DIR"' "${jfs_dir}/cube-volume-juicefs.sh" \
    || fail "admin mount cache directory must be created root-only (0700)"
}

test_component_build_inputs_exist
test_webui_nginx_placeholders
test_cubeproxy_nginx_template_generation
test_cubeproxy_host_log_wiring
test_cubeproxy_nofile_limits
test_reinstall_cleanup_tracks_packaged_components
test_env_templates_are_split
test_build_scripts_parse
test_volume_juicefs_packaging

if [[ "${failures}" -gt 0 ]]; then
  echo "${failures} package-layout test(s) failed" >&2
  exit 1
fi

echo "package layout tests OK"
