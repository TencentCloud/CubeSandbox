#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Unit checks for patch_yaml_scalar_path / apply_dynamicconf_overrides in
# component-entrypoint.sh (no container required). Covers the baseline
# override, idempotent replay (the core guarantee: Pod recreation re-applies
# the same overrides without drift), fail-fast on unresolvable paths, escaping
# of quoted values, comment preservation, and disambiguation of same-named
# leaves across sections.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENTRY="${SCRIPT_DIR}/component-entrypoint.sh"
SHIPPED_CONF="${SCRIPT_DIR}/../../../../Cubelet/dynamicconf/conf.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

# Load entrypoint helpers without executing main.
# shellcheck disable=SC1090
source <(sed '/^main "$@"/d' "${ENTRY}")

# The two entrypoints duplicate these functions by convention (every other
# shared helper exists in both files too). Assert the copies stay identical,
# otherwise only one side would be exercised below and a one-sided edit could
# silently fork behaviour on the other entrypoint.
for fn in patch_yaml_scalar_path apply_dynamicconf_overrides; do
  sed -n "/^${fn}()/,/^}/p" "${SCRIPT_DIR}/component-entrypoint.sh" > "${TMP}/fn-component"
  sed -n "/^${fn}()/,/^}/p" "${SCRIPT_DIR}/cube-node-entrypoint.sh" > "${TMP}/fn-cube-node"
  if ! cmp -s "${TMP}/fn-component" "${TMP}/fn-cube-node"; then
    printf 'FAIL: %s has drifted between component-entrypoint.sh and cube-node-entrypoint.sh\n' "${fn}" >&2
    diff -u "${TMP}/fn-component" "${TMP}/fn-cube-node" >&2
    exit 1
  fi
  printf 'ok: %s identical in both entrypoints\n' "${fn}"
done

assert_eq() {
  local got="$1" want="$2" msg="$3"
  if [[ "${got}" != "${want}" ]]; then
    printf 'FAIL: %s (got=%q want=%q)\n' "${msg}" "${got}" "${want}" >&2
    exit 1
  fi
  printf 'ok: %s\n' "${msg}"
}

expect_fail() { # <conf> <key> <value> <expected message substring>
  local out rc=0
  out="$(patch_yaml_scalar_path "$1" "$2" "$3" 2>&1)" || rc=$?
  if (( rc == 0 )); then
    printf 'FAIL: %s (accepted, expected rejection)\n' "$4" >&2
    exit 1
  fi
  if [[ "${out}" != *"$4"* ]]; then
    printf 'FAIL: rejected, but not by the expected guard\n  want substring: %q\n  got: %q\n' "$4" "${out}" >&2
    exit 1
  fi
  printf 'ok: %s\n' "$4"
}

# fresh_conf <name> -> path of a pristine copy of the shipped conf.yaml.
fresh_conf() {
  cp "${SHIPPED_CONF}" "${TMP}/$1"
  printf '%s/%s\n' "${TMP}" "$1"
}

# assert_leaf_value <conf> <leaf-key> <expected-leaf-line-tail>
# Greps the (single) leaf line carrying <leaf-key> and asserts its tail from
# after "key:" matches exactly — byte-level, stdlib-only (no PyYAML; the CI
# runner does not install it), which is stricter than a YAML-equality check.
assert_leaf_value() {
  local got
  got="$(grep -E "^[[:space:]]*$2:[[:space:]]" "$1" | sed "s/^[[:space:]]*$2:[[:space:]]*//")"
  assert_eq "${got}" "$3" "leaf $2 ($1)"
}

# Assert exactly one line differs and that it carries the expected leaf text,
# so a mis-anchored edit that mangles neighbouring lines cannot pass silently.
# The diff is captured first: under pipefail, "diff | grep -q" fails with
# SIGPIPE when grep exits early on a match, which would read as "no match".
assert_one_line_diff() { # <file> <baseline> <expected-leaf-substring>
  local n d
  n="$(diff -u "$2" "$1" | grep -c '^[+-][^+-]' || true)"
  assert_eq "${n}" "2" "exactly one line changed (${3})"
  # diff exits 1 when files differ; neutralize it or set -e kills the script.
  d="$(diff -u "$2" "$1" || true)"
  grep -q "+.*${3}" <<< "${d}" || {
    printf 'FAIL: changed line does not carry %q\n' "$3" >&2
    diff -u "$2" "$1" >&2
    exit 1
  }
}

