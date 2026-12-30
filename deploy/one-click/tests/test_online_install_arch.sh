#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for architecture detection and release asset selection in
# online-install.sh.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
ONLINE_INSTALL_SH="${ONE_CLICK_DIR}/online-install.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

assert_eq() {
  local want="$1" got="$2" label="$3"
  [[ "${got}" == "${want}" ]] || fail "${label}: want '${want}', got '${got}'"
}

assert_fails() {
  local label="$1"
  shift
  if "$@" >/dev/null 2>&1; then
    fail "${label}: expected failure"
  fi
}

bash -n "${ONLINE_INSTALL_SH}" "${BASH_SOURCE[0]}"

# Extract the production helpers so tests exercise the real implementation.
for fn in normalize_host_arch detect_host_arch select_mirror_url select_github_asset_url resolve_download_url tarball_filename_from_url; do
  code="$(sed -n "/^${fn}() {/,/^}/p" "${ONLINE_INSTALL_SH}")"
  [[ -n "${code}" ]] || fail "${fn} not found in ${ONLINE_INSTALL_SH}"
  # shellcheck disable=SC1090
  eval "${code}"
done

echo "== host architecture mapping"
assert_eq "amd64" "$(normalize_host_arch x86_64)" "x86_64"
assert_eq "amd64" "$(normalize_host_arch amd64)" "amd64"
assert_eq "arm64" "$(normalize_host_arch aarch64)" "aarch64"
assert_eq "arm64" "$(normalize_host_arch arm64)" "arm64"
assert_fails "unknown host architecture" normalize_host_arch riscv64
assert_fails "empty host architecture" normalize_host_arch ""

uname() { printf 'aarch64\n'; }
assert_eq "arm64" "$(detect_host_arch)" "detect aarch64"
unset -f uname
uname() { printf 'x86_64\n'; }
assert_eq "amd64" "$(detect_host_arch)" "detect x86_64"
unset -f uname

echo "== CN mirror metadata selection"
MIRROR_AMD64="https://example.com/cube-sandbox-one-click-v1.2.3-amd64.tar.gz"
MIRROR_ARM64="https://example.com/cube-sandbox-one-click-v1.2.3-arm64.tar.gz"
MIRROR_LEGACY_URL="https://example.com/legacy-amd64.tar.gz"

MIRROR_BOTH="{\"url\":\"${MIRROR_LEGACY_URL}\",\"urls\":{\"amd64\":\"${MIRROR_AMD64}\",\"arm64\":\"${MIRROR_ARM64}\"}}"
assert_eq "${MIRROR_AMD64}" "$(select_mirror_url "${MIRROR_BOTH}" amd64)" "mirror amd64"
assert_eq "${MIRROR_ARM64}" "$(select_mirror_url "${MIRROR_BOTH}" arm64)" "mirror arm64"

# A present urls map is authoritative: never fall back to the legacy url.
MIRROR_AMD64_ONLY="{\"url\":\"${MIRROR_AMD64}\",\"urls\":{\"amd64\":\"${MIRROR_AMD64}\"}}"
assert_eq "${MIRROR_AMD64}" "$(select_mirror_url "${MIRROR_AMD64_ONLY}" amd64)" "mirror amd64-only"
assert_fails "mirror missing arm64 must not use legacy url" \
  select_mirror_url "${MIRROR_AMD64_ONLY}" arm64

# Legacy metadata without urls was historically AMD64-only.
MIRROR_LEGACY="{\"url\":\"${MIRROR_AMD64}\"}"
assert_eq "${MIRROR_AMD64}" "$(select_mirror_url "${MIRROR_LEGACY}" amd64)" "legacy mirror amd64"
assert_fails "legacy mirror on arm64" select_mirror_url "${MIRROR_LEGACY}" arm64

assert_fails "malformed mirror JSON" select_mirror_url "not-json" amd64
assert_fails "non-object mirror JSON" select_mirror_url "[]" amd64
assert_fails "non-object urls" select_mirror_url '{"urls":[]}' amd64
assert_fails "null urls with legacy url" select_mirror_url "{\"url\":\"${MIRROR_LEGACY_URL}\",\"urls\":null}" amd64
assert_fails "non-string mirror URL" select_mirror_url '{"urls":{"amd64":123}}' amd64
assert_fails "empty mirror URL" select_mirror_url '{"urls":{"amd64":""}}' amd64
assert_fails "missing legacy url on amd64" select_mirror_url '{}' amd64

