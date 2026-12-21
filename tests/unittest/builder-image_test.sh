#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Regression checks for the root Makefile builder-image target and
# BUILDER_FORCE_REBUILD flag handling.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TMPDIR_TEST="$(mktemp -d)"
trap 'rm -rf "${TMPDIR_TEST}"' EXIT

FAKE_BIN="${TMPDIR_TEST}/bin"
LOG_FILE="${TMPDIR_TEST}/docker.log"
mkdir -p "${FAKE_BIN}"

cat >"${FAKE_BIN}/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "${FAKE_DOCKER_LOG}"
if [[ "${1:-}" == "image" && "${2:-}" == "inspect" ]]; then
	if [[ "${FAKE_IMAGE_EXISTS:-1}" == "1" ]]; then
		exit 0
	fi
	exit 1
fi
exit 0
EOF
chmod +x "${FAKE_BIN}/docker"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

run_case() {
	local name="$1"
	local image_exists="$2"
	local expect_build="$3"
	local expect_no_cache="$4"
	local expect_warning="$5"
	shift 5

	: >"${LOG_FILE}"
	local output
	output="$(
		PATH="${FAKE_BIN}:${PATH}" \
			FAKE_DOCKER_LOG="${LOG_FILE}" \
			FAKE_IMAGE_EXISTS="${image_exists}" \
			make -C "${ROOT}" builder-image "$@" 2>&1
	)"

	local build_line=""
	build_line="$(grep -E '^build ' "${LOG_FILE}" || true)"

	if [[ "${expect_build}" == "yes" ]]; then
		if [[ -z "${build_line}" ]]; then
			fail "${name}: expected docker build invocation, got log: $(cat "${LOG_FILE}")"
		fi
		if [[ "${expect_no_cache}" == "yes" ]]; then
			if [[ "${build_line}" != *"--no-cache"* ]]; then
				fail "${name}: expected --no-cache in docker build args, got: ${build_line}"
			fi
		else
			if [[ "${build_line}" == *"--no-cache"* ]]; then
				fail "${name}: did not expect --no-cache in docker build args, got: ${build_line}"
			fi
		fi
	else
		if [[ -n "${build_line}" ]]; then
			fail "${name}: expected docker build to be skipped, got: ${build_line}"
		fi
	fi

	if [[ "${expect_warning}" == "yes" ]]; then
		if [[ "${output}" != *"is not recognized by builder-image"* ]]; then
			fail "${name}: expected warning for unrecognized flag, got: ${output}"
		fi
	else
		if [[ "${output}" == *"is not recognized by builder-image"* ]]; then
			fail "${name}: unexpected warning in output: ${output}"
		fi
	fi

	echo "ok ${name}"
}

# Existing image with disabled values must skip docker build.
run_case "existing image, unset" 1 no no no
run_case "existing image, empty" 1 no no no "BUILDER_FORCE_REBUILD="
run_case "existing image, 0" 1 no no no "BUILDER_FORCE_REBUILD=0"
run_case "existing image, padded 0" 1 no no no "BUILDER_FORCE_REBUILD=  0  "
run_case "existing image, false" 1 no no no "BUILDER_FORCE_REBUILD=false"
run_case "existing image, FALSE" 1 no no no "BUILDER_FORCE_REBUILD=FALSE"
run_case "existing image, no" 1 no no no "BUILDER_FORCE_REBUILD=no"
run_case "existing image, off" 1 no no no "BUILDER_FORCE_REBUILD=off"

# Existing image with enabled values must force a --no-cache rebuild.
run_case "existing image, 1" 1 yes yes no "BUILDER_FORCE_REBUILD=1"
run_case "existing image, true" 1 yes yes no "BUILDER_FORCE_REBUILD=true"
run_case "existing image, yes" 1 yes yes no "BUILDER_FORCE_REBUILD=yes"
run_case "existing image, on" 1 yes yes no "BUILDER_FORCE_REBUILD=on"

# Missing image builds with cache unless forced.
run_case "missing image, unset" 0 yes no no
run_case "missing image, 0" 0 yes no no "BUILDER_FORCE_REBUILD=0"
run_case "missing image, false" 0 yes no no "BUILDER_FORCE_REBUILD=false"
run_case "missing image, 1" 0 yes yes no "BUILDER_FORCE_REBUILD=1"

# Unrecognized or multi-word values warn and stay disabled.
run_case "existing image, unrecognized" 1 no no yes "BUILDER_FORCE_REBUILD=bogus"
run_case "existing image, multi-word 1 bogus" 1 no no yes "BUILDER_FORCE_REBUILD=1 bogus"

# Shell metacharacters in BUILDER_FORCE_REBUILD must not execute in /bin/sh.
INJECT_MARKER="${TMPDIR_TEST}/injected"
run_case "existing image, shell metacharacters" 1 no no yes \
	"BUILDER_FORCE_REBUILD=0\"; touch ${INJECT_MARKER} #"
if [[ -e "${INJECT_MARKER}" ]]; then
	fail "shell metacharacters in BUILDER_FORCE_REBUILD executed in recipe"
fi
echo "ok no shell injection from BUILDER_FORCE_REBUILD"

# Environment-variable overrides (e.g. CI env: BUILDER_FORCE_REBUILD=0) must
# behave identically to Make command-line overrides.
run_env_case() {
	local name="$1"
	local env_val="$2"
	local expect_build="$3"
	local expect_no_cache="$4"

	: >"${LOG_FILE}"
	PATH="${FAKE_BIN}:${PATH}" \
		FAKE_DOCKER_LOG="${LOG_FILE}" \
		FAKE_IMAGE_EXISTS=1 \
		BUILDER_FORCE_REBUILD="${env_val}" \
		make -C "${ROOT}" builder-image >/dev/null 2>&1

	local build_line=""
	build_line="$(grep -E '^build ' "${LOG_FILE}" || true)"
	if [[ "${expect_build}" == "yes" ]]; then
		[[ -n "${build_line}" ]] || fail "${name}: expected docker build invocation"
		if [[ "${expect_no_cache}" == "yes" && "${build_line}" != *"--no-cache"* ]]; then
			fail "${name}: expected --no-cache in docker build args, got: ${build_line}"
		fi
	else
		[[ -z "${build_line}" ]] || fail "${name}: expected docker build to be skipped, got: ${build_line}"
	fi
	echo "ok ${name}"
}

run_env_case "env BUILDER_FORCE_REBUILD=''" "" no no
run_env_case "env BUILDER_FORCE_REBUILD=0" "0" no no
run_env_case "env BUILDER_FORCE_REBUILD=false" "false" no no
run_env_case "env BUILDER_FORCE_REBUILD=1" "1" yes yes

echo "builder-image tests passed"
