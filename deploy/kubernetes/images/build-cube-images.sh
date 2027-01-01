#!/usr/bin/env bash
# Build and optionally push CubeSandbox images for the Kubernetes/TKE chart.
#
# Runtime images are built per component from repository source and/or pre-built
# Release artifacts (kernel/guest). The legacy monolithic cube-node image is not
# in the build list; node runtime pieces are built as cubelet/shim/kernel/guest/agent.
#
# Development shortcuts:
#   Pass one or more image names to build only those images.
# cube-shim / cubelet are source-built like CI; use SOURCE_REF="" for the worktree.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
WORKTREE_ROOT="${REPO_ROOT}"

VERSION="${VERSION:-v1.0.0-rc2}"
IMAGE_TAG="${IMAGE_TAG:-${VERSION}}"
REGISTRY="${REGISTRY:-cube-sandbox-int.tencentcloudcr.com/cube-sandbox}"
# SOURCE_REF pins the CubeMaster / CubeAPI / CubeOps / pkgs/cubedb / CubeProxy /
# CubeEgress / web / deploy/one-click/webui (and
# cube-master / cubemastercli / cubelet / cube-shim sibling modules) source
# tree used when building cube-master / cubemastercli / cubelet / cube-shim /
# cube-api / cube-ops / cube-proxy / cube-egress /
# cube-webui from repository source, ensuring the delivered images match the
# release tag rather than the current worktree. Set SOURCE_REF="" to build
# from the current worktree.
SOURCE_REF="${SOURCE_REF-${VERSION}}"
PUSH="${PUSH:-0}"
NO_CACHE="${NO_CACHE:-0}"
LOCAL_BIN="${LOCAL_BIN:-0}"
LOCAL_BIN_DIR="${LOCAL_BIN_DIR:-${WORKTREE_ROOT}/_output/bin}"
BUILD_ROOT="${BUILD_ROOT:-/tmp/cube-kubernetes-images-${VERSION}}"
CUBE_NODE_BASE_IMAGE="${CUBE_NODE_BASE_IMAGE:-}"
CUBE_EGRESS_OPENRESTY_BASE_IMAGE="${CUBE_EGRESS_OPENRESTY_BASE_IMAGE:-cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/openresty-tproxy}"
# CubeProxy / webui OpenResty bases. Private TCR defaults need auth; override to
# a reachable image (same knobs CI passes as OPENRESTY_BASE_IMAGE).
CUBE_PROXY_BASE_IMAGE="${CUBE_PROXY_BASE_IMAGE:-openresty/openresty:1.21.4.1-6-alpine-fat}"
OPENRESTY_BASE_IMAGE="${OPENRESTY_BASE_IMAGE:-${CUBE_PROXY_BASE_IMAGE}}"
# Match CI release-docker-images.yml metadata build-args for cube-master / webui.
CUBE_COMMIT="${CUBE_COMMIT:-$(git -C "${WORKTREE_ROOT}" rev-parse HEAD 2>/dev/null || echo unknown)}"
CUBE_BUILD_TIME="${CUBE_BUILD_TIME:-$(date -u +'%Y-%m-%dT%H:%M:%SZ')}"
# Builder image for Cubelet/Dockerfile and CubeShim/Dockerfile
# (CGO / cubecow / clang+bpf2go / Rust). Override for air-gapped builds.
CUBE_BUILDER_IMAGE="${CUBE_BUILDER_IMAGE:-ghcr.io/tencentcloud/cubesandbox-builder:ubuntu2004}"
# Base image for the JuiceFS volume controller (derived from the upstream
# client image pinned in the chart's images.juicefs).
JUICEFS_IMAGE="${JUICEFS_IMAGE:-${REGISTRY}/juicefs:ce-v1.4.2}"
# Adjacent Dockerfile.dockerignore files require BuildKit.
export DOCKER_BUILDKIT="${DOCKER_BUILDKIT:-1}"

ONE_CLICK_ARCH="${ONE_CLICK_ARCH:-amd64}"
# MIRROR selects the release download origin for one-click + PVM host packages:
#   cn  -> https://cnb.cool/CubeSandbox/CubeSandbox/-/releases (China)
#   ""  -> https://github.com/TencentCloud/CubeSandbox/releases (default / overseas)
# Explicit ONE_CLICK_URL / PVM_KERNEL_*_URL overrides still win.
MIRROR="${MIRROR:-}"
ONE_CLICK_ARTIFACT="${ONE_CLICK_ARTIFACT:-cube-sandbox-one-click-${VERSION}-${ONE_CLICK_ARCH}.tar.gz}"
PVM_KERNEL_RPM_ARTIFACT="${PVM_KERNEL_RPM_ARTIFACT:-kernel-core-6.6.117-45.20.cubesandbox.oc9.x86_64.rpm}"
# Empty companion names are derived from PVM_KERNEL_RPM_ARTIFACT so overriding
# only the kernel-core filename cannot leave the other four packages behind.
PVM_KERNEL_META_RPM_ARTIFACT="${PVM_KERNEL_META_RPM_ARTIFACT:-}"
PVM_KERNEL_MODULES_RPM_ARTIFACT="${PVM_KERNEL_MODULES_RPM_ARTIFACT:-}"
PVM_KERNEL_DEVEL_RPM_ARTIFACT="${PVM_KERNEL_DEVEL_RPM_ARTIFACT:-}"
PVM_KERNEL_HEADERS_RPM_ARTIFACT="${PVM_KERNEL_HEADERS_RPM_ARTIFACT:-}"
PVM_KERNEL_DEB_ARTIFACT="${PVM_KERNEL_DEB_ARTIFACT:-linux-image-6.6.117-opencloudos9.cubesandbox.pvm.host-gbcbb3eb62d58_6.6.117-gbcbb3eb62d58-1_amd64.deb}"
case "${MIRROR}" in
  cn|CN|cnb|CNB)
    RELEASE_DOWNLOAD_BASE="https://cnb.cool/CubeSandbox/CubeSandbox/-/releases/download/${VERSION}"
    ;;
  ""|github|GITHUB|gh|GH)
    RELEASE_DOWNLOAD_BASE="https://github.com/TencentCloud/CubeSandbox/releases/download/${VERSION}"
    ;;
  *)
    printf '[build-cube-images] ERROR: unsupported MIRROR=%s (use cn or github)\n' "${MIRROR}" >&2
    exit 1
    ;;
esac
ONE_CLICK_URL="${ONE_CLICK_URL:-${RELEASE_DOWNLOAD_BASE}/${ONE_CLICK_ARTIFACT}}"
# PVM host rpm/deb live on the dedicated kernel-release-* pin (see
# deploy/release-assets.yaml), not the product VERSION / IMAGE_TAG.
# Filled after load_release_asset_pins unless the operator set the URL.
PVM_KERNEL_RPM_URL="${PVM_KERNEL_RPM_URL:-}"
PVM_KERNEL_META_RPM_URL="${PVM_KERNEL_META_RPM_URL:-}"
PVM_KERNEL_MODULES_RPM_URL="${PVM_KERNEL_MODULES_RPM_URL:-}"
PVM_KERNEL_DEVEL_RPM_URL="${PVM_KERNEL_DEVEL_RPM_URL:-}"
PVM_KERNEL_HEADERS_RPM_URL="${PVM_KERNEL_HEADERS_RPM_URL:-}"
PVM_KERNEL_DEB_URL="${PVM_KERNEL_DEB_URL:-}"

# Optional SHA256 checksums for the downloaded artifacts. When set, the
# download function refuses to accept a mismatching file. Chart operators
# should always set these when publishing images to protect the build against
# release-mirror tampering. Leave empty for interactive development builds.
ONE_CLICK_SHA256="${ONE_CLICK_SHA256:-}"
PVM_KERNEL_RPM_SHA256="${PVM_KERNEL_RPM_SHA256:-}"
PVM_KERNEL_META_RPM_SHA256="${PVM_KERNEL_META_RPM_SHA256:-}"
PVM_KERNEL_MODULES_RPM_SHA256="${PVM_KERNEL_MODULES_RPM_SHA256:-}"
PVM_KERNEL_DEVEL_RPM_SHA256="${PVM_KERNEL_DEVEL_RPM_SHA256:-}"
PVM_KERNEL_HEADERS_RPM_SHA256="${PVM_KERNEL_HEADERS_RPM_SHA256:-}"
PVM_KERNEL_DEB_SHA256="${PVM_KERNEL_DEB_SHA256:-}"

# Bake kernel packages into cube-pvm-host-bootstrap by default so delivery only
# depends on normal image pulls from the target registry.
INCLUDE_PVM_KERNEL_RPM="${INCLUDE_PVM_KERNEL_RPM:-1}"
INCLUDE_PVM_KERNEL_DEB="${INCLUDE_PVM_KERNEL_DEB:-1}"
DOWNLOAD_RETRIES="${DOWNLOAD_RETRIES:-5}"
DOWNLOAD_CONNECT_TIMEOUT="${DOWNLOAD_CONNECT_TIMEOUT:-20}"

ALL_IMAGES=(
  cube-master
  cube-volume-juicefs-controller
  cube-templatecenter
  cube-api
  cube-ops
  cube-ops-agent
  cubemastercli
  cube-proxy
  cube-egress
  cube-egress-net
  cubestord
  cube-webui
  cube-observability
  cubelet
  cube-node-operator
  cube-shim
  cube-kernel
  cube-guest
  cube-agent
  cube-node-init
  cube-wait-node-prep
  cube-pvm-host-bootstrap
)

# Images that need sandbox-package layout/binaries.
# (empty: cube-guest stages from Release / local paths; no package consumers left)
PACKAGE_IMAGES=()