echo "== GitHub release asset selection"
GH_AMD64="https://example.com/releases/cube-sandbox-one-click-v1.2.3-amd64.tar.gz"
GH_ARM64="https://example.com/releases/cube-sandbox-one-click-v1.2.3-arm64.tar.gz"
GH_LEGACY="https://example.com/releases/cube-sandbox-one-click-v1.2.3.tar.gz"

GH_BOTH="{\"assets\":[
  {\"name\":\"notes.txt\",\"browser_download_url\":\"https://example.com/notes.txt\"},
  {\"name\":\"cube-sandbox-one-click-v1.2.3-arm64.tar.gz\",\"browser_download_url\":\"${GH_ARM64}\"},
  {\"name\":\"cube-sandbox-one-click-v1.2.3-amd64.tar.gz\",\"browser_download_url\":\"${GH_AMD64}\"}
]}"
assert_eq "${GH_AMD64}" "$(select_github_asset_url "${GH_BOTH}" amd64)" "github amd64"
assert_eq "${GH_ARM64}" "$(select_github_asset_url "${GH_BOTH}" arm64)" "github arm64"

GH_AMD64_ONLY="{\"assets\":[
  {\"name\":\"cube-sandbox-one-click-v1.2.3-amd64.tar.gz\",\"browser_download_url\":\"${GH_AMD64}\"}
]}"
assert_fails "github missing arm64" select_github_asset_url "${GH_AMD64_ONLY}" arm64

GH_ARM64_ONLY="{\"assets\":[
  {\"name\":\"cube-sandbox-one-click-v1.2.3-arm64.tar.gz\",\"browser_download_url\":\"${GH_ARM64}\"}
]}"
assert_fails "github amd64 must not select arm64 asset" select_github_asset_url "${GH_ARM64_ONLY}" amd64

GH_LEGACY_ONLY="{\"assets\":[
  {\"name\":\"cube-sandbox-one-click-v1.2.3.tar.gz\",\"browser_download_url\":\"${GH_LEGACY}\"}
]}"
assert_eq "${GH_LEGACY}" "$(select_github_asset_url "${GH_LEGACY_ONLY}" amd64)" "legacy github amd64"
assert_fails "legacy github on arm64" select_github_asset_url "${GH_LEGACY_ONLY}" arm64

GH_LEGACY_RC_ONLY="{\"assets\":[
  {\"name\":\"cube-sandbox-one-click-v1.2.3-rc1.tar.gz\",\"browser_download_url\":\"${GH_LEGACY}\"}
]}"
assert_eq "${GH_LEGACY}" "$(select_github_asset_url "${GH_LEGACY_RC_ONLY}" amd64)" "legacy rc github amd64"

for suffix in aarch64 ARM64 arm64v8 aarch64_be riscv64 mips src; do
  NON_AMD64="{\"assets\":[
    {\"name\":\"cube-sandbox-one-click-v1.2.3-${suffix}.tar.gz\",\"browser_download_url\":\"https://example.com/other.tar.gz\"}
  ]}"
  assert_fails "github amd64 must not treat -${suffix} as legacy" \
    select_github_asset_url "${NON_AMD64}" amd64
done

THREE_ASSETS="{\"assets\":[
  {\"name\":\"cube-sandbox-one-click-v1.2.3.tar.gz\",\"browser_download_url\":\"${GH_LEGACY}\"},
  {\"name\":\"cube-sandbox-one-click-v1.2.3-arm64.tar.gz\",\"browser_download_url\":\"${GH_ARM64}\"},
  {\"name\":\"cube-sandbox-one-click-v1.2.3-amd64.tar.gz\",\"browser_download_url\":\"${GH_AMD64}\"}
]}"
assert_eq "${GH_AMD64}" "$(select_github_asset_url "${THREE_ASSETS}" amd64)" "github prefers arch asset"
assert_eq "${GH_ARM64}" "$(select_github_asset_url "${THREE_ASSETS}" arm64)" "github prefers arm64 asset"

assert_fails "malformed github JSON" select_github_asset_url "not-json" amd64
assert_fails "non-list github assets" select_github_asset_url '{"assets":{}}' amd64
assert_fails "empty github assets" select_github_asset_url '{"assets":[]}' amd64

echo "== resolve_download_url control flow"
bypass="$(
  DOWNLOAD_URL="https://example.com/custom.tar.gz"
  detect_host_arch() { return 1; }
  http_get() { return 1; }
  resolve_download_url 2>/dev/null
  printf '%s\n' "${DOWNLOAD_URL}"
)"
assert_eq "https://example.com/custom.tar.gz" "${bypass}" "explicit URL bypass"

