#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Runs the Cubelet tests that need a real FICLONERANGE: the reflink probe and
# a layered EROFS prepare that reflinks its blobs into the composite image.
# They need a reflink-capable filesystem, so this script makes a loopback XFS
# with reflink=1, points CUBELET_REFLINK_TEST_DIR at it and removes it again.
#
# Needs root, loop devices (a privileged container) and mkfs.xfs (the builder
# image installs xfsprogs). Run by `make cubelet-mount-test`.
set -euo pipefail

if ! command -v mkfs.xfs >/dev/null 2>&1; then
	echo "mkfs.xfs not found: rebuild the builder image (docker/Dockerfile.builder installs xfsprogs)" >&2
	exit 1
fi

cubelet_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d /tmp/cubelet-reflink.XXXXXX)"
image="${work}/xfs.img"
mnt="${work}/mnt"

cleanup() {
	if grep -qs " ${mnt} " /proc/mounts; then
		umount "${mnt}" || umount -l "${mnt}" || true
	fi
	rm -rf "${work}"
}
trap cleanup EXIT

mkdir -p "${mnt}"
# xfsprogs refuses filesystems below 300 MiB.
truncate -s 512M "${image}"
mkfs.xfs -q -m reflink=1 "${image}"
mount -o loop "${image}" "${mnt}"

cd "${cubelet_dir}"
# -v plus the PASS check proves the tests ran instead of skipping.
out="$(CUBELET_REFLINK_TEST_DIR="${mnt}" CI=true go test -count=1 -v \
	-run '^(TestCloneRangeOnReflinkCapableFilesystem|TestPrepareWithRealFICloneRange)$' \
	./pkg/reflink ./internal/cube/server/images/erofsimage 2>&1)" || {
	printf '%s\n' "${out}"
	exit 1
}
printf '%s\n' "${out}"
for test in TestCloneRangeOnReflinkCapableFilesystem TestPrepareWithRealFICloneRange; do
	if ! grep -q -- "--- PASS: ${test} " <<<"${out}"; then
		echo "${test} did not run on the reflink filesystem" >&2
		exit 1
	fi
done