# Images that read source trees under REPO_ROOT (worktree or SOURCE_REF export).
SOURCE_IMAGES=(
  cube-master
  cube-volume-juicefs-controller
  cube-templatecenter
  cubemastercli
  cubelet
  cube-node-operator
  cube-shim
  cube-api
  cube-ops
  cube-ops-agent
  cube-proxy
  cube-egress
  cube-egress-net
  cubestord
  cube-webui
)

SELECTED_IMAGES=()
BUILT_IMAGES=()
PACKAGE_READY=0
SOURCE_READY=0
PAUSE_BUILT_TAG=""

log() { printf '[build-cube-images] %s\n' "$*"; }
fail() { printf '[build-cube-images] ERROR: %s\n' "$*" >&2; exit 1; }

need() {
  command -v "$1" >/dev/null 2>&1 || fail "missing required command: $1"
}

# cubelog lived at cubelog/ through v0.7.0 and moved to pkgs/CubeLog afterwards.
# SOURCE_REF may therefore be an older tag whose Dockerfiles still COPY cubelog/.
cubelog_module_at_ref() {
  local sha="$1"
  if git -C "${WORKTREE_ROOT}" cat-file -e "${sha}:pkgs/CubeLog/go.mod" 2>/dev/null; then
    printf '%s\n' "pkgs/CubeLog"
    return 0
  fi
  if git -C "${WORKTREE_ROOT}" cat-file -e "${sha}:cubelog/go.mod" 2>/dev/null; then
    printf '%s\n' "cubelog"
    return 0
  fi
  return 1
}

require_cubelog_module() {
  if [[ -d "${REPO_ROOT}/pkgs/CubeLog" || -d "${REPO_ROOT}/cubelog" ]]; then
    return 0
  fi
  fail "missing pkgs/CubeLog or legacy cubelog sibling module in ${REPO_ROOT}"
}

# CubeDB lived at CubeDB/ until it moved to pkgs/cubedb. SOURCE_REF may
# therefore be an older tag whose Dockerfiles still COPY CubeDB/.
cubedb_module_at_ref() {
  local sha="$1"
  if git -C "${WORKTREE_ROOT}" cat-file -e "${sha}:pkgs/cubedb/go.mod" 2>/dev/null; then
    printf '%s\n' "pkgs/cubedb"
    return 0
  fi
  if git -C "${WORKTREE_ROOT}" cat-file -e "${sha}:CubeDB/go.mod" 2>/dev/null; then
    printf '%s\n' "CubeDB"
    return 0
  fi
  return 1
}

require_cubedb_module() {
  if [[ -d "${REPO_ROOT}/pkgs/cubedb" || -d "${REPO_ROOT}/CubeDB" ]]; then
    return 0
  fi
  fail "missing pkgs/cubedb or legacy CubeDB sibling module in ${REPO_ROOT}"
}

# blobstore did not exist on older SOURCE_REF trees. Export/require only when
# a consumer go.mod replace-points at it.
blobstore_module_at_ref() {
  local sha="$1"
  if git -C "${WORKTREE_ROOT}" cat-file -e "${sha}:pkgs/blobstore/go.mod" 2>/dev/null; then
    printf '%s\n' "pkgs/blobstore"
    return 0
  fi
  return 1
}

require_blobstore_module() {
  local gomod
  for gomod in \
    "${REPO_ROOT}/CubeMaster/go.mod" \
    "${REPO_ROOT}/CubeOps/go.mod" \
    "${REPO_ROOT}/CubeTemplateCenter/go.mod"; do
    if [[ -f "${gomod}" ]] && grep -q 'pkgs/blobstore' "${gomod}"; then
      [[ -d "${REPO_ROOT}/pkgs/blobstore" ]] \
        || fail "missing pkgs/blobstore sibling module in ${REPO_ROOT}"
      return 0
    fi
  done
}

usage() {
  cat <<EOF
Usage: $(basename "$0") [options] [image...]

Build CubeSandbox Kubernetes delivery images.

Options:
  -h, --help     Show this help
  --local        Overlay binaries from LOCAL_BIN_DIR (default: <repo>/_output/bin)
                 Equivalent to LOCAL_BIN=1

Environment:
  VERSION / IMAGE_TAG / REGISTRY / SOURCE_REF / PUSH / NO_CACHE / BUILD_ROOT
  LOCAL_BIN / LOCAL_BIN_DIR / PACKAGE_DIR_OVERRIDE / MIRROR
  CUBE_PROXY_BASE_IMAGE / OPENRESTY_BASE_IMAGE / CUBE_EGRESS_OPENRESTY_BASE_IMAGE
  CUBE_BUILDER_IMAGE
  CUBE_KERNEL_VMLINUX / CUBE_KERNEL_PVM_VMLINUX
  CUBE_GUEST_IMAGE_DIR / CUBE_GUEST_IMAGE_TAR
  KERNEL_BM_AMD64_RELEASE_TAG / KERNEL_BM_ARM64_RELEASE_TAG
  KERNEL_PVM_RELEASE_TAG / GUEST_IMAGE_RELEASE_TAG
    (empty = read deploy/release-assets.yaml; same pins as CI)

When no image names are given, all images are built. --local / LOCAL_BIN=1 is
kept for package-based overlays; currently no package image uses it.

cube-master / cubemastercli / cubelet / cube-shim are source-built like CI;
use SOURCE_REF="" to compile from the current worktree.

cube-kernel assembles pre-built vmlinux assets from CUBE_KERNEL_VMLINUX
(and optional CUBE_KERNEL_PVM_VMLINUX) or from the dedicated kernel-release-*
pins in deploy/release-assets.yaml (not IMAGE_TAG / GitHub latest).
BM is always required; PVM is required on amd64 and optional on arm64.

cube-guest assembles pre-built guest rootfs assets from CUBE_GUEST_IMAGE_DIR /
CUBE_GUEST_IMAGE_TAR or from the guest-image-* pin in deploy/release-assets.yaml.

Examples:
  SOURCE_REF="" IMAGE_TAG=dev $0 cube-master
  SOURCE_REF="" IMAGE_TAG=dev $0 cubemastercli
  SOURCE_REF="" IMAGE_TAG=dev $0 cubelet
  SOURCE_REF="" IMAGE_TAG=dev $0 cube-shim
  CUBE_KERNEL_VMLINUX=/path/vmlinux CUBE_KERNEL_PVM_VMLINUX=/path/vmlinux-pvm \\
    IMAGE_TAG=dev $0 cube-kernel
  IMAGE_TAG=v1.0.0-rc2 $0 cube-kernel
  CUBE_GUEST_IMAGE_DIR=/path/to/cube-image IMAGE_TAG=dev $0 cube-guest
  IMAGE_TAG=v1.0.0-rc2 $0 cube-guest
  SOURCE_REF="" IMAGE_TAG=dev $0 cube-api
  SOURCE_REF="" IMAGE_TAG=dev $0 cube-ops

Available images:
$(printf '  %s\n' "${ALL_IMAGES[@]}")
EOF
}

is_known_image() {
  local candidate="$1"
  local name
  for name in "${ALL_IMAGES[@]}"; do
    if [[ "${name}" == "${candidate}" ]]; then
      return 0
    fi
  done
  return 1
}

parse_args() {
  local arg
  while [[ $# -gt 0 ]]; do
    arg="$1"
    shift
    case "${arg}" in
      -h|--help)
        usage
        exit 0
        ;;
      --local)
        LOCAL_BIN=1
        ;;
      --)
        while [[ $# -gt 0 ]]; do
          SELECTED_IMAGES+=("$1")
          shift
        done
        ;;
      -*)
        fail "unknown option: ${arg} (try --help)"
        ;;
      *)
        SELECTED_IMAGES+=("${arg}")
        ;;
    esac
  done

  if [[ ${#SELECTED_IMAGES[@]} -eq 0 ]]; then
    SELECTED_IMAGES=("${ALL_IMAGES[@]}")
  else
    local name
    for name in "${SELECTED_IMAGES[@]}"; do
      is_known_image "${name}" || fail "unknown image '${name}'. Valid: ${ALL_IMAGES[*]}"
    done
  fi
}

should_build() {
  local candidate="$1"
  local name
  for name in "${SELECTED_IMAGES[@]}"; do
    if [[ "${name}" == "${candidate}" ]]; then
      return 0
    fi
  done
  return 1
}

selection_needs_package() {
  local name
  for name in "${PACKAGE_IMAGES[@]}"; do
    should_build "${name}" && return 0
  done
  return 1
}

selection_needs_source() {
  local name
  for name in "${SOURCE_IMAGES[@]}"; do
    should_build "${name}" && return 0
  done
  return 1
}

record_built() {
  BUILT_IMAGES+=("$1")
}

validate_download() {
  local out="$1"
  local validator="${2:-file}"
  local expected_sha="${3:-}"
  case "${validator}" in
    tar.gz)
      tar -tzf "${out}" >/dev/null || return 1
      ;;
    file)
      [[ -s "${out}" ]] || return 1
      ;;
    *)
      fail "unknown download validator: ${validator}"
      ;;
  esac
  if [[ -n "${expected_sha}" ]]; then
    local actual_sha
    actual_sha="$(sha256sum "${out}" | awk '{print $1}')"
    if [[ "${actual_sha}" != "${expected_sha}" ]]; then
      log "sha256 mismatch on ${out}: expected ${expected_sha} got ${actual_sha}"
      return 1
    fi
  fi
  return 0
}