cn_flow="$(
  DOWNLOAD_URL=""
  export MIRROR=cn CN_MIRROR_LATEST_URL="https://mirror.example/latest.json"
  detect_host_arch() { printf 'arm64\n'; }
  http_get() {
    [[ "$1" == "https://mirror.example/latest.json" ]] || return 1
    printf '%s\n' "{\"urls\":{\"amd64\":\"${MIRROR_AMD64}\",\"arm64\":\"${MIRROR_ARM64}\"}}"
  }
  resolve_download_url 2>/dev/null
  printf '%s\n' "${DOWNLOAD_URL}"
)"
assert_eq "${MIRROR_ARM64}" "${cn_flow}" "CN mirror resolves host architecture"

gh_flow="$(
  DOWNLOAD_URL=""
  export MIRROR="" GITHUB_API_BASE="https://api.example/repos/demo" GITHUB_REPO="demo/repo"
  detect_host_arch() { printf 'amd64\n'; }
  http_get() {
    printf '%s\n' "{\"assets\":[{\"name\":\"cube-sandbox-one-click-v1.2.3-amd64.tar.gz\",\"browser_download_url\":\"${GH_AMD64}\"}]}"
  }
  resolve_download_url 2>/dev/null
  printf '%s\n' "${DOWNLOAD_URL}"
)"
assert_eq "${GH_AMD64}" "${gh_flow}" "GitHub resolves host architecture"

rc=0
unsupported="$(
  DOWNLOAD_URL=""
  detect_host_arch() { return 1; }
  uname() { printf 'sparc64\n'; }
  http_get() { printf 'HTTP_CALLED\n'; }
  resolve_download_url 2>&1
)" || rc=$?
assert_eq "3" "${rc}" "unsupported architecture exit code"
[[ "${unsupported}" != *"HTTP_CALLED"* ]] || fail "unsupported architecture must fail before fetching"
[[ "${unsupported}" == *"sparc64"* ]] || fail "unsupported architecture should report detected machine"

echo "== tarball filename extraction"
assert_eq "cube-sandbox-one-click-v1.2.3-amd64.tar.gz" \
  "$(tarball_filename_from_url "https://example.com/releases/cube-sandbox-one-click-v1.2.3-amd64.tar.gz")" \
  "plain URL"
assert_eq "cube-sandbox-one-click-v1.2.3-amd64.tar.gz" \
  "$(tarball_filename_from_url "https://example.com/cube-sandbox-one-click-v1.2.3-amd64.tar.gz?X-Amz-Credential=a/b/c&X-Amz-Signature=abc#frag")" \
  "signed URL with query and fragment"

echo "== online-install.sh wiring"
grep -Fxq 'resolve_download_url' "${ONLINE_INSTALL_SH}" \
  || fail "online-install.sh must invoke resolve_download_url"
grep -Fq 'host_arch="$(detect_host_arch)"' "${ONLINE_INSTALL_SH}" \
  || fail "online-install.sh must detect the host architecture"
grep -Fq 'select_mirror_url "${latest_json}" "${host_arch}"' "${ONLINE_INSTALL_SH}" \
  || fail "online-install.sh must select the CN mirror asset by architecture"
grep -Fq 'select_github_asset_url "${release_json}" "${host_arch}"' "${ONLINE_INSTALL_SH}" \
  || fail "online-install.sh must select the GitHub asset by architecture"
grep -Fq 'TARBALL_FILENAME="$(tarball_filename_from_url "${DOWNLOAD_URL}")"' "${ONLINE_INSTALL_SH}" \
  || fail "online-install.sh must derive the filename from the URL path"

echo "PASS: online-install architecture selection"
