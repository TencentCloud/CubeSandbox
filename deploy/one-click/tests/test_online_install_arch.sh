#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

ONLINE_INSTALL_SH="${ONE_CLICK_DIR}/online-install.sh"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# online-install.sh cannot be sourced (its top-level code runs preflights and
# exits), so the architecture-selection functions are extracted the same way
# test_cubestor_nofile_limit.sh extracts apply_nofile_limit().
eval "$(sed -n '/^detect_bundle_arch() {/,/^}/p' "${ONLINE_INSTALL_SH}")"
eval "$(sed -n '/^select_github_asset_url() {/,/^}/p' "${ONLINE_INSTALL_SH}")"
eval "$(sed -n '/^select_cn_mirror_url() {/,/^}/p' "${ONLINE_INSTALL_SH}")"

command -v detect_bundle_arch >/dev/null || fail "detect_bundle_arch not extracted from online-install.sh"
command -v select_github_asset_url >/dev/null || fail "select_github_asset_url not extracted from online-install.sh"
command -v select_cn_mirror_url >/dev/null || fail "select_cn_mirror_url not extracted from online-install.sh"

# ---------------------------------------------------------------------------
# detect_bundle_arch: uname -m -> bundle arch suffix
# ---------------------------------------------------------------------------
test_detect_bundle_arch() {
  # detect_bundle_arch() declares `local machine`, and bash `local` is
  # dynamically scoped, so the fake uname must read a differently-named
  # variable or it would see the unset local instead of the test input.
  fake_uname() { printf '%s\n' "${fake_machine}"; }

  local test_machine expected
  for test_machine in x86_64 amd64; do
    expected="amd64"
    got="$(fake_machine="${test_machine}"; uname() { fake_uname; }; detect_bundle_arch 2>/dev/null; printf '%s' "${BUNDLE_ARCH}")" \
      || fail "detect_bundle_arch failed for ${test_machine}"
    [[ "${got}" == "${expected}" ]] || fail "detect_bundle_arch(${test_machine}) = '${got}', expected '${expected}'"
  done
  for test_machine in aarch64 arm64; do
    expected="arm64"
    got="$(fake_machine="${test_machine}"; uname() { fake_uname; }; detect_bundle_arch 2>/dev/null; printf '%s' "${BUNDLE_ARCH}")" \
      || fail "detect_bundle_arch failed for ${test_machine}"
    [[ "${got}" == "${expected}" ]] || fail "detect_bundle_arch(${test_machine}) = '${got}', expected '${expected}'"
  done

  # The rejection path calls `exit 3` inside the function, so run it in a
  # subshell to keep the exit contained.
  if fake_machine="riscv64"; uname() { fake_uname; }; ( detect_bundle_arch 2>/dev/null ); then
    fail "detect_bundle_arch(riscv64) unexpectedly succeeded"
  fi
  echo "PASS: detect_bundle_arch maps x86_64/amd64 -> amd64, aarch64/arm64 -> arm64, and rejects others"
}

# ---------------------------------------------------------------------------
# select_github_asset_url: newest stable release with a matching-arch bundle
# ---------------------------------------------------------------------------
make_release() {
  local tag="$1" prerelease="$2"
  shift 2
  local assets=""
  local name url
  for spec in "$@"; do
    name="${spec%%|*}"
    url="${spec#*|}"
    assets+="{\"name\": \"${name}\", \"browser_download_url\": \"${url}\"},"
  done
  printf '{"tag_name": "%s", "prerelease": %s, "draft": false, "assets": [%s]}' \
    "${tag}" "${prerelease}" "${assets%,}"
}