download_file() {
  local url="$1"
  local out="$2"
  local validator="${3:-file}"
  local expected_sha="${4:-}"
  local attempt

  if [[ -f "${out}" ]]; then
    if validate_download "${out}" "${validator}" "${expected_sha}"; then
      log "reusing existing download: ${out}"
      return 0
    fi
    log "existing download is invalid, redownloading: ${out}"
    rm -f "${out}"
  fi

  mkdir -p "$(dirname "${out}")"
  for attempt in $(seq 1 "${DOWNLOAD_RETRIES}"); do
    log "downloading $(basename "${out}") attempt ${attempt}/${DOWNLOAD_RETRIES}: ${url}"
    local curl_extra_args=()
    # --retry-all-errors was introduced in curl 7.71. Enable only when
    # available AND we're not concerned about false-positive retries on 4xx.
    # In practice CubeSandbox artifacts are static: a 4xx from SourceForge
    # means the URL is wrong (typo, moved), not a transient issue, so keep
    # it opt-in via CURL_RETRY_ALL_ERRORS=1.
    if [[ "${CURL_RETRY_ALL_ERRORS:-0}" == "1" ]] \
       && curl --help all 2>/dev/null | grep -q -- '--retry-all-errors'; then
      curl_extra_args+=(--retry-all-errors)
    fi
    if curl \
      --fail \
      --location \
      --continue-at - \
      --retry 3 \
      "${curl_extra_args[@]}" \
      --retry-delay 5 \
      --connect-timeout "${DOWNLOAD_CONNECT_TIMEOUT}" \
      --show-error \
      --progress-bar \
      -o "${out}" \
      "${url}"; then
      if validate_download "${out}" "${validator}" "${expected_sha}"; then
        return 0
      fi
      log "downloaded file failed ${validator} validation: ${out}"
    fi
    if [[ "${attempt}" != "${DOWNLOAD_RETRIES}" ]]; then
      log "retrying download after 5 seconds"
      sleep 5
    fi
  done
  fail "failed to download valid file after ${DOWNLOAD_RETRIES} attempts: ${url}"
}

ensure_source_tree() {
  [[ "${SOURCE_READY}" == "1" ]] && return 0
  SOURCE_READY=1

  # When SOURCE_REF is set (default: ${VERSION}), export the CubeMaster / CubeAPI /
  # CubeOps / pkgs/cubedb / CubeProxy / CubeEgress / web /
  # deploy/one-click/webui trees at that ref into ${SOURCE_TREE_DIR} and point
  # REPO_ROOT there. This ensures cube-master, cubemastercli, cubelet, cube-api,
  # cube-ops, cube-proxy, cube-egress, cube-webui and
  # related contexts are compiled from the release-tag source, not from whatever
  # happens to be in the current worktree (which may be ahead of the tag).
  if [[ -z "${SOURCE_REF}" ]]; then
    REPO_ROOT="${WORKTREE_ROOT}"
    log "using current worktree source (SOURCE_REF empty)"
    return 0
  fi

  need git
  git -C "${WORKTREE_ROOT}" rev-parse --verify "${SOURCE_REF}^{commit}" >/dev/null 2>&1 \
    || fail "SOURCE_REF=${SOURCE_REF} is not a valid git ref in ${WORKTREE_ROOT}"
  SOURCE_REF_SHA="$(git -C "${WORKTREE_ROOT}" rev-parse "${SOURCE_REF}^{commit}")"
  SOURCE_TREE_STAMP="${SOURCE_TREE_DIR}/.exported-sha"
  # Probe cubelog only when a consumer image is selected. cube-api / cube-proxy /
  # cube-webui / cube-egress never export it, so a
  # SOURCE_REF that predates both pkgs/CubeLog and cubelog must still be able to
  # build those images (same reason CubeOps is gated below).
  CUBELOG_SRC=""
  CUBEDB_SRC=""
  BLOBSTORE_SRC=""
  if should_build cube-master || should_build cubemastercli \
     || should_build cubelet || should_build cube-ops \
     || should_build cube-templatecenter; then
    CUBELOG_SRC="$(cubelog_module_at_ref "${SOURCE_REF_SHA}")" \
      || fail "SOURCE_REF=${SOURCE_REF} has neither pkgs/CubeLog nor cubelog"
  fi
  if should_build cube-master || should_build cubemastercli \
     || should_build cube-ops || should_build cube-templatecenter; then
    CUBEDB_SRC="$(cubedb_module_at_ref "${SOURCE_REF_SHA}")" \
      || fail "SOURCE_REF=${SOURCE_REF} has neither pkgs/cubedb nor CubeDB"
  fi
  if should_build cube-master || should_build cubemastercli \
     || should_build cube-ops || should_build cube-templatecenter; then
    BLOBSTORE_SRC="$(blobstore_module_at_ref "${SOURCE_REF_SHA}" || true)"
  fi
  # CubeOps is post-v0.5.1; only export when building cube-ops so older release
  # tags still work for cube-api / cube-proxy / webui / etc. cube-master /
  # cubemastercli need ${CUBELOG_SRC} / ${CUBEDB_SRC} / Cubelet; cubemastercli also needs
  # CubeOps (the image bundles both cubemastercli and cubeopscli binaries).
  # cube-master also needs
  # deploy/scripts for volume-deps. cubelet needs Cubelet / CubeNet / ${CUBELOG_SRC} /
  # cubecow / deploy scripts + volume plugin examples.
  # cube-shim needs CubeShim / hypervisor / config-cube.toml + entrypoint.
  SOURCE_EXPORT_SET="CubeMaster CubeAPI CubeProxy CubeEgress web deploy/one-click/webui"
  if should_build cubestord; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} Cubestor deploy/one-click/cubestord deploy/one-click/scripts/common/cubestor_quota.sh"
  fi
  if should_build cube-master || should_build cubemastercli \
     || should_build cube-templatecenter; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} ${CUBELOG_SRC} ${CUBEDB_SRC} Cubelet"
  fi
  if should_build cube-templatecenter; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} CubeTemplateCenter"
  fi
  if [[ -n "${BLOBSTORE_SRC}" ]]; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} ${BLOBSTORE_SRC}"
  fi
  if should_build cubemastercli; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} CubeOps"
  fi
  if should_build cube-master; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} deploy/scripts examples/volume/cos examples/volume/s3"
  fi
  if should_build cube-volume-juicefs-controller; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} examples/volume/juicefs/controller"
  fi
  if should_build cubelet; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} Cubelet CubeNet ${CUBELOG_SRC} cubecow deploy/scripts deploy/kubernetes/images/scripts examples/volume/cos examples/volume/s3 examples/volume/juicefs"
  fi
  # Match the sibling modules copied by the selected Dockerfiles. Probe the
  # pinned ref, not the worktree: older releases predate some of these modules.
  local -a modules=()
  if should_build cube-master || should_build cubemastercli \
     || should_build cube-templatecenter || should_build cubelet \
     || should_build cube-volume-juicefs-controller; then
    modules+=(proto sandboxrestart snapshotmode kernelcmdline telemetry)
  fi
  if should_build cube-master || should_build cubemastercli \
     || should_build cube-templatecenter || should_build cube-ops; then
    modules+=(redisx)
  fi
  if should_build cubemastercli || should_build cubelet || should_build cube-ops; then
    modules+=(globalegress)
  fi
  local module
  for module in "${modules[@]}"; do
    if git -C "${WORKTREE_ROOT}" cat-file -e "${SOURCE_REF_SHA}:pkgs/${module}/go.mod" 2>/dev/null; then
      SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} pkgs/${module}"
    fi
  done
  if should_build cube-node-operator; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} deploy/kubernetes/operator"
  fi
  if should_build cube-shim; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} CubeShim hypervisor deploy/one-click/config-cube.toml deploy/kubernetes/images/scripts"
  fi
  if should_build cube-ops; then
    SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} CubeOps ${CUBELOG_SRC}"
    if ! should_build cube-master && ! should_build cubemastercli; then
      SOURCE_EXPORT_SET="${SOURCE_EXPORT_SET} ${CUBEDB_SRC}"
    fi
  fi
  if [[ ! -f "${SOURCE_TREE_STAMP}" ]] \
    || [[ "$(cat "${SOURCE_TREE_STAMP}")" != "${SOURCE_REF_SHA}"$'\n'"${SOURCE_EXPORT_SET}" ]]; then
    log "exporting source tree at ${SOURCE_REF} (${SOURCE_REF_SHA:0:12}) into ${SOURCE_TREE_DIR}"
    rm -rf "${SOURCE_TREE_DIR}"
    mkdir -p "${SOURCE_TREE_DIR}"
    for module in ${SOURCE_EXPORT_SET}; do
      git -C "${WORKTREE_ROOT}" archive --format=tar "${SOURCE_REF_SHA}" -- "${module}" \
        | tar -C "${SOURCE_TREE_DIR}" -x \
        || fail "failed to export ${module} at ${SOURCE_REF}"
    done
    printf '%s\n%s\n' "${SOURCE_REF_SHA}" "${SOURCE_EXPORT_SET}" > "${SOURCE_TREE_STAMP}"
  else
    log "reusing exported source tree at ${SOURCE_REF} (${SOURCE_REF_SHA:0:12})"
  fi
  REPO_ROOT="${SOURCE_TREE_DIR}"
}

