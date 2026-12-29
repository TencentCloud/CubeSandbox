#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Select Unit Test Check components from changed paths.
#
#   tests/unittest/select-components.sh --all
#   printf '%s\n' path/a path/b | tests/unittest/select-components.sh
#
# Prints one component name per line. Prints nothing when no component runs.
# The workflow turns these names into the arch/variant matrix.

set -euo pipefail

declare -A seen=()
components=()

add_component() {
	local name="$1"
	if [[ -z "${seen[$name]+x}" ]]; then
		seen["$name"]=1
		components+=("$name")
	fi
}

add_all_components() {
	add_component "CubeAPI"
	add_component "CubeOps"
	add_component "OpsAgent"
	add_component "CubeProxy"
	add_component "CubeMaster"
	add_component "CubeTemplateCenter"
	add_component "CubeShim"
	add_component "cubecow"
	add_component "cubelog"
	add_component "cubedb"
	add_component "blobstore"
	add_component "redisx"
	add_component "kernelcmdline"
	add_component "cubelet"
	add_component "cubevs"
	add_component "agent"
	add_component "hypervisor"
	add_component "volume-s3"
	add_component "volume-nfs"
	add_component "volume-cos-rpc"
	add_component "volume-juicefs"
	add_component "proto"
	add_component "cubebench"
	add_component "cubeegress"
	add_component "sandboxrestart"
	add_component "snapshotmode"
	add_component "telemetry"
}

add_shared_module_consumers() {
	# CubeMaster, Cubelet and CubeTemplateCenter replace these modules.
	add_component "CubeMaster"
	add_component "cubelet"
	add_component "CubeTemplateCenter"
}

# Mirrors requires_builder in tests/unittest/unit-test-matrix.jq.
component_needs_builder() {
	case "$1" in
	CubeProxy | cubelog | cubedb | blobstore | redisx | kernelcmdline | proto | cubebench | cubeegress | sandboxrestart | snapshotmode | telemetry)
		return 1
		;;
	*)
		return 0
		;;
	esac
}

if [[ "${1:-}" == "--all" ]]; then
	if [[ "$#" -ne 1 ]]; then
		echo "usage: select-components.sh [--all]" >&2
		echo "       changed paths on stdin, one per line" >&2
		exit 1
	fi
	add_all_components
	printf '%s\n' "${components[@]}"
	exit 0
fi
if [[ "$#" -gt 0 ]]; then
	echo "usage: select-components.sh [--all]" >&2
	echo "       changed paths on stdin, one per line" >&2
	exit 1
fi

makefile_changed=0

