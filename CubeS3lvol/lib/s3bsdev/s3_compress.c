/* Copyright (c) 2026 Tencent Inc.
 * SPDX-License-Identifier: Apache-2.0 */
/*
 *   Chunk-object LZ4 compression: worker pool and codec selection.
 *   See s3_compress.h.
 */

#include "spdk/stdinc.h"
#include "spdk/log.h"

#include <lz4.h>

#include "s3lvol/s3_spawner.h"
#include "s3_compress.h"
#ifdef S3LVOL_WITH_QAT
#include "s3_qat_lz4.h"
#endif

/* Below this QAT costs more than it saves; liblz4 handles it. */
#define S3C_QAT_MIN_LEN   (64u << 10)
#define S3C_MAX_THREADS   64

struct s3c_work {
	void (*fn)(void *);
	void *arg;
	struct s3c_work *next;
};

static bool g_enabled;
static bool g_decode;
static bool g_use_qat;
#ifdef S3LVOL_WITH_QAT
static int g_qat_state; /* 0 not started, 1 starting, 2 ready, 3 unavailable */
#endif
static int g_nthreads = 4;
static pthread_t g_workers[S3C_MAX_THREADS];
static int g_nworkers;

/* Under g_lock. g_accept gates s3c_submit(); g_stop makes idle workers exit. */
static bool g_accept;
static bool g_stop;
static pthread_mutex_t g_lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t g_cond = PTHREAD_COND_INITIALIZER;
static struct s3c_work *g_head, *g_tail;

bool
s3c_enabled(void)
{
	return g_enabled;
}

bool
s3c_decode_enabled(void)
{
	return g_decode;
}

static bool
is_uuid(const char *s, size_t len)
{
	if (len != 36) {
		return false;
	}
	for (size_t i = 0; i < len; i++) {
		bool dash = (i == 8 || i == 13 || i == 18 || i == 23);
		if (dash ? s[i] != '-' : !isxdigit((unsigned char)s[i])) {
			return false;
		}
	}
	return true;
}

/* <prefix>/data/<uuid> or <prefix>/exports/<uuid>/<16 hex>. Everything else
 * (meta/, checkpoints, manifests, leases) is JSON or small and stays raw. */
bool
s3c_key_is_chunk(const char *key)
{
	const char *last = strrchr(key, '/');
	const char *prev;
	size_t n;

	if (!last || last == key) {
		return false;
	}
	n = strlen(last + 1);
	for (prev = last - 1; prev > key && *prev != '/'; prev--) {
	}
	if (*prev != '/') {
		return false;
	}
	/* prev .. last is "/<component>" */
	if ((size_t)(last - prev - 1) == 4 && !strncmp(prev + 1, "data", 4)) {
		return is_uuid(last + 1, n);
	}
	if (n == 16 && is_uuid(prev + 1, (size_t)(last - prev - 1)) &&
	    prev - key >= 8 && !strncmp(prev - 8, "/exports", 8)) {
		for (size_t i = 0; i < 16; i++) {
			if (!isxdigit((unsigned char)last[1 + i])) {
				return false;
			}
		}
		return true;
	}
	return false;
}

size_t
s3c_bound(size_t len)
{
	return (size_t)LZ4_compressBound((int)len);
}

#ifdef S3LVOL_WITH_QAT
static void *
s3c_qat_start(void *arg)
{
	int rc;

	(void)arg;
	pthread_setname_np(pthread_self(), "s3c_qat");
	/* One instance per worker: each call holds one for its duration. */
	rc = qlz4_init(1, g_nthreads);
	if (rc > 0) {
		SPDK_NOTICELOG("s3c: QAT ready, %d dc instance(s)\n", rc);
	} else {
		SPDK_WARNLOG("s3c: QAT not available: %s; using liblz4\n", qlz4_strerror(rc));
	}
	__atomic_store_n(&g_qat_state, rc > 0 ? 2 : 3, __ATOMIC_RELEASE);
	return NULL;
}

/* QAT is started on first use, so a node that never touches an LZ4 object
 * never opens qatlib. qatlib start-up takes seconds; liblz4 covers until then. */
