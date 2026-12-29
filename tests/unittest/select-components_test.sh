#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Fixture checks for tests/unittest/select-components.sh.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SCRIPT="${ROOT}/tests/unittest/select-components.sh"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

select_sorted() {
	printf '%s\n' "$@" | bash "${SCRIPT}" | sort
}

assert_set() {
	local name="$1"
	shift
	local expected actual
	expected="$(printf '%s\n' "$@" | sort)"
	actual="$(select_sorted "${files[@]}")"
	if [[ "${expected}" != "${actual}" ]]; then
		echo "FAIL ${name}" >&2
		echo "expected:" >&2
		echo "${expected}" >&2
		echo "actual:" >&2
		echo "${actual}" >&2
		exit 1
	fi
	echo "ok ${name}"
}

assert_all() {
	local name="$1" actual
	actual="$(select_sorted "${files[@]}")"
	if [[ "${actual}" != "${all_sorted}" ]]; then
		fail "${name}: expected every component"
	fi
	echo "ok ${name}"
}

files=()

files=(Cubelet/services/cubebox/snapshot_base_memory.go)
assert_set "cubelet business file" cubelet

files=(Cubelet/pkg/cubecow/engine.go)
assert_set "cubelet cubecow binding" cubelet cubecow

files=(Cubelet/third_party/cubecow/include/cubecow.h)
assert_set "cubelet third_party cubecow" cubelet cubecow

files=(CubeMaster/pkg/selector/filter/diskfilter.go)
assert_set "cubemaster selector" CubeMaster CubeTemplateCenter

files=(CubeMaster/pkg/qos/qos.go)
assert_set "cubemaster qos" CubeMaster CubeTemplateCenter

files=(CubeMaster/cmd/cubemastercli/commands/cubebox/template.go)
assert_set "cubemaster cli" CubeMaster

files=(CubeMaster/tools/schedsim/main.go)
assert_set "cubemaster tools" CubeMaster

files=(CubeMaster/pkg/templatecenter/template_image_test.go)
assert_set "cubemaster test only" CubeMaster

files=(CubeMaster/pkg/service/sandbox/envd_sidecar.go)
assert_set "cubemaster sandbox service" CubeMaster CubeTemplateCenter

files=(CubeMaster/pkg/templatecenter/store.go)
assert_set "cubemaster imported package" CubeMaster CubeTemplateCenter

files=(CubeMaster/pkg/service/sandbox/types/types.go)
assert_set "cubemaster sandbox types" CubeMaster CubeTemplateCenter

files=(CubeMaster/go.mod)
assert_set "cubemaster go.mod" CubeMaster CubeTemplateCenter

files=(Makefile Cubelet/cmd/cubelet/main.go)
assert_set "makefile plus cubelet" cubelet

all_sorted="$(bash "${SCRIPT}" --all | sort)"
files=(Makefile)
actual="$(select_sorted "${files[@]}")"
if [[ "${actual}" != "${all_sorted}" ]]; then
	fail "makefile only should select every component"
fi
echo "ok makefile only"

for required in cubevs kernelcmdline sandboxrestart snapshotmode; do
	if ! grep -qx "${required}" <<<"${all_sorted}"; then
		fail "--all missing ${required}"
	fi
done
echo "ok all includes cubevs sandboxrestart snapshotmode"

files=(docker/Dockerfile.builder)
actual="$(select_sorted "${files[@]}")"
if [[ "${actual}" != "${all_sorted}" ]]; then
	fail "builder dockerfile should select every component"
fi
echo "ok builder dockerfile"

files=(.github/workflows/unit-test-check.yml Cubelet/cmd/cubelet/main.go)
actual="$(select_sorted "${files[@]}")"
if [[ "${actual}" != "${all_sorted}" ]]; then
	fail "workflow edit should select every component"
fi
echo "ok workflow file forces all"

files=(pkgs/CubeLog/log.go)
assert_set "cubelog consumers" \
	CubeMaster CubeOps CubeTemplateCenter OpsAgent cubelet cubelog

files=(pkgs/proto/api.proto)
assert_set "proto consumers" \
	CubeMaster CubeTemplateCenter cubelet proto volume-cos-rpc volume-juicefs

files=(pkgs/sandboxrestart/policy.go)
assert_set "sandboxrestart consumers" \
	CubeMaster CubeTemplateCenter cubelet sandboxrestart

files=(pkgs/snapshotmode/mode.go)
assert_set "snapshotmode consumers" \
	CubeMaster CubeTemplateCenter cubelet snapshotmode

files=(pkgs/telemetry/telemetry.go)
assert_set "telemetry consumers" \
	CubeMaster CubeTemplateCenter cubelet telemetry

files=(pkgs/kernelcmdline/policy.go)
assert_set "kernelcmdline consumers" \
	CubeMaster CubeTemplateCenter cubelet kernelcmdline

files=(Makefile pkgs/kernelcmdline/policy.go)
assert_set "makefile plus kernelcmdline fanout" \
	CubeMaster CubeTemplateCenter cubelet kernelcmdline

files=(examples/volume/cos/rpc/main.go)
assert_set "cos rpc example" volume-cos-rpc