while IFS= read -r file || [[ -n "${file}" ]]; do
	[[ -n "${file}" ]] || continue
	case "${file}" in
	docker/Dockerfile.builder | .github/workflows/build-builder-image.yml | .github/workflows/unit-test-check.yml | tests/unittest/select-components.sh | tests/unittest/unit-test-matrix.jq)
		# Builder image, the selector, or the matrix filter. These are the CI
		# contract; run everything to validate the mapping.
		add_all_components
		;;
	Makefile)
		# Do not upgrade a diff that already selected a builder lane. A
		# Makefile-only diff still runs the full set below. If the selected set
		# is host-only, the guard below also falls back to the full set.
		makefile_changed=1
		;;
	tests/unittest/run.sh | tests/unittest/select-components_test.sh | tests/unittest/unit-test-matrix_test.sh)
		# Validated on their own; they do not select component lanes.
		;;
	CubeAPI/*)
		add_component "CubeAPI"
		;;
	CubeOps/*)
		add_component "CubeOps"
		;;
	OpsAgent/*)
		add_component "OpsAgent"
		;;
	pkgs/cubedb/*)
		# cubedb is consumed locally by CubeOps, CubeMaster and
		# CubeTemplateCenter (replace => ../pkgs/cubedb).
		add_component "cubedb"
		add_component "CubeOps"
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		;;
	pkgs/redisx/*)
		add_component "redisx"
		add_component "CubeOps"
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		;;
	pkgs/blobstore/*)
		add_component "blobstore"
		add_component "CubeOps"
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		;;
	CubeProxy/*)
		add_component "CubeProxy"
		;;
	CubeMaster/*_test.go)
		# Importers compile non-test files only.
		add_component "CubeMaster"
		;;
	CubeMaster/cmd/* | CubeMaster/tools/*)
		# Outside CubeTemplateCenter's compile closure.
		add_component "CubeMaster"
		;;
	CubeMaster/*)
		# Includes transitive CubeMaster packages that CubeTemplateCenter
		# compiles via replace => ../CubeMaster, plus go.mod and go.sum.
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		;;
	CubeTemplateCenter/*)
		add_component "CubeTemplateCenter"
		;;
	CubeShim/*)
		add_component "CubeShim"
		;;
	CubeNet/cubevs/*)
		# cubevs is its own Go module. Cubelet embeds that runtime.
		add_component "cubevs"
		add_component "cubelet"
		;;
	CubeNet/*)
		# Cubelet/network/runtime exercises the CubeNet eBPF helpers.
		add_component "cubelet"
		;;
	pkgs/CubeLog/*)
		# Consumers import CubeLog via replace => ../pkgs/CubeLog.
		add_component "cubelog"
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		add_component "cubelet"
		add_component "CubeOps"
		add_component "OpsAgent"
		;;
	pkgs/proto/*)
		# Importer go test does not run a dependency's _test.go files.
		add_component "proto"
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		add_component "cubelet"
		add_component "volume-cos-rpc"
		add_component "volume-juicefs"
		;;
	pkgs/sandboxrestart/*)
		add_component "sandboxrestart"
		add_shared_module_consumers
		;;
	pkgs/snapshotmode/*)
		add_component "snapshotmode"
		add_shared_module_consumers
		;;
	pkgs/telemetry/*)
		add_component "telemetry"
		add_shared_module_consumers
		;;
	pkgs/kernelcmdline/*)
		# Run the shared policy's own tests plus the consumers that compile it.
		# Importer go test never runs a dependency's _test.go files.
		add_component "kernelcmdline"
		add_component "CubeMaster"
		add_component "CubeTemplateCenter"
		add_component "cubelet"
		;;
	cubecow/*)
		add_component "cubecow"
		;;
	Cubelet/pkg/cubecow/* | Cubelet/third_party/cubecow/*)
		# Go bindings and the imported crate. Other Cubelet files do not.
		add_component "cubelet"
		add_component "cubecow"
		;;
	Cubelet/*)
		add_component "cubelet"
		;;
	agent/*)
		add_component "agent"
		;;
	hypervisor/*)
		add_component "hypervisor"
		;;
	examples/volume/s3/*)
		add_component "volume-s3"
		;;
	examples/volume/nfs/*)
		add_component "volume-nfs"
		;;
	examples/volume/cos/rpc/*)
		add_component "volume-cos-rpc"
		;;
	examples/volume/juicefs/controller/*)
		add_component "volume-juicefs"
		;;
	CubeEgress/*)
		add_component "cubeegress"
		;;
	tests/perf/*|examples/cube-bench/*|scripts/cow_pages.py|scripts/test_cow_pages.py|scripts/source-training/*|\
	deploy/one-click/install.sh|deploy/one-click/build-release-bundle*.sh|\
	deploy/one-click/scripts/one-click/configure-source-training.sh|deploy/one-click/tests/test_source_training_install.sh)
		add_component "cubebench"
		;;
	esac
done

if [[ "${makefile_changed}" -eq 1 ]]; then
	# A Makefile change can alter a shared builder recipe. Keep the narrowed
	# set only when it already contains a builder lane; otherwise run all.
	selected_needs_builder=0
	if [[ "${#components[@]}" -gt 0 ]]; then
		for component in "${components[@]}"; do
			if component_needs_builder "${component}"; then
				selected_needs_builder=1
				break
			fi
		done
	fi
	if [[ "${selected_needs_builder}" -eq 0 ]]; then
		# Reset both arrays: keeping seen would make add_component skip names
		# that were already selected, leaving a partial set.
		components=()
		seen=()
		add_all_components
	fi
fi

if [[ "${#components[@]}" -eq 0 ]]; then
	exit 0
fi
printf '%s\n' "${components[@]}"
