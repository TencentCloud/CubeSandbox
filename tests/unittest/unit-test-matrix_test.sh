#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Fixture checks for tests/unittest/unit-test-matrix.jq.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SELECTOR="${ROOT}/tests/unittest/select-components.sh"
JQ_FILTER="${ROOT}/tests/unittest/unit-test-matrix.jq"
WORKFLOW="${ROOT}/.github/workflows/unit-test-check.yml"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

assert_jq() {
	local name="$1" filter="$2"
	if ! printf '%s\n' "${matrix}" | jq -e "${filter}" >/dev/null; then
		fail "${name}"
	fi
	echo "ok ${name}"
}

[[ -f "${JQ_FILTER}" ]] || fail "missing ${JQ_FILTER}"

components="$(bash "${SELECTOR}" --all)"
[[ -n "${components}" ]] || fail "selector --all produced no components"

component_count="$(printf '%s\n' "${components}" | wc -l)"
[[ "${component_count}" -eq 28 ]] || fail "--all has ${component_count} components, want 28"
echo "ok --all has 28 components"

if ! matrix="$(printf '%s\n' "${components}" | jq -R -s -c -f "${JQ_FILTER}")"; then
	fail "matrix filter failed"
fi
[[ -n "${matrix}" ]] || fail "matrix is empty"

assert_jq "68 matrix entries" 'length == 68'
assert_jq "36 builder entries" '[.[] | select(.requires_builder == true)] | length == 36'
assert_jq "32 host entries" '[.[] | select(.requires_builder == false)] | length == 32'
assert_jq "entry keys" 'all(.[]; (keys | sort) == ["arch", "component", "display_name", "make_target", "requires_builder", "run_mode", "runner"])'
assert_jq "non-empty fields" 'all(.[]; ((.component | type) == "string") and ((.component | length) > 0) and ((.display_name | type) == "string") and ((.display_name | length) > 0) and ((.make_target | type) == "string") and ((.make_target | length) > 0) and ((.runner | type) == "string") and ((.runner | length) > 0) and ((.requires_builder | type) == "boolean"))'
assert_jq "arch and runner match" 'all(.[]; (((.arch == "amd64") and (.runner == "ubuntu-latest")) or ((.arch == "arm64") and (.runner == "ubuntu-24.04-arm"))))'
assert_jq "known run_mode" 'all(.[]; (.run_mode == "root_make") or (.run_mode == "cubemaster_builder") or (.run_mode == "cubemaster_host") or (.run_mode == "cubetemplatecenter_host"))'
assert_jq "unique display names" '([.[].display_name] | length) == ([.[].display_name] | unique | length)'

matrix_components="$(printf '%s\n' "${matrix}" | jq -r '.[].component' | sort -u)"
expected_components="$(printf '%s\n' "${components}" | sort)"
[[ "${matrix_components}" == "${expected_components}" ]] || fail "matrix components do not match --all"
echo "ok matrix components match --all"