files=(pkgs/cubedb/dao/dao.go)
assert_set "cubedb consumers" cubedb CubeOps CubeMaster CubeTemplateCenter

files=(pkgs/redisx/client.go)
assert_set "redisx consumers" redisx CubeOps CubeMaster CubeTemplateCenter

files=(pkgs/blobstore/gateway/gateway.go)
assert_set "blobstore consumers" blobstore CubeOps CubeMaster CubeTemplateCenter

files=(CubeNet/cubevs/policy.go)
assert_set "cubevs and cubelet" cubevs cubelet

files=(CubeNet/src/connect.bpf.c)
assert_set "cubenet helpers" cubelet

files=(cubecow/src/lib.rs)
assert_set "cubecow crate" cubecow

files=(CubeAPI/main.go)
assert_set "cubeapi" CubeAPI

files=(CubeOps/main.go)
assert_set "cubeops" CubeOps

files=(OpsAgent/main.go)
assert_set "opsagent" OpsAgent

files=(CubeProxy/src/main.lua)
assert_set "cubeproxy" CubeProxy

files=(CubeTemplateCenter/cmd/main.go)
assert_set "cubetemplatecenter" CubeTemplateCenter

files=(CubeShim/src/lib.rs)
assert_set "cubeshim" CubeShim

files=(agent/src/main.rs)
assert_set "agent" agent

files=(hypervisor/src/main.rs)
assert_set "hypervisor" hypervisor

files=(examples/volume/s3/main.go)
assert_set "volume-s3" volume-s3

files=(examples/volume/nfs/main.go)
assert_set "volume-nfs" volume-nfs

files=(examples/volume/juicefs/controller/main.go)
assert_set "volume-juicefs" volume-juicefs

files=(CubeEgress/init.sh)
assert_set "cubeegress" cubeegress

files=(tests/perf/bench.sh)
assert_set "cubebench" cubebench

for path in examples/cube-bench/main.go scripts/cow_pages.py scripts/test_cow_pages.py \
    scripts/source-training/source_training.py deploy/one-click/install.sh \
    deploy/one-click/build-release-bundle-arm64.sh \
    deploy/one-click/scripts/one-click/configure-source-training.sh \
    deploy/one-click/tests/test_source_training_install.sh; do
    files=("$path")
    assert_set "cubebench triggered by $path" cubebench
done

files=(.github/workflows/build-builder-image.yml)
assert_all "builder workflow forces all"

files=(tests/unittest/select-components.sh)
assert_all "selector forces all"

files=(tests/unittest/unit-test-matrix.jq)
assert_all "matrix filter forces all"

files=(tests/unittest/run.sh)
assert_set "run.sh no-op"

files=(tests/unittest/unit-test-matrix_test.sh)
assert_set "matrix test no-op"

files=(unknown/path.go)
assert_set "unknown path"

files=(CubeMasterX/x.go)
assert_set "component prefix boundary"

files=()
assert_set "empty input"

files=(CubeMaster/go.sum)
assert_set "cubemaster go.sum" CubeMaster CubeTemplateCenter

files=(Cubelet/pkg/cubecow/a.go Cubelet/pkg/cubecow/b.go)
assert_set "duplicate paths are deduplicated" cubelet cubecow

if bash "${SCRIPT}" foo >/dev/null 2>&1; then
	fail "positional argument should fail"
fi
echo "ok rejects positional argument"

files=(Makefile CubeProxy/src/main.lua)
assert_all "makefile plus host-only component"

files=(Makefile tests/perf/bench.sh)
assert_all "makefile plus cubebench"

files=(Makefile CubeEgress/init.sh)
assert_all "makefile plus cubeegress"

files=(Makefile CubeProxy/src/main.lua Cubelet/cmd/cubelet/main.go)
assert_set "makefile plus host and builder" CubeProxy cubelet

files=(Makefile pkgs/proto/api.proto)
assert_set "makefile plus proto fanout" \
	CubeMaster CubeTemplateCenter cubelet proto volume-cos-rpc volume-juicefs

files=(Makefile pkgs/cubedb/dao/dao.go)
assert_set "makefile plus cubedb fanout" \
	CubeMaster CubeOps CubeTemplateCenter cubedb

files=(Makefile pkgs/CubeLog/log.go)
assert_set "makefile plus cubelog fanout" \
	CubeMaster CubeOps CubeTemplateCenter OpsAgent cubelet cubelog

if bash "${SCRIPT}" --all extra >/dev/null 2>&1; then
	fail "--all with extra args should fail"
fi
echo "ok --all rejects extra args"

jq_filter="${ROOT}/tests/unittest/unit-test-matrix.jq"
while IFS= read -r name; do
	count="$(grep -Ec "(if|elif) \\. == \"${name}\" then" "${jq_filter}" || true)"
	if [[ "${count}" -ne 2 ]]; then
		fail "matrix filter maps ${name} ${count} times, want 2 (display_name and make_target)"
	fi
done < <(bash "${SCRIPT}" --all)
echo "ok all components have jq display_name and make_target"

echo "select-components tests passed"