ensure_package_dir() {
  [[ "${PACKAGE_READY}" == "1" ]] && return 0
  PACKAGE_READY=1

  if [[ -n "${PACKAGE_DIR_OVERRIDE:-}" ]]; then
    PACKAGE_DIR="${PACKAGE_DIR_OVERRIDE}"
    [[ -d "${PACKAGE_DIR}" ]] || fail "PACKAGE_DIR_OVERRIDE does not exist: ${PACKAGE_DIR}"
  else
    if [[ ! -f "${ONE_CLICK_TAR}" ]] || ! tar -tzf "${ONE_CLICK_TAR}" >/dev/null 2>&1; then
      log "downloading one-click release package: ${ONE_CLICK_URL}"
      download_file "${ONE_CLICK_URL}" "${ONE_CLICK_TAR}" tar.gz "${ONE_CLICK_SHA256}"
    fi
    if [[ ! -f "${SANDBOX_PACKAGE_TAR}" ]]; then
      log "extracting one-click release package"
      rm -rf "${EXTRACT_DIR}/${ONE_CLICK_DIRNAME}"
      tar -C "${EXTRACT_DIR}" -xzf "${ONE_CLICK_TAR}"
    fi
    if [[ ! -d "${PACKAGE_DIR}" ]]; then
      log "extracting sandbox-package"
      rm -rf "${PACKAGE_DIR}"
      mkdir -p "${BUILD_ROOT}"
      tar -C "${BUILD_ROOT}" -xzf "${SANDBOX_PACKAGE_TAR}"
    fi
  fi

  [[ -d "${PACKAGE_DIR}/CubeMaster" ]] || fail "invalid package dir: missing CubeMaster"
  [[ -d "${PACKAGE_DIR}/Cubelet" ]] || fail "invalid package dir: missing Cubelet"
  [[ -d "${PACKAGE_DIR}/CubeAPI" ]] || fail "invalid package dir: missing CubeAPI"
}

make_hint_for_bin() {
  case "$1" in
    cubelet|cubecli) printf 'make cubelet' ;;
    cubemaster|cubemastercli) printf 'make cubemaster' ;;
    cubeops) printf 'cd CubeOps && go build' ;;
    *) printf 'make <component>' ;;
  esac
}

# Copy a locally built binary into the docker context. No-op unless LOCAL_BIN=1.
# Does not mutate PACKAGE_DIR / PACKAGE_DIR_OVERRIDE.
overlay_local_bin() {
  local src_name="$1"
  local dest_path="$2"
  local required="${3:-1}"
  local src="${LOCAL_BIN_DIR}/${src_name}"

  [[ "${LOCAL_BIN}" == "1" ]] || return 0

  if [[ ! -x "${src}" ]]; then
    if [[ "${required}" == "1" ]]; then
      fail "missing local binary ${src}; run: $(make_hint_for_bin "${src_name}")"
    fi
    return 0
  fi
  mkdir -p "$(dirname "${dest_path}")"
  cp "${src}" "${dest_path}"
  chmod +x "${dest_path}"
  log "overlay local binary ${src} -> ${dest_path}"
}

overlay_local_bins_for_component() {
  local name="$1"
  local ctx="$2"
  local pkg_basename="$3"

  case "${name}" in
    *)
      :
      ;;
  esac
}

copy_scripts() {
  local ctx="$1"
  shift
  mkdir -p "${ctx}/scripts"
  for script in "$@"; do
    cp "${SCRIPT_DIR}/scripts/${script}" "${ctx}/scripts/${script}"
    chmod +x "${ctx}/scripts/${script}"
  done
}

prepare_context() {
  local name="$1"
  local ctx="${CONTEXT_DIR}/${name}"
  rm -rf "${ctx}"
  mkdir -p "${ctx}/package" "${ctx}/scripts" "${ctx}/artifacts"
  printf '%s\n' "${ctx}"
}

copy_cube_proxy_component_context() {
  local ctx="$1"
  local src="${REPO_ROOT}/CubeProxy"

  [[ -f "${src}/nginx.conf" ]] || fail "missing CubeProxy nginx.conf"
  [[ -d "${src}/conf/includes" ]] || fail "missing CubeProxy conf/includes"

  cp -a "${src}/lua" "${ctx}/lua"
  mkdir -p "${ctx}/conf"
  cp -a "${src}/conf/includes" "${ctx}/conf/includes"
  cp "${src}/nginx.conf" "${ctx}/nginx.conf"
  cp "${src}/rotate_nginx_log.sh" "${ctx}/rotate_nginx_log.sh"
  cp "${src}/root" "${ctx}/root"
  cp "${src}/start.sh" "${ctx}/start.sh"
}

build_cube_observability_image() {
  local src="${WORKTREE_ROOT}/CubeObservability"
  local dockerfile="${src}/Dockerfile"
  [[ -f "${dockerfile}" ]] || fail "missing CubeObservability Dockerfile: ${dockerfile}"
  [[ -d "${src}/grafana/dashboards" ]] || fail "missing CubeObservability dashboards: ${src}/grafana/dashboards"
  build_image cube-observability "${src}" "${dockerfile}"
  record_built cube-observability
}

# Same as .github/workflows/release-docker-images.yml for component "webui":
# context=., file=deploy/one-click/webui/Dockerfile, OPENRESTY_BASE_IMAGE + CUBE_*.
build_cube_webui_image() {
  local dockerfile="${REPO_ROOT}/deploy/one-click/webui/Dockerfile"
  local image="${REGISTRY}/cube-webui:${IMAGE_TAG}"
  local docker_args=(
    -f "${dockerfile}"
    -t "${image}"
    --build-arg "CUBE_VERSION=${IMAGE_TAG}"
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}"
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
    --build-arg "OPENRESTY_BASE_IMAGE=${OPENRESTY_BASE_IMAGE}"
    --build-arg "CUBE_PROXY_BASE_IMAGE=${CUBE_PROXY_BASE_IMAGE}"
  )
  [[ -f "${dockerfile}" ]] || fail "missing webui Dockerfile: ${dockerfile}"
  [[ -f "${REPO_ROOT}/web/package.json" ]] || fail "missing web/ frontend sources in ${REPO_ROOT}"
  if [[ "${NO_CACHE}" == "1" ]]; then
    docker_args=(--no-cache --pull "${docker_args[@]}")
  fi
  log "building ${image} from ${dockerfile} (context=${REPO_ROOT}, base=${OPENRESTY_BASE_IMAGE})"
  docker build "${docker_args[@]}" "${REPO_ROOT}"
  if [[ "${PUSH}" == "1" ]]; then
    log "pushing ${image}"
    docker push "${image}"
  fi
  record_built cube-webui
}

build_cube_proxy_image() {
  local ctx="$1"
  local dockerfile="${REPO_ROOT}/CubeProxy/Dockerfile"
  local image="${REGISTRY}/cube-proxy:${IMAGE_TAG}"
  local docker_args=(
    -f "${dockerfile}"
    -t "${image}"
    --build-arg "CUBE_PROXY_BASE_IMAGE=${CUBE_PROXY_BASE_IMAGE}"
  )
  if [[ "${NO_CACHE}" == "1" ]]; then
    docker_args=(--no-cache --pull "${docker_args[@]}")
  fi
  log "building ${image} from ${dockerfile} (base=${CUBE_PROXY_BASE_IMAGE})"
  docker build "${docker_args[@]}" "${ctx}"
  if [[ "${PUSH}" == "1" ]]; then
    log "pushing ${image}"
    docker push "${image}"
  fi
  record_built cube-proxy
}

build_image() {
  local name="$1"
  local ctx="$2"
  shift 2
  local dockerfile="${SCRIPT_DIR}/${name}/Dockerfile"
  if [[ $# -gt 0 && "$1" != --* ]]; then
    dockerfile="$1"
    shift
  fi
  local image="${REGISTRY}/${name}:${IMAGE_TAG}"
  local docker_args=(-f "${dockerfile}" -t "${image}" "$@")
  if [[ "${NO_CACHE}" == "1" ]]; then
    docker_args=(--no-cache --pull "${docker_args[@]}")
  fi
  log "building ${image} from ${dockerfile}"
  docker build "${docker_args[@]}" "${ctx}"
  if [[ "${PUSH}" == "1" ]]; then
    log "pushing ${image}"
    docker push "${image}"
  fi
}

# Same as .github/workflows/release-docker-images.yml for component "cube-api":
# context=CubeAPI, file=CubeAPI/Dockerfile, CUBE_VERSION / CUBE_COMMIT / CUBE_BUILD_TIME.
build_cube_api_image() {
  [[ -f "${REPO_ROOT}/CubeAPI/Dockerfile" ]] || fail "missing CubeAPI/Dockerfile in ${REPO_ROOT}"
  build_image cube-api "${REPO_ROOT}/CubeAPI" "${REPO_ROOT}/CubeAPI/Dockerfile" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cube-api
}

# JuiceFS volume controller: context=., file=examples/volume/juicefs/controller/Dockerfile.
# Derived from JUICEFS_IMAGE; the Go bridge is compiled in the builder stage.
build_cube_volume_juicefs_controller_image() {
  local dockerfile="${REPO_ROOT}/examples/volume/juicefs/controller/Dockerfile"
  [[ -f "${dockerfile}" ]] || fail "missing ${dockerfile}"
  [[ -f "${REPO_ROOT}/examples/volume/juicefs/controller/go.mod" ]] \
    || fail "missing JuiceFS controller go.mod in ${REPO_ROOT}"
  [[ -d "${REPO_ROOT}/pkgs/proto" ]] || fail "missing pkgs/proto module in ${REPO_ROOT}"
  build_image cube-volume-juicefs-controller "${REPO_ROOT}" "${dockerfile}" \
    --build-arg "JUICEFS_IMAGE=${JUICEFS_IMAGE}"
  record_built cube-volume-juicefs-controller
}

# Same as .github/workflows/release-docker-images.yml for component "cube-master":
# context=., file=CubeMaster/docker/Dockerfile, CUBE_VERSION / CUBE_COMMIT / CUBE_BUILD_TIME.
build_cube_master_image() {
  [[ -f "${REPO_ROOT}/CubeMaster/docker/Dockerfile" ]] || fail "missing CubeMaster/docker/Dockerfile in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/CubeMaster/go.mod" ]] || fail "missing CubeMaster go.mod in ${REPO_ROOT}"
  require_cubelog_module
  require_cubedb_module
  require_blobstore_module
  [[ -d "${REPO_ROOT}/Cubelet" ]] || fail "missing Cubelet sibling module in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/deploy/scripts/docker-install-volume-deps.sh" ]] \
    || fail "missing deploy/scripts/docker-install-volume-deps.sh in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/cos/binary/cube-volume-cos.sh" ]] \
    || fail "missing examples/volume/cos/binary/cube-volume-cos.sh in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/s3/go.mod" ]] \
    || fail "missing examples/volume/s3 Go module in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/s3/cmd/cube-volume-s3/main.go" ]] \
    || fail "missing examples/volume/s3/cmd/cube-volume-s3/main.go in ${REPO_ROOT}"
  build_image cube-master "${REPO_ROOT}" "${REPO_ROOT}/CubeMaster/docker/Dockerfile" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cube-master
}

