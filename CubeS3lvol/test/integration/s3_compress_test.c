/* Copyright (c) 2026 Tencent Inc.
 * SPDX-License-Identifier: Apache-2.0 */
/*
 * Chunk-object compression helpers (lib/s3bsdev/s3_compress.c): which keys are
 * compressed, the liblz4 round trip the S3 client relies on, and the worker
 * pool's start / drain / restart. No S3; QAT only when the host has it.
 */

#include "s3_compress.h"
#include "s3lvol/s3_spawner.h"
#ifdef S3LVOL_WITH_QAT
#include "s3_qat_lz4.h"
#include <lz4.h>
#endif

#include <errno.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define CHUNK (1u << 20)

static int g_pass, g_fail;

static void
check_true(const char *what, bool ok)
{
	if (ok) {
		g_pass++;
		printf("\t[PASS] %s\n", what);
	} else {
		g_fail++;
		printf("\t[FAIL] %s\n", what);
	}
}

static void
test_keys(void)
{
	printf("[1] only block objects are compressed\n");
	check_true("data chunk",
		   s3c_key_is_chunk("rcow-1/data/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"));
	check_true("export chunk",
		   s3c_key_is_chunk("rcow-1/exports/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9/00000000000000a1"));
	check_true("export manifest is not",
		   !s3c_key_is_chunk("exports/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9.json"));
	check_true("prefixed export manifest is not",
		   !s3c_key_is_chunk("rcow-1/exports/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9.json"));
	check_true("checkpoint is not", !s3c_key_is_chunk("rcow-1/meta/checkpoint"));
	check_true("export lease is not",
		   !s3c_key_is_chunk("rcow-1/meta/exports/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9.lease"));
	check_true("data key without a uuid is not", !s3c_key_is_chunk("rcow-1/data/owner"));
	check_true("unprefixed data key is not",
		   !s3c_key_is_chunk("data/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"));
	check_true("export index must be 16 hex digits",
		   !s3c_key_is_chunk("rcow-1/exports/0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9/a1"));
	check_true("compression is off until s3c_init()", !s3c_enabled() && !s3c_decode_enabled());
}

static void
test_round_trip(void)
{
	char *src = malloc(CHUNK), *out = malloc(CHUNK);
	size_t cap = s3c_bound(CHUNK);
	char *z = malloc(cap);
	int n;

	printf("[2] compressible chunk round-trips\n");
	for (size_t i = 0; i < CHUNK; i++) {
		src[i] = (i % 4096) < 1024 ? (char)(i * 7) : 0;
	}
	n = s3c_compress(src, CHUNK, z, cap);
	check_true("compresses to a smaller object", n > 0 && (size_t)n < CHUNK);
	check_true("decompresses to the original", n > 0 &&
		   s3c_decompress(z, (size_t)n, out, CHUNK) == 0 && memcmp(src, out, CHUNK) == 0);
	check_true("a wrong raw length is an error", n > 0 &&
		   s3c_decompress(z, (size_t)n, out, CHUNK - 1) != 0);
	check_true("a truncated object is an error", n > 1 &&
		   s3c_decompress(z, (size_t)n / 2, out, CHUNK) != 0);

	printf("[3] incompressible chunk stays raw\n");
	srand(1);
	for (size_t i = 0; i < CHUNK; i++) {
		src[i] = (char)rand();
	}
	check_true("random data is not stored compressed", s3c_compress(src, CHUNK, z, cap) < 0);

	free(src);
	free(out);
	free(z);
}

#ifdef S3LVOL_WITH_QAT
/* Passes with and without QAT on the host: either QAT output decodes with
 * liblz4, or QAT is reported unavailable and every call defers to software. */
static void
test_qat(void)
{
	char *src = malloc(CHUNK), *out = malloc(CHUNK);
	size_t cap = s3c_bound(CHUNK);
	char *z = malloc(cap);
	int rc, n;

	printf("[4] QAT build: QAT output or a clean fallback\n");
	for (size_t i = 0; i < CHUNK; i++) {
		src[i] = (i % 4096) < 1024 ? (char)(i * 7) : 0;
	}
	rc = qlz4_init(1, 1);
	n = qlz4_compress(src, CHUNK, z, (int)cap);
	if (rc > 0) {
		printf("\tQAT ready (%d instance)\n", rc);
		check_true("QAT output decodes with liblz4", n > 0 &&
			   LZ4_decompress_safe(z, out, n, CHUNK) == (int)CHUNK &&
			   memcmp(src, out, CHUNK) == 0);
	} else {
		printf("\tQAT not available: %s\n", qlz4_strerror(rc));
		check_true("init reports a known error", rc >= QLZ4_EINST && rc <= QLZ4_ENOLIB);
		check_true("compress defers to software", n < 0);
		check_true("decompress defers to software", qlz4_decompress(z, 16, out, CHUNK) < 0);
	}
	free(src);
	free(out);
	free(z);
}
#endif

#define NTASKS 64

static int g_ran;

static void
count_task(void *arg)
{
	(void)arg;
	usleep(1000);
	__atomic_add_fetch(&g_ran, 1, __ATOMIC_RELAXED);
}

static int
submit_n(int n)
{
	int ok = 0;

	for (int i = 0; i < n; i++) {
		ok += s3c_submit(count_task, NULL) == 0;
	}
	return ok;
}

static void
test_pool(void)
{
	printf("[5] worker pool lifecycle\n");
	setenv("S3LVOL_COMPRESS_THREADS", "2", 1);
	check_true("init without a spawner fails", s3c_init() < 0);
	check_true("and refuses work", s3c_submit(count_task, NULL) == -ESHUTDOWN);

	if (s3_spawner_start(NULL) != 0) {
		check_true("spawner starts", false);
		return;
	}
	check_true("init on the spawner succeeds", s3c_init() == 0);
	check_true("a second init is refused", s3c_init() == -EBUSY);
	check_true("queued work is accepted", submit_n(NTASKS) == NTASKS);
	s3c_fini();
	check_true("fini runs everything queued before it", g_ran == NTASKS);
	check_true("work after fini is refused", s3c_submit(count_task, NULL) == -ESHUTDOWN);

	g_ran = 0;
	check_true("init after fini succeeds", s3c_init() == 0);
	check_true("the restarted pool runs work", submit_n(NTASKS) == NTASKS);
	s3c_fini();
	check_true("and drains it on fini", g_ran == NTASKS);
	s3_spawner_stop();
}

int
main(void)
{
	test_keys();
	test_round_trip();
#ifdef S3LVOL_WITH_QAT
	test_qat();
#endif
	test_pool();
	printf("\n%d passed, %d failed\n", g_pass, g_fail);
	return g_fail ? 1 : 0;
}