test_github_selects_matching_arch() {
  # A kernel release (no one-click bundle) sits at the top of the list; the
  # selector must walk past it instead of failing like /releases/latest did
  # when kernel-release-20261216-1 was the newest release.
  local r1 r2 r3 got
  r1="$(make_release kernel-release-20261216-1 false "kernel-bm-4.19.91.kvm.x86_64.rpm|https://gh/kernel.rpm")"
  r2="$(make_release v0.10.0-rc1 true "cube-sandbox-one-click-v0.10.0-rc1-arm64.tar.gz|https://gh/rc1-arm64")"
  r3="$(make_release v0.9.0 false \
    "cube-agent-v0.9.0-amd64.tar.gz|https://gh/agent-amd64" \
    "cube-sandbox-one-click-v0.9.0-amd64.tar.gz|https://gh/v0.9.0-amd64" \
    "cube-sandbox-one-click-v0.9.0-arm64.tar.gz|https://gh/v0.9.0-arm64")"
  local list="[${r1},${r2},${r3}]"

  got="$(select_github_asset_url arm64 <<<"${list}")" \
    || fail "select_github_asset_url(arm64) failed on a mixed release list"
  [[ "${got}" == "https://gh/v0.9.0-arm64" ]] \
    || fail "select_github_asset_url(arm64) picked '${got}', expected the v0.9.0 arm64 bundle"

  got="$(select_github_asset_url amd64 <<<"${list}")" \
    || fail "select_github_asset_url(amd64) failed on a mixed release list"
  [[ "${got}" == "https://gh/v0.9.0-amd64" ]] \
    || fail "select_github_asset_url(amd64) picked '${got}', expected the v0.9.0 amd64 bundle"

  # Prerelease bundles must be skipped, matching /releases/latest semantics.
  got="$(select_github_asset_url arm64 <<<"[${r2},${r3}]")" \
    || fail "select_github_asset_url(arm64) failed with a prerelease on top"
  [[ "${got}" == "https://gh/v0.9.0-arm64" ]] \
    || fail "select_github_asset_url(arm64) picked prerelease asset '${got}'"
  echo "PASS: select_github_asset_url walks past kernel releases and prereleases to the matching arch"
}

test_github_rejects_wrong_arch_only() {
  local list out rc
  list="[$(make_release v0.9.0 false "cube-sandbox-one-click-v0.9.0-amd64.tar.gz|https://gh/v0.9.0-amd64")]"
  out="$(select_github_asset_url arm64 <<<"${list}" 2>&1)" && rc=0 || rc=$?
  [[ "${rc}" -ne 0 ]] || fail "select_github_asset_url(arm64) accepted an amd64-only release list"
  grep -q "amd64" <<<"${out}" || fail "error does not name the published arches: ${out}"
  grep -q "arm64" <<<"${out}" || fail "error does not name the requested arch: ${out}"

  # Kernel-only release list: nothing to select at all.
  list="[$(make_release kernel-release-20261216-1 false "kernel-bm-4.19.91.kvm.x86_64.rpm|https://gh/kernel.rpm")]"
  out="$(select_github_asset_url amd64 <<<"${list}" 2>&1)" && rc=0 || rc=$?
  [[ "${rc}" -ne 0 ]] || fail "select_github_asset_url(amd64) accepted a kernel-only release list"
  grep -q "cube-sandbox-one-click" <<<"${out}" || fail "error does not mention the missing one-click asset: ${out}"
  echo "PASS: select_github_asset_url fails with actionable messages on arch/kernel-only lists"
}

# ---------------------------------------------------------------------------
# select_cn_mirror_url: per-arch schema with legacy single-url back-compat
# ---------------------------------------------------------------------------
test_cn_mirror_per_arch_schema() {
  local json
  json='{"amd64": {"url": "https://mirror/v0.9.0-amd64.tar.gz"}, "arm64": {"url": "https://mirror/v0.9.0-arm64.tar.gz"}}'

  got="$(select_cn_mirror_url arm64 "${json}")" \
    || fail "select_cn_mirror_url(arm64) failed on the per-arch latest.json schema"
  [[ "${got}" == "https://mirror/v0.9.0-arm64.tar.gz" ]] \
    || fail "select_cn_mirror_url(arm64) picked '${got}'"

  got="$(select_cn_mirror_url amd64 "${json}")" \
    || fail "select_cn_mirror_url(amd64) failed on the per-arch latest.json schema"
  [[ "${got}" == "https://mirror/v0.9.0-amd64.tar.gz" ]] \
    || fail "select_cn_mirror_url(amd64) picked '${got}'"
  echo "PASS: select_cn_mirror_url resolves the per-arch latest.json schema"
}