# Same as .github/workflows/release-docker-images.yml for component
# "cube-templatecenter": context=., file=CubeTemplateCenter/docker/Dockerfile.
# TC reuses CubeMaster packages, so it needs the same local replace modules.
build_cube_templatecenter_image() {
  [[ -f "${REPO_ROOT}/CubeTemplateCenter/docker/Dockerfile" ]] \
    || fail "missing CubeTemplateCenter/docker/Dockerfile in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/CubeTemplateCenter/go.mod" ]] || fail "missing CubeTemplateCenter go.mod in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/CubeMaster/go.mod" ]] || fail "missing CubeMaster go.mod in ${REPO_ROOT}"
  require_cubelog_module
  require_cubedb_module
  require_blobstore_module
  [[ -d "${REPO_ROOT}/pkgs/proto" ]] || fail "missing pkgs/proto sibling module in ${REPO_ROOT}"
  [[ -d "${REPO_ROOT}/Cubelet" ]] || fail "missing Cubelet sibling module in ${REPO_ROOT}"
  build_image cube-templatecenter "${REPO_ROOT}" "${REPO_ROOT}/CubeTemplateCenter/docker/Dockerfile" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cube-templatecenter
}

# Same as .github/workflows/release-docker-images.yml for component "cubemastercli":
# context=., file=CubeMaster/docker/Dockerfile.cubemastercli, CUBE_* build-args.
# The image bundles both cubemastercli (CubeMaster) and cubeopscli (CubeOps).
build_cubemastercli_image() {
  [[ -f "${REPO_ROOT}/CubeMaster/docker/Dockerfile.cubemastercli" ]] \
    || fail "missing CubeMaster/docker/Dockerfile.cubemastercli in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/CubeMaster/go.mod" ]] || fail "missing CubeMaster go.mod in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/CubeOps/go.mod" ]] || fail "missing CubeOps go.mod in ${REPO_ROOT}"
  require_cubelog_module
  require_cubedb_module
  require_blobstore_module
  [[ -d "${REPO_ROOT}/Cubelet" ]] || fail "missing Cubelet sibling module in ${REPO_ROOT}"
  build_image cubemastercli "${REPO_ROOT}" "${REPO_ROOT}/CubeMaster/docker/Dockerfile.cubemastercli" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cubemastercli
}

# Same as .github/workflows/release-docker-images.yml for component "cubelet":
# context=., file=Cubelet/Dockerfile (CGO + cubecow via CUBE_BUILDER_IMAGE).
build_cubelet_image() {
  [[ -f "${REPO_ROOT}/Cubelet/Dockerfile" ]] || fail "missing Cubelet/Dockerfile in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/Cubelet/go.mod" ]] || fail "missing Cubelet go.mod in ${REPO_ROOT}"
  [[ -d "${REPO_ROOT}/CubeNet" ]] || fail "missing CubeNet tree in ${REPO_ROOT}"
  require_cubelog_module
  [[ -d "${REPO_ROOT}/cubecow" ]] || fail "missing cubecow tree in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/deploy/scripts/docker-install-volume-deps.sh" ]] \
    || fail "missing deploy/scripts/docker-install-volume-deps.sh in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/deploy/kubernetes/images/scripts/component-entrypoint.sh" ]] \
    || fail "missing component-entrypoint.sh in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/cos/binary/cube-volume-cos.sh" ]] \
    || fail "missing examples/volume/cos/binary/cube-volume-cos.sh in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/s3/go.mod" ]] \
    || fail "missing examples/volume/s3 Go module in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/s3/cmd/cube-volume-s3/main.go" ]] \
    || fail "missing examples/volume/s3/cmd/cube-volume-s3/main.go in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/juicefs/cube-volume-juicefs.sh" ]] \
    || fail "missing examples/volume/juicefs/cube-volume-juicefs.sh in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/juicefs/volume-juicefs.conf.example" ]] \
    || fail "missing examples/volume/juicefs/volume-juicefs.conf.example in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/examples/volume/juicefs/LICENSE.juicefs" ]] \
    || fail "missing examples/volume/juicefs/LICENSE.juicefs in ${REPO_ROOT}"
  build_image cubelet "${REPO_ROOT}" "${REPO_ROOT}/Cubelet/Dockerfile" \
    --build-arg "CUBE_BUILDER_IMAGE=${CUBE_BUILDER_IMAGE}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cubelet
}

# Same as .github/workflows/release-docker-images.yml for component "cube-shim":
# context=., file=CubeShim/Dockerfile (cargo via CUBE_BUILDER_IMAGE).
build_cube_shim_image() {
  [[ -f "${REPO_ROOT}/CubeShim/Dockerfile" ]] || fail "missing CubeShim/Dockerfile in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/CubeShim/Cargo.toml" ]] || fail "missing CubeShim Cargo.toml in ${REPO_ROOT}"
  [[ -d "${REPO_ROOT}/hypervisor" ]] || fail "missing hypervisor tree in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/deploy/one-click/config-cube.toml" ]] \
    || fail "missing deploy/one-click/config-cube.toml in ${REPO_ROOT}"
  [[ -f "${REPO_ROOT}/deploy/kubernetes/images/scripts/component-entrypoint.sh" ]] \
    || fail "missing component-entrypoint.sh in ${REPO_ROOT}"
  build_image cube-shim "${REPO_ROOT}" "${REPO_ROOT}/CubeShim/Dockerfile" \
    --build-arg "CUBE_BUILDER_IMAGE=${CUBE_BUILDER_IMAGE}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cube-shim
}

# Same as .github/workflows/release-docker-images.yml for component "cube-ops":
# context=., file=CubeOps/Dockerfile (needs local replace modules via
# Dockerfile.dockerignore).
build_cube_ops_image() {
  [[ -f "${REPO_ROOT}/CubeOps/go.mod" ]] || fail "missing CubeOps go.mod in ${REPO_ROOT}"
  require_cubedb_module
  require_cubelog_module
  require_blobstore_module
  build_image cube-ops "${REPO_ROOT}" "${REPO_ROOT}/CubeOps/Dockerfile"
  record_built cube-ops
}

# Same as cube-ops: context=repo root, file=OpsAgent/Dockerfile (sibling
# pkgs/CubeLog via the Dockerfile.dockerignore allowlist).
build_cube_ops_agent_image() {
  [[ -f "${REPO_ROOT}/OpsAgent/go.mod" ]] || fail "missing OpsAgent go.mod in ${REPO_ROOT}"
  require_cubelog_module
  build_image cube-ops-agent "${REPO_ROOT}" "${REPO_ROOT}/OpsAgent/Dockerfile"
  record_built cube-ops-agent
}

build_cube_egress_openresty_base_image() {
  local image="cube-egress/openresty:1.29.2.5-tproxy"
  local docker_args=(
    -f "${REPO_ROOT}/CubeEgress/openresty/Dockerfile"
    -t "${image}"
    -t "${CUBE_EGRESS_OPENRESTY_BASE_IMAGE}"
  )
  if [[ "${NO_CACHE}" == "1" ]]; then
    docker_args=(--no-cache --pull "${docker_args[@]}")
  fi
  log "building ${image} from ${REPO_ROOT}/CubeEgress/openresty/Dockerfile"
  log "tagging ${image} as ${CUBE_EGRESS_OPENRESTY_BASE_IMAGE} for CubeEgress/Dockerfile"
  docker build "${docker_args[@]}" "${REPO_ROOT}/CubeEgress/openresty"
}