# ── 1. Baseline override: leaf value rewritten, everything else untouched ────
conf="$(fresh_conf baseline)"
cp "${conf}" "${TMP}/baseline.orig"
CUBE_DYNAMICCONF_OVERRIDES='host.quota.paused_resource_release_ratio=0.5' \
  apply_dynamicconf_overrides "${conf}"
assert_one_line_diff "${conf}" "${TMP}/baseline.orig" "paused_resource_release_ratio: 0.5"
assert_leaf_value "${conf}" "paused_resource_release_ratio" "0.5"

# ── 2. Idempotent replay: a second run is byte-identical ────────────────────
# Both runs must carry the env: a bare call inside this block would read an
# inherited value and test nothing. The guarantee under verification is the
# Pod-recreation replay path — staging resets, env re-applies.
cp "${conf}" "${TMP}/first"
CUBE_DYNAMICCONF_OVERRIDES='host.quota.paused_resource_release_ratio=0.5' \
  apply_dynamicconf_overrides "${conf}"
if ! cmp -s "${TMP}/first" "${conf}"; then
  printf 'FAIL: replay is not idempotent\n' >&2
  diff -u "${TMP}/first" "${conf}" >&2
  exit 1
fi
echo "ok: idempotent replay is byte-identical"

# ── 3. Unresolvable paths fail and leave the file untouched ─────────────────
expect_fail "${conf}" "host.quota.typo_ratio" "0.5" "does not resolve"
expect_fail "${conf}" "nosuchsection.key" "1" "does not resolve"
# A bare section header has no value to anchor a scalar onto; rewriting it
# would destroy the section, so it must be rejected too.
expect_fail "${conf}" "host" "0.5" "does not resolve"
# Skipped levels must fail, not silently patch a different key:
# mem_limit actually lives at host.quota, code_expiration_time at host.gc.
expect_fail "${conf}" "host.mem_limit" '"2Gi"' "does not resolve"
expect_fail "${conf}" "host.code_expiration_time" '"96h"' "does not resolve"
# Flow-style containers carry a value but a scalar override would silently
# change the key's type.
expect_fail "${conf}" "common.default_dns_searches" '"x"' "does not resolve"
if ! cmp -s "${TMP}/first" "${conf}"; then
  printf 'FAIL: failed lookups modified the file\n' >&2
  diff -u "${TMP}/first" "${conf}" >&2
  exit 1
fi
echo "ok: failed lookups leave the file untouched"

# A deeper-indented comment must not shadow real keys for the level lock.
conf="$(fresh_conf bannercomment)"
awk 'NR==30 { print "      # oddly indented banner comment" } { print }' "${SHIPPED_CONF}" > "${conf}"
CUBE_DYNAMICCONF_OVERRIDES='host.quota.paused_resource_release_ratio=0.5' \
  apply_dynamicconf_overrides "${conf}" >/dev/null
assert_leaf_value "${conf}" "paused_resource_release_ratio" "0.5"
echo "ok: deeper-indented comment does not shadow the level lock"

# ── 4. Escaping: quoted values survive " \ # & and URLs byte-exactly ────────
conf="$(fresh_conf escaping)"
CUBE_DYNAMICCONF_OVERRIDES='host.quota.mem_limit="2Gi"' apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "mem_limit" '"2Gi"'
CUBE_DYNAMICCONF_OVERRIDES='common.cgroup_set_memory_reparent_file="a\\b\"c"' \
  apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "cgroup_set_memory_reparent_file" '"a\\b\"c"'
CUBE_DYNAMICCONF_OVERRIDES='meta_server_config.meta_server_endpoint="http://ops.svc:3010/a?x=1&y=2#frag"' \
  apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "meta_server_endpoint" '"http://ops.svc:3010/a?x=1&y=2#frag"'