test_cn_mirror_legacy_backcompat() {
  local json out rc
  json='{"url": "https://mirror/v0.9.0-amd64.tar.gz"}'

  got="$(select_cn_mirror_url amd64 "${json}")" \
    || fail "select_cn_mirror_url(amd64) rejected the legacy latest.json schema"
  [[ "${got}" == "https://mirror/v0.9.0-amd64.tar.gz" ]] \
    || fail "select_cn_mirror_url(amd64) picked '${got}' from the legacy schema"

  out="$(select_cn_mirror_url arm64 "${json}" 2>&1)" && rc=0 || rc=$?
  [[ "${rc}" -ne 0 ]] || fail "select_cn_mirror_url(arm64) accepted a legacy latest.json pointing at amd64"
  grep -q "v0.9.0-amd64.tar.gz" <<<"${out}" || fail "error does not name the served bundle: ${out}"
  grep -q "arm64" <<<"${out}" || fail "error does not name the needed arch: ${out}"
  echo "PASS: select_cn_mirror_url back-compat accepts a suffix-bearing amd64 legacy entry and rejects it on arm64"

  # the historically documented legacy shape carries no arch suffix at all;
  # it must keep installing on amd64 (pre-PR behavior) and be refused on arm64
  json='{"url": "https://mirror/cube-sandbox-one-click-v0.9.0.tar.gz"}'

  got="$(select_cn_mirror_url amd64 "${json}")" \
    || fail "select_cn_mirror_url(amd64) rejected the suffix-free legacy latest.json shape"
  [[ "${got}" == "https://mirror/cube-sandbox-one-click-v0.9.0.tar.gz" ]] \
    || fail "select_cn_mirror_url(amd64) picked '${got}' from the suffix-free legacy shape"

  out="$(select_cn_mirror_url arm64 "${json}" 2>&1)" && rc=0 || rc=$?
  [[ "${rc}" -ne 0 ]] || fail "select_cn_mirror_url(arm64) accepted a suffix-free legacy latest.json"
  grep -q "cube-sandbox-one-click-v0.9.0.tar.gz" <<<"${out}" || fail "error does not name the served bundle: ${out}"
  grep -q "amd64-only" <<<"${out}" || fail "error does not explain the legacy entry is amd64-only: ${out}"
  grep -q "arm64" <<<"${out}" || fail "error does not name the needed arch: ${out}"
  echo "PASS: select_cn_mirror_url back-compat accepts the suffix-free legacy entry on amd64 and rejects it on arm64"

  # the documented legacy basename is "<version-or-sha>": a trailing SHA or
  # prerelease tag is not an arch suffix and must fall through to the same
  # suffix-free path (accepted on amd64, refused on arm64)
  for b in cube-sandbox-one-click-9f86d081884c7d65.tar.gz \
           cube-sandbox-one-click-20260101.tar.gz \
           cube-sandbox-one-click-v0.9.0-rc1.tar.gz; do
    json="{\"url\": \"https://mirror/${b}\"}"
    got="$(select_cn_mirror_url amd64 "${json}")" \
      || fail "select_cn_mirror_url(amd64) rejected the legacy SHA/date/rc basename '${b}'"
    [[ "${got}" == "https://mirror/${b}" ]] \
      || fail "select_cn_mirror_url(amd64) picked '${got}' for legacy basename '${b}'"
    out="$(select_cn_mirror_url arm64 "${json}" 2>&1)" && rc=0 || rc=$?
    [[ "${rc}" -ne 0 ]] || fail "select_cn_mirror_url(arm64) accepted legacy basename '${b}'"
    grep -q "amd64-only" <<<"${out}" || fail "error for '${b}' does not explain the legacy entry is amd64-only: ${out}"
  done
  echo "PASS: select_cn_mirror_url treats SHA/date/rc legacy basenames as suffix-free (amd64 installs, arm64 refuses)"
}

# ---------------------------------------------------------------------------
# Structural: the wiring inside online-install.sh
# ---------------------------------------------------------------------------
test_structural() {
  grep -q 'GITHUB_API_BASE}/releases?per_page=100' "${ONLINE_INSTALL_SH}" \
    || fail "main flow no longer walks the GitHub releases list"
  ! grep -q 'GITHUB_API_BASE}/releases/latest' "${ONLINE_INSTALL_SH}" \
    || fail "main flow still resolves /releases/latest (broken during kernel-release windows)"
  grep -q 'select_github_asset_url "${BUNDLE_ARCH}"' "${ONLINE_INSTALL_SH}" \
    || fail "GitHub asset selection is not arch-filtered"
  grep -q 'select_cn_mirror_url "${BUNDLE_ARCH}"' "${ONLINE_INSTALL_SH}" \
    || fail "CN mirror selection is not arch-filtered"
  grep -q 'PVM mode (CUBE_PVM_ENABLE=1) is only available on x86_64' "${ONLINE_INSTALL_SH}" \
    || fail "PVM x86_64-only guard missing"
  grep -qF -- '-(amd64|arm64)$' "${ONLINE_INSTALL_SH}" \
    || fail "wrong-arch bundle filename check missing"
  echo "PASS: online-install.sh wiring (release-list walk, arch filter, PVM guard, wrong-arch check)"
}

main() {
  test_detect_bundle_arch
  test_github_selects_matching_arch
  test_github_rejects_wrong_arch_only
  test_cn_mirror_per_arch_schema
  test_cn_mirror_legacy_backcompat
  test_structural
  echo "ALL TESTS PASSED: test_online_install_arch.sh"
}

main "$@"