build_cube_egress_image() {
  local image="${REGISTRY}/cube-egress:${IMAGE_TAG}"
  local docker_args=(
    -f "${REPO_ROOT}/CubeEgress/Dockerfile"
    -t "${image}"
    --build-arg "CUBE_VERSION=${IMAGE_TAG}"
    --build-arg "CUBE_COMMIT=$(git -C "${REPO_ROOT}" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
    --build-arg "CUBE_BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  )
  if [[ "${NO_CACHE}" == "1" ]]; then
    # Do not add --pull here: CubeEgress/Dockerfile uses a fixed FROM name.
    # build_cube_egress_openresty_base_image tags the locally built base with
    # that exact name so the egress image remains reproducible.
    docker_args=(--no-cache "${docker_args[@]}")
  fi
  log "building ${image} from ${REPO_ROOT}/CubeEgress/Dockerfile"
  docker build "${docker_args[@]}" "${REPO_ROOT}/CubeEgress"
  if [[ "${PUSH}" == "1" ]]; then
    log "pushing ${image}"
    docker push "${image}"
  fi
  record_built cube-egress
}

build_cube_node_from_base_image() {
  local ctx
  local dockerfile

  [[ -n "${CUBE_NODE_BASE_IMAGE}" ]] || fail "CUBE_NODE_BASE_IMAGE is required"
  ctx="$(prepare_context cube-node)"
  copy_scripts "${ctx}" cube-node-entrypoint.sh stage-toolbox.sh
  dockerfile="${ctx}/Dockerfile.rebase"

  cat > "${dockerfile}" <<EOF
FROM ${CUBE_NODE_BASE_IMAGE}

COPY scripts/cube-node-entrypoint.sh /usr/local/bin/cube-node-entrypoint.sh
COPY scripts/stage-toolbox.sh /usr/local/bin/stage-toolbox.sh

RUN chmod +x /usr/local/bin/cube-node-entrypoint.sh /usr/local/bin/stage-toolbox.sh

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/cube-node-entrypoint.sh"]
EOF

  build_image cube-node "${ctx}" "${dockerfile}"
}

# Same as .github/workflows/release-docker-images.yml for component "cubestord":
# context=., file=deploy/one-click/cubestord/Dockerfile, CUBE_VERSION / CUBE_COMMIT / CUBE_BUILD_TIME.
build_cubestord_image() {
  local dockerfile="${REPO_ROOT}/deploy/one-click/cubestord/Dockerfile"
  [[ -f "${dockerfile}" ]] \
    || fail "missing deploy/one-click/cubestord/Dockerfile"
  [[ -d "${REPO_ROOT}/Cubestor" ]] || fail "missing Cubestor tree in ${REPO_ROOT}"
  build_image cubestord "${REPO_ROOT}" "${dockerfile}" \
    --build-arg "CUBE_BUILDER_IMAGE=${CUBE_BUILDER_IMAGE}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_COMMIT=${CUBE_COMMIT}" \
    --build-arg "CUBE_BUILD_TIME=${CUBE_BUILD_TIME}"
  record_built cubestord
}

copy_cube_egress_net_context() {
  local ctx="$1"
  local init_script="${REPO_ROOT}/CubeEgress/scripts/cube-egress-iptables-init.sh"

  [[ -f "${init_script}" ]] || fail "missing CubeEgress network init script: ${init_script}"
  cp "${init_script}" "${ctx}/scripts/cube-egress-iptables-init.sh"
  cp "${SCRIPT_DIR}/scripts/cube-egress-net-entrypoint.sh" "${ctx}/scripts/cube-egress-net-entrypoint.sh"
  chmod +x \
    "${ctx}/scripts/cube-egress-iptables-init.sh" \
    "${ctx}/scripts/cube-egress-net-entrypoint.sh"
}

# Big Pod REV3: per-component images (no monolithic cube-node).
build_component_image() {
  local name="$1"
  local pkg_dir="$2"
  local ctx
  local pkg_basename
  [[ -d "${PACKAGE_DIR}/${pkg_dir}" ]] || fail "invalid sandbox-package: missing ${pkg_dir} for ${name}"
  pkg_basename="$(basename "${pkg_dir}")"
  ctx="$(prepare_context "${name}")"
  copy_scripts "${ctx}" component-entrypoint.sh
  mkdir -p "${ctx}/package"
  cp -a "${PACKAGE_DIR}/${pkg_dir}" "${ctx}/package/${pkg_basename}"
  overlay_local_bins_for_component "${name}" "${ctx}" "${pkg_basename}"
  build_image "${name}" "${ctx}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}"
  record_built "${name}"
}

# Heavy assets (guest vmlinux / guest rootfs / PVM host packages) are pinned in
# deploy/release-assets.yaml — the same source CI reads. IMAGE_TAG is only the
# output image tag and is not a Release that holds those binaries.
load_release_asset_pins() {
  if [[ -n "${KERNEL_BM_AMD64_RELEASE_TAG:-}" \
     && -n "${KERNEL_BM_ARM64_RELEASE_TAG:-}" \
     && -n "${KERNEL_PVM_RELEASE_TAG:-}" \
     && -n "${GUEST_IMAGE_RELEASE_TAG:-}" ]]; then
    return 0
  fi
  local reader="${WORKTREE_ROOT}/scripts/read-release-assets.sh"
  [[ -f "${reader}" ]] || fail "missing ${reader}"
  log "loading heavy-asset pins from deploy/release-assets.yaml"
  eval "$("${reader}")"
  [[ -n "${KERNEL_BM_AMD64_RELEASE_TAG:-}" ]] \
    || fail "KERNEL_BM_AMD64_RELEASE_TAG empty after reading pins"
  [[ -n "${KERNEL_BM_ARM64_RELEASE_TAG:-}" ]] \
    || fail "KERNEL_BM_ARM64_RELEASE_TAG empty after reading pins"
  [[ -n "${KERNEL_PVM_RELEASE_TAG:-}" ]] \
    || fail "KERNEL_PVM_RELEASE_TAG empty after reading pins"
  [[ -n "${GUEST_IMAGE_RELEASE_TAG:-}" ]] \
    || fail "GUEST_IMAGE_RELEASE_TAG empty after reading pins"
}

kernel_bm_release_tag() {
  local arch="$1"
  case "${arch}" in
    amd64) printf '%s\n' "${KERNEL_BM_AMD64_RELEASE_TAG}" ;;
    arm64) printf '%s\n' "${KERNEL_BM_ARM64_RELEASE_TAG}" ;;
    *) fail "unsupported arch for kernel BM pin: ${arch}" ;;
  esac
}

derive_pvm_rpm_url() {
  local core_url="$1"
  local package_name="$2"
  [[ "${core_url}" == *kernel-core-* ]] || return 1
  printf '%s%s-%s\n' "${core_url%%kernel-core-*}" "${package_name}" "${core_url##*kernel-core-}"
}

derive_pvm_rpm_artifact() {
  local core_artifact="$1"
  local package_name="$2"
  [[ "${core_artifact}" == kernel-core-* ]] || return 1
  printf '%s-%s\n' "${package_name}" "${core_artifact#kernel-core-}"
}

fill_pvm_host_package_urls() {
  local pvm_base custom_core_url=0
  load_release_asset_pins
  pvm_base="$(release_download_base_for_tag "${KERNEL_PVM_RELEASE_TAG}")"
  [[ -n "${PVM_KERNEL_RPM_URL}" ]] && custom_core_url=1
  PVM_KERNEL_RPM_URL="${PVM_KERNEL_RPM_URL:-${pvm_base}/${PVM_KERNEL_RPM_ARTIFACT}}"
  PVM_KERNEL_DEB_URL="${PVM_KERNEL_DEB_URL:-${pvm_base}/${PVM_KERNEL_DEB_ARTIFACT}}"
  local meta_artifact modules_artifact devel_artifact headers_artifact
  meta_artifact="${PVM_KERNEL_META_RPM_ARTIFACT:-$(derive_pvm_rpm_artifact "${PVM_KERNEL_RPM_ARTIFACT}" kernel || true)}"
  modules_artifact="${PVM_KERNEL_MODULES_RPM_ARTIFACT:-$(derive_pvm_rpm_artifact "${PVM_KERNEL_RPM_ARTIFACT}" kernel-modules || true)}"
  devel_artifact="${PVM_KERNEL_DEVEL_RPM_ARTIFACT:-$(derive_pvm_rpm_artifact "${PVM_KERNEL_RPM_ARTIFACT}" kernel-devel || true)}"
  headers_artifact="${PVM_KERNEL_HEADERS_RPM_ARTIFACT:-$(derive_pvm_rpm_artifact "${PVM_KERNEL_RPM_ARTIFACT}" kernel-headers || true)}"
  if [[ "${custom_core_url}" == "1" ]]; then
    PVM_KERNEL_META_RPM_URL="${PVM_KERNEL_META_RPM_URL:-$(derive_pvm_rpm_url "${PVM_KERNEL_RPM_URL}" kernel || true)}"
    PVM_KERNEL_MODULES_RPM_URL="${PVM_KERNEL_MODULES_RPM_URL:-$(derive_pvm_rpm_url "${PVM_KERNEL_RPM_URL}" kernel-modules || true)}"
    PVM_KERNEL_DEVEL_RPM_URL="${PVM_KERNEL_DEVEL_RPM_URL:-$(derive_pvm_rpm_url "${PVM_KERNEL_RPM_URL}" kernel-devel || true)}"
    PVM_KERNEL_HEADERS_RPM_URL="${PVM_KERNEL_HEADERS_RPM_URL:-$(derive_pvm_rpm_url "${PVM_KERNEL_RPM_URL}" kernel-headers || true)}"
  else
    PVM_KERNEL_META_RPM_URL="${PVM_KERNEL_META_RPM_URL:-${pvm_base}/${meta_artifact}}"
    PVM_KERNEL_MODULES_RPM_URL="${PVM_KERNEL_MODULES_RPM_URL:-${pvm_base}/${modules_artifact}}"
    PVM_KERNEL_DEVEL_RPM_URL="${PVM_KERNEL_DEVEL_RPM_URL:-${pvm_base}/${devel_artifact}}"
    PVM_KERNEL_HEADERS_RPM_URL="${PVM_KERNEL_HEADERS_RPM_URL:-${pvm_base}/${headers_artifact}}"
  fi
  [[ -n "${PVM_KERNEL_META_RPM_URL}" && -n "${PVM_KERNEL_MODULES_RPM_URL}" \
    && -n "${PVM_KERNEL_DEVEL_RPM_URL}" && -n "${PVM_KERNEL_HEADERS_RPM_URL}" ]] \
    || fail "PVM_KERNEL_RPM_URL must name a kernel-core RPM, or all companion RPM URLs must be set"
  PVM_KERNEL_RPM="${DOWNLOAD_DIR}/$(basename "${PVM_KERNEL_RPM_URL}")"
  PVM_KERNEL_META_RPM="${DOWNLOAD_DIR}/$(basename "${PVM_KERNEL_META_RPM_URL}")"
  PVM_KERNEL_MODULES_RPM="${DOWNLOAD_DIR}/$(basename "${PVM_KERNEL_MODULES_RPM_URL}")"
  PVM_KERNEL_DEVEL_RPM="${DOWNLOAD_DIR}/$(basename "${PVM_KERNEL_DEVEL_RPM_URL}")"
  PVM_KERNEL_HEADERS_RPM="${DOWNLOAD_DIR}/$(basename "${PVM_KERNEL_HEADERS_RPM_URL}")"
  PVM_KERNEL_DEB="${DOWNLOAD_DIR}/$(basename "${PVM_KERNEL_DEB_URL}")"
  log "PVM host packages from dedicated Release ${KERNEL_PVM_RELEASE_TAG}"
}