static bool
s3c_qat_ready(size_t len)
{
	int state = 0;
	pthread_t t;

	if (!g_use_qat || len < S3C_QAT_MIN_LEN) {
		return false;
	}
	if (__atomic_compare_exchange_n(&g_qat_state, &state, 1, false,
					__ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
		if (pthread_create(&t, NULL, s3c_qat_start, NULL) == 0) {
			pthread_detach(t);
		} else {
			__atomic_store_n(&g_qat_state, 3, __ATOMIC_RELEASE);
		}
		return false;
	}
	return state == 2;
}
#endif

int
s3c_compress(const void *src, size_t len, void *dst, size_t cap)
{
	int n = -1;

	if (len == 0 || len > INT32_MAX || cap > INT32_MAX) {
		return -1;
	}
#ifdef S3LVOL_WITH_QAT
	if (s3c_qat_ready(len)) {
		n = qlz4_compress(src, (int)len, dst, (int)cap);
	}
#endif
	if (n <= 0) {
		n = LZ4_compress_default(src, dst, (int)len, (int)cap);
	}
	return n > 0 && (size_t)n < len ? n : -1;
}

int
s3c_decompress(const void *src, size_t len, void *dst, size_t raw_len)
{
	int n = -1;

	if (len == 0 || len > INT32_MAX || raw_len > INT32_MAX) {
		return -1;
	}
#ifdef S3LVOL_WITH_QAT
	/* QAT rejects some blocks it did not write itself; liblz4 retries. */
	if (s3c_qat_ready(raw_len)) {
		n = qlz4_decompress(src, (int)len, dst, (int)raw_len);
	}
#endif
	if (n != (int)raw_len) {
		n = LZ4_decompress_safe(src, dst, (int)len, (int)raw_len);
	}
	return n == (int)raw_len ? 0 : -1;
}

int
s3c_submit(void (*fn)(void *), void *arg)
{
	struct s3c_work *w = malloc(sizeof(*w));

	if (!w) {
		return -ENOMEM;
	}
	w->fn = fn;
	w->arg = arg;
	w->next = NULL;
	pthread_mutex_lock(&g_lock);
	if (!g_accept) {
		pthread_mutex_unlock(&g_lock);
		free(w);
		return -ESHUTDOWN;
	}
	if (g_tail) {
		g_tail->next = w;
	} else {
		g_head = w;
	}
	g_tail = w;
	pthread_cond_signal(&g_cond);
	pthread_mutex_unlock(&g_lock);
	return 0;
}

static void *
s3c_worker(void *arg)
{
	char name[16];

	snprintf(name, sizeof(name), "s3c_wk%d", (int)(intptr_t)arg);
	pthread_setname_np(pthread_self(), name);

	for (;;) {
		struct s3c_work *w;

		pthread_mutex_lock(&g_lock);
		while (!g_head && !g_stop) {
			pthread_cond_wait(&g_cond, &g_lock);
		}
		if (!g_head) {
			pthread_mutex_unlock(&g_lock);
			break;
		}
		w = g_head;
		g_head = w->next;
		if (!g_head) {
			g_tail = NULL;
		}
		pthread_mutex_unlock(&g_lock);

		w->fn(w->arg);
		free(w);
	}
	return NULL;
}

/* Runs on the spawner, so the workers inherit its non-reactor affinity. */
static void *
s3c_start_workers(void *arg)
{
	int *rc = arg;

	for (g_nworkers = 0; g_nworkers < g_nthreads; g_nworkers++) {
		*rc = -pthread_create(&g_workers[g_nworkers], NULL, s3c_worker,
				      (void *)(intptr_t)g_nworkers);
		if (*rc != 0) {
			break;
		}
	}
	return rc;
}

/* Stop taking work, let the workers finish what is queued, then join them. */
static void
s3c_stop_workers(void)
{
	pthread_mutex_lock(&g_lock);
	g_accept = false;
	g_stop = true;
	pthread_cond_broadcast(&g_cond);
	pthread_mutex_unlock(&g_lock);

	for (int i = 0; i < g_nworkers; i++) {
		pthread_join(g_workers[i], NULL);
	}
	g_nworkers = 0;

	pthread_mutex_lock(&g_lock);
	g_stop = false;
	pthread_mutex_unlock(&g_lock);
}

int
s3c_init(void)
{
	const char *e = getenv("S3LVOL_COMPRESS");
	bool write_lz4 = false;
	int rc = 0;

	if (g_nworkers > 0) {
		return -EBUSY;
	}
	/* LZ4 chunks are always readable; S3LVOL_COMPRESS only picks how new ones are written. */
	if (e && !(write_lz4 = !strcasecmp(e, "lz4")) && strcasecmp(e, "none")) {
		SPDK_ERRLOG("s3c: S3LVOL_COMPRESS must be none|lz4, got '%s'\n", e);
		return -EINVAL;
	}
	if ((e = getenv("S3LVOL_COMPRESS_THREADS"))) {
		g_nthreads = atoi(e);
	}
	if (g_nthreads < 1 || g_nthreads > S3C_MAX_THREADS) {
		SPDK_ERRLOG("s3c: S3LVOL_COMPRESS_THREADS must be 1..%d\n", S3C_MAX_THREADS);
		return -EINVAL;
	}
#ifdef S3LVOL_WITH_QAT
	e = getenv("S3LVOL_COMPRESS_QAT");
	g_use_qat = !e || atoi(e) > 0;
#endif

	if (s3_spawner_run_task(s3c_start_workers, &rc) == NULL) {
		rc = -EPERM;
	}
	if (rc != 0) {
		SPDK_ERRLOG("s3c: cannot start %d worker(s): %d\n", g_nthreads, rc);
		s3c_stop_workers();
		return rc;
	}
	pthread_mutex_lock(&g_lock);
	g_accept = true;
	pthread_mutex_unlock(&g_lock);
	g_enabled = write_lz4;
	g_decode = true;
	SPDK_NOTICELOG("s3c: LZ4 %s for chunk objects, %d worker(s), %s\n",
		       write_lz4 ? "write+read" : "read only", g_nthreads,
		       g_use_qat ? "QAT on first use (liblz4 fallback)" : "liblz4");
	return 0;
}

void
s3c_fini(void)
{
	g_enabled = false;
	g_decode = false;
	s3c_stop_workers();
}