# A quoted string whose value contains '#' must keep its trailing comment on
# replay AND write the '#' verbatim inside the quotes (bot-found latent bug).
CUBE_DYNAMICCONF_OVERRIDES='common.enable_pf_mode="no" # naming convention' \
  apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "enable_pf_mode" '"no" # naming convention'
# A value containing an ESCAPED quote and a later " #" must not grow a fake
# comment on replay (the quote-parity scan must skip \-escaped characters).
CUBE_DYNAMICCONF_OVERRIDES='host.scheduler_label="x \" #y"' \
  apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "scheduler_label" '"x \" #y"'
cp "${conf}" "${TMP}/escaped.first"
CUBE_DYNAMICCONF_OVERRIDES='host.scheduler_label="x \" #y"' \
  apply_dynamicconf_overrides "${conf}"
if ! cmp -s "${TMP}/escaped.first" "${conf}"; then
  printf 'FAIL: escaped-quote value is not idempotent on replay\n' >&2
  diff -u "${TMP}/escaped.first" "${conf}" >&2
  exit 1
fi
echo "ok: escaping + quoted # + comment preserved"

# ── 5. Mixed types in one replay + trailing comment on the leaf line ────────
conf="$(fresh_conf mixed)"
sed -i 's|^    paused_resource_release_ratio: 0.0$|    paused_resource_release_ratio: 0.0  # density vs headroom|' "${conf}"
grep -q 'density vs headroom' "${conf}" || {
  printf 'FAIL: shipped conf.yaml format changed; the fixture sed did not apply\n' >&2
  exit 1
}
CUBE_DYNAMICCONF_OVERRIDES=$'host.quota.paused_resource_release_ratio=0.5\nhost.quota.mem_limit="2Gi"\ncommon.enable_pf_mode=false\ncommon.sandbox_exec_cmd_time_out=10s' \
  apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "paused_resource_release_ratio" "0.5 # density vs headroom"
assert_leaf_value "${conf}" "mem_limit" '"2Gi"'
assert_leaf_value "${conf}" "enable_pf_mode" "false"
assert_leaf_value "${conf}" "sandbox_exec_cmd_time_out" "10s"
echo "ok: mixed types + trailing comment preserved"

# ── 6. Same leaf name in two sections: only the anchored path changes ───────
conf="${TMP}/disambig"
cat > "${conf}" <<'YAML'
common:
  ratio: 1.0
host:
  quota:
    ratio: 0.0
YAML
CUBE_DYNAMICCONF_OVERRIDES='host.quota.ratio=0.5' apply_dynamicconf_overrides "${conf}"
assert_eq "$(grep -c '^    ratio: 0.5$' "${conf}")" "1" "only host.quota.ratio rewritten"
assert_eq "$(grep -c '^  ratio: 1.0$' "${conf}")" "1" "common.ratio untouched"

# ── 7. Empty/absent env is a no-op ──────────────────────────────────────────
conf="$(fresh_conf noop)"
cp "${conf}" "${TMP}/noop.orig"
CUBE_DYNAMICCONF_OVERRIDES="" apply_dynamicconf_overrides "${conf}"
unset CUBE_DYNAMICCONF_OVERRIDES
apply_dynamicconf_overrides "${conf}"
if ! cmp -s "${TMP}/noop.orig" "${conf}"; then
  printf 'FAIL: empty/absent overrides modified the file\n' >&2
  exit 1
fi
echo "ok: empty/absent overrides are a no-op"

# ── 8. Records split at the FIRST "=" only ──────────────────────────────────
conf="$(fresh_conf eqsplit)"
CUBE_DYNAMICCONF_OVERRIDES='host.quota.mem_limit="a=b"' apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "mem_limit" '"a=b"'

# ── 9. Overrides also reach the injected endpoint keys; the entrypoint calls
# this AFTER its meta_server/cubemaster sed injection, so an explicit override
# wins over the chart-injected endpoints (documented in values.yaml).
conf="$(fresh_conf endpoint)"
CUBE_DYNAMICCONF_OVERRIDES='meta_server_config.meta_server_endpoint="http://ops-override:3010"' \
  apply_dynamicconf_overrides "${conf}"
assert_leaf_value "${conf}" "meta_server_endpoint" '"http://ops-override:3010"'

printf 'all dynamicconf override tests passed\n'