release_download_base_for_tag() {
  local tag="$1"
  case "${MIRROR}" in
    cn|CN|cnb|CNB)
      printf 'https://cnb.cool/CubeSandbox/CubeSandbox/-/releases/download/%s\n' "${tag}"
      ;;
    *)
      printf 'https://github.com/TencentCloud/CubeSandbox/releases/download/%s\n' "${tag}"
      ;;
  esac
}

# Assemble cube-kernel from pre-built vmlinux artifacts.
# BM is always required. PVM is required on amd64, optional on arm64 (no PVM guest).
# Priority: CUBE_KERNEL_VMLINUX (+ optional CUBE_KERNEL_PVM_VMLINUX), else the
# dedicated kernel-release-* pins in deploy/release-assets.yaml (BM and PVM
# may be different Releases).
build_cube_kernel_image() {
  local arch="${ONE_CLICK_ARCH:-amd64}"
  local bm_src="${CUBE_KERNEL_VMLINUX:-}"
  local pvm_src="${CUBE_KERNEL_PVM_VMLINUX:-}"
  local dl_dir="${BUILD_ROOT}/downloads/kernel-artifacts"
  local ctx
  local bm_url pvm_url
  local pvm_required=0
  local bm_tag pvm_tag
  local bm_version pvm_version

  case "${arch}" in
    amd64) pvm_required=1 ;;
    arm64) pvm_required=0 ;;
    *) fail "unsupported ONE_CLICK_ARCH for cube-kernel: ${arch} (use amd64 or arm64)" ;;
  esac

  if [[ -n "${bm_src}" || -n "${pvm_src}" ]]; then
    [[ -n "${bm_src}" ]] || fail "cube-kernel requires CUBE_KERNEL_VMLINUX"
    [[ -f "${bm_src}" ]] || fail "CUBE_KERNEL_VMLINUX not found: ${bm_src}"
    if [[ -n "${pvm_src}" ]]; then
      [[ -f "${pvm_src}" ]] || fail "CUBE_KERNEL_PVM_VMLINUX not found: ${pvm_src}"
    elif [[ "${pvm_required}" == "1" ]]; then
      fail "cube-kernel on ${arch} requires CUBE_KERNEL_PVM_VMLINUX (PVM guest kernel)"
    fi
    bm_version="${IMAGE_TAG}"
    pvm_version="${IMAGE_TAG}"
  else
    load_release_asset_pins
    bm_tag="$(kernel_bm_release_tag "${arch}")"
    pvm_tag="${KERNEL_PVM_RELEASE_TAG}"
    bm_version="${bm_tag}"
    pvm_version="${pvm_tag}"
    mkdir -p "${dl_dir}"
    bm_url="$(release_download_base_for_tag "${bm_tag}")/vmlinux-${arch}"
    pvm_url="$(release_download_base_for_tag "${pvm_tag}")/vmlinux-pvm-${arch}"
    bm_src="${dl_dir}/${bm_tag}-vmlinux-${arch}"
    pvm_src="${dl_dir}/${pvm_tag}-vmlinux-pvm-${arch}"
    log "downloading cube-kernel BM vmlinux from ${bm_url} (pin ${bm_tag})"
    download_file "${bm_url}" "${bm_src}" file
    if [[ "${pvm_required}" == "1" ]]; then
      log "downloading cube-kernel PVM vmlinux from ${pvm_url} (pin ${pvm_tag})"
      download_file "${pvm_url}" "${pvm_src}" file
    elif download_file "${pvm_url}" "${pvm_src}" file; then
      log "downloaded optional cube-kernel PVM vmlinux from ${pvm_url}"
    else
      log "no vmlinux-pvm-${arch} on pin ${pvm_tag}; building BM-only cube-kernel for ${arch}"
      pvm_src=""
    fi
  fi

  ctx="$(prepare_context cube-kernel)"
  mkdir -p "${ctx}/artifacts"
  copy_scripts "${ctx}" component-entrypoint.sh
  install -m 0644 "${bm_src}" "${ctx}/artifacts/vmlinux-bm"
  if [[ -n "${pvm_src}" ]]; then
    install -m 0644 "${pvm_src}" "${ctx}/artifacts/vmlinux-pvm"
  fi
  build_image cube-kernel "${ctx}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}" \
    --build-arg "CUBE_KERNEL_BM_VERSION=${CUBE_KERNEL_BM_VERSION:-${bm_version}}" \
    --build-arg "CUBE_KERNEL_PVM_VERSION=${CUBE_KERNEL_PVM_VERSION:-${pvm_version}}"
  record_built cube-kernel
}

# Assemble cube-guest from pre-built guest rootfs artifacts.
# Priority: CUBE_GUEST_IMAGE_DIR (directory with the three files),
# CUBE_GUEST_IMAGE_TAR (tar.gz of those files), else the guest-image-* pin
# in deploy/release-assets.yaml.
build_cube_guest_image() {
  local arch="${ONE_CLICK_ARCH:-amd64}"
  local guest_dir="${CUBE_GUEST_IMAGE_DIR:-}"
  local guest_tar="${CUBE_GUEST_IMAGE_TAR:-}"
  local dl_dir="${BUILD_ROOT}/downloads/guest-artifacts"
  local ctx stage_dir
  local guest_tag guest_base guest_url

  stage_dir="${BUILD_ROOT}/guest-image-stage"
  rm -rf "${stage_dir}"
  mkdir -p "${stage_dir}"

  if [[ -n "${guest_dir}" ]]; then
    [[ -d "${guest_dir}" ]] || fail "CUBE_GUEST_IMAGE_DIR not found: ${guest_dir}"
    cp -a "${guest_dir}/." "${stage_dir}/"
  elif [[ -n "${guest_tar}" ]]; then
    [[ -f "${guest_tar}" ]] || fail "CUBE_GUEST_IMAGE_TAR not found: ${guest_tar}"
    tar -xzf "${guest_tar}" -C "${stage_dir}"
  else
    load_release_asset_pins
    guest_tag="${GUEST_IMAGE_RELEASE_TAG}"
    guest_base="$(release_download_base_for_tag "${guest_tag}")"
    mkdir -p "${dl_dir}"
    guest_url="${guest_base}/cube-guest-image-${arch}.tar.gz"
    guest_tar="${dl_dir}/${guest_tag}-cube-guest-image-${arch}.tar.gz"
    log "downloading cube-guest rootfs from ${guest_url} (pin ${guest_tag})"
    download_file "${guest_url}" "${guest_tar}" tar.gz
    tar -xzf "${guest_tar}" -C "${stage_dir}"
  fi

  [[ -f "${stage_dir}/cube-guest-image-cpu.img" ]] \
    || fail "guest artifacts missing cube-guest-image-cpu.img"
  [[ -f "${stage_dir}/version" ]] || fail "guest artifacts missing version"
  # agent-version is legacy (agent baked into guest image). New layout uses
  # independent cube-agent/version next to cube-agent.ext4; tolerate absence.
  if [[ ! -f "${stage_dir}/agent-version" ]]; then
    log "guest artifacts have no agent-version (expected with independent cube-agent.ext4)"
  fi

  ctx="$(prepare_context cube-guest)"
  mkdir -p "${ctx}/package/cube-image"
  copy_scripts "${ctx}" component-entrypoint.sh
  cp -a "${stage_dir}/." "${ctx}/package/cube-image/"
  build_image cube-guest "${ctx}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}"
  record_built cube-guest
}

