#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Regenerates meta-3dev.erofs with mkfs.erofs 1.9.4 and the converter
# parameters pinned in converter.go: three tiny layer blobs (20 KiB, 16 KiB,
# 8 KiB; the last plays the inject layer) merged by rebuild mode. Only the
# 4 KiB meta is kept as test data.
# Usage: gen-meta.sh <output-dir>
set -euo pipefail
export TZ=UTC
out=$(cd "$1" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
mkdir -p l0/etc l0/bin l1/etc l2/opt
printf 'hello\n' >l0/etc/hostname
head -c 9000 /dev/zero | tr '\0' a >l0/bin/tool
printf 'x\n' >l1/etc/motd
head -c 5000 /dev/zero | tr '\0' b >l1/etc/big
printf 'envd\n' >l2/opt/envd
find l0 l1 l2 -exec touch -h -t 202601010000 {} +
layer_args=(--tar=f --aufs -b4096 -Enoinline_data -T0 --mkfs-time --quiet)
for i in 0 1 2; do
	(cd "l$i" && COPYFILE_DISABLE=1 tar --format=pax -cf - .) |
		mkfs.erofs "${layer_args[@]}" -U "6f3c0d2e-6b8b-4f3c-9b8e-2f1f0e5a9c1$i" "b$i.erofs"
done
mkfs.erofs -b4096 -T0 --mkfs-time --quiet --ovlfs-strip=1 \
	-U 6f3c0d2e-6b8b-4f3c-9b8e-2f1f0e5a9c19 meta.erofs b0.erofs b1.erofs b2.erofs
ls -l b0.erofs b1.erofs b2.erofs meta.erofs
cp meta.erofs "$out/meta-3dev.erofs"