assert_jq "CubeMaster race variant" 'any(.[]; (.component == "CubeMaster") and (.display_name == "CubeMaster Race (amd64)") and (.make_target == "test-race") and (.run_mode == "cubemaster_builder") and (.requires_builder == true))'
assert_jq "CubeMaster docker variant" 'any(.[]; (.component == "CubeMaster") and (.display_name == "CubeMaster Docker (arm64)") and (.make_target == "test-docker") and (.run_mode == "cubemaster_host") and (.requires_builder == false))'
assert_jq "CubeTemplateCenter docker variant" 'any(.[]; (.component == "CubeTemplateCenter") and (.display_name == "CubeTemplateCenter Docker (amd64)") and (.make_target == "test-docker") and (.run_mode == "cubetemplatecenter_host") and (.requires_builder == false))'
assert_jq "CubeTemplateCenter layerstream variant" 'any(.[]; (.component == "CubeTemplateCenter") and (.display_name == "CubeTemplateCenter LayerStream (amd64)") and (.make_target == "test-layerstream") and (.run_mode == "cubetemplatecenter_host") and (.requires_builder == false))'
assert_jq "Cubelet admission race variant" 'any(.[]; (.component == "cubelet") and (.display_name == "Cubelet Admission Race (amd64)") and (.make_target == "cubelet-admission-race-test") and (.run_mode == "root_make") and (.requires_builder == true))'
assert_jq "Cubelet mount variant" 'any(.[]; (.component == "cubelet") and (.display_name == "Cubelet Mount (amd64)") and (.make_target == "cubelet-mount-test") and (.run_mode == "root_make") and (.requires_builder == true))'
assert_jq "kernelcmdline is host-only" 'any(.[]; (.component == "kernelcmdline") and (.make_target == "kernelcmdline-test") and (.requires_builder == false))'
assert_jq "globalegress is host-only" 'any(.[]; (.component == "globalegress") and (.make_target == "globalegress-test") and (.requires_builder == false))'
assert_jq "telemetry runs on both hosts" '[.[] | select(.component == "telemetry" and .make_target == "telemetry-test" and .requires_builder == false) | .arch] | sort == ["amd64", "arm64"]'

while IFS= read -r target; do
	[[ -n "${target}" ]] || continue
	if grep -Eq "^${target}:" "${ROOT}/Makefile"; then
		continue
	fi
	case "${target}" in
	test-race)
		grep -Eq '^test-race:' "${ROOT}/CubeMaster/Makefile" || fail "missing make target ${target}"
		;;
	test-docker)
		if ! grep -Eq '^test-docker:' "${ROOT}/CubeMaster/Makefile" &&
			! grep -Eq '^test-docker:' "${ROOT}/CubeTemplateCenter/Makefile"; then
			fail "missing make target ${target}"
		fi
		;;
	test-layerstream)
		grep -Eq '^test-layerstream:' "${ROOT}/CubeTemplateCenter/Makefile" || fail "missing make target ${target}"
		;;
	*)
		fail "missing make target ${target}"
		;;
	esac
done < <(printf '%s\n' "${matrix}" | jq -r '.[].make_target' | sort -u)
echo "ok make targets exist"

actual_options="$(sed -n '/^  workflow_dispatch:/,/^  concurrency:/p' "${WORKFLOW}" | sed -n 's/^          - //p')"
expected_options="$({ printf 'all\n'; printf '%s\n' "${components}" | LC_ALL=C tr '[:upper:]' '[:lower:]'; })"
[[ "$(printf '%s\n' "${actual_options}" | sort)" == "$(printf '%s\n' "${expected_options}" | sort)" ]] ||
	fail "workflow_dispatch options do not match --all"
echo "ok dispatch options match --all"

push_paths="$(sed -n '/^  push:/,/^  pull_request:/p' "${WORKFLOW}" | sed -n "s/^      - '\\(.*\\)'\$/\1/p")"
pr_paths="$(sed -n '/^  pull_request:/,/^  workflow_dispatch:/p' "${WORKFLOW}" | sed -n "s/^      - '\\(.*\\)'\$/\1/p")"
[[ "${push_paths}" == "${pr_paths}" ]] || fail "on.push.paths and on.pull_request.paths differ"
for required in tests/unittest/unit-test-matrix.jq tests/unittest/unit-test-matrix_test.sh; do
	grep -Fxq "${required}" <<<"${push_paths}" || fail "on.paths missing ${required}"
done
echo "ok on.paths lists match and include the matrix files"

if grep -Fq 'split("\n")[:-1]' "${WORKFLOW}"; then
	fail "workflow still contains the inline matrix filter"
fi
grep -Fq 'jq -R -s -c -f tests/unittest/unit-test-matrix.jq' "${WORKFLOW}" ||
	fail "workflow does not call the matrix filter"
echo "ok workflow uses the matrix filter"

echo "unit-test-matrix tests passed"