# Assemble cube-agent from pre-built cube-agent.ext4 artifacts.
build_cube_agent_image() {
  local arch="${ONE_CLICK_ARCH:-amd64}"
  local agent_dir="${CUBE_AGENT_IMAGE_DIR:-}"
  local agent_tar="${CUBE_AGENT_IMAGE_TAR:-}"
  local dl_dir="${BUILD_ROOT}/downloads/agent-artifacts"
  local ctx stage_dir
  local agent_tag agent_base agent_url

  stage_dir="${BUILD_ROOT}/agent-image-stage"
  rm -rf "${stage_dir}"
  mkdir -p "${stage_dir}"

  if [[ -n "${agent_dir}" ]]; then
    [[ -d "${agent_dir}" ]] || fail "CUBE_AGENT_IMAGE_DIR not found: ${agent_dir}"
    cp -a "${agent_dir}/." "${stage_dir}/"
  elif [[ -n "${agent_tar}" ]]; then
    [[ -f "${agent_tar}" ]] || fail "CUBE_AGENT_IMAGE_TAR not found: ${agent_tar}"
    tar -xzf "${agent_tar}" -C "${stage_dir}"
  else
    # cube-agent is a product-release asset (v*), not in release-assets.yaml.
    agent_tag="${VERSION}"
    agent_base="$(release_download_base_for_tag "${agent_tag}")"
    mkdir -p "${dl_dir}"
    agent_url="${agent_base}/cube-agent-${arch}.tar.gz"
    agent_tar="${dl_dir}/${agent_tag}-cube-agent-${arch}.tar.gz"
    log "downloading cube-agent artifacts from ${agent_url} (product ${agent_tag})"
    download_file "${agent_url}" "${agent_tar}" tar.gz
    tar -xzf "${agent_tar}" -C "${stage_dir}"
  fi

  [[ -f "${stage_dir}/cube-agent.ext4" ]] \
    || fail "agent artifacts missing cube-agent.ext4"
  [[ -f "${stage_dir}/version" ]] || fail "agent artifacts missing version"

  ctx="$(prepare_context cube-agent)"
  mkdir -p "${ctx}/package/cube-agent"
  copy_scripts "${ctx}" component-entrypoint.sh
  cp -a "${stage_dir}/." "${ctx}/package/cube-agent/"
  build_image cube-agent "${ctx}" \
    --build-arg "CUBE_VERSION=${IMAGE_TAG}"
  record_built cube-agent
}

run_selected_builds() {
  local ctx

  if should_build cube-master; then
    ensure_source_tree
    build_cube_master_image
  fi

  if should_build cube-templatecenter; then
    ensure_source_tree
    build_cube_templatecenter_image
  fi

  if should_build cube-api; then
    ensure_source_tree
    build_cube_api_image
  fi

  if should_build cube-ops; then
    ensure_source_tree
    build_cube_ops_image
  fi

  if should_build cube-ops-agent; then
    ensure_source_tree
    build_cube_ops_agent_image
  fi

  if should_build cubemastercli; then
    ensure_source_tree
    build_cubemastercli_image
  fi

  if should_build cube-proxy; then
    ensure_source_tree
    ctx="$(prepare_context cube-proxy)"
    copy_cube_proxy_component_context "${ctx}"
    build_cube_proxy_image "${ctx}"
  fi

  if should_build cube-egress; then
    ensure_source_tree
    build_cube_egress_openresty_base_image
    build_cube_egress_image
  fi

  if should_build cube-egress-net; then
    ensure_source_tree
    ctx="$(prepare_context cube-egress-net)"
    copy_cube_egress_net_context "${ctx}"
    build_image cube-egress-net "${ctx}"
    record_built cube-egress-net
  fi

  if should_build cubestord; then
    ensure_source_tree
    build_cubestord_image
  fi

  if should_build cube-webui; then
    ensure_source_tree
    build_cube_webui_image
  fi

  if should_build cube-volume-juicefs-controller; then
    ensure_source_tree
    build_cube_volume_juicefs_controller_image
  fi

  if should_build cube-observability; then
    build_cube_observability_image
  fi

  if should_build cubelet; then
    ensure_source_tree
    build_cubelet_image
  fi
  if should_build cube-node-operator; then
    ensure_source_tree
    build_image cube-node-operator "${REPO_ROOT}/deploy/kubernetes/operator" \
      "${REPO_ROOT}/deploy/kubernetes/operator/Dockerfile" --build-arg "CUBE_BUILDER_IMAGE=${CUBE_BUILDER_IMAGE}"
    record_built cube-node-operator
  fi
  if should_build cube-shim; then
    ensure_source_tree
    build_cube_shim_image
  fi
  if should_build cube-kernel; then
    build_cube_kernel_image
  fi
  if should_build cube-guest; then
    build_cube_guest_image
  fi
  if should_build cube-agent; then
    build_cube_agent_image
  fi

  if should_build cube-node-init; then
    ctx="$(prepare_context cube-node-init)"
    copy_scripts "${ctx}" cube-node-init.sh wait-pvm-host.sh node-prep-lib.sh prepare-shared-mounts.sh cubestor-nvme-udev.sh
    build_image cube-node-init "${ctx}"
    record_built cube-node-init
  fi

  if should_build cube-wait-node-prep; then
    ctx="$(prepare_context cube-wait-node-prep)"
    copy_scripts "${ctx}" node-prep-lib.sh wait-node-prep.sh write-node-prep-ready.sh
    build_image cube-wait-node-prep "${ctx}"
    record_built cube-wait-node-prep
  fi

  if should_build cube-pvm-host-bootstrap; then
    fill_pvm_host_package_urls
    ctx="$(prepare_context cube-pvm-host-bootstrap)"
    copy_scripts "${ctx}" \
      pvm-host-bootstrap.sh cubestor-nvme-udev.sh \
      node-prep-lib.sh \
      pvm-startup-gate-lib.sh \
      pvm-startup-gate-reconcile.sh \
      pvm-startup-gate-preflight.sh
    if [[ "${INCLUDE_PVM_KERNEL_RPM}" == "1" ]]; then
      log "downloading PVM host kernel rpms for bootstrap image"
      download_file "${PVM_KERNEL_RPM_URL}" "${PVM_KERNEL_RPM}" file "${PVM_KERNEL_RPM_SHA256}"
      download_file "${PVM_KERNEL_META_RPM_URL}" "${PVM_KERNEL_META_RPM}" file "${PVM_KERNEL_META_RPM_SHA256}"
      download_file "${PVM_KERNEL_MODULES_RPM_URL}" "${PVM_KERNEL_MODULES_RPM}" file "${PVM_KERNEL_MODULES_RPM_SHA256}"
      download_file "${PVM_KERNEL_DEVEL_RPM_URL}" "${PVM_KERNEL_DEVEL_RPM}" file "${PVM_KERNEL_DEVEL_RPM_SHA256}"
      download_file "${PVM_KERNEL_HEADERS_RPM_URL}" "${PVM_KERNEL_HEADERS_RPM}" file "${PVM_KERNEL_HEADERS_RPM_SHA256}"
      cp "${PVM_KERNEL_RPM}" "${ctx}/artifacts/kernel-pvm-host.rpm"
      cp "${PVM_KERNEL_META_RPM}" "${ctx}/artifacts/kernel-pvm-host-meta.rpm"
      cp "${PVM_KERNEL_MODULES_RPM}" "${ctx}/artifacts/kernel-pvm-host-modules.rpm"
      cp "${PVM_KERNEL_DEVEL_RPM}" "${ctx}/artifacts/kernel-pvm-host-devel.rpm"
      cp "${PVM_KERNEL_HEADERS_RPM}" "${ctx}/artifacts/kernel-pvm-host-headers.rpm"
    fi
    if [[ "${INCLUDE_PVM_KERNEL_DEB}" == "1" ]]; then
      log "downloading PVM host kernel deb for bootstrap image"
      download_file "${PVM_KERNEL_DEB_URL}" "${PVM_KERNEL_DEB}" file "${PVM_KERNEL_DEB_SHA256}"
      cp "${PVM_KERNEL_DEB}" "${ctx}/artifacts/linux-image-pvm-host.deb"
    fi
    build_image cube-pvm-host-bootstrap "${ctx}"
    record_built cube-pvm-host-bootstrap
  fi
}

print_summary() {
  local name
  cat <<EOF

Built CubeSandbox images:
EOF
  for name in "${BUILT_IMAGES[@]}"; do
    printf '  %s/%s:%s\n' "${REGISTRY}" "${name}" "${IMAGE_TAG}"
  done
  cat <<EOF

Use these values:
  images.*.repository: ${REGISTRY}/<image-name>
  images.*.tag: ${IMAGE_TAG}
EOF
}

# --- main ---
parse_args "$@"

need docker
need tar
need curl
need sha256sum
# Go is not required on the host: component binaries are compiled inside
# Dockerfile builder stages. LOCAL_BIN=1 only overlays prebuilt binaries.

DOWNLOAD_DIR="${BUILD_ROOT}/downloads"
EXTRACT_DIR="${BUILD_ROOT}/extract"
CONTEXT_DIR="${BUILD_ROOT}/contexts"
SOURCE_TREE_DIR="${BUILD_ROOT}/source-tree"
ONE_CLICK_DIRNAME="cube-sandbox-one-click-${VERSION}-${ONE_CLICK_ARCH}"
ONE_CLICK_TAR="${DOWNLOAD_DIR}/${ONE_CLICK_DIRNAME}.tar.gz"
PVM_KERNEL_RPM=""
PVM_KERNEL_META_RPM=""
PVM_KERNEL_MODULES_RPM=""
PVM_KERNEL_DEVEL_RPM=""
PVM_KERNEL_HEADERS_RPM=""
PVM_KERNEL_DEB=""
SANDBOX_PACKAGE_TAR="${EXTRACT_DIR}/${ONE_CLICK_DIRNAME}/assets/package/sandbox-package.tar.gz"
PACKAGE_DIR="${BUILD_ROOT}/sandbox-package"

mkdir -p "${DOWNLOAD_DIR}" "${EXTRACT_DIR}" "${CONTEXT_DIR}"
log "release download base (${MIRROR:-github}): ${RELEASE_DOWNLOAD_BASE}"
log "selected images: ${SELECTED_IMAGES[*]}"
if [[ "${LOCAL_BIN}" == "1" ]]; then
  log "LOCAL_BIN=1; overlaying binaries from ${LOCAL_BIN_DIR}"
fi

# Eagerly prepare only what the selection needs so single-image builds stay fast.
if selection_needs_source; then
  ensure_source_tree
fi
if selection_needs_package; then
  ensure_package_dir
fi

run_selected_builds
print_summary
