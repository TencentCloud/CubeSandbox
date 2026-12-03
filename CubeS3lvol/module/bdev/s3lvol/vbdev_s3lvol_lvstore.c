/* Copyright (c) 2026 Tencent Inc.
 * SPDX-License-Identifier: Apache-2.0 */
/*
 *   vbdev_s3lvol_lvstore -- the lvstore and lvol lifecycle
 *
 *   Chain: s3_client_get_or_create -> s3_bs_dev_create -> spdk_lvs_init ->
 *   spdk_lvol_create -> vbdev_s3lvol_bdev_register
 *
 *   === Why maintain our own lvstore list ===
 *
 *   The upstream lvstore<->bdev pairing table g_spdk_lvol_pairs is static
 *   private (vbdev_lvol.c); no external API can insert entries, so the
 *   built-in bdev_lvol_* RPCs are unavailable to us. We keep our own copy for
 *   the bespoke RPCs to look up.
 *
 *   === Why not use the upstream vbdev_lvs_create() ===
 *
 *   It assumes the lvstore sits on a real bdev: it builds its own bs_dev with
 *   spdk_bdev_create_bs_dev_ext() and then unconditionally dereferences
 *   bs_dev->get_base_bdev() (vbdev_lvol.c). Our bs_dev has no bdev
 *   underneath; get_base_bdev is NULL and it would segfault. spdk_lvs_init()
 *   itself only needs a struct spdk_bs_dev *, so the wrapper is bypassed and
 *   it is called directly.
 */

#include "spdk/stdinc.h"
#include "spdk/bdev_module.h"
#include "spdk/blob.h"
#include "spdk/log.h"
#include "spdk/lvol.h"
#include "spdk/string.h"
#include "spdk/thread.h"

#include "spdk_internal/lvolstore.h"

#include "s3lvol/s3_bs_dev.h"
#include "s3lvol/s3_checkpoint.h"
#include "s3lvol/s3_chunk_map.h"
#include "s3lvol/s3_client.h"
#include "s3lvol/s3_export.h"
#include "s3lvol/s3_owner.h"
#include "s3lvol/s3_journal.h"
#include "s3lvol/s3_local_dev.h"
#include "s3lvol/s3_types.h"
#include "s3lvol/s3_wal.h"
#include "s3lvol/s3_writeback.h"

#include "vbdev_s3lvol.h"

struct lvol_destroy_op;
struct lvol_destroy_waiter;

struct s3lvol_lvstore {
	struct spdk_lvol_store  *lvs;
	struct spdk_bs_dev      *bs_dev;
	struct s3_client        *client;
	char                    *name;

	/* Copy of lvs->uuid, taken once the blobstore is open.
	 *
	 * Needed because the unload path clears lvs->lvs before
	 * s3lvol_lvstore_free() runs, and the free is where this lvstore's
	 * pending-delete marks are dropped -- reading the uuid off lvs->lvs
	 * there would read NULL and skip the cleanup. Stays all-zero on the
	 * setup error paths, which never got as far as an open blobstore. */
	struct spdk_uuid         uuid;

	/* The namespace this lvstore was created in. An import defaults to the
	 * same namespace, which is the common case. The COS target is resolved
	 * from this name through rcow_namespace_to_target(). */
	char                    *ns_name;

	/* Auto-generated blobstore name (bstore_XXXXXXXX). Used for spdk_lvs_init
	 * and spdk_lvs_load_ext; the user never sees it. */
	char                    *bs_name;

	/* Local device carrying the metadata journal and the WAL.
	 *
	 * All NULL when the lvstore was created without a wal_bdev, which leaves
	 * it in the direct-to-S3 mode: no crash safety and no protection against
	 * concurrent partial-chunk writes. Only useful for smoke testing against
	 * S3 without a local disk. */
	struct s3_local_dev     *local_dev;
	struct s3_journal       *journal;
	struct s3_wal           *wal;

	/* True once <name>/meta/owner in S3 says this process owns the lvstore.
	 * Tracked so release can verify the exact claim and publish its
	 * nonce-specific clean-release proof before completing teardown. */
	bool                    owner_held;
	/* Exact document confirmed by acquire. Release must present this identity
	 * so a late cleanup can detect a later force takeover. */
	struct s3_owner_info    owner_identity;
	/* Admission closes before the asynchronous drain starts. Without this,
	 * an export/import/derive/decouple can enter after unload's pending-work
	 * checks and retain raw lvstore pointers past s3lvol_lvstore_free(). */
	bool                    unloading;
	size_t                  derive_inflight;
	/* esnap clones whose bdev is not registered yet. The decouple quiesce
	 * set waits for these, then refuses any further import of that export. */
	size_t                  import_clone_inflight;
	TAILQ_HEAD(, s3lvol_lvol_open_failure) open_failures;
	struct s3lvol_lvol_open_failure *open_failure_storage;
	struct lvol_destroy_op *destroy_op;
	TAILQ_HEAD(, lvol_destroy_waiter) destroy_queue;
	bool                    destroy_kicking;
	bool                    destroy_completing;

	TAILQ_ENTRY(s3lvol_lvstore) link;
};

static TAILQ_HEAD(, s3lvol_lvstore) g_lvstores = TAILQ_HEAD_INITIALIZER(g_lvstores);

/* Hot-prepare state. Declared here rather than beside the prepare chain below
 * because s3lvol_lvstore_unload() guards on g_hot_prepare_active, and an unload
 * can be requested at any point in the attach/prepare lifetime. */
static bool g_hot_prepare_active;
static bool g_hot_prepare_done;

#define LVS_OPEN_MAX_INFLIGHT 16
#define LVS_OPEN_MAX_ATTEMPTS 32
#define LVS_OPEN_RETRY_US     10000
#define LVS_OPEN_TIMEOUT_SEC  30

enum lvol_open_state {
	LVOL_OPEN_INITIAL,
	LVOL_OPEN_INFLIGHT,
	LVOL_OPEN_RETRY,
	LVOL_OPEN_DONE,
};

struct lvol_open_item {
	struct lvs_setup_ctx *setup;
	struct spdk_lvol     *lvol;
	struct s3lvol_lvol_open_failure *failure;
	enum lvol_open_state  state;
	uint32_t              attempts;
};

/* State carried across the create *or* attach chain. The lvstore is only
 * published in g_lvstores once blobstore is up.
 *
 * Both chains share this, and with it the whole unwind (lvs_setup_fail and
 * friends). That is not just to save code: the unwind is the part that is easy to
 * get wrong -- what has to be released depends on how far the chain got, and the
 * bs_dev teardown is asynchronous -- and having two copies of it would mean the
 * rarely exercised one silently rots.
 *
 * The caller's opts do not outlive the first callback, so whatever later steps
 * need is copied in here. */
struct lvs_setup_ctx {
	struct s3lvol_lvstore   *lvs;
	s3lvol_lvs_op_cb         cb_fn;
	void                    *cb_arg;

	struct s3_lvs_opts       opts;
	char                    *wal_bdev_name;
	char                    *cache_bdev_name;
	uint64_t                 journal_size;
	uint64_t                 wal_size;

	/* Attach only. */
	bool                     attaching;
	/* Re-entry guard while the process-shared ring is replayed before
	 * blobstore is allowed to issue reads. */
	bool                     writeback_recovered;
	/* Create only: recovery metadata was committed before blobstore init and
	 * must be removed if a later setup stage fails. */
	bool                     bstore_recorded;
	/* Take the lvstore over even if S3 says somebody else holds it. */
	bool                     force;
	/* Journal LSN to replay from, i.e. what the last checkpoint covered. */
	uint64_t                 from_lsn;
	/* uuid recorded on the local device; all-zeroes when the create never got
	 * as far as writing it back. */
	struct spdk_uuid         expect_uuid;
	/* Create only: s3_head() writes the object size here. Unused -- only the
	 * status matters -- but it has to outlive the async call, so it cannot be
	 * a local in lvs_create_prefix_check(). */
	uint64_t                 prefix_probe_size;
	/* Attach only: bounded lvol-open scheduler. spdk_lvol_open() can complete
	 * inline, including with a NULL callback lvol on request-allocation
	 * failure, so each callback owns an explicit item rather than relying on
	 * the callback handle. */
	struct lvol_open_item   *open_items;
	size_t                   open_items_count;
	size_t                   open_initial_next;
	uint32_t                 open_inflight;
	bool                     open_pumping;
	struct spdk_poller      *open_retry_poller;
	uint64_t                 open_deadline_ticks;
	uint32_t                 lvols_ok;
	uint32_t                 lvols_failed;
#ifdef DEBUG
	char                     test_open_fail_name[SPDK_LVOL_NAME_MAX];
	uint32_t                 test_open_fail_attempts;
#endif

	/* Carried through the unwind: the bs_dev teardown is asynchronous, so the
	 * failure that started it has to be remembered somewhere. */
	int                      status;
};

/* ==========================================================================
 * Destroy (rcow_delete_lvstore)
 *
 * Unloads the lvstore and then deletes the S3 objects it owned, as opposed to
 * unload, which keeps everything and expects a later attach.
 *
 * The object list is derived rather than listed: the data objects come from
 * walking the chunk map (which names every chunk this lvstore has written)
 * and the metadata objects are the four fixed keys, plus one manifest per
 * registered export.
 *
 * What it does *not* cover is orphans -- an object whose mapping never made it
 * into the chunk map, e.g. a create-once delete that failed, or a flush that
 * was cut short before its journal record landed. Those are exactly what GC is
 * for, and until GC exists a destroy can leave some behind. Said plainly here
 * rather than implied, because "delete" reads like it reclaims everything.
 *
 * === Why the unload comes first===
 *
 * The obvious order -- delete, then unload -- is wrong twice over, and the first
 * version of this code had both faults:
 *
 *   - Unload *reads* what it is about to rewrite. Deleting first turns those
 *     metadata reads into 404s, the chunk map is then reported as inconsistent
 *     ("the chunk map entry is wrong"), and spdk_lvs_unload() fails with
 *     -ENOENT. The lvstore is then left in the registry with its data already
 *     gone: unloadable, unattachable, and still listed.
 *
 *   - Unload *writes*. Blobstore flushes its final metadata during unload, those
 *     writes go through create-once like any other, and each one lands as a new
 *     object with a new uuid. Anything enumerated before the unload therefore
 *     misses them -- one leaked object per destroy, every time.
 *
 * So: unload first, take the object list from the final chunk map through
 * s3_bs_dev_set_reap_cb() (the one instant it is both complete and still
 * readable), and delete afterwards. Two consequences follow from the unload
 * having already finished when the deletes are issued:
 *
 *   - The lvstore is freed by then, so nothing here may touch it afterwards.
 *     Everything needed later -- its name, its client -- is taken up front, and
 *     the client is held through a reference of our own.
 *
 *   - A failed unload is now recoverable: nothing has been deleted yet, so the
 *     destroy simply reports the failure and leaves the lvstore intact.
 * ========================================================================== */

/* Same bound as the one s3_bs_dev.c uses for the keys it builds. */
#define LVS_DESTROY_KEY_MAX 512

struct lvs_destroy_ctx {
	/* Copies, because the unload frees the lvstore before the deletes run. */
	char                   *lvs_name;
	struct spdk_uuid         lvs_uuid;
	struct s3_client*client;

	spdk_lvs_op_complete    cb_fn;
	void                   *cb_arg;

	/* The keys to delete, collected in two stages: the fixed metadata and the
	 * export manifests up front (the export registry is freed with the
	 * lvstore), the data objects from the final chunk map during the unload. */
	char                **keys;
	uint32_t                n_keys;
	uint32_t                cap_keys;

	uint32_t                inflight;
	bool                    issued_all;

	/* Set once the unload succeeded, which is what makes the deletes safe to
	 * issue and the bstore entry safe to remove. */
	bool                    unloaded;

	/* The bs_dev the reap callback was registered on, kept so the failure path
	 * can unregister it: the callback is armed before the unload and would
	 * otherwise outlive this ctx, which the failure path frees. */
	struct spdk_bs_dev     *bs_dev;

	/* Set when a key could not be recorded. Kept apart from delete_status
	 * because the object is not merely undeleted, it is unaccounted for: no
	 * retry of this destroy will find it, only GC will. */
	bool                    lost_keys;

	/* First delete error. Does not stop the remaining deletes: the lvstore is
	 * already unloaded, so stopping would leave strictly more behind. */
	int                     delete_status;
};

static void lvs_destroy_finish(struct lvs_destroy_ctx *ctx, int status);

/* Record one key for later deletion. */
static int
lvs_destroy_add_key(struct lvs_destroy_ctx *ctx, const char *key)
{
	char *dup;

	if (ctx->n_keys == ctx->cap_keys) {
		uint32_t cap = ctx->cap_keys ? ctx->cap_keys * 2 : 64;
		char **grown = realloc(ctx->keys, cap * sizeof(*grown));

		if (!grown) {
			return -ENOMEM;
		}
		ctx->keys = grown;
		ctx->cap_keys = cap;
	}

	dup = strdup(key);
	if (!dup) {
		return -ENOMEM;
	}
	ctx->keys[ctx->n_keys++] = dup;
	return 0;
}

static void
lvs_destroy_add_key_checked(struct lvs_destroy_ctx *ctx, const char *key)
{
	if (lvs_destroy_add_key(ctx, key) != 0) {
		ctx->lost_keys = true;
	}
}

static void
lvs_destroy_delete_done(void *cb_arg, int status)
{
	struct lvs_destroy_ctx *ctx = cb_arg;

	/* A missing object is the expected outcome for anything already deleted --
	 * the owner marker in particular, which the unload releases on its own. */
	if (status != 0 && status != -ENOENT && ctx->delete_status == 0) {
		ctx->delete_status = status;
	}

	assert(ctx->inflight > 0);
	ctx->inflight--;

	if (ctx->issued_all && ctx->inflight == 0) {
		lvs_destroy_finish(ctx, ctx->delete_status);
	}
}

/* Terminal step: report, drop the client reference and free the context.
 *
 * The bstore.json entry goes last on the success path, so a destroy interrupted
 * halfway still leaves a record of what needs cleaning up. It is kept entirely
 * when the unload failed, because the lvstore is still there. */
static void
lvs_destroy_finish(struct lvs_destroy_ctx *ctx, int status)
{
	uint32_t i;

	/* Only when the lvstore really went away. A failed unload leaves it
	 * loaded and its data intact, and the entry is what a recovery script
	 * needs to find it again. */
	if (ctx->unloaded) {
		int rc = s3_writeback_discard(ctx->lvs_name,
					     ctx->lvs_uuid.u.raw);

		if (rc != 0 && rc != -ENOENT) {
			SPDK_WARNLOG("lvstore '%s' destroyed, but its shared "
				     "write-back ring could not be discarded: %s\n",
				     ctx->lvs_name, spdk_strerror(-rc));
		}
		bstore_remove_entry(ctx->lvs_name);
	}

	if (!ctx->unloaded) {
		SPDK_ERRLOG("lvstore '%s' not destroyed: the unload failed (%s); "
			    "no object was deleted and the lvstore is still "
			    "loaded\n", ctx->lvs_name, spdk_strerror(-status));

		/* The reap callback was armed before the unload and still points at
		 * this ctx, which is freed below. A refused unload leaves the lvstore
		 * loaded, so a later one will run the reap path -- through freed
		 * memory unless the callback is cleared here. The bs_dev outlives this
		 * ctx, so clearing it is safe. */
		if (ctx->bs_dev) {
			s3_bs_dev_set_reap_cb(ctx->bs_dev, NULL, NULL);
		}
	} else if (ctx->delete_status != 0 || ctx->lost_keys) {
		SPDK_WARNLOG("lvstore '%s' destroyed, but %s; the remaining "
			     "objects need GC\n", ctx->lvs_name,
			     ctx->lost_keys ? "some keys could not be recorded"
					    : "some objects could not be deleted");
	} else {
		SPDK_NOTICELOG("lvstore '%s' destroyed: %" PRIu32 " objects "
			       "deleted\n", ctx->lvs_name, ctx->n_keys);
	}

	if (ctx->cb_fn) {
		ctx->cb_fn(ctx->cb_arg, status);
	}

	for (i = 0; i < ctx->n_keys; i++) {
		free(ctx->keys[i]);
	}
	free(ctx->keys);
	if (ctx->client) {
		s3_client_put(ctx->client);
	}
	free(ctx->lvs_name);
	free(ctx);
}

/* Called from the bs_dev teardown with the final chunk map, just before it is
 * freed. Only collects: the deletes cannot be issued until the unload has
 * finished, and this runs in the middle of it. */
static int
lvs_destroy_reap_one(void *cb_arg, uint64_t chunk_index,
		     const struct spdk_uuid *uuid, uint32_t valid_bytes,
		     uint32_t flags, uint64_t gen)
{
	struct lvs_destroy_ctx *ctx = cb_arg;
	char key[LVS_DESTROY_KEY_MAX];

	s3_chunk_data_key(ctx->lvs_name, uuid, key, sizeof(key));
	lvs_destroy_add_key_checked(ctx, key);
	return 0;
}

static void
lvs_destroy_reap(void *cb_arg, struct s3_chunk_map *map)
{
	struct lvs_destroy_ctx *ctx = cb_arg;

	if (!map) {
		return;
	}
	s3_chunk_map_foreach(map, lvs_destroy_reap_one, ctx);
}

static void
lvs_destroy_unload_done(void *cb_arg, int lvserrno)
{
	struct lvs_destroy_ctx *ctx = cb_arg;
	uint32_t i;

	if (lvserrno != 0) {
		/* Nothing has been deleted, so the lvstore is intact and staying:
		 * s3lvol_lvstore_unload() leaves it in the registry on failure. */
		lvs_destroy_finish(ctx, lvserrno);
		return;
	}

	ctx->unloaded = true;

	/* The lvstore is gone from here on -- only ctx->lvs_name and ctx->client
	 * remain valid. */
	if (ctx->n_keys == 0) {
		lvs_destroy_finish(ctx, 0);
		return;
	}

	for (i = 0; i < ctx->n_keys; i++) {
		int rc;

		ctx->inflight++;
		rc = s3_delete(ctx->client, ctx->keys[i],
			       lvs_destroy_delete_done, ctx);
		if (rc != 0) {
			/* Never queued, so no callback is coming for it. */
			if (ctx->delete_status == 0) {
				ctx->delete_status = rc;
			}
			ctx->inflight--;
		}
	}

	/* Set last: until every delete is queued, a completion that drains
	 * inflight to zero must not finish the destroy. */
	ctx->issued_all = true;
	if (ctx->inflight == 0) {
		lvs_destroy_finish(ctx, ctx->delete_status);
	}
}

void
s3lvol_lvstore_destroy(struct s3lvol_lvstore *lvs,
		       spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	static const char * const meta_suffix[] = {
		"owner", "checkpoint", "exports.json", "imports.json",
	};
	struct lvs_destroy_ctx *ctx;
	const struct s3_target *target;
	struct s3lvol_export *exp;
	uint32_t n_exports = 0;
	size_t n;
	int rc;

	if (!lvs || !lvs->lvs) {
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		if (cb_fn) {
			cb_fn(cb_arg, -ENOMEM);
		}
		return;
	}

	ctx->cb_fn  = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->lvs_name = strdup(lvs->name);
	if (!ctx->lvs_name) {
		free(ctx);
		if (cb_fn) {
			cb_fn(cb_arg, -ENOMEM);
		}
		return;
	}
	spdk_uuid_copy(&ctx->lvs_uuid, &lvs->lvs->uuid);

	/* A reference of our own, because the deletes outlive the lvstore: the
	 * unload frees it, and with it its reference to this same pooled client.
	 * Resolved through the namespace while the lvstore is still here to name
	 * it. */
	target = rcow_namespace_to_target(lvs->ns_name);
	if (!target) {
		SPDK_ERRLOG("lvstore '%s': namespace '%s' is no longer "
			    "configured, so its objects cannot be deleted\n",
			    lvs->name, lvs->ns_name ? lvs->ns_name : "(null)");
		rc = -ENODEV;
		goto err;
	}
	rc = s3_client_get_or_create(target, &ctx->client);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': could not hold an S3 client for the "
			    "deletes: %s\n", lvs->name, spdk_strerror(-rc));
		goto err;
	}

	/* The fixed metadata keys. */
	for (n = 0; n < SPDK_COUNTOF(meta_suffix); n++) {
		char key[LVS_DESTROY_KEY_MAX];

		snprintf(key, sizeof(key), "%s/meta/%s", lvs->name,
			 meta_suffix[n]);
		lvs_destroy_add_key_checked(ctx, key);
	}

	/* Export manifests, collected now because the registry holding them is
	 * freed with the lvstore. Anything still importing one of these on another
	 * node is about to lose the objects behind it -- there is no way to ask,
	 * since the reference lives in the other node's registry, so this is left
	 * as the caller's responsibility and merely stated in the log. */
	for (exp = s3lvol_export_first(lvs); exp != NULL;
	     exp = s3lvol_export_next(exp)) {
		struct s3lvol_export_entry e;
		char key[LVS_DESTROY_KEY_MAX];

		s3lvol_export_get(exp, &e);
		snprintf(key, sizeof(key), "%s/exports/%s.json",
			 lvs->name, e.export_uuid);
		lvs_destroy_add_key_checked(ctx, key);
		n_exports++;
	}
	if (n_exports > 0) {
		SPDK_WARNLOG("lvstore '%s': deleting %" PRIu32 " export "
			     "manifest(s); any node still importing one of them "
			     "will start failing reads\n", lvs->name, n_exports);
	}

	/* The data objects come later, from the final chunk map. Registered before
	 * the unload because that is what triggers it. Remembered on the ctx so the
	 * failure path can unregister it again -- see lvs_destroy_finish(). */
	if (lvs->bs_dev) {
		ctx->bs_dev = lvs->bs_dev;
		s3_bs_dev_set_reap_cb(lvs->bs_dev, lvs_destroy_reap, ctx);
	}

	s3lvol_lvstore_unload(lvs, lvs_destroy_unload_done, ctx);
	return;

err:
	free(ctx->lvs_name);
	free(ctx);
	if (cb_fn) {
		cb_fn(cb_arg, rc);
	}
}

/* ==========================================================================
 * Lookup and iteration
 * ========================================================================== */

struct s3lvol_lvstore *
s3lvol_lvstore_pick_one(void)
{
	struct s3lvol_lvstore *lvs, *found = NULL;

	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		if (found) {
			return NULL;	/* more than one */
		}
		found = lvs;
	}
	return found;
}

unsigned
s3lvol_lvstore_count(void)
{
	struct s3lvol_lvstore *lvs;
	unsigned n = 0;

	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		n++;
	}
	return n;
}

struct s3lvol_lvstore *
s3lvol_lvstore_find(const char *name)
{
	struct s3lvol_lvstore *lvs;

	if (!name) {
		return NULL;
	}
	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		if (strcmp(lvs->name, name) == 0) {
			return lvs;
		}
	}
	return NULL;
}

struct s3lvol_lvstore *
s3lvol_lvstore_first(void)
{
	return TAILQ_FIRST(&g_lvstores);
}

struct s3lvol_lvstore *
s3lvol_lvstore_next(struct s3lvol_lvstore *prev)
{
	return prev ? TAILQ_NEXT(prev, link) : NULL;
}

struct s3lvol_lvstore *
s3lvol_lvstore_find_by_lvs(struct spdk_lvol_store *store)
{
	struct s3lvol_lvstore *lvs;

	if (!store) {
		return NULL;
	}
	/* Returns NULL while an lvstore is still loading -- lvs->lvs is only filled
	 * in once spdk_lvs_load_ext() completes, and the esnap callback fires before
	 * that. Callers that run during load must not depend on this; it is here so
	 * they can name the lvstore in a message when it happens to be known. */
	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		if (lvs->lvs == store) {
			return lvs;
		}
	}
	return NULL;
}

struct spdk_lvol_store *
s3lvol_lvstore_get_lvs(struct s3lvol_lvstore *lvs)
{
	return lvs ? lvs->lvs : NULL;
}

struct s3_client *
s3lvol_lvstore_get_client(struct s3lvol_lvstore *lvs)
{
	return lvs ? lvs->client : NULL;
}

struct spdk_bs_dev *
s3lvol_lvstore_get_bs_dev(struct s3lvol_lvstore *lvs)
{
	return lvs ? lvs->bs_dev : NULL;
}

const char *
s3lvol_lvstore_get_namespace(struct s3lvol_lvstore *lvs)
{
	return lvs ? lvs->ns_name : NULL;
}

const char *
s3lvol_lvstore_get_name(struct s3lvol_lvstore *lvs)
{
	return lvs ? lvs->name : NULL;
}

bool
s3lvol_lvstore_is_unloading(const struct s3lvol_lvstore *lvs)
{
	return lvs && lvs->unloading;
}

const struct s3lvol_lvol_open_failure *
s3lvol_lvstore_open_failure_first(const struct s3lvol_lvstore *lvs)
{
	return lvs ? TAILQ_FIRST(&lvs->open_failures) : NULL;
}

const struct s3lvol_lvol_open_failure *
s3lvol_lvstore_open_failure_next(
	const struct s3lvol_lvol_open_failure *failure)
{
	return failure ? TAILQ_NEXT(failure, link) : NULL;
}

bool
s3lvol_lvstore_has_open_failures(const struct s3lvol_lvstore *lvs)
{
	return lvs && !TAILQ_EMPTY(&lvs->open_failures);
}

/* ==========================================================================
 * lvstore creation
 *
 * The chain, when a wal_bdev was given:
 *
 *   s3_client_get_or_create
 *   -> s3_local_dev_format ... super block and region layout
 *   -> s3_journal_create ... format the metadata journal
 *   -> s3_wal_create ... format the write-ahead log
 *   -> s3_bs_dev_create
 *   -> s3_bs_dev_attach_journal ... chunk map changes become durable
 *   -> s3_bs_dev_attach_wal ... writes are acknowledged from shm; an
 *      existing data WAL is still replayed so an older volume can upgrade
 *   -> spdk_lvs_init
 *
 * Without a wal_bdev the middle steps are skipped and the bs_dev writes
 * straight to S3 (the direct-to-S3 behaviour).
 *
 * Every step is asynchronous, hence the callback chain. The whole thing runs on
 * the thread that called s3lvol_lvstore_create(), which becomes the lvstore's
 * owner thread -- the journal, the WAL, the overlay and the flusher all assume
 * that and hold no locks.
 * ========================================================================== */

/* Release the local device stack.
 *
 * The order is forced by who writes to what:
 *
 *   bs_dev (its flusher writes the WAL, its chunk map writes the journal)
 *   -> journal
 *   -> local_dev
 *
 * So this may only run once the bs_dev is completely gone. On the WAL path that
 * is *not* when spdk_lvs_unload() completes -- see s3_bs_dev_set_destroy_cb(). */
static void
s3lvol_lvstore_release_local(struct s3lvol_lvstore *lvs)
{
	/* Closed by the bs_dev, which owns the flusher that writes it. */
	lvs->wal = NULL;

	if (lvs->journal) {
		s3_journal_destroy(lvs->journal);
		lvs->journal = NULL;
	}
	if (lvs->local_dev) {
		s3_local_dev_close(lvs->local_dev);
		lvs->local_dev = NULL;
	}
}

static void
s3lvol_lvstore_free(struct s3lvol_lvstore *lvs)
{
	struct s3lvol_lvol_open_failure *failure, *tmp;

	if (!lvs) {
		return;
	}

	/* Pending-delete marks belong to this lvstore's lvols, all of which are
	 * gone by now: unload closed them, delete destroyed them. Leaving the
	 * marks behind is what would let --retry-pending act on a same-named
	 * snapshot in the lvstore that gets attached next. The single funnel for
	 * unload, delete and the setup error paths, so one call covers all.
	 *
	 * Keyed off the copy rather than lvs->lvs, which the unload path has
	 * already cleared by the time it gets here. All-zero means the setup
	 * never reached an open blobstore, so there is nothing to clear. */
	if (!spdk_uuid_is_null(&lvs->uuid)) {
		s3lvol_snapshot_pending_clear_lvs(&lvs->uuid);
	}

	/* Cached import manifests go with the lvstore. The registry object in S3
	 * stays: it belongs to the lvstore, and the next attach needs it. */
	s3lvol_xfer_lvstore_fini(lvs);
	s3lvol_xfer_exports_fini(lvs);
	s3lvol_lvstore_release_local(lvs);
	if (lvs->client) {
		s3_client_put(lvs->client);
	}
	/* The bstore.json entry deliberately stays.
	 *
	 * This runs on unload as well as on teardown, and an unload keeps the S3
	 * data: the lvstore is meant to be attachable again afterwards. The entry
	 * is what tells a recovery script that it exists and which namespace and
	 * WAL bdev to attach it with, so dropping it here would leave the data
	 * with nothing pointing at it. Only rcow_delete_lvstore, which destroys
	 * the data, removes the entry. */
	free(lvs->bs_name);
	free(lvs->ns_name);
	free(lvs->name);
	TAILQ_FOREACH_SAFE(failure, &lvs->open_failures, link, tmp) {
		TAILQ_REMOVE(&lvs->open_failures, failure, link);
	}
	free(lvs->open_failure_storage);
	free(lvs);
}

static void
lvs_setup_ctx_free(struct lvs_setup_ctx *ctx)
{
	if (ctx->open_retry_poller) {
		spdk_poller_unregister(&ctx->open_retry_poller);
	}
	free(ctx->open_items);
	free(ctx->wal_bdev_name);
	free(ctx->cache_bdev_name);
	free(ctx);
}

static void lvs_setup_report(struct lvs_setup_ctx *ctx);

/* The owner marker is gone; carry on failing. */
static void
lvs_setup_owner_released(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	/* s3_owner_release() has already logged anything worth logging, and there
	 * is nothing useful to do about it here -- the setup is failing either
	 * way, and the original error is the one worth reporting. */
	(void)status;

	lvs_setup_report(ctx);
}

/* Terminal step of both chains: publish the lvstore, or tear everything down. */
static void
lvs_setup_report(struct lvs_setup_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	s3lvol_lvs_op_cb cb_fn = ctx->cb_fn;
	void *cb_arg = ctx->cb_arg;
	int status = ctx->status;
	bool ctx_attaching = ctx->attaching;

	/* Claimed the lvstore in S3 but could not bring it up. Publish the guarded
	 * clean-release proof before unwinding so a retry can take over without
	 * force, while a concurrent force takeover remains protected by its nonce.
	 *
	 * Clearing owner_held first is what stops this from recursing: the release
	 * completion comes back here and takes the normal path. */
	if (status != 0 && lvs->owner_held) {
		lvs->owner_held = false;
		s3_owner_release(lvs->client, lvs->name, &lvs->owner_identity,
				 lvs_setup_owner_released, ctx);
		return;
	}

	if (status != 0 && ctx->bstore_recorded) {
		int rc = bstore_remove_entry(lvs->name);

		if (rc != 0) {
			SPDK_ERRLOG("lvstore '%s': setup failed and its provisional "
				    "recovery entry could not be removed: %s\n",
				    lvs->name, spdk_strerror(-rc));
		}
		ctx->bstore_recorded = false;
	}

	lvs_setup_ctx_free(ctx);

	if (status != 0) {
		s3lvol_lvstore_free(lvs);
		if (cb_fn) {
			cb_fn(cb_arg, NULL, status);
		}
		return;
	}

	TAILQ_INSERT_TAIL(&g_lvstores, lvs, link);

	/* Deletes that were asked for before the last restart and could not be
	 * carried out. Started here rather than earlier in the chain because the
	 * queue is keyed by lvstore uuid, which only exists once blobstore is up,
	 * and because it must not be able to hold the attach up: it is fire and
	 * forget. Callbacks re-resolve this wrapper by uuid, so an unload that
	 * wins the race drops the body instead of using a freed pointer. */
	s3lvol_pending_load(lvs);

	SPDK_NOTICELOG("lvstore '%s' %s: cluster=%" PRIu64 " bytes, "
		       "%" PRIu64 " free clusters, write path=%s\n",
		       lvs->name, ctx_attaching ? "attached" : "ready",
		       spdk_bs_get_cluster_size(lvs->lvs->blobstore),
		       spdk_bs_free_cluster_count(lvs->lvs->blobstore),
		       lvs->wal ? "WAL" : "direct-to-S3");

	if (cb_fn) {
		cb_fn(cb_arg, lvs, 0);
	}
}

/* The bs_dev finished tearing itself down after a failed create or attach. Only
 * now is it safe to release the journal and the local device. */
static void
lvs_setup_bs_dev_gone(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	(void)status;
	ctx->lvs->bs_dev = NULL;
	lvs_setup_report(ctx);
}

static void
lvs_setup_wal_closed(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("Failed to close the WAL while unwinding: %d\n", status);
	}
	ctx->lvs->wal = NULL;
	lvs_setup_report(ctx);
}

/* Failure anywhere in the chain.
 *
 * Three cases, by how far we got:
 *   - a bs_dev exists: it owns the WAL now, and its teardown is asynchronous
 *   - a WAL exists but was never attached: close it here
 *   - neither: report directly
 */
static void
lvs_setup_fail(struct lvs_setup_ctx *ctx, int status)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;

	ctx->status = status;

	if (lvs->bs_dev) {
		s3_bs_dev_set_destroy_cb(lvs->bs_dev, lvs_setup_bs_dev_gone, ctx);
		lvs->bs_dev->destroy(lvs->bs_dev);
		return;
	}
	if (lvs->wal) {
		s3_wal_close(lvs->wal, lvs_setup_wal_closed, ctx);
		return;
	}

	lvs_setup_report(ctx);
}

/* Last step of a successful create: record which lvstore this local device
 * belongs to, so a later attach can refuse to pair it with a different one.
 *
 * A failure here does not fail the create. The lvstore is up and correct; only
 * the attach-time check degrades from "name and uuid" to "name only". Unwinding
 * a working lvstore over a bookkeeping write would be the worse trade. */
static void
lvs_create_uuid_recorded(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_WARNLOG("lvstore '%s': could not record its uuid on the "
			     "local device (%d); a later attach will only be able "
			     "to check the name\n", ctx->lvs->name, status);
	}

	ctx->status = 0;
	lvs_setup_report(ctx);
}

static void lvs_unload_ignored(void *cb_arg, int lvserrno);

static void
s3lvol_lvs_init_cb(void *cb_arg, struct spdk_lvol_store *lvol_store, int lvserrno)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	if (lvserrno != 0) {
		SPDK_ERRLOG("Failed to init lvstore '%s': %s\n",
			    lvs->name, spdk_strerror(-lvserrno));
		/* spdk_lvs_init's failure path already called bs_dev->destroy(),
		 * so it must not be called again. But on the WAL path that
		 * teardown is asynchronous, and the destroy callback registered
		 * before spdk_lvs_init() is what tells us when the
		 * journal and the local device are free. */
		ctx->status = lvserrno;
		if (lvs->bs_dev) {
			return;
		}
		lvs_setup_report(ctx);
		return;
	}

	lvs->lvs = lvol_store;

	/* Kept for s3lvol_lvstore_free(): the unload clears lvs->lvs before the
	 * free runs, and the free is where this lvstore's pending-delete marks
	 * are dropped. */
	spdk_uuid_copy(&lvs->uuid, &lvol_store->uuid);
	rc = s3_bs_dev_bind_writeback_instance(lvs->bs_dev,
					       &lvol_store->uuid);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': could not bind shared write-back "
			    "state to its uuid: %d\n", lvs->name, rc);
		lvs->lvs = NULL;
		ctx->status = rc;
		if (spdk_lvs_unload(lvol_store, lvs_unload_ignored, NULL) != 0) {
			lvs_setup_fail(ctx, rc);
		}
		return;
	}

	/* The create context is about to go away, so drop its destroy callback;
	 * the unload path registers its own. */
	s3_bs_dev_set_destroy_cb(lvs->bs_dev, NULL, NULL);

	if (lvs->local_dev) {
		/* Only knowable now: blobstore generates the uuid and refuses to
		 * take one from outside, so the disk was formatted with zeroes
		 * there. */
		s3_local_dev_set_lvs_uuid(lvs->local_dev, &lvol_store->uuid,
					  lvs_create_uuid_recorded, ctx);
		return;
	}

	ctx->status = 0;
	lvs_setup_report(ctx);
}

static void lvs_create_start_blobstore(struct lvs_setup_ctx *ctx);

static void
lvs_create_writeback_recovered(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("Failed to recover shared write-back data for '%s': %d\n",
			    ctx->lvs->name, status);
		lvs_setup_fail(ctx, status);
		return;
	}
	ctx->writeback_recovered = true;
	lvs_create_start_blobstore(ctx);
}

static void
lvs_create_start_blobstore(struct lvs_setup_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct spdk_lvs_opts lvs_opts;
	int rc;

	if (ctx->writeback_recovered) {
		goto init_blobstore;
	}

	rc = s3_bs_dev_create(&ctx->opts, lvs->client,
			      ctx->opts.capacity_bytes, &lvs->bs_dev);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to create bs_dev for '%s': %d\n", lvs->name, rc);
		lvs_setup_fail(ctx, rc);
		return;
	}

	if (lvs->journal) {
		rc = s3_bs_dev_attach_journal(lvs->bs_dev, lvs->journal,
					      lvs->local_dev);
		if (rc != 0) {
			SPDK_ERRLOG("Failed to attach the journal to '%s': %d\n",
				    lvs->name, rc);
			lvs_setup_fail(ctx, rc);
			return;
		}

		/* Deliberately not checked: a missing or unusable cache region
		 * means reads go to S3, which is how this worked before the cache
		 * existed. It is not a reason to fail creating the lvstore. */
		(void)s3_bs_dev_attach_cache(lvs->bs_dev);
	}

	if (lvs->wal) {
		/* From here on the bs_dev owns closing the WAL. */
		rc = s3_bs_dev_attach_wal(lvs->bs_dev, lvs->wal, NULL);
		if (rc != 0) {
			SPDK_ERRLOG("Failed to attach the WAL to '%s': %d\n",
				    lvs->name, rc);
			lvs_setup_fail(ctx, rc);
			return;
		}
		s3_bs_dev_recover_writeback(lvs->bs_dev,
					   lvs_create_writeback_recovered, ctx);
		return;
	}

	ctx->writeback_recovered = true;
init_blobstore:
	spdk_lvs_opts_init(&lvs_opts);

	/* The cluster size follows the device's chunk size unless it was asked for
	 * explicitly.
	 *
	 * Two reasons, and the second one is why the default had to change. A cluster
	 * that spans several chunks makes copy-on-write read every one of them: a
	 * write to an unallocated cluster pulls the whole cluster through the back
	 * device, which at a 4 MiB cluster over 1 MiB chunks is four GETs and four
	 * PUTs for one write. And a zero-copy export needs one blob cluster to be
	 * exactly one chunk map entry, so any other ratio sends every handoff down
	 * the copying path -- which is what SPDK's 4 MiB default silently did, while
	 * the device defaulted to 1 MiB chunks.
	 *
	 * An explicit cluster size is still honoured, because an lvstore that will
	 * never be exported may legitimately want a coarser one; it just gets told
	 * what it is giving up. */
	if (ctx->opts.cluster_size) {
		uint32_t chunk_size = s3_bs_dev_get_chunk_size(lvs->bs_dev);

		lvs_opts.cluster_sz = ctx->opts.cluster_size;
		if (chunk_size != 0 && lvs_opts.cluster_sz != chunk_size) {
			SPDK_WARNLOG("lvstore '%s' has a %u-byte cluster over %u-byte "
				     "chunks. Exports of it cannot be zero-copy, and every "
				     "copy-on-write will touch %" PRIu64 " chunk(s).\n", lvs->name,
				     lvs_opts.cluster_sz, chunk_size,
				     spdk_divide_round_up(lvs_opts.cluster_sz, chunk_size));
		}
	} else {
		lvs_opts.cluster_sz = s3_bs_dev_get_chunk_size(lvs->bs_dev);
	}
	/* The blobstore name is auto-generated so the user never has to pick one
	 * that does not already exist on the local device. The user-visible name
	 * (lvs->name) stays as-is for RPC addressing, S3 prefix, and bdev naming. */
	char generated[32];

	bstore_generate_bs_name(generated, sizeof(generated));
	lvs->bs_name = strdup(generated);
	if (!lvs->bs_name) {
		lvs_setup_fail(ctx, -ENOMEM);
		return;
	}
	snprintf(lvs_opts.name, sizeof(lvs_opts.name), "%s", generated);

	/* Commit the recovery pointer before creating persistent blobstore state.
	 * If this write fails, setup stops without leaving an unrecorded lvstore.
	 * Any later setup failure removes this provisional entry in
	 * lvs_setup_report(). */
	/* Cleanup is required even when save reports failure: the rename may have
	 * published the file before the following directory fsync failed. */
	ctx->bstore_recorded = true;
	rc = bstore_save_entry(lvs->name, lvs->bs_name, lvs->ns_name,
			       ctx->wal_bdev_name);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': could not persist recovery metadata: %s\n",
			    lvs->name, spdk_strerror(-rc));
		lvs_setup_fail(ctx, rc);
		return;
	}
	/* Registered on the create path too, not only on load. A brand new lvstore
	 * has no esnap clones, but it can acquire one the moment an import runs
	 * against it, and blobstore asks this callback for the parent while creating
	 * the clone -- not only while loading it. spdk_lvs_init() passes it straight
	 * through to spdk_bs_opts, with esnap_ctx set to the lvol store, so the
	 * callback sees the same arguments as on the load path.
	 *
	 * One asymmetry upstream, in case someone reaches for those APIs later: init
	 * does *not* also record it in lvs->esnap_bs_dev_create, which is what
	 * spdk_lvol_set_external_parent() and spdk_lvs_notify_hotplug() call. Neither
	 * is used here; calling one against a freshly created lvstore would find a
	 * NULL there. */
	lvs_opts.esnap_bs_dev_create = s3lvol_esnap_dev_create;

	/* Registered before spdk_lvs_init() because *both* of its failure paths
	 * destroy the bs_dev, and that teardown is asynchronous. */
	s3_bs_dev_set_destroy_cb(lvs->bs_dev, lvs_setup_bs_dev_gone, ctx);

	rc = spdk_lvs_init(lvs->bs_dev, &lvs_opts, s3lvol_lvs_init_cb, ctx);
	if (rc != 0) {
		SPDK_ERRLOG("spdk_lvs_init failed for '%s': %d\n", lvs->name, rc);
		/* Synchronous failure: spdk_lvs_init never took the bs_dev, so we
		 * destroy it ourselves. */
		lvs_setup_fail(ctx, rc);
	}
}

static void
lvs_create_wal_done(void *cb_arg, struct s3_wal *wal, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("Failed to format the WAL on '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	ctx->lvs->wal = wal;
	lvs_create_start_blobstore(ctx);
}

static void
lvs_create_journal_done(void *cb_arg, struct s3_journal *journal, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("Failed to format the journal on '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	ctx->lvs->journal = journal;

	s3_wal_create(ctx->lvs->local_dev, NULL, lvs_create_wal_done, ctx);
}

static void
lvs_create_local_dev_done(void *cb_arg, struct s3_local_dev *dev, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("Failed to format the local device '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	ctx->lvs->local_dev = dev;

	s3_journal_create(dev, lvs_create_journal_done, ctx);
}

/* Common prologue of both chains: allocate the lvstore and the setup context,
 * take a copy of everything the callbacks will still need, and get the S3 client.
 *
 * Nothing here is asynchronous, so a failure is reported through the return value
 * and neither the lvstore nor the context exists afterwards. On success the
 * caller owns *ctx and must finish through lvs_setup_report() or
 * lvs_setup_fail(). */
static int
lvs_setup_begin(const struct s3_lvs_opts *opts, s3lvol_lvs_op_cb cb_fn,
		void *cb_arg, struct lvs_setup_ctx **out)
{
	struct s3lvol_lvstore *lvs;
	struct lvs_setup_ctx *ctx;
	int rc;

	lvs = calloc(1, sizeof(*lvs));
	ctx = calloc(1, sizeof(*ctx));
	if (!lvs || !ctx) {
		free(ctx);
		free(lvs);
		return -ENOMEM;
	}
	ctx->lvs = lvs;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	TAILQ_INIT(&lvs->open_failures);
	TAILQ_INIT(&lvs->destroy_queue);

	lvs->name = strdup(opts->lvs_name);
	if (!lvs->name) {
		free(ctx);
		free(lvs);
		return -ENOMEM;
	}

	/* Copied here rather than read back from the client later: the caller's
	 * opts do not survive the first callback, and an import that defaults to
	 * the same namespace needs it long afterwards. */
	lvs->ns_name = strdup(opts->ns_name ? opts->ns_name : "");
	if (!lvs->ns_name) {
		rc = -ENOMEM;
		goto err;
	}

	/* The chain outlives the caller's opts, so copy what later steps need.
	 * s3_bs_dev_create() only reads lvs_name and chunk_size, and lvs_name has
	 * to point at our own copy. */
	ctx->opts = *opts;
	ctx->opts.lvs_name = lvs->name;
	ctx->opts.wal_bdev_name = NULL;
	ctx->opts.cache_bdev_name = NULL;

	if (opts->wal_bdev_name) {
		ctx->wal_bdev_name = strdup(opts->wal_bdev_name);
		if (!ctx->wal_bdev_name) {
			rc = -ENOMEM;
			goto err;
		}
	}
	if (opts->cache_bdev_name) {
		ctx->cache_bdev_name = strdup(opts->cache_bdev_name);
		if (!ctx->cache_bdev_name) {
			rc = -ENOMEM;
			goto err;
		}
	}
	ctx->journal_size = (uint64_t)opts->journal_size_mb * 1024 * 1024;
	ctx->wal_size = (uint64_t)opts->wal_size_mb * 1024 * 1024;

	rc = s3_client_get_or_create(&opts->target, &lvs->client);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to get S3 client for %s: %d\n",
			    opts->target.endpoint, rc);
		goto err;
	}

	*out = ctx;
	return 0;

err:
	lvs_setup_ctx_free(ctx);
	s3lvol_lvstore_free(lvs);
	return rc;
}

/* Defined with the attach chain below; both chains resume through the shared
 * owner callback. */
static void lvs_attach_after_owner(struct lvs_setup_ctx *ctx);

/* Everything the create chain does after it owns the lvstore. */
static void
lvs_create_after_owner(struct lvs_setup_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct s3_local_dev_format_opts fopts = {0};

	if (!ctx->wal_bdev_name) {
		/* No local device: the direct-to-S3 mode. Loud about it, because
		 * that mode loses concurrent partial-chunk writes and survives
		 * no crash. It is a smoke-test mode, not a usable
		 * configuration. */
		SPDK_WARNLOG("lvstore '%s' created without a wal_bdev: writes go "
			     "straight to S3, which is neither crash safe nor "
			     "correct under concurrent partial-chunk writes\n",
			     lvs->name);
		lvs_create_start_blobstore(ctx);
		return;
	}

	/* The lvstore uuid does not exist yet -- blobstore generates it and will
	 * not accept one from outside -- so the disk is formatted with zeroes
	 * there and the real value is written back in s3lvol_lvs_init_cb().
	 * Capacity and name *are* recorded now: the attach path reads them back
	 * instead of asking the operator to repeat them. */
	fopts.wal_bdev_name   = ctx->wal_bdev_name;
	fopts.cache_bdev_name = ctx->cache_bdev_name;
	fopts.lvs_name        = lvs->name;
	fopts.capacity_bytes  = ctx->opts.capacity_bytes;
	fopts.chunk_size      = ctx->opts.chunk_size ? ctx->opts.chunk_size :
				S3LVOL_DEFAULT_CHUNK_SIZE;
	fopts.journal_size    = ctx->journal_size;
	fopts.wal_size        = ctx->wal_size;

	s3_local_dev_format(&fopts, lvs_create_local_dev_done, ctx);
}

/* Does this prefix already hold a blobstore?
 *
 * The owner marker answers "is somebody writing to it right now", which is not the
 * same question: a clean unload releases the marker (lvs_unload_maybe_finish), so
 * an lvstore that was stopped properly leaves no trace in it at all. Creating then
 * proceeds and lays a fresh blobstore super block over live data. Two ways in:
 *
 *   - the local bstore.json is gone or was never written on this host, so
 *     rcow_start.sh cannot tell that the prefix is in use and falls back to create;
 *   - two nodes derive the same lvstore name, which is a key prefix, and the first
 *     one to have used it was cleanly stopped.
 *
 * Neither is exotic. The first one happened here.
 *
 * `<prefix>/meta/checkpoint` is the marker used because it is the only object with
 * a deterministic name that outlives a clean shutdown: data objects are uuid-named
 * and cannot be enumerated, and meta/owner is by design transient.
 *
 * What this does not cover: an lvstore created and cleanly stopped before its first
 * checkpoint ever ran. Its prefix holds nothing but uuid-named data objects, and
 * nothing here can find them. Closing that needs either a working list or an
 * identity object written at create time -- the latter is a small change, but it
 * adds an object whose lifecycle has to be right in every delete path, and getting
 * that wrong turns "create refuses over live data" into "create refuses forever".
 * Left alone deliberately; the window is a create followed by a clean stop with no
 * checkpoint in between.
 *
 * --force skips the check, and has to: it is the documented way to take over a
 * prefix, and it is also the only escape if a checkpoint object is somehow left
 * behind by a prefix that is genuinely dead.
 */
static void
lvs_create_prefix_checked(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status == 0) {
		SPDK_ERRLOG("refusing to create lvstore '%s': the key prefix "
			    "'%s/' in this bucket already holds a blobstore "
			    "(found %s/meta/checkpoint)\n",
			    ctx->lvs->name, ctx->lvs->name, ctx->lvs->name);
		SPDK_ERRLOG("creating over it would write a fresh super block on "
			    "top of live data. Attach it instead, or pick another "
			    "lvstore name; pass force=true only if you know this "
			    "prefix is dead\n");
		lvs_setup_fail(ctx, -EEXIST);
		return;
	}

	if (status != -ENOENT) {
		/* Anything other than a clean 404 leaves the question open, and
		 * the destructive answer is the wrong default: a 403 on a bucket
		 * that does hold a blobstore would otherwise be read as "empty".
		 * force=true still gets through, since that is what it is for. */
		SPDK_ERRLOG("refusing to create lvstore '%s': cannot tell whether "
			    "the prefix '%s/' is already in use (HEAD "
			    "%s/meta/checkpoint failed: %s)\n",
			    ctx->lvs->name, ctx->lvs->name, ctx->lvs->name,
			    spdk_strerror(-status));
		lvs_setup_fail(ctx, status);
		return;
	}

	lvs_create_after_owner(ctx);
}

static void
lvs_create_prefix_check(struct lvs_setup_ctx *ctx)
{
	char key[S3_LVS_NAME_MAX + sizeof("/meta/checkpoint")];
	int rc;

	if (ctx->force) {
		SPDK_WARNLOG("lvstore '%s': force=true, so not checking whether the "
			     "key prefix '%s/' already holds a blobstore\n",
			     ctx->lvs->name, ctx->lvs->name);
		lvs_create_after_owner(ctx);
		return;
	}

	rc = snprintf(key, sizeof(key), "%s/meta/checkpoint", ctx->lvs->name);
	if (rc < 0 || (size_t)rc >= sizeof(key)) {
		/* lvs_name_ok() and the RPC layer bound the name well below this,
		 * so reaching here means one of those grew a hole. */
		SPDK_ERRLOG("lvstore '%s': name too long to build the checkpoint "
			    "key\n", ctx->lvs->name);
		lvs_setup_fail(ctx, -ENAMETOOLONG);
		return;
	}

	rc = s3_head(ctx->lvs->client, key, &ctx->prefix_probe_size,
		     lvs_create_prefix_checked, ctx);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': cannot probe the prefix: %s\n",
			    ctx->lvs->name, spdk_strerror(-rc));
		lvs_setup_fail(ctx, rc);
	}
}

/* The lvstore is ours (or it is not, and we stop here).
 *
 * Shared by both chains, which is why it dispatches on ctx->attaching: the check
 * itself and its failure handling are identical, only what comes next differs. */
static void
lvs_setup_owner_acquired(void *cb_arg, const struct s3_owner_info *owner,
			 int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		/* s3_owner_acquire() has already logged who holds it and what to
		 * do about it, in more detail than is available here. */
		(void)owner;
		lvs_setup_fail(ctx, status);
		return;
	}

	assert(owner != NULL);
	ctx->lvs->owner_identity = *owner;
	ctx->lvs->owner_held = true;

	if (ctx->attaching) {
		lvs_attach_after_owner(ctx);
	} else {
		lvs_create_prefix_check(ctx);
	}
}

/* An lvstore's name is its key prefix in the bucket, so it cannot collide with the
 * one place that is addressed without a prefix: export manifests live at
 * `exports/<uuid>.json`, which is what lets an importer find one knowing only the
 * uuid (see s3_export_manifest_key()). An lvstore called "exports" would write its
 * own metadata into that space.
 *
 * Checked on attach as well as create. A bucket written by an older build could
 * hold such an lvstore, and attaching it would be the same collision. */
static int
lvs_name_ok(const char *name)
{
	if (strcmp(name, S3_EXPORTS_DIR) == 0) {
		SPDK_ERRLOG("'%s' is reserved: export manifests live under that "
			    "prefix so that an importer needs nothing but the export "
			    "uuid to find one\n", S3_EXPORTS_DIR);
		return -EINVAL;
	}
	return 0;
}

int
s3lvol_lvstore_create(const struct s3_lvs_opts *opts,
		      s3lvol_lvs_op_cb cb_fn, void *cb_arg)
{
	struct lvs_setup_ctx *ctx;
	int rc;

	if (!opts || !opts->lvs_name || opts->capacity_bytes == 0) {
		return -EINVAL;
	}
	rc = lvs_name_ok(opts->lvs_name);
	if (rc != 0) {
		return rc;
	}
	if (s3lvol_lvstore_find(opts->lvs_name)) {
		SPDK_ERRLOG("lvstore '%s' already exists\n", opts->lvs_name);
		return -EEXIST;
	}

	/* Do this before formatting the local device.  A non-empty same-name
	 * ring belongs to an earlier incarnation whose disk must be attached for
	 * recovery; formatting first would destroy that only recovery source. */
	rc = s3_writeback_cleanup(opts->lvs_name);
	if (rc != 0 && rc != -ENOENT) {
		SPDK_ERRLOG("Cannot create lvstore '%s': its shared write-back "
			    "ring still contains recovery data (%s)\n",
			    opts->lvs_name, spdk_strerror(-rc));
		return rc;
	}

	rc = lvs_setup_begin(opts, cb_fn, cb_arg, &ctx);
	if (rc != 0) {
		return rc;
	}
	ctx->force = opts->force;

	/* Claim the lvstore before touching anything in S3.
	 *
	 * Create checks this too, not just attach: an existing marker under this
	 * name means another process is actively writing to the same key prefix,
	 * and creating over it would have blobstore lay a fresh super block on top
	 * of live data. The uuid is all-zeroes because blobstore has not generated
	 * one yet -- it is a diagnostic field in the marker, nothing keys off it. */
	s3_owner_acquire(ctx->lvs->client, ctx->lvs->name, NULL, ctx->force,
			 lvs_setup_owner_acquired, ctx);
	return 0;
}

/* ==========================================================================
 * lvstore attach -- re-hang an existing lvstore (including crash recovery)
 *
 * The chain mirrors create, with _open in place of _create and two replays
 * inserted:
 *
 *   s3_client_get_or_create
 *   -> s3_local_dev_open ....... read the layout, capacity and identity back
 *   -> s3_journal_open ......... synchronous, reads checkpoint_lsn only
 *   -> s3_wal_open ............. picks the newer of the two super slots
 *   -> s3_bs_dev_create ........ geometry comes from the super block, not the RPC
 *   -> s3_bs_dev_attach_journal
 *   -> s3_journal_replay ....... rebuild chunk_index -> S3 object
 *   -> s3_bs_dev_attach_wal .... the overlay has to exist before the WAL replay
 *   -> s3_wal_replay ........... re-apply writes that never reached S3
 *   -> spdk_lvs_load_ext
 *   -> register a bdev for every lvol that was found
 *
 * === Why the order is exactly this ===
 *
 * *Both replays must precede spdk_lvs_load_ext().* blobstore reads its super
 * block as its very first action, and that read has to already see the recovered
 * state -- there is no way to tell blobstore "reload, the device changed".
 *
 * *The journal must precede the WAL.* The journal says which S3 objects exist;
 * the WAL then re-applies the writes that had not reached them yet. Replaying in
 * the other order would let a journal record overwrite a newer mapping.
 *
 * *attach_wal must precede the WAL replay* because replayed entries land in the
 * overlay, which attach_wal creates.
 *
 * === Identity checking, and what it cannot cover ===
 *
 * Pairing the wrong local device with an lvstore is destructive: replay would
 * write another lvstore's data into this one. Two checks:
 *
 *   1. lvs_name, compared right after s3_local_dev_open, i.e. *before* any
 *      replay. This catches the plausible operator error (pointing attach at a
 *      leftover image from a different lvstore) at zero cost.
 *   2. lvs_uuid, compared once spdk_lvs_load_ext() has run -- the uuid only
 *      exists inside blobstore, so it cannot be checked earlier. This catches
 *      the case the name misses: the lvstore was destroyed and recreated under
 *      the same name while this disk was kept.
 *
 * The second check is therefore *late*: by the time it fires, the WAL has been
 * replayed into the overlay and the flusher may already have uploaded some of
 * it. Closing that window needs identity metadata in S3 that can be read before
 * blobstore is loaded (the meta/owner object is the natural place), which does
 * not exist yet. Until then a uuid mismatch is reported as a failed attach with
 * a loud log, not as silent tolerance.
 * ========================================================================== */

/* Everything that had to be opened has been. Finish the attach. */
static void
lvs_attach_lvols_done(struct lvs_setup_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;

	/* Blobstore and lvol metadata have been read from the overlay, so the hold
	 * taken for that load in lvs_attach_start_blobstore() has served its
	 * purpose. It is left in place a little longer, through rcow_start's
	 * restore of active namespaces and listeners: 32 S3 uploads on the owner
	 * reactor can otherwise delay that I/O recovery path by seconds, and
	 * rcow_start resumes on that real milestone. The fallback armed when the
	 * hold was taken still covers direct RPC users and startup-script version
	 * skew, so nothing is re-armed here. */

	SPDK_NOTICELOG("lvstore '%s': %u lvol(s) exported as bdevs%s\n",
		       lvs->name, ctx->lvols_ok,
		       ctx->lvols_failed ? " (some could not be opened or "
		       "registered)" : "");

	if (spdk_uuid_is_null(&ctx->expect_uuid) && lvs->local_dev) {
		/* Repair the pairing record left incomplete by an interrupted
		 * create, so the next attach gets the stronger check. Failure is
		 * not fatal for the same reason it is not on the create path. */
		s3_local_dev_set_lvs_uuid(lvs->local_dev, &lvs->lvs->uuid,
					  lvs_create_uuid_recorded, ctx);
		return;
	}

	ctx->status = 0;
	lvs_setup_report(ctx);
}

static void lvs_attach_open_pump(struct lvs_setup_ctx *ctx, bool retry_tick);

static void
lvs_attach_record_open_failure(struct lvol_open_item *item, int status)
{
	struct lvs_setup_ctx *ctx = item->setup;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct s3lvol_lvol_open_failure *failure;
	struct spdk_lvol *lvol = item->lvol;

	failure = item->failure;
	assert(failure != NULL);
	snprintf(failure->name, sizeof(failure->name), "%s", lvol->name);
	snprintf(failure->uuid, sizeof(failure->uuid), "%s", lvol->uuid_str);
	failure->status = status;
	failure->attempts = item->attempts;
	TAILQ_INSERT_TAIL(&lvs->open_failures, failure, link);

	SPDK_ERRLOG("lvstore '%s': could not open lvol '%s' after %u "
		    "attempt(s): %s\n", lvs->name, lvol->name, item->attempts,
		    spdk_strerror(-status));

	/* An unopened lvol cannot remain in this list: unload would call close on
	 * its NULL blob and fail with -EINVAL. */
	assert(lvol->blob == NULL);
	TAILQ_REMOVE(&lvs->lvs->lvols, lvol, link);
	if (lvs->lvs->lvol_count > 0) {
		lvs->lvs->lvol_count--;
	}
	free(lvol);
	item->lvol = NULL;
	item->state = LVOL_OPEN_DONE;
	ctx->lvols_failed++;
}

static void
lvs_attach_lvol_opened(void *cb_arg, struct spdk_lvol *opened, int lvolerrno)
{
	struct lvol_open_item *item = cb_arg;
	struct lvs_setup_ctx *ctx = item->setup;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct spdk_lvol *lvol = item->lvol;
	int rc;

	assert(item->state == LVOL_OPEN_INFLIGHT);
	assert(ctx->open_inflight > 0);
	ctx->open_inflight--;

	/* spdk_lvol_open() reports request-allocation failure as
	 * (NULL, -ENOMEM). The item, not that optional handle, owns identity. */
	if (opened) {
		assert(opened == lvol);
	}

	if (lvolerrno == -ENOMEM &&
	    item->attempts < LVS_OPEN_MAX_ATTEMPTS &&
	    spdk_get_ticks() < ctx->open_deadline_ticks) {
		item->state = LVOL_OPEN_RETRY;
		lvs_attach_open_pump(ctx, false);
		return;
	}
	if (lvolerrno != 0) {
		lvs_attach_record_open_failure(item, lvolerrno);
		lvs_attach_open_pump(ctx, false);
		return;
	}

	/* Only now is this safe: registration needs lvol->blob for block count. */
	rc = vbdev_s3lvol_bdev_register(lvol, lvs->name);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': could not register a bdev for lvol "
			    "'%s': %d\n", lvs->name, lvol->name, rc);
		/* The blob is open, so leave it in the list for unload to close. */
		ctx->lvols_failed++;
	} else {
		ctx->lvols_ok++;
	}
	item->state = LVOL_OPEN_DONE;
	lvs_attach_open_pump(ctx, false);
}

static bool
lvs_attach_has_retry(const struct lvs_setup_ctx *ctx)
{
	size_t i;

	for (i = 0; i < ctx->open_items_count; i++) {
		if (ctx->open_items[i].state == LVOL_OPEN_RETRY) {
			return true;
		}
	}
	return false;
}

static void
lvs_attach_submit_open(struct lvol_open_item *item)
{
#ifdef DEBUG
	struct lvs_setup_ctx *ctx = item->setup;

	/* Deterministic coverage for SPDK's request-allocation failure shape.
	 * Kept out of release builds and inert unless the dataplane test exports
	 * both variables. Completing inline also exercises the scheduler's
	 * re-entry guard, while NULL verifies that identity comes from the item. */
	if (ctx->test_open_fail_attempts > 0 &&
	    strcmp(item->lvol->name, ctx->test_open_fail_name) == 0 &&
	    item->attempts <= ctx->test_open_fail_attempts) {
		lvs_attach_lvol_opened(item, NULL, -ENOMEM);
		return;
	}
#endif

	spdk_lvol_open(item->lvol, lvs_attach_lvol_opened, item);
}

static int
lvs_attach_open_retry_poll(void *arg)
{
	lvs_attach_open_pump(arg, true);
	return SPDK_POLLER_BUSY;
}

static void
lvs_attach_open_pump(struct lvs_setup_ctx *ctx, bool retry_tick)
{
	struct lvol_open_item *item = NULL;
	bool finish = false;
	size_t i;

	if (ctx->open_pumping) {
		return;
	}
	ctx->open_pumping = true;

	while (ctx->open_initial_next < ctx->open_items_count &&
	       ctx->open_inflight < LVS_OPEN_MAX_INFLIGHT) {
		item = &ctx->open_items[ctx->open_initial_next++];
		item->state = LVOL_OPEN_INFLIGHT;
		item->attempts++;
		ctx->open_inflight++;
		lvs_attach_submit_open(item);
	}

	if (ctx->open_initial_next == ctx->open_items_count &&
	    ctx->open_inflight == 0) {
		if (spdk_get_ticks() >= ctx->open_deadline_ticks) {
			for (i = 0; i < ctx->open_items_count; i++) {
				item = &ctx->open_items[i];
				if (item->state == LVOL_OPEN_RETRY) {
					lvs_attach_record_open_failure(item, -ENOMEM);
				}
			}
		} else if (retry_tick) {
			for (i = 0; i < ctx->open_items_count; i++) {
				item = &ctx->open_items[i];
				if (item->state != LVOL_OPEN_RETRY) {
					continue;
				}
				if (item->attempts >= LVS_OPEN_MAX_ATTEMPTS) {
					lvs_attach_record_open_failure(item, -ENOMEM);
					continue;
				}
				item->state = LVOL_OPEN_INFLIGHT;
				item->attempts++;
				ctx->open_inflight++;
				lvs_attach_submit_open(item);
				break; /* retries are deliberately serial */
			}
		}

		if (ctx->open_inflight == 0 && !lvs_attach_has_retry(ctx)) {
			if (ctx->open_retry_poller) {
				spdk_poller_unregister(&ctx->open_retry_poller);
			}
			finish = true;
		} else if (!ctx->open_retry_poller) {
			ctx->open_retry_poller = SPDK_POLLER_REGISTER(
				lvs_attach_open_retry_poll, ctx,
				LVS_OPEN_RETRY_US);
			if (!ctx->open_retry_poller) {
				for (i = 0; i < ctx->open_items_count; i++) {
					item = &ctx->open_items[i];
					if (item->state == LVOL_OPEN_RETRY) {
						lvs_attach_record_open_failure(
							item, -ENOMEM);
					}
				}
				finish = ctx->open_inflight == 0;
			}
		}
	}

	ctx->open_pumping = false;
	if (finish) {
		lvs_attach_lvols_done(ctx);
	}
}

static void
lvs_attach_open_setup_failed(struct lvs_setup_ctx *ctx, int status)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct spdk_lvol_store *store = lvs->lvs;
	int rc;

	/* spdk_lvs_load_ext() already transferred the bs_dev into a live
	 * blobstore. Destroying that device directly would leave the loaded
	 * lvol_store behind and violate the blobstore/device teardown order.
	 * None of its lvols has been opened yet, so unload can release the store
	 * as-is and its bs_dev destroy callback completes the ordinary setup
	 * unwind. */
	ctx->status = status;
	lvs->lvs = NULL;
	s3_bs_dev_set_destroy_cb(lvs->bs_dev, lvs_setup_bs_dev_gone, ctx);
	rc = spdk_lvs_unload(store, lvs_unload_ignored, NULL);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to unload lvstore '%s' after open scheduler "
			    "setup failed: %s\n", lvs->name, spdk_strerror(-rc));
		lvs_setup_fail(ctx, status);
	}
}

/* Open every lvol the load found, then export each as a bdev.
 *
 * spdk_lvs_load() only rebuilds the lvol *list*; it leaves the blobs closed.
 * So this is not an optional extra step -- without it every lvol has a NULL
 * blob and nothing can be exported. */
static void
lvs_attach_open_lvols(struct lvs_setup_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct spdk_lvol *lvol;
	size_t i = 0;
#ifdef DEBUG
	const char *fail_name = getenv("S3LVOL_TEST_OPEN_FAIL_NAME");
	const char *fail_attempts = getenv("S3LVOL_TEST_OPEN_FAIL_ATTEMPTS");
	char *end = NULL;
	unsigned long attempts;
#endif

	ctx->open_items_count = lvs->lvs->lvol_count;
	if (ctx->open_items_count == 0) {
		lvs_attach_lvols_done(ctx);
		return;
	}
#ifdef DEBUG
	if (getenv("S3LVOL_TEST_OPEN_SETUP_ENOMEM")) {
		SPDK_WARNLOG("test hook: failing lvol-open scheduler setup with "
			     "ENOMEM\n");
		lvs_attach_open_setup_failed(ctx, -ENOMEM);
		return;
	}
#endif
	ctx->open_items = calloc(ctx->open_items_count,
				 sizeof(*ctx->open_items));
	lvs->open_failure_storage = calloc(ctx->open_items_count,
					   sizeof(*lvs->open_failure_storage));
	if (!ctx->open_items || !lvs->open_failure_storage) {
		lvs_attach_open_setup_failed(ctx, -ENOMEM);
		return;
	}

	TAILQ_FOREACH(lvol, &lvs->lvs->lvols, link) {
		assert(i < ctx->open_items_count);
		ctx->open_items[i].setup = ctx;
		ctx->open_items[i].lvol = lvol;
		ctx->open_items[i].failure = &lvs->open_failure_storage[i];
		ctx->open_items[i].state = LVOL_OPEN_INITIAL;
		i++;
	}
	ctx->open_items_count = i;
	ctx->open_deadline_ticks = spdk_get_ticks() +
		LVS_OPEN_TIMEOUT_SEC * spdk_get_ticks_hz();
#ifdef DEBUG
	if (fail_name && fail_name[0] != '\0' && fail_attempts) {
		errno = 0;
		attempts = strtoul(fail_attempts, &end, 10);
		if (errno == 0 && end != fail_attempts && *end == '\0' &&
		    attempts > 0 && attempts <= LVS_OPEN_MAX_ATTEMPTS) {
			snprintf(ctx->test_open_fail_name,
				 sizeof(ctx->test_open_fail_name), "%s", fail_name);
			ctx->test_open_fail_attempts = (uint32_t)attempts;
			SPDK_WARNLOG("test hook: failing the first %u open "
				     "attempt(s) for lvol '%s' with ENOMEM\n",
				     ctx->test_open_fail_attempts,
				     ctx->test_open_fail_name);
		}
	}
#endif
	lvs_attach_open_pump(ctx, false);
}

/* spdk_lvs_unload() calls its callback unconditionally on the -EBUSY paths, so a
 * NULL one would segfault. Used where there is genuinely nothing to do with the
 * result: the unwind is driven by the bs_dev destroy callback instead. */
static void
lvs_unload_ignored(void *cb_arg, int lvserrno)
{
	(void)cb_arg;

	if (lvserrno != 0) {
		SPDK_ERRLOG("Failed to unload the lvstore while unwinding: %s\n",
			    spdk_strerror(-lvserrno));
	}
}

static void
s3lvol_lvs_load_cb(void *cb_arg, struct spdk_lvol_store *lvol_store, int lvserrno)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	if (lvserrno != 0) {
		SPDK_ERRLOG("Failed to load lvstore '%s': %s\n",
			    lvs->name, spdk_strerror(-lvserrno));
		/* Every failure path inside spdk_lvs_load_ext() ends in
		 * spdk_bs_load()/spdk_bs_unload() destroying the bs_dev, exactly
		 * like spdk_lvs_init(). So do not destroy it again; wait for the
		 * destroy callback, which is what says the journal and the local
		 * device may be released. */
		ctx->status = lvserrno;
		if (lvs->bs_dev) {
			return;
		}
		lvs_setup_report(ctx);
		return;
	}

	/* Second identity check. It can only happen here: the uuid lives in
	 * blobstore's own metadata.
	 *
	 * All-zeroes means the create crashed between formatting the disk and
	 * recording the uuid, which is a legitimate state -- accept it and repair
	 * it below rather than refuse an otherwise healthy pair. */
	if (!spdk_uuid_is_null(&ctx->expect_uuid) &&
	    spdk_uuid_compare(&ctx->expect_uuid, &lvol_store->uuid) != 0) {
		char want[SPDK_UUID_STRING_LEN], got[SPDK_UUID_STRING_LEN];

		spdk_uuid_fmt_lower(want, sizeof(want), &ctx->expect_uuid);
		spdk_uuid_fmt_lower(got, sizeof(got), &lvol_store->uuid);

		SPDK_ERRLOG("local device '%s' belongs to lvstore uuid %s, but "
			    "'%s' in the bucket is %s -- the lvstore was most "
			    "likely destroyed and recreated under the same name "
			    "while this device was kept. Refusing to attach; the "
			    "log on this device has already been replayed into "
			    "memory but the device itself is untouched.\n",
			    ctx->wal_bdev_name, want, lvs->name, got);

		lvs->lvs = NULL;
		ctx->status = -EINVAL;
		/* Unloading is what destroys the bs_dev, and the destroy callback
		 * is still ours, so the unwind continues from there.
		 * spdk_lvs_unload() also frees lvol_store, hence not storing it. */
		if (spdk_lvs_unload(lvol_store, lvs_unload_ignored, NULL) != 0) {
			/* It refused, so no bs_dev teardown is coming from it and
			 * nothing else will ever complete the unwind. */
			lvs_setup_fail(ctx, -EINVAL);
		}
		return;
	}

	lvs->lvs = lvol_store;

	/* Kept for s3lvol_lvstore_free(): the unload clears lvs->lvs before the
	 * free runs, and the free is where this lvstore's pending-delete marks
	 * are dropped. */
	spdk_uuid_copy(&lvs->uuid, &lvol_store->uuid);
	rc = s3_bs_dev_bind_writeback_instance(lvs->bs_dev,
					       &lvol_store->uuid);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': shared write-back identity does not "
			    "match the loaded lvstore uuid: %d\n", lvs->name, rc);
		lvs->lvs = NULL;
		ctx->status = rc;
		if (spdk_lvs_unload(lvol_store, lvs_unload_ignored, NULL) != 0) {
			lvs_setup_fail(ctx, rc);
		}
		return;
	}

	/* Recover the generated blobstore name from blobstore's own metadata: an
	 * attach never generated one, and spdk_lvs_load_ext() has just read it
	 * back from the super block. Without this lvs->bs_name stays NULL for the
	 * whole life of an attached lvstore. */
	if (!lvs->bs_name) {
		lvs->bs_name = strdup(lvol_store->name);
	}

	/* Re-record the entry rather than assume one is there.
	 *
	 * An attach is the point where this process learns that the lvstore exists
	 * and which namespace and WAL bdev reach it, which is exactly what the
	 * entry holds -- so writing it here makes the file self-healing if it was
	 * lost, and refreshes wal_bdev when an attach uses a different one from
	 * the create. */
	rc = bstore_save_entry(lvs->name, lvs->bs_name, lvs->ns_name,
			       ctx->wal_bdev_name);
	if (rc != 0) {
		SPDK_ERRLOG("lvstore '%s': could not persist recovery metadata: %s\n",
			    lvs->name, spdk_strerror(-rc));
		lvs->lvs = NULL;
		ctx->status = rc;
		if (spdk_lvs_unload(lvol_store, lvs_unload_ignored, NULL) != 0) {
			lvs_setup_fail(ctx, rc);
		}
		return;
	}

	/* The setup context is about to go away, so drop its destroy callback;
	 * the normal unload path registers its own. */
	s3_bs_dev_set_destroy_cb(lvs->bs_dev, NULL, NULL);

	/* Opening the lvols is asynchronous, so the rest of the attach continues
	 * from lvs_attach_lvols_done(). */
	lvs_attach_open_lvols(ctx);
}

/* The imports registry is in memory; blobstore may now ask for esnap parents. */
static void lvs_attach_exports_loaded(void *cb_arg, int status);

static void
lvs_attach_imports_loaded(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	if (status != 0) {
		SPDK_ERRLOG("Failed to read the imports registry of '%s': %s. Not "
			    "loading: an esnap clone whose manifest is unknown would "
			    "either fail to open or, worse, be opened against nothing.\n",
			    lvs->name, spdk_strerror(-status));
		lvs_setup_fail(ctx, status);
		return;
	}

	/* And what this lvstore has published. Not needed by blobstore, so the
	 * ordering here is arbitrary -- but it has to be in memory before any RPC can
	 * delete an lvol, because it is what says which snapshots are spoken for. */
	rc = s3lvol_xfer_exports_load(lvs, lvs_attach_exports_loaded, ctx);
	if (rc != 0) {
		lvs_setup_fail(ctx, rc);
	}
}

static void
lvs_attach_exports_loaded(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct spdk_lvs_opts lvs_opts;

	if (status != 0) {
		SPDK_ERRLOG("Failed to read the exports registry of '%s': %s. Not "
			    "loading: without it this node would not know which "
			    "snapshots are spoken for, and a delete could revoke one "
			    "another node is still reading.\n",
			lvs->name, spdk_strerror(-status));
		lvs_setup_fail(ctx, status);
		return;
	}

	/* Registered before spdk_lvs_load_ext() because all of its failure paths
	 * destroy the bs_dev, and that teardown is asynchronous. */
	s3_bs_dev_set_destroy_cb(lvs->bs_dev, lvs_setup_bs_dev_gone, ctx);

	/* The only member that matters on load: the name, the uuid and the cluster
	 * size all come from blobstore's own metadata, and lvs_load() reads nothing
	 * else out of these opts.
	 *
	 * esnap_bs_dev_create is *not* optional. Without it blobstore refuses to
	 * open any esnap clone it finds, which is the whole lvstore failing to load
	 * -- and that is the good outcome; the alternative would be clones that
	 * read as zeroes. */
	spdk_lvs_opts_init(&lvs_opts);
	lvs_opts.esnap_bs_dev_create = s3lvol_esnap_dev_create;

	spdk_lvs_load_ext(lvs->bs_dev, &lvs_opts, s3lvol_lvs_load_cb, ctx);
}

static void lvs_attach_blobstore_flusher_held(void *cb_arg, int status);

static void
lvs_attach_start_blobstore(struct lvs_setup_ctx *ctx)
{
	/* Hold uploads only from here on, i.e. for the blobstore load and through
	 * to the lvol export. This is the phase the hold exists for: blobstore
	 * reads metadata out of the overlay, and a flusher that PUT+deletes a
	 * metadata chunk underneath it corrupts the load.
	 *
	 * The WAL replay that just finished is deliberately *not* covered. Uploads
	 * during replay are safe -- replay goes through s3_overlay_write(), which
	 * only writes overlay blocks and never reads blobstore metadata -- and
	 * holding them would make peak overlay occupancy the size of the unflushed
	 * WAL. With the pre-kill flush now skipped by default the WAL arrives at
	 * this point as full as it can be, so an unbounded replay would mean
	 * mallocing tens of GiB in a single attach.
	 *
	 * Arm the fallback in the same breath as taking the hold, not after the
	 * lvols are exported: if blobstore's own metadata write is parked on WAL
	 * backpressure or a full overlay, the only thing that can free space is the
	 * flusher held here, and a timer armed later would never break that cycle. */
	s3_bs_dev_schedule_flusher_resume(ctx->lvs->bs_dev,
					  S3_FLUSHER_ATTACH_GRACE_US);
	s3_bs_dev_suspend_flusher(ctx->lvs->bs_dev,
				  S3_FLUSHER_NO_SUSPEND_TIMEOUT,
				  lvs_attach_blobstore_flusher_held, ctx);
}

static void
lvs_attach_blobstore_flusher_held(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	int rc;

	if (status != 0) {
		SPDK_ERRLOG("Failed to hold the flusher for '%s' before the "
			    "blobstore load: %s\n",
			    ctx->lvs->name, spdk_strerror(-status));
		lvs_setup_fail(ctx, status);
		return;
	}

	/* Fetch the manifests *first*. blobstore asks for the parent of each esnap
	 * clone synchronously while loading, and that can only be answered out of
	 * memory: waiting there for an S3 GET would deadlock the very thread that
	 * has to poll for its completion. */
	rc = s3lvol_xfer_imports_load(ctx->lvs, lvs_attach_imports_loaded, ctx);
	if (rc != 0) {
		lvs_setup_fail(ctx, rc);
	}
}

static void
lvs_attach_writeback_recovered(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("Shared write-back recovery failed on '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}
	ctx->writeback_recovered = true;
	s3_bs_dev_log_overlay(ctx->lvs->bs_dev);
	lvs_attach_start_blobstore(ctx);
}

static void
lvs_attach_wal_replayed(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3_wal_stats st = {0};

	if (status != 0) {
		SPDK_ERRLOG("WAL replay failed on '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	s3_wal_get_stats(ctx->lvs->wal, &st);
	SPDK_NOTICELOG("lvstore '%s': replayed %" PRIu64 " WAL entries, "
		       "dropped %" PRIu64 " unclosed batch(es)\n",
		       ctx->lvs->name, st.replayed_entries,
		       st.dropped_batches);
	s3_bs_dev_recover_writeback(ctx->lvs->bs_dev,
				   lvs_attach_writeback_recovered, ctx);
}

static void
lvs_attach_journal_replayed(void *cb_arg, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	if (status != 0) {
		SPDK_ERRLOG("Journal replay failed on '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	/* From here on the bs_dev owns closing the WAL. It also has to happen
	 * before the replay below: replayed entries go into the overlay, which
	 * this call creates. */
	rc = s3_bs_dev_attach_wal(lvs->bs_dev, lvs->wal, NULL);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to attach the WAL to '%s': %d\n",
			    lvs->name, rc);
		lvs_setup_fail(ctx, rc);
		return;
	}

	/* Replay with the flusher running: replayed entries land in the overlay,
	 * and the flusher draining them as they arrive is what keeps the peak
	 * occupancy bounded. The hold is taken afterwards, for the blobstore load
	 * -- see lvs_attach_start_blobstore(). */
	s3_wal_replay(lvs->wal, (s3_wal_replay_cb)s3_bs_dev_wal_apply, lvs->bs_dev,
		      lvs_attach_wal_replayed, ctx);
}

static void lvs_attach_checkpoint_loaded(void *cb_arg, uint64_t lsn,
					 uint64_t gen, int status);

static void
lvs_attach_wal_opened(void *cb_arg, struct s3_wal *wal, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	if (status != 0) {
		SPDK_ERRLOG("Failed to open the WAL on '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	lvs->wal = wal;

	rc = s3_bs_dev_create(&ctx->opts, lvs->client,
			      ctx->opts.capacity_bytes, &lvs->bs_dev);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to create bs_dev for '%s': %d\n", lvs->name, rc);
		lvs_setup_fail(ctx, rc);
		return;
	}

	rc = s3_bs_dev_attach_journal(lvs->bs_dev, lvs->journal,
					      lvs->local_dev);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to attach the journal to '%s': %d\n",
			    lvs->name, rc);
		lvs_setup_fail(ctx, rc);
		return;
	}

	/* Deliberately not checked; see the create path. Doing it here rather than
	 * after replay only means the cache is available to the very first read,
	 * which is blobstore's super block. */
	(void)s3_bs_dev_attach_cache(lvs->bs_dev);

	/* Rebuild the table from the snapshot before replaying anything.
	 *
	 * *Skipping this loses data as soon as any checkpoint has ever run.* Once
	 * checkpoint_lsn > 0 the journal no longer holds the records at or below
	 * it -- they were truncated -- so those mappings exist only in the
	 * snapshot. Replaying the journal alone would come up with a table missing
	 * everything older than the last checkpoint, and every S3 object behind
	 * those mappings would be unreachable. */
	s3_checkpoint_load(lvs->client, lvs->name, &ctx->expect_uuid,
			   s3_bs_dev_get_chunk_map(lvs->bs_dev),
			   lvs_attach_checkpoint_loaded, ctx);
}

static void
lvs_attach_checkpoint_loaded(void *cb_arg, uint64_t lsn, uint64_t gen,
			     int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;

	if (status != 0) {
		SPDK_ERRLOG("Failed to load the checkpoint for '%s': %d\n",
			    lvs->name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	/* A checkpoint upload always precedes the super block update, and
	 * truncation only happens after the super block records checkpoint_lsn.
	 * So a snapshot in S3 can legitimately be *ahead* of ctx->from_lsn (a
	 * crash landed between upload and super block write), but it can never
	 * be *behind* it unless the S3 object was deleted or rolled back out of
	 * band. Continuing from a lower LSN after truncation would start with a
	 * chunk map missing every mapping at or below ctx->from_lsn that has
	 * already been evicted from the journal ring. */
	if (ctx->from_lsn > 0 && lsn == 0) {
		SPDK_ERRLOG("lvstore '%s': the local super block records "
			    "checkpoint LSN %" PRIu64 ", but '%s/meta/checkpoint' "
			    "is missing in S3. Refusing to attach: journal "
			    "records at or below that LSN may already have been "
			    "truncated, so replaying without the checkpoint "
			    "would lose mappings\n",
			    lvs->name, ctx->from_lsn, lvs->name);
		lvs_setup_fail(ctx, -ENOENT);
		return;
	}
	if (lsn < ctx->from_lsn) {
		SPDK_ERRLOG("lvstore '%s': the local super block records "
			    "checkpoint LSN %" PRIu64 ", but '%s/meta/checkpoint' "
			    "in S3 only covers LSN %" PRIu64 " (gen=%" PRIu64 "). "
			    "Refusing to attach against a stale checkpoint\n",
			    lvs->name, ctx->from_lsn, lvs->name, lsn, gen);
		lvs_setup_fail(ctx, -ESTALE);
		return;
	}
	if (lsn > ctx->from_lsn) {
		/* The snapshot is *ahead* of the super block: the upload landed and
		 * the super block update did not. Harmless -- the journal still
		 * holds everything from the super block's LSN onwards, so replaying
		 * from the snapshot's higher LSN skips nothing. */
		SPDK_NOTICELOG("lvstore '%s': checkpoint gen=%" PRIu64 " (LSN %"
			       PRIu64 ") is newer than the super block (LSN %"
			       PRIu64 "); a crash interrupted the last checkpoint "
			       "after the upload, replaying from the snapshot's "
			       "value\n", lvs->name, gen, lsn, ctx->from_lsn);
	}
	ctx->from_lsn = lsn;

	/* The journal first: it says which S3 objects exist, and the WAL replay
	 * then re-applies whatever had not reached them. */
	s3_journal_replay(lvs->journal, ctx->from_lsn,
			  (s3_journal_apply_cb)s3_bs_dev_journal_apply,
			  lvs->bs_dev, lvs_attach_journal_replayed, ctx);
}

/* Everything the attach chain does after it owns the lvstore. */
static void
lvs_attach_after_owner(struct lvs_setup_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	rc = s3_journal_open(lvs->local_dev, &lvs->journal);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to open the journal on '%s': %d\n",
			    ctx->wal_bdev_name, rc);
		lvs_setup_fail(ctx, rc);
		return;
	}

	s3_wal_open(lvs->local_dev, lvs_attach_wal_opened, ctx);
}

static void
lvs_attach_local_dev_opened(void *cb_arg, struct s3_local_dev *dev, int status)
{
	struct lvs_setup_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	const struct s3_super_block *sb;

	if (status != 0) {
		SPDK_ERRLOG("Failed to open the local device '%s': %d\n",
			    ctx->wal_bdev_name, status);
		lvs_setup_fail(ctx, status);
		return;
	}

	lvs->local_dev = dev;
	sb = s3_local_dev_get_super(dev);

	/* First identity check, and the only one that happens before any replay.
	 * The S3 key prefix is derived from the name, so a mismatch means this
	 * disk's log describes a different lvstore and replaying it would write
	 * foreign data into this one. */
	if (strcmp(sb->lvs_name, lvs->name) != 0) {
		SPDK_ERRLOG("local device '%s' belongs to lvstore '%s', not '%s' "
			    "-- refusing to attach\n",
			    ctx->wal_bdev_name, sb->lvs_name, lvs->name);
		lvs_setup_fail(ctx, -EINVAL);
		return;
	}
	if (sb->capacity_bytes == 0) {
		SPDK_ERRLOG("local device '%s' records no capacity; it was "
			    "formatted by an older build and cannot be attached\n",
			    ctx->wal_bdev_name);
		lvs_setup_fail(ctx, -EPROTO);
		return;
	}

	/* Geometry comes from the disk, never from the RPC. Handing blobstore a
	 * different capacity than it was created with either fails the load
	 * (-EILSEQ, when smaller) or quietly invites a grow (when larger), and a
	 * typo in an RPC parameter should not be able to do either. */
	ctx->opts.capacity_bytes = sb->capacity_bytes;
	ctx->opts.chunk_size     = sb->chunk_size;
	ctx->from_lsn            = sb->checkpoint_lsn;
	spdk_uuid_copy(&ctx->expect_uuid, &sb->lvs_uuid);

	/* Claim the lvstore now: after the local device has been read, because the
	 * marker records which lvstore uuid we think we are attaching, but *before*
	 * the WAL is attached and the flusher starts uploading. Anything later
	 * would mean a second owner had already written to S3 by the time it was
	 * told it was not the owner. */
	s3_owner_acquire(lvs->client, lvs->name, &sb->lvs_uuid, ctx->force,
			 lvs_setup_owner_acquired, ctx);
}

int
s3lvol_lvstore_attach(const struct s3_lvs_opts *opts, s3lvol_lvs_op_cb cb_fn,
		      void *cb_arg)
{
	struct lvs_setup_ctx *ctx;
	int rc;

	if (!opts || !opts->lvs_name) {
		return -EINVAL;
	}
	rc = lvs_name_ok(opts->lvs_name);
	if (rc != 0) {
		return rc;
	}
	/* A local device is not optional here. Without one there is no journal,
	 * so the chunk map cannot be rebuilt, and every object in the bucket is
	 * an orphan: the data is there but nothing maps an LBA to it. Attaching
	 * "without a WAL" would produce an lvstore that reads as zeroes. */
	if (!opts->wal_bdev_name) {
		SPDK_ERRLOG("attaching lvstore '%s' needs the wal_bdev it was "
			    "created with: the chunk map lives in that device's "
			    "journal and cannot be reconstructed from S3\n",
			    opts->lvs_name);
		return -EINVAL;
	}
	if (s3lvol_lvstore_find(opts->lvs_name)) {
		SPDK_ERRLOG("lvstore '%s' is already attached\n", opts->lvs_name);
		return -EEXIST;
	}

	rc = lvs_setup_begin(opts, cb_fn, cb_arg, &ctx);
	if (rc != 0) {
		return rc;
	}
	ctx->attaching = true;
	ctx->force = opts->force;

	s3_local_dev_open(ctx->wal_bdev_name, ctx->cache_bdev_name,
			  lvs_attach_local_dev_opened, ctx);
	return 0;
}

/* ==========================================================================
 * lvstore unload
 *
 * Two things have to happen in order, and neither is optional on the WAL path:
 *
 *   1. everything acknowledged so far reaches S3 (INV2), and
 *   2. the journal and the local device are only released once the bs_dev is
 *      completely done with them.
 *
 * The subtlety is that spdk_lvs_unload() writes blobstore's final metadata,
 * *those writes are acknowledged from the log*, and bs_dev->destroy() cannot
 * block. So destroy() finishes in the background and reports through its own
 * callback -- spdk_lvs_unload()'s completion is not the end of the story.
 *
 * The two completions can arrive in either order, so this rendezvouses on both.
 * ========================================================================== */

struct lvs_unload_ctx {
	struct s3lvol_lvstore *lvs;
	spdk_lvs_op_complete cb_fn;
	void *cb_arg;

	bool lvs_done;
	bool bs_dev_done;
	int status;

	/* Outstanding lvol bdev unregisters, plus one self reference so an inline
	 * completion cannot finish the round early. */
	uint32_t lvols_pending;

	/* Set while spdk_lvs_unload() is on the stack. It reports its -EBUSY
	 * failures *both* through the callback and through the return value, so
	 * without this the error would be handled twice -- which is exactly the
	 * double free that segfaulted the target on the first live run. */
	bool in_submit;
	bool cb_ran;
};

static void lvs_unload_maybe_finish(struct lvs_unload_ctx *ctx);

/* The claim in S3 is gone; finish the unload. */
static void
lvs_unload_owner_released(void *cb_arg, int status)
{
	struct lvs_unload_ctx *ctx = cb_arg;

	/* Already logged by s3_owner_release(), and deliberately not turned into
	 * an unload failure: a marker left behind only costs the next attach a
	 * force=true, whereas failing here would leave a half-unloaded lvstore. */
	(void)status;

	lvs_unload_maybe_finish(ctx);
}

static void
lvs_unload_maybe_finish(struct lvs_unload_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	spdk_lvs_op_complete cb_fn = ctx->cb_fn;
	void *user_arg = ctx->cb_arg;
	int status = ctx->status;

	if (!ctx->lvs_done || !ctx->bs_dev_done) {
		return;
	}

	/* Give the claim back only now. Everything that writes to S3 has stopped:
	 * the flusher was drained, blobstore has unloaded and the bs_dev is gone.
	 * Releasing earlier would advertise the lvstore as free while this process
	 * was still writing to it.
	 *
	 * Clearing owner_held first is what stops this from recursing. */
	if (lvs->owner_held) {
		lvs->owner_held = false;
		s3_owner_release(lvs->client, lvs->name, &lvs->owner_identity,
				 lvs_unload_owner_released, ctx);
		return;
	}

	free(ctx);

	SPDK_NOTICELOG("lvstore '%s' unloaded\n", lvs->name);

	TAILQ_REMOVE(&g_lvstores, lvs, link);
	/* Frees the journal and closes the local device, which is safe now that
	 * the bs_dev is gone. */
	s3lvol_lvstore_free(lvs);

	if (cb_fn) {
		cb_fn(user_arg, status);
	}
}

static void
lvs_unload_bs_dev_gone(void *cb_arg, int status)
{
	struct lvs_unload_ctx *ctx = cb_arg;

	(void)status;
	ctx->lvs->bs_dev = NULL;
	ctx->bs_dev_done = true;
	lvs_unload_maybe_finish(ctx);
}

/* Nothing was torn down, so no destroy callback is coming. Drop it anyway: if
 * the bs_dev does get destroyed later it must not call into a freed context. */
static void
lvs_unload_report_error(struct lvs_unload_ctx *ctx, int status)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	spdk_lvs_op_complete cb_fn = ctx->cb_fn;
	void *user_arg = ctx->cb_arg;

	if (lvs->bs_dev) {
		s3_bs_dev_set_destroy_cb(lvs->bs_dev, NULL, NULL);
	}

	/* The lvstore stays in the registry: an unload that failed leaves it
	 * usable, and removing it would turn it into an unreachable object. */
	lvs->unloading = false;
	free(ctx);

	if (cb_fn) {
		cb_fn(user_arg, status);
	}
}

static void
s3lvol_lvs_unload_cb(void *cb_arg, int lvserrno)
{
	struct lvs_unload_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *lvs = ctx->lvs;

	if (lvserrno != 0) {
		SPDK_ERRLOG("Failed to unload lvstore '%s': %s\n",
			    lvs->name, spdk_strerror(-lvserrno));

		/* spdk_lvs_unload() reports its -EBUSY failures through *both* the
		 * callback and the return value, so the submitting frame is still
		 * on the stack and owns the cleanup. Handling it here as well is
		 * what double-freed the context on the first live run. */
		if (ctx->in_submit) {
			ctx->cb_ran = true;
			ctx->status = lvserrno;
			return;
		}

		lvs_unload_report_error(ctx, lvserrno);
		return;
	}

	lvs->lvs = NULL;
	ctx->lvs_done = true;
	lvs_unload_maybe_finish(ctx);
}

static void
lvs_unload_do_unload(struct lvs_unload_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	if (ctx->status != 0) {
		/* An lvol failed to close, so the lvstore is still busy and
		 * unloading it would only fail with -EBUSY. */
		SPDK_ERRLOG("lvstore '%s': not every lvol could be closed (%s); "
			    "not unloading\n", lvs->name, spdk_strerror(-ctx->status));
		if (ctx->status == -EINVAL) {
			/* From spdk_lvol_close() with ref_count already 0. The
			 * "has no bdev" notices just above name the candidates. */
			SPDK_ERRLOG("lvstore '%s': -EINVAL here means an lvol was "
				    "already closed; see the 'has no bdev' notices "
				    "above for which\n", lvs->name);
		}
		lvs_unload_report_error(ctx, ctx->status);
		return;
	}

	ctx->in_submit = true;
	rc = spdk_lvs_unload(lvs->lvs, s3lvol_lvs_unload_cb, ctx);
	ctx->in_submit = false;

	if (rc == 0) {
		return;
	}

	SPDK_ERRLOG("spdk_lvs_unload failed for '%s': %d\n", lvs->name, rc);
	lvs_unload_report_error(ctx, ctx->cb_ran ? ctx->status : rc);
}

/* One lvol bdev is gone. Its destruct closed the lvol, which is what releases
 * the reference spdk_lvs_unload() refuses to unload over. */
static void
lvs_unload_lvol_unregistered(void *cb_arg, int bdeverrno)
{
	struct lvs_unload_ctx *ctx = cb_arg;

	if (bdeverrno != 0 && ctx->status == 0) {
		ctx->status = bdeverrno;
	}

	assert(ctx->lvols_pending > 0);
	if (--ctx->lvols_pending > 0) {
		return;
	}

	lvs_unload_do_unload(ctx);
}

/* Step 2: close every lvol.
 *
 * spdk_lvs_unload() rejects an lvstore with open lvols, and an lvol stays open
 * for as long as its bdev is registered. Upstream vbdev_lvol does the same
 * (_vbdev_lvs_remove). The first live run failed here: the script deleted the
 * nvmf namespace but the bdev was still registered, so unload returned -EBUSY. */
static void
lvs_unload_close_lvols(struct lvs_unload_ctx *ctx)
{
	struct s3lvol_lvstore *lvs = ctx->lvs;
	struct spdk_lvol *lvol, *tmp;

	/* Self reference, so an unregister that completes inline cannot run the
	 * next step before the loop has finished submitting. */
	ctx->lvols_pending = 1;

	TAILQ_FOREACH_SAFE(lvol, &lvs->lvs->lvols, link, tmp) {
		ctx->lvols_pending++;

		if (lvol->bdev != NULL) {
			spdk_bdev_unregister(lvol->bdev,
					     lvs_unload_lvol_unregistered, ctx);
		} else {
			/* No bdev but possibly still open (a failed registration,
			 * or a future internal lvol). Same callback shape.
			 *
			 * Logged because this is the branch that produces the -22
			 * below: spdk_lvol_close() answers -EINVAL when ref_count is
			 * already 0, i.e. when the lvol is closed as well as
			 * bdev-less. Without the name, that error identifies nothing
			 * and the only way to find the lvol is by elimination. */
			SPDK_NOTICELOG("lvstore '%s': lvol '%s' has no bdev; closing "
				       "it directly\n", lvs->name, lvol->name);
			spdk_lvol_close(lvol, lvs_unload_lvol_unregistered, ctx);
		}
	}

	lvs_unload_lvol_unregistered(ctx, 0);
}

/* Step 1: get as much as possible into S3 while blobstore is still up. What
 * unloading itself writes is handled by the bs_dev teardown. */
static void
lvs_unload_drained(void *cb_arg, int status)
{
	struct lvs_unload_ctx *ctx = cb_arg;

	if (status != 0) {
		/* Nothing destructive has started yet. Keep the lvstore loaded so
		 * the caller can retry instead of reporting a clean unload while
		 * recovery data remains only in shm/WAL. */
		SPDK_ERRLOG("lvstore '%s': drain failed before unload (%d); "
			    "leaving it loaded\n", ctx->lvs->name, status);
		lvs_unload_report_error(ctx, status);
		return;
	}

	lvs_unload_close_lvols(ctx);
}

/* True while a snapshot or clone of a blob in this lvstore is queued or
 * in flight. Defined with the derive queue below. */
static bool s3lvol_derive_pending(const struct s3lvol_lvstore *lvs);

void
s3lvol_lvstore_unload(struct s3lvol_lvstore *lvs,
		      spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	struct lvs_unload_ctx *ctx;

	if (!lvs || !lvs->lvs) {
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}
	if (lvs->unloading) {
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	/* Materialisation is direct blobstore work, not lvol bdev I/O. Unregistering
	 * the bdevs below therefore does not drain it: a completion would retain
	 * d->lvol, d->channel and blobstore pointers after unload freed them.
	 * Queued decouples retain the same raw pointers and must block unload too.
	 * A snapshot or clone queued behind a busy parent retains the parent lvol
	 * the same way, so unload waits for that queue as well. */
	if (s3lvol_lvstore_decouple_pending(lvs)) {
		SPDK_WARNLOG("lvstore '%s' has a running or queued decouple; "
			     "refusing unload until it completes\n", lvs->name);
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}
	if (s3lvol_derive_pending(lvs)) {
		SPDK_WARNLOG("lvstore '%s' has a snapshot or clone queued behind "
			     "a busy parent; refusing unload until it completes\n",
			     lvs->name);
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}
	if (s3lvol_xfer_pending(lvs) ||
	    s3lvol_lvstore_import_clone_inflight(lvs)) {
		SPDK_WARNLOG("lvstore '%s' has an export or import operation in "
			     "flight; refusing unload until it completes\n",
			     lvs->name);
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}
	if (lvs->destroy_op || lvs->destroy_kicking || lvs->destroy_completing ||
	    !TAILQ_EMPTY(&lvs->destroy_queue)) {
		SPDK_WARNLOG("lvstore '%s' has an lvol destroy in flight; "
			     "refusing unload until it completes\n", lvs->name);
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	/* A hot prepare walks g_lvstores with a bare TAILQ_NEXT across asynchronous
	 * boundaries, so an unload that freed its lvs mid-walk would leave that walk
	 * on freed memory. Today it happens to survive -- the drain cancels the
	 * pending suspend, which lands the prepare on its failure branch without
	 * touching suspend_next again -- but that is an emergent property of the
	 * cancel path, not something the walk guarantees, so refuse explicitly.
	 *
	 * Only `active`, not the sticky `done`: the hazard is the walk, which is
	 * over once the prepare returns. A `done` prepare holds the flushers, but
	 * unload is about to destroy the flusher anyway -- and refusing then would
	 * leave rcow_stop.sh unable to shut down a node whose upgrade was abandoned.
	 * The prepare is bounded now (see S3_FLUSHER_SUSPEND_TIMEOUT_US), so a caller
	 * can retry. */
	if (g_hot_prepare_active) {
		SPDK_WARNLOG("lvstore '%s' cannot be unloaded while a hot prepare "
			     "is walking the lvstore list; retry once it settles\n",
			     lvs->name);
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		if (cb_fn) {
			cb_fn(cb_arg, -ENOMEM);
		}
		return;
	}
	ctx->lvs = lvs;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	/* Registered before anything else: spdk_lvs_unload() destroys the bs_dev
	 * internally, and this is the only signal for when that finished. */
	lvs->unloading = true;
	s3_bs_dev_set_destroy_cb(lvs->bs_dev, lvs_unload_bs_dev_gone, ctx);

	s3_bs_dev_drain(lvs->bs_dev, 0, lvs_unload_drained, ctx);
}

/* Push everything acknowledged so far into S3 without unloading.
 *
 * Exists for testing: after this returns the overlay is empty, so a subsequent
 * read has to come from S3 rather than from RAM. That is the difference between
 * "the data is in the process" and "the data is in the object store".
 *
 * timeout_us of 0 takes the flusher's default; see s3_bs_dev_drain(). */
void
s3lvol_lvstore_flush(struct s3lvol_lvstore *lvs, uint64_t timeout_us,
		     spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	if (!lvs || !lvs->bs_dev) {
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}

	/* A hot prepare holds every flusher and relies on that hold to declare
	 * "all data-plane I/O reached the target" before the SIGKILL. A drain here
	 * would clear the hold -- s3_flusher_drain supersedes an established hold
	 * with no callback at all -- and the prepare would then finish reporting
	 * success over a flusher that is running again. Refuse it the way unload
	 * already does, and let the caller retry once the prepare settles.
	 *
	 * Both flags count. `active` covers a prepare still walking the lvstores;
	 * `done` is the sticky success state, which lasts until the process is
	 * killed or resume_subsystems clears it -- the whole point of it is that the
	 * hold must survive a caller that gives up, so a drain must not be what
	 * ends it.
	 *
	 * The teardown drain in s3_bs_dev_destroy() does not come through here, so
	 * a stop is still able to make its last push. */
	if (g_hot_prepare_active || g_hot_prepare_done) {
		SPDK_WARNLOG("not draining lvstore '%s' while a hot prepare holds "
			     "its flusher; retry once it settles\n", lvs->name);
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	s3_bs_dev_drain(lvs->bs_dev, timeout_us, (s3_bs_dev_cb)cb_fn, cb_arg);
}

static struct spdk_blob *
lvs_blob_by_id(struct spdk_lvol_store *store, spdk_blob_id id)
{
	struct spdk_lvol *lvol;

	TAILQ_FOREACH(lvol, &store->lvols, link) {
		if (lvol->blob_id == id) {
			return lvol->blob;
		}
	}
	return NULL;
}

/* The chunks a flush has to wait for. Only chunks with an overlay entry are
 * kept: one without has nothing that is not already in S3, and
 * s3_overlay_flush_chunk_prepare() would skip it anyway. The blob allocation
 * walk in lvol_flush() is O(allocated clusters), while filtering here keeps
 * the queued chunk list -- and the sort, waiter copy, and S3 upload behind it
 * -- bounded by what the overlay can hold (max_bytes / chunk_size) rather than
 * by how much of the volume is allocated. Built and handed to
 * s3_bs_dev_flush_chunks() in one run on the owner thread, so no write can
 * dirty a dropped chunk in between. */
struct lvol_chunk_list {
	struct spdk_bs_dev *bs_dev;
	uint64_t  stack[64];
	uint64_t *chunks;
	uint32_t  count;
	uint32_t  cap;
};

static void
lvol_chunk_list_init(struct lvol_chunk_list *l, struct spdk_bs_dev *bs_dev)
{
	l->bs_dev = bs_dev;
	l->chunks = l->stack;
	l->count = 0;
	l->cap = SPDK_COUNTOF(l->stack);
}

static void
lvol_chunk_list_free(struct lvol_chunk_list *l)
{
	if (l->chunks != l->stack) {
		free(l->chunks);
	}
	l->chunks = l->stack;
}

/* Duplicates are fine: s3_flusher_flush_chunks() removes them. */
static int
lvol_chunk_list_add_range(struct lvol_chunk_list *l, uint64_t first,
			  uint64_t last)
{
	for (uint64_t c = first; c <= last; c++) {
		if (!s3_bs_dev_chunk_in_overlay(l->bs_dev, c)) {
			continue;
		}
		if (l->count == l->cap) {
			uint32_t new_cap;
			uint64_t *grown;

			if (l->cap > UINT32_MAX / 2) {
				return -ENOMEM;
			}
			new_cap = l->cap * 2;
			if (l->chunks == l->stack) {
				grown = malloc((size_t)new_cap * sizeof(*grown));
				if (grown) {
					memcpy(grown, l->stack, sizeof(l->stack));
				}
			} else {
				grown = realloc(l->chunks,
						(size_t)new_cap * sizeof(*grown));
			}
			if (!grown) {
				return -ENOMEM;
			}
			l->chunks = grown;
			l->cap = new_cap;
		}
		l->chunks[l->count++] = c;
	}
	return 0;
}

/* Every chunk the blobstore metadata region occupies: the super block, the
 * metadata page mask and the metadata pages themselves, which sit in the
 * clusters ahead of the first data cluster and belong to no blob's cluster
 * map. Only the chunks in the overlay are listed (see lvol_chunk_list), so
 * on a quiet lvstore this costs one pointer lookup per chunk and nothing else.
 *
 * The region is not small. lvol sizes it at one 4 KiB page per cluster
 * (num_md_pages_per_cluster_ratio = 100), so a 16 TiB lvstore over 1 MiB
 * clusters carries ~64 GiB of it: ~65k lookups on the reactor per snapshot,
 * well under a millisecond. Do not shorten the range to save them -- any page
 * in it can hold the snapshot's blob. */
static int
lvol_chunk_list_add_md(struct lvol_chunk_list *l, struct spdk_blob_store *bs,
		       struct spdk_bs_dev *bs_dev, uint32_t chunk_shift)
{
	uint64_t cluster_size = spdk_bs_get_cluster_size(bs);
	uint64_t total_clusters, md_clusters, md_blocks;

	if (cluster_size == 0 || bs_dev->blocklen == 0 ||
	    cluster_size < bs_dev->blocklen) {
		return 0;
	}
	assert(bs_dev->blocklen == S3LVOL_BLOCK_SIZE);
	total_clusters = bs_dev->blockcnt * bs_dev->blocklen / cluster_size;
	if (total_clusters <= spdk_bs_total_data_cluster_count(bs)) {
		return 0;
	}
	md_clusters = total_clusters - spdk_bs_total_data_cluster_count(bs);
	md_blocks = md_clusters * (cluster_size / bs_dev->blocklen);
	assert(md_blocks > 0);
	return lvol_chunk_list_add_range(l, 0,
					 s3_lba_to_chunk_index(md_blocks - 1,
							       chunk_shift));
}

static uint32_t
lvs_lvol_count(struct spdk_lvol_store *store)
{
	struct spdk_lvol *lvol;
	uint32_t n = 0;

	TAILQ_FOREACH(lvol, &store->lvols, link) {
		n++;
	}
	return n;
}

/* Push dirty overlay chunks of `lvol` and its local snapshot chain to S3.
 *
 * The callback's status is the caller's durability answer -- 0 means every
 * chunk the walk named is in S3 -- so a state where nothing could be walked or
 * flushed is an error, never a quiet 0.
 *
 * `for_snapshot` is the create_snapshot contract, which is stricter than
 * export's in two ways:
 *
 * - It adds the blobstore metadata region. What create_snapshot promises is
 *   that the snapshot survives losing the write-back ring, and a snapshot whose
 *   cluster list and blob pages exist only in that ring does not: the clusters
 *   would be in S3 with nothing naming them. Export reads the metadata from
 *   memory, and its manifest records data objects only.
 *
 * - It walks the whole chain and fails if it cannot. Export stops at
 *   S3LVOL_DEFAULT_MAX_CHAIN_DEPTH and at an ancestor no lvol has open, because
 *   export_build_chain() refuses exactly those two chains and the export then
 *   copies -- reading through the bdev, which needs nothing published. A
 *   snapshot has no such fallback: stopping early would report the deeper
 *   layers' ring-only data as durable. Over-limit chains are a supported state
 *   (deriving only warns), so the snapshot walk has no depth limit; it is
 *   bounded by the lvol count instead, since every step reaches a distinct
 *   open lvol. */
static void
lvol_flush(struct spdk_lvol *lvol, bool for_snapshot, uint64_t timeout_us,
	   spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_store *store;
	struct s3lvol_lvstore *lvs;
	struct spdk_blob_store *bs;
	struct spdk_bs_dev *bs_dev;
	struct spdk_blob *cur;
	struct lvol_chunk_list list;
	uint32_t chunk_size, chunk_shift;
	uint64_t cluster_size, io_unit_size, io_units_per_cluster;
	uint64_t blocks_per_cluster;
	uint32_t depth = 0, max_depth;
	int rc;

	if (!lvol || !lvol->blob || !lvol->lvol_store) {
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}

	/* Hot-upgrade prepare holds every flusher after pausing the NVMf
	 * subsystems. Do not upload through the hold, and do not report success:
	 * the callers are snapshot and export, which promise a chunk map. */
	if (g_hot_prepare_active || g_hot_prepare_done) {
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	store = lvol->lvol_store;
	lvs = s3lvol_lvstore_find_by_lvs(store);
	bs_dev = lvs ? lvs->bs_dev : store->bs_dev;
	bs = store->blobstore;
	if (!bs_dev || !bs) {
		SPDK_ERRLOG("lvol '%s': lvstore has no %s; nothing can be "
			    "published\n", lvol->name,
			    !bs_dev ? "device" : "blobstore");
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}

	chunk_size = s3_bs_dev_get_chunk_size(bs_dev);
	cluster_size = spdk_bs_get_cluster_size(bs);
	io_unit_size = spdk_bs_get_io_unit_size(bs);
	if (chunk_size == 0 || io_unit_size == 0 || bs_dev->blocklen == 0 ||
	    cluster_size < io_unit_size || cluster_size < bs_dev->blocklen) {
		SPDK_ERRLOG("lvol '%s': cannot map clusters to chunks (chunk %" PRIu32
			    ", cluster %" PRIu64 ", io unit %" PRIu64
			    ", device block %" PRIu32 ")\n",
			    lvol->name, chunk_size, cluster_size, io_unit_size,
			    bs_dev->blocklen);
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}
	chunk_shift = spdk_u32log2(chunk_size);
	/* Two units, kept apart: the walk steps through the blob in io units,
	 * but spdk_blob_get_io_unit_lba() answers in device blocks, so the
	 * cluster's extent on the device is counted in device blocks. They are
	 * the same size today (S3LVOL_BLOCK_SIZE); the split keeps a cluster
	 * from being under-covered if they ever differ. */
	io_units_per_cluster = cluster_size / io_unit_size;
	blocks_per_cluster = cluster_size / bs_dev->blocklen;
	max_depth = for_snapshot ? lvs_lvol_count(store) :
		    S3LVOL_DEFAULT_MAX_CHAIN_DEPTH;

	lvol_chunk_list_init(&list, bs_dev);
	rc = for_snapshot ? lvol_chunk_list_add_md(&list, bs, bs_dev, chunk_shift) : 0;

	cur = lvol->blob;
	while (rc == 0) {
		uint64_t num_io_units = spdk_blob_get_num_io_units(cur);
		uint64_t offset = 0;
		spdk_blob_id pid;

		if (depth == max_depth) {
			if (for_snapshot) {
				/* Unreachable: each step reaches a distinct open
				 * lvol. Reported, because the alternative is a
				 * snapshot short of its deepest layers. */
				SPDK_ERRLOG("lvol '%s': snapshot chain is longer "
					    "than the %" PRIu32 " lvols of its "
					    "lvstore\n", lvol->name, max_depth);
				rc = -ELOOP;
			}
			/* Export: export_build_chain() refuses this chain with
			 * -E2BIG and copies instead. */
			break;
		}
		depth++;
		while (rc == 0 && offset < num_io_units) {
			uint64_t lba;

			offset = spdk_blob_get_next_allocated_io_unit(cur, offset);
			if (offset == UINT64_MAX || offset >= num_io_units) {
				break;
			}
			lba = spdk_blob_get_io_unit_lba(cur, offset);
			if (lba == UINT64_MAX) {
				/* Allocated a moment ago according to the query
				 * above, on this thread and in this run, so not
				 * expected. A snapshot must not skip it: reporting
				 * 0 would call the cluster published while its data
				 * may still be ring-only. Same answer as
				 * s3_export_ref.c:walk_layer(). Export goes on: its
				 * own walk refuses this layer and copies. */
				SPDK_ERRLOG("lvol '%s': cluster at io unit %" PRIu64
					    " of blob %" PRIu64 " reports no LBA; "
					    "cannot publish it\n", lvol->name, offset,
					    spdk_blob_get_id(cur));
				if (for_snapshot) {
					rc = -EAGAIN;
					break;
				}
			} else {
				rc = lvol_chunk_list_add_range(
					     &list,
					     s3_lba_to_chunk_index(lba, chunk_shift),
					     s3_lba_to_chunk_index(
						     lba + blocks_per_cluster - 1,
						     chunk_shift));
			}
			offset += io_units_per_cluster;
		}

		if (rc != 0 || spdk_blob_is_esnap_clone(cur)) {
			break;
		}
		pid = spdk_blob_get_parent_snapshot(bs, spdk_blob_get_id(cur));
		if (pid == SPDK_BLOBID_INVALID) {
			break;
		}
		cur = lvs_blob_by_id(store, pid);
		if (!cur) {
			/* Should not happen: every blob in an lvstore belongs to
			 * an lvol, and the store holds them open. Export copies
			 * instead (export_build_chain() answers -ENOENT); a
			 * snapshot cannot, so it fails rather than leave that
			 * layer's ring-only data out. */
			if (for_snapshot) {
				SPDK_ERRLOG("lvol '%s': snapshot chain names blob "
					    "%" PRIu64 ", which no lvol has open; "
					    "cannot publish it\n", lvol->name, pid);
				rc = -ENOENT;
			}
			break;
		}
	}
	if (rc != 0) {
		lvol_chunk_list_free(&list);
		if (cb_fn) {
			cb_fn(cb_arg, rc);
		}
		return;
	}

	/* The list is copied before this returns, so it can go right after. */
	s3_bs_dev_flush_chunks(bs_dev, list.chunks, list.count, timeout_us,
			       (s3_bs_dev_cb)cb_fn, cb_arg);
	lvol_chunk_list_free(&list);
}

void
s3lvol_lvol_flush(struct spdk_lvol *lvol, uint64_t timeout_us,
		  spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	lvol_flush(lvol, false, timeout_us, cb_fn, cb_arg);
}

void
s3lvol_lvstore_checkpoint(struct s3lvol_lvstore *lvs, spdk_lvs_op_complete cb_fn,
			  void *cb_arg)
{
	if (!lvs || !lvs->bs_dev) {
		if (cb_fn) {
			cb_fn(cb_arg, -EINVAL);
		}
		return;
	}

	s3_bs_dev_checkpoint(lvs->bs_dev, (s3_bs_dev_cb)cb_fn, cb_arg);
}

struct lvs_hot_prepare_ctx {
	struct s3lvol_lvstore *suspend_next;
	spdk_lvs_op_complete cb_fn;
	void *cb_arg;
	int status;

	/* Budget for holding each flusher, in microseconds; 0 means the flusher's
	 * own default. The prepare is the one suspend with a caller waiting on a
	 * stop budget, so it is the one that must be bounded. */
	uint64_t suspend_timeout_us;
};

static void lvs_hot_prepare_finish(struct lvs_hot_prepare_ctx *ctx, int status);

static void
lvs_hot_prepare_finish(struct lvs_hot_prepare_ctx *ctx, int status)
{
	spdk_lvs_op_complete cb_fn = ctx->cb_fn;
	void *cb_arg = ctx->cb_arg;

	g_hot_prepare_active = false;
	if (status == 0) {
		g_hot_prepare_done = true;
	}
	free(ctx);
	if (cb_fn) {
		cb_fn(cb_arg, status);
	}
}

static void
lvs_hot_prepare_resumed(void *cb_arg, int status)
{
	struct lvs_hot_prepare_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("not every RCOW subsystem resumed after hot prepare "
			    "failed: %s\n", spdk_strerror(-status));
	}
	lvs_hot_prepare_finish(ctx, ctx->status != 0 ? ctx->status : status);
}

static void
lvs_hot_prepare_fail(struct lvs_hot_prepare_ctx *ctx, int status)
{
	struct s3lvol_lvstore *lvs;
	int rc;

	ctx->status = status;
	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		s3_bs_dev_resume_flusher(lvs->bs_dev);
	}
	rc = s3lvol_nvmf_resume_all(lvs_hot_prepare_resumed, ctx);
	if (rc != 0) {
		SPDK_ERRLOG("could not resume RCOW subsystems after hot prepare "
			    "failed: %s\n", spdk_strerror(-rc));
		lvs_hot_prepare_finish(ctx, status);
	}
}

static void lvs_hot_prepare_suspend_next(struct lvs_hot_prepare_ctx *ctx);

static void
lvs_hot_prepare_flusher_suspended(void *cb_arg, int status)
{
	struct lvs_hot_prepare_ctx *ctx = cb_arg;

	if (status != 0) {
		SPDK_ERRLOG("failed to suspend flusher for '%s': %s\n",
			    ctx->suspend_next->name, spdk_strerror(-status));
		lvs_hot_prepare_fail(ctx, status);
		return;
	}

	ctx->suspend_next = s3lvol_lvstore_next(ctx->suspend_next);
	lvs_hot_prepare_suspend_next(ctx);
}

static void
lvs_hot_prepare_suspend_next(struct lvs_hot_prepare_ctx *ctx)
{
	if (!ctx->suspend_next) {
		/* Leave blobstore dirty. A live clean-sync can persist a used-blob
		 * mask that the next clean load cannot open, and the replacement
		 * then comes up short a volume. Dirty recovery is slower and proven. */
		SPDK_NOTICELOG("hot prepare: namespaces paused and flushers held; "
			       "blobstore stays dirty for the next attach\n");
		lvs_hot_prepare_finish(ctx, 0);
		return;
	}

	s3_bs_dev_suspend_flusher(ctx->suspend_next->bs_dev,
				 ctx->suspend_timeout_us,
				 lvs_hot_prepare_flusher_suspended, ctx);
}

static void
lvs_hot_prepare_paused(void *cb_arg, int status)
{
	struct lvs_hot_prepare_ctx *ctx = cb_arg;

	if (status != 0) {
		/* pause_all has already resumed the subsystems it paused. */
		lvs_hot_prepare_finish(ctx, status);
		return;
	}

	ctx->suspend_next = s3lvol_lvstore_first();
	lvs_hot_prepare_suspend_next(ctx);
}

void
s3lvol_prepare_hot_upgrade(spdk_lvs_op_complete cb_fn, void *cb_arg,
			   uint64_t suspend_timeout_us)
{
	struct lvs_hot_prepare_ctx *ctx;
	struct s3lvol_lvstore *lvs;
	int rc;

	/* The successful state is intentionally sticky until process exit:
	 * subsystems and flushers remain paused. A timed-out caller may retry the
	 * RPC, and that retry must not enter rollback and resume data-plane I/O. */
	if (g_hot_prepare_done) {
		if (cb_fn) {
			cb_fn(cb_arg, 0);
		}
		return;
	}
	if (g_hot_prepare_active) {
		if (cb_fn) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		if (!lvs->lvs || s3lvol_lvstore_decouple_pending(lvs)) {
			if (cb_fn) {
				cb_fn(cb_arg, -EBUSY);
			}
			return;
		}
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		if (cb_fn) {
			cb_fn(cb_arg, -ENOMEM);
		}
		return;
	}
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->suspend_timeout_us = suspend_timeout_us;
	g_hot_prepare_active = true;

	rc = s3lvol_nvmf_pause_all(lvs_hot_prepare_paused, ctx);
	if (rc != 0) {
		lvs_hot_prepare_finish(ctx, rc);
	}
}

void
s3lvol_resume_flushers(void)
{
	struct s3lvol_lvstore *lvs;

	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		s3_bs_dev_resume_flusher(lvs->bs_dev);
	}
}

struct lvs_resume_ctx {
	spdk_lvs_op_complete cb_fn;
	void *cb_arg;
};

static void
lvs_resume_subsystems_done(void *cb_arg, int status)
{
	struct lvs_resume_ctx *ctx = cb_arg;
	spdk_lvs_op_complete cb_fn = ctx->cb_fn;
	void *user_arg = ctx->cb_arg;

	if (status != 0) {
		/* Flushers are still suspended. Leave the sticky flag set so a
		 * later prepare does not report success over a running flusher. */
		SPDK_ERRLOG("could not resume every RCOW subsystem: %s\n",
			    spdk_strerror(-status));
	} else {
		struct s3lvol_lvstore *lvs;

		TAILQ_FOREACH(lvs, &g_lvstores, link) {
			s3_bs_dev_resume_flusher(lvs->bs_dev);
		}
		g_hot_prepare_done = false;
	}
	free(ctx);

	if (cb_fn) {
		cb_fn(user_arg, status);
	}
}

int
s3lvol_resume_subsystems(spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	struct lvs_resume_ctx *ctx;
	int rc;

	/* The escape hatch for a hot prepare that succeeded but was never
	 * followed by the SIGKILL: every RCOW subsystem is paused and every
	 * flusher is held, and nothing else in the process would ever undo it.
	 * rcow_resume_flushers is not enough -- it releases uploads but leaves the
	 * namespaces paused.
	 *
	 * Clear the sticky flag so a *later* prepare can run again; under the
	 * normal no-way-back assumption the retry would otherwise just re-report
	 * success over a target that is no longer quiesced. Guarded on
	 * g_hot_prepare_active so a resume cannot open a second prepare's window --
	 * a prepare in flight is left alone rather than interleaved.
	 *
	 * That refusal is reported rather than swallowed: a caller that reads it as
	 * success would tell an operator the node had been released while it is
	 * still frozen, which is the one thing this function exists to prevent.
	 * With the prepare's own flusher holds now bounded (see
	 * S3_FLUSHER_SUSPEND_TIMEOUT_US) the refusal is transient -- it lasts only
	 * as long as a prepare that is already unwinding. */
	if (g_hot_prepare_active) {
		SPDK_WARNLOG("a hot prepare is still in flight; not resuming RCOW "
			     "subsystems under it\n");
		return -EBUSY;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		return -ENOMEM;
	}
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	/* Flushers stay suspended until every subsystem resume has succeeded.
	 * Releasing them first would leave uploads running while a failed resume
	 * keeps g_hot_prepare_done set, and the next prepare would then report
	 * the node quiesced. spdk_nvmf_subsystem_resume() is safe on a subsystem
	 * that was never paused: it only undoes a pause, and reports success
	 * otherwise. */
	rc = s3lvol_nvmf_resume_all(lvs_resume_subsystems_done, ctx);
	if (rc != 0) {
		SPDK_ERRLOG("could not resume RCOW subsystems: %s\n",
			    spdk_strerror(-rc));
		free(ctx);
		return rc;
	}

	return 0;
}

void
s3lvol_lvstore_get_stats(struct s3lvol_lvstore *lvs, struct s3_bs_dev_stats *out)
{
	if (!lvs || !lvs->bs_dev || !out) {
		return;
	}
	s3_bs_dev_get_stats(lvs->bs_dev, out);
}

/* ==========================================================================
 * lvol creation
 * ========================================================================== */

struct derive_req;

struct lvol_create_ctx {
	struct s3lvol_lvstore   *lvs;
	s3lvol_lvol_op_cb        cb_fn;
	void                    *cb_arg;
	struct derive_req       *req;
};

static void
s3lvol_lvol_create_cb(void *cb_arg, struct spdk_lvol *lvol, int lvolerrno)
{
	struct lvol_create_ctx *ctx = cb_arg;
	s3lvol_lvol_op_cb cb_fn = ctx->cb_fn;
	void *user_arg = ctx->cb_arg;
	const char *lvs_name = ctx->lvs->name;
	int rc;

	free(ctx);

	if (lvolerrno != 0) {
		SPDK_ERRLOG("Failed to create lvol: %s\n", spdk_strerror(-lvolerrno));
		if (cb_fn) {
			cb_fn(user_arg, NULL, lvolerrno);
		}
		return;
	}

	/* Register as a bdev -- this step is the whole point of the layer; nvmf
	 * only recognises names in the global bdev table. */
	rc = vbdev_s3lvol_bdev_register(lvol, lvs_name);
	if (rc != 0) {
		SPDK_ERRLOG("Failed to register bdev for lvol '%s': %d\n",
			    lvol->name, rc);
		/* Destroy the lvol on registration failure, or an inaccessible
		 * lvol would be left behind. */
		spdk_lvol_destroy(lvol, (spdk_lvol_op_complete)NULL, NULL);
		if (cb_fn) {
			cb_fn(user_arg, NULL, rc);
		}
		return;
	}

	if (cb_fn) {
		cb_fn(user_arg, lvol, 0);
	}
}

int
s3lvol_lvol_create(struct s3lvol_lvstore *lvs, const char *name,
		   uint64_t size_bytes, bool thin_provision,
		   s3lvol_lvol_op_cb cb_fn, void *cb_arg)
{
	struct lvol_create_ctx *ctx;
	int rc;

	if (!lvs || !lvs->lvs || !name || size_bytes == 0) {
		return -EINVAL;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		return -ENOMEM;
	}
	ctx->lvs    = lvs;
	ctx->cb_fn  = cb_fn;
	ctx->cb_arg = cb_arg;

	/* clear_method is UNMAP: on an S3 backend, "clear to zero" means
	 * unmap the chunk -- an unallocated region reads as zero, with no need
	 * to write zero bytes. */
	rc = spdk_lvol_create(lvs->lvs, name, size_bytes, thin_provision,
			      LVOL_CLEAR_WITH_UNMAP,
			      s3lvol_lvol_create_cb, ctx);
	if (rc != 0) {
		free(ctx);
		return rc;
	}

	return 0;
}

/* ==========================================================================
 * Snapshots and clones
 *
 * On an S3 backend neither of these **moves data**: a snapshot freezes the
 * origin blob's cluster list into a read-only blob and the origin becomes
 * CoW; a clone's new blob points straight at the parent's clusters. The
 * existing chunk objects stay referenced, and only new writes produce new
 * objects.
 *
 * === Why CoW cannot rewrite a shared chunk ===
 *
 * This was verified in the blobstore before touching it, because guessing
 * wrong silently corrupts snapshots:
 *
 *   blob_can_copy() requires `blob->bs->dev->copy != NULL` **and**
 *   `translate_lba()` to return true. We satisfy neither (copy left NULL,
 *   translate_lba always returns false; the reasons are in the
 *   s3_bs_dev_translate_lba comment), so the "move data inside the device"
 *   fast path can never be entered.
 *
 * The remaining regular path allocates a cluster_sz buffer, reads the whole
 * cluster from the back_bs_dev, then writes to
 *   `bs_cluster_to_lba(bs, ctx->new_cluster)` --
 *   **the write target is a freshly allocated cluster**, landing on a new LBA,
 *   a new chunk, a new uuid, a new S3 object. Rewriting the parent's chunk in
 *   place is impossible on this path.
 *
 * The cost is amplification: a write landing on an unallocated cluster first
 * reads a whole cluster. At 1 MiB chunks and 4 MiB clusters that is 4 GETs
 * plus 4 PUTs. Correct but not cheap; worth benchmarking on a clone before
 * discussing performance.
 *
 * === I/O on the origin volume is frozen during the snapshot ===
 *
 * `spdk_bs_create_snapshot()` freezes the origin blob's I/O internally. If an
 * S3 request is stuck and never returns at that moment, the snapshot stalls
 * with it. This is not solvable here, but it should be the first thing
 * considered when diagnosing.
 *
 * === The snapshot's chunks are in S3 before the caller is told ===
 *
 * Freezing the cluster list names device LBAs. The chunk map names the S3
 * object for each of those LBAs, and it is updated only after the PUT. A
 * snapshot that returned first would let export record the previous uuid, or
 * none. So once the read-only blob exists, its allocated clusters -- and the
 * parent chain, stopping at an external snapshot -- are flushed, and the
 * caller's callback runs only after that flush finishes. New writes to the
 * origin allocate fresh clusters and are not part of this flush.
 * ========================================================================== */

/* Completion callback for snapshot / clone.
 *
 * The only difference from create is what happens when registration fails --
 * and that difference is mandatory. A failed create deletes the lvol; that
 * must not happen here: once the snapshot exists, **the origin is already its
 * clone**, and the blobstore refuses to delete a snapshot that still has a
 * clone. Copying create's behaviour would only produce a failing cleanup plus
 * a misleading error log.
 *
 * So the snapshot is kept and the registration failure is reported honestly.
 * The data is intact; only a bdev is missing, and re-attaching the lvstore
 * registers it. */
static void derive_inflight_put(struct s3lvol_lvstore *lvs);

/* One snapshot or clone at a time per parent blob. The fields are up here
 * because the completion callback below reads them; the queue itself is
 * defined with the submit path. */
struct derive_req {
	struct s3lvol_lvstore     *lvs;
	struct spdk_lvol          *parent;
	char                       name[SPDK_LVOL_NAME_MAX];
	bool                       is_snapshot;
	uint32_t                   busy_retries;
	s3lvol_lvol_op_cb          cb_fn;
	void                      *cb_arg;
	TAILQ_ENTRY(derive_req)    link;
};

struct derive_lane {
	struct spdk_lvol          *parent;
	struct derive_req         *inflight;
	TAILQ_HEAD(, derive_req)   queue;
	bool                       kicking;
	struct spdk_poller        *busy_poller;
	TAILQ_ENTRY(derive_lane)   link;
};

static struct derive_lane *derive_lane_find(struct spdk_lvol *parent);
static void derive_busy_again(struct derive_lane *lane, struct derive_req *req);
static void derive_finish(struct derive_lane *lane, struct derive_req *req,
			  struct spdk_lvol *lvol, int status);

/* Held across the post-snapshot flush. derive_finish() runs on derive_thread,
 * which is the thread that submitted the snapshot; the flush itself runs on
 * the lvstore owner thread. */
struct snapshot_publish_ctx {
	struct derive_lane *lane;
	struct derive_req  *req;
	struct spdk_lvol   *snapshot;
	struct spdk_thread *derive_thread;
	int                 status;
};

static void snapshot_publish_finish(void *arg);

/* Whether a create_snapshot of `origin` under a name that `existing` already
 * holds can be answered with `existing` instead of -EEXIST.
 *
 * The case this is for: the first attempt did create the snapshot but its
 * caller never heard so -- publishing its chunks failed or outlasted the
 * caller's RPC timeout -- and the snapshot cannot be deleted, because the
 * origin is already its clone. Without this the retry fails on the name and
 * the snapshot is left with nobody tracking it.
 *
 * Answering with an older snapshot is only right if it holds exactly what a
 * new one would. That is what the checks establish, with no state kept about
 * earlier attempts: `existing` is the origin's direct parent, so no snapshot
 * was taken in between, and the origin owns no cluster of its own, so nothing
 * was written to it since -- in a thin clone, every acknowledged write
 * allocates a cluster before it completes. A resize since would change the
 * cluster count. Anything else keeps the old -EEXIST: the caller has to pick
 * another name rather than receive content older than it asked for. */
static bool
snapshot_retry_matches(struct spdk_lvol *origin, struct spdk_lvol *existing)
{
	struct spdk_blob_store *bs;

	if (!origin || !existing || !origin->blob || !existing->blob ||
	    origin->lvol_store != existing->lvol_store ||
	    !origin->lvol_store || !spdk_blob_is_read_only(existing->blob)) {
		return false;
	}
	bs = origin->lvol_store->blobstore;
	if (spdk_blob_get_parent_snapshot(bs, spdk_blob_get_id(origin->blob)) !=
	    spdk_blob_get_id(existing->blob)) {
		return false;
	}
	return spdk_blob_get_num_allocated_clusters(origin->blob) == 0 &&
	       spdk_blob_get_num_clusters(origin->blob) ==
	       spdk_blob_get_num_clusters(existing->blob);
}

static void
snapshot_publish_finish(void *arg)
{
	struct snapshot_publish_ctx *pub = arg;
	struct derive_lane *lane = pub->lane;
	struct derive_req *req = pub->req;
	struct spdk_lvol *snapshot = pub->snapshot;
	int status = pub->status;

	free(pub);
	if (status != 0) {
		/* Same rule as a registration failure: the origin is already this
		 * snapshot's clone, so deleting it is not possible. The callback
		 * still fails, because success would mean the chunk map names the
		 * frozen bytes. A retry under the same name finishes the job, as
		 * long as the origin has not been written since (see
		 * snapshot_retry_matches). */
		SPDK_ERRLOG("snapshot '%s' was created but its chunks could not be "
			    "published (%s). The snapshot is kept; asking for it "
			    "again under the same name publishes it\n",
			    snapshot->name, spdk_strerror(-status));
		derive_finish(lane, req, NULL, status);
		return;
	}
	derive_finish(lane, req, snapshot, 0);
}

static void
snapshot_publish_done(void *cb_arg, int status)
{
	struct snapshot_publish_ctx *pub = cb_arg;
	int rc;

	pub->status = status;
	if (!pub->derive_thread || pub->derive_thread == spdk_get_thread()) {
		snapshot_publish_finish(pub);
		return;
	}
	rc = spdk_thread_send_msg(pub->derive_thread, snapshot_publish_finish, pub);
	if (rc != 0) {
		/* Not reachable with the SPDK this builds against: send_msg
		 * abort()s on an exited thread or a full ring rather than
		 * returning. Kept so a future SPDK that does return cannot fall
		 * through into derive_finish() on the wrong thread -- the lane is
		 * only ever touched on the submit thread. */
		SPDK_ERRLOG("snapshot '%s': publish finished but the submit thread "
			    "is gone (%s)\n",
			    pub->snapshot->name, spdk_strerror(-rc));
		free(pub);
	}
}

static void
snapshot_publish_on_owner(void *arg)
{
	struct snapshot_publish_ctx *pub = arg;

	/* s3lvol_lvol_flush() refuses while a hot prepare holds the flusher.
	 * Checked here as well so a prepare that starts during the blob
	 * freeze cannot be reported as a published snapshot. */
	if (g_hot_prepare_active || g_hot_prepare_done) {
		snapshot_publish_done(pub, -EBUSY);
		return;
	}
	/* timeout_us 0 is the flusher's S3_FLUSHER_DRAIN_TIMEOUT_US (30 s), on
	 * purpose. What has to go is bounded by the overlay (max_bytes, 4 GiB at
	 * most per lvstore), so a healthy S3 finishes in seconds. The tighter
	 * bound is the caller's: cubecow gives every RPC rpc_timeout_ms (10 s by
	 * default), and a longer deadline here would only make this reply later
	 * than anyone waits for it. When either one trips, the snapshot is kept
	 * and the caller is told it failed; asking again under the same name
	 * publishes it (see snapshot_retry_matches()). A larger budget belongs
	 * with a per-call client timeout for this RPC, not here alone. */
	lvol_flush(pub->snapshot, true, 0, snapshot_publish_done, pub);
}

static void
snapshot_publish_start(struct derive_lane *lane, struct derive_req *req,
		       struct spdk_lvol *snapshot)
{
	struct snapshot_publish_ctx *pub;
	struct spdk_thread *owner;
	int rc;

	if (g_hot_prepare_active || g_hot_prepare_done) {
		SPDK_ERRLOG("snapshot '%s' was created while a hot prepare holds "
			    "the flusher; its chunks were not published\n",
			    snapshot->name);
		derive_finish(lane, req, NULL, -EBUSY);
		return;
	}

	/* The flush has to run on the lvstore's thread: the overlay and the
	 * flusher are owned there, and s3_bs_dev_flush_chunks() asserts it.
	 * SPDK sets the thread when it allocates the store, so a missing one is
	 * a bug -- reported rather than run here, where a release build would
	 * race the flusher. */
	owner = snapshot->lvol_store ? snapshot->lvol_store->thread : NULL;
	if (!owner) {
		SPDK_ERRLOG("snapshot '%s': its lvstore has no owner thread; "
			    "cannot publish its chunks\n", snapshot->name);
		derive_finish(lane, req, NULL, -ENODEV);
		return;
	}

	pub = calloc(1, sizeof(*pub));
	if (!pub) {
		derive_finish(lane, req, NULL, -ENOMEM);
		return;
	}
	pub->lane = lane;
	pub->req = req;
	pub->snapshot = snapshot;
	pub->derive_thread = spdk_get_thread();

	if (owner == pub->derive_thread) {
		snapshot_publish_on_owner(pub);
		return;
	}
	rc = spdk_thread_send_msg(owner, snapshot_publish_on_owner, pub);
	if (rc != 0) {
		free(pub);
		SPDK_ERRLOG("snapshot '%s': cannot publish its chunks on the "
			    "lvstore thread: %s\n",
			    snapshot->name, spdk_strerror(-rc));
		derive_finish(lane, req, NULL, rc);
	}
}

static void
s3lvol_lvol_derive_cb(void *cb_arg, struct spdk_lvol *lvol, int lvolerrno)
{
	struct lvol_create_ctx *ctx = cb_arg;
	struct derive_req *req = ctx->req;
	struct derive_lane *lane = req ? derive_lane_find(req->parent) : NULL;
	const char *lvs_name = ctx->lvs->name;
	struct s3lvol_lvstore *lvs = ctx->lvs;
	int rc;

	/* Blobstore holds the parent for one snapshot or clone and answers
	 * EBUSY for the next. The caller is already waiting on this callback,
	 * so the request stays queued and is retried when the lock is free. */
	if (lvolerrno == -EBUSY && req && lane) {
		free(ctx);
		derive_busy_again(lane, req);
		return;
	}

	if (lvolerrno != 0) {
		s3lvol_lvol_op_cb cb_fn = ctx->cb_fn;
		void *user_arg = ctx->cb_arg;

		free(ctx);
		SPDK_ERRLOG("Failed to create snapshot/clone: %s\n",
			    spdk_strerror(-lvolerrno));
		if (req) {
			derive_finish(lane, req, NULL, lvolerrno);
		} else if (cb_fn) {
			cb_fn(user_arg, NULL, lvolerrno);
		}
		return;
	}

	/* Say so while there is still room to act.
	 *
	 * Deriving is the only thing that lengthens a chain, so this is the one
	 * place the crossing can be caught as it happens. Past
	 * S3LVOL_DEFAULT_MAX_CHAIN_DEPTH an export of this lvol silently stops being
	 * zero-copy and duplicates the whole volume into an export that is then
	 * never reaped -- correct, expensive, and permanent. The soft threshold
	 * leaves eight snapshots' worth of warning before that.
	 *
	 * A warning and not a refusal: the snapshot is the caller's to keep, and
	 * failing an ordinary create_snapshot to avoid a cost they may be willing to
	 * pay would be the worse trade. What the message has to carry is therefore
	 * what to *do* -- deleting an intermediate snapshot shortens the chain and is
	 * pure metadata, no S3 traffic, because blobstore merges the deleted layer
	 * into its single clone.
	 *
	 * Logged after the bdev registration below would be tidier, but this runs
	 * before it deliberately: a registration failure keeps the snapshot, so the
	 * chain is longer either way and the caller should hear about it either way. */
	if (lvs) {
		uint32_t depth = s3lvol_lvol_chain_depth(lvs, lvol);

		if (depth > S3LVOL_DEFAULT_MAX_CHAIN_DEPTH) {
			SPDK_WARNLOG("lvol '%s/%s' is %u snapshot(s) deep, past the "
				     "limit of %u: exporting it can no longer name "
				     "the objects it already has and will copy the "
				     "whole volume instead, into an export nothing "
				     "reclaims. Delete an intermediate snapshot to "
				     "shorten the chain -- that is metadata only, no "
				     "S3 traffic.\n",
				     lvs_name, lvol->name, depth,
				     S3LVOL_DEFAULT_MAX_CHAIN_DEPTH);
		} else if (depth >= S3LVOL_DEFAULT_SOFT_CHAIN_DEPTH) {
			SPDK_WARNLOG("lvol '%s/%s' is %u snapshot(s) deep; at %u an "
				     "export stops being zero-copy and duplicates the "
				     "volume. Deleting an intermediate snapshot "
				     "shortens the chain and moves no data.\n",
				     lvs_name, lvol->name, depth,
				     S3LVOL_DEFAULT_MAX_CHAIN_DEPTH + 1);
		}
	}

	rc = vbdev_s3lvol_bdev_register(lvol, lvs_name);
	/* After registration. The decouple quiesce set treats a zero count as
	 * "every descendant bdev is visible", so dropping it earlier lets that
	 * set close while this bdev is still being registered. A failed
	 * registration leaves no bdev, so there is nothing further to wait for.
	 * derive_finish() drops the count and starts the next waiter. */
	free(ctx);
	if (rc != 0) {
		SPDK_ERRLOG("lvol '%s' was created but its bdev could not be "
			    "registered (%d). The data is intact -- re-attach the "
			    "lvstore to expose it.\n", lvol->name, rc);
		derive_finish(lane, req, NULL, rc);
		return;
	}

	/* Clones name clusters the parent snapshot already published. A snapshot
	 * has to publish its own frozen clusters before the caller is told it
	 * exists, so export can record those uuids without draining the lvstore. */
	if (req && req->is_snapshot) {
		snapshot_publish_start(lane, req, lvol);
		return;
	}

	derive_finish(lane, req, lvol, 0);
}

/* The lvol must belong to lvs: the caller looked up both separately, and
 * without this check a cross-lvstore combination would travel all the way to
 * the blobstore before exploding. */
static int
derive_check(struct s3lvol_lvstore *lvs, struct spdk_lvol *lvol, const char *name)
{
	if (!lvs || !lvs->lvs || !lvol || !name || name[0] == '\0') {
		return -EINVAL;
	}
	if (lvol->lvol_store != lvs->lvs) {
		SPDK_ERRLOG("lvol '%s' does not belong to lvstore '%s'\n",
			    lvol->name, lvs->name);
		return -EINVAL;
	}
	if (!lvol->blob) {
		/* During framework shutdown the lvol can remain discoverable until
		 * its store is removed even though its blob has already closed.
		 * Do not pass that half-closed object to spdk_lvol_*(), whose derive
		 * path assumes a live blob and asserts in spdk_blob_get_id(). */
		SPDK_ERRLOG("lvol '%s' is closing and cannot be derived\n",
			    lvol->name);
		return -ENODEV;
	}

	/* A decouple in flight is the case this is really about. Snapshotting an lvol
	 * halfway through one hands the esnap parent to the snapshot, and the decouple
	 * would then go on materialising and clearing the parent of a blob that no
	 * longer has it -- while the snapshot keeps reading an export everybody has
	 * stopped accounting for. blobstore's own locked_operation_in_progress does
	 * not cover this: a decouple deliberately does not hold it, so that the volume
	 * stays usable while the data is copied. */
	if (lvol->action_in_progress) {
		SPDK_ERRLOG("another operation is in progress on lvol '%s'\n",
			    lvol->name);
		return -EBUSY;
	}

	/* A queued decouple deliberately does not hold action_in_progress -- a
	 * queued volume must remain deletable -- but snapshotting it is just as
	 * destructive: the snapshot takes the external snapshot identity with it,
	 * and the queued decouple then fails its detach with "blob is not a clone
	 * of an external snapshot" after materialising the data. */
	if (s3lvol_lvol_decouple_pending(lvol)) {
		SPDK_ERRLOG("lvol '%s' is queued to be decoupled; a snapshot or "
			    "clone would take its external snapshot while the "
			    "decouple still reads through it\n", lvol->name);
		return -EBUSY;
	}
	/* Set after the last cluster is copied and before the family is quiesced.
	 * A descendant registered in that window is not in the quiesce set, and
	 * clear_external_parent then destroys the esnap channel under it. */
	if (s3lvol_lvol_import_finalizing(lvs, lvol)) {
		SPDK_ERRLOG("lvol '%s' still reads an export whose decouple is "
			    "detaching it; a snapshot or clone would miss the "
			    "quiesce\n", lvol->name);
		return -EBUSY;
	}
	return 0;
}

static struct lvol_create_ctx *
derive_ctx_alloc(struct s3lvol_lvstore *lvs, s3lvol_lvol_op_cb cb_fn, void *cb_arg)
{
	struct lvol_create_ctx *ctx = calloc(1, sizeof(*ctx));

	if (ctx) {
		ctx->lvs    = lvs;
		ctx->cb_fn  = cb_fn;
		ctx->cb_arg = cb_arg;
	}
	return ctx;
}

/* One snapshot or clone at a time per parent blob.
 *
 * Blobstore sets locked_operation_in_progress on that blob for the whole
 * metadata operation and returns -EBUSY for a second one. The two calls are
 * independent for different parents, so the queue is per parent: fifty
 * snapshots of fifty volumes still run together, and fifty snapshots of one
 * volume, or fifty clones of one snapshot, take turns. The caller's callback
 * runs when its own turn has finished. */
#define DERIVE_BUSY_RETRY_US    (10 * 1000)
#define DERIVE_BUSY_RETRY_MAX   6000

static TAILQ_HEAD(, derive_lane) g_derive_lanes =
	TAILQ_HEAD_INITIALIZER(g_derive_lanes);

static void derive_lane_kick(struct derive_lane *lane);
static void derive_issue(struct derive_lane *lane, struct derive_req *req);

static struct derive_lane *
derive_lane_find(struct spdk_lvol *parent)
{
	struct derive_lane *lane;

	TAILQ_FOREACH(lane, &g_derive_lanes, link) {
		if (lane->parent == parent) {
			return lane;
		}
	}
	return NULL;
}

static struct derive_lane *
derive_lane_ensure(struct spdk_lvol *parent)
{
	struct derive_lane *lane;

	lane = derive_lane_find(parent);
	if (lane) {
		return lane;
	}
	lane = calloc(1, sizeof(*lane));
	if (!lane) {
		return NULL;
	}
	lane->parent = parent;
	TAILQ_INIT(&lane->queue);
	TAILQ_INSERT_TAIL(&g_derive_lanes, lane, link);
	return lane;
}

static bool
s3lvol_derive_pending(const struct s3lvol_lvstore *lvs)
{
	struct derive_lane *lane;
	struct derive_req *req;

	if (!lvs) {
		return false;
	}
	TAILQ_FOREACH(lane, &g_derive_lanes, link) {
		if (lane->inflight && lane->inflight->lvs == lvs) {
			return true;
		}
		TAILQ_FOREACH(req, &lane->queue, link) {
			if (req->lvs == lvs) {
				return true;
			}
		}
	}
	return false;
}

static void
derive_lane_release(struct derive_lane *lane)
{
	if (!lane || lane->inflight || lane->busy_poller ||
	    !TAILQ_EMPTY(&lane->queue)) {
		return;
	}
	TAILQ_REMOVE(&g_derive_lanes, lane, link);
	free(lane);
}

static void
derive_finish(struct derive_lane *lane, struct derive_req *req,
	      struct spdk_lvol *lvol, int status)
{
	s3lvol_lvol_op_cb cb_fn = NULL;
	void *cb_arg = NULL;
	struct s3lvol_lvstore *lvs = NULL;

	if (!req) {
		return;
	}
	cb_fn = req->cb_fn;
	cb_arg = req->cb_arg;
	lvs = req->lvs;
	if (lane && lane->inflight == req) {
		lane->inflight = NULL;
	}
	free(req);
	if (lvs) {
		derive_inflight_put(lvs);
	}
	if (lane) {
		derive_lane_kick(lane);
	}
	if (cb_fn) {
		cb_fn(cb_arg, lvol, status);
	}
}

static void
derive_issue(struct derive_lane *lane, struct derive_req *req)
{
	struct lvol_create_ctx *ctx;

	lane->inflight = req;
	if (req->is_snapshot && (g_hot_prepare_active || g_hot_prepare_done)) {
		SPDK_ERRLOG("lvol '%s': refusing snapshot '%s' while a hot prepare "
			    "holds the flusher; nothing was created, retry once "
			    "the prepare is resumed or the upgrade completes\n",
			    req->parent->name, req->name);
		derive_finish(lane, req, NULL, -EBUSY);
		return;
	}
	/* Looked up here, at the head of the lane, rather than at submit: a
	 * retry that arrives while the first attempt is still queued or still
	 * publishing only finds the snapshot once that attempt has run. */
	if (req->is_snapshot) {
		struct spdk_lvol *existing = s3lvol_lvol_find(req->lvs, req->name);

		if (existing) {
			if (!snapshot_retry_matches(req->parent, existing)) {
				SPDK_ERRLOG("lvol '%s': a snapshot or volume named "
					    "'%s' already exists and is not an "
					    "unchanged snapshot of it\n",
					    req->parent->name, req->name);
				derive_finish(lane, req, NULL, -EEXIST);
				return;
			}
			if (!existing->bdev) {
				int rc = vbdev_s3lvol_bdev_register(existing,
								    req->lvs->name);

				if (rc != 0) {
					SPDK_ERRLOG("lvol '%s': snapshot '%s' exists "
						    "without a registered bdev and "
						    "re-registration failed (%d)\n",
						    req->parent->name, existing->name,
						    rc);
					derive_finish(lane, req, NULL, rc);
					return;
				}
			}
			SPDK_NOTICELOG("lvol '%s': snapshot '%s' already exists "
				       "and nothing was written since; publishing "
				       "it again instead of creating another\n",
				       req->parent->name, req->name);
			snapshot_publish_start(lane, req, existing);
			return;
		}
	}
	ctx = derive_ctx_alloc(req->lvs, req->cb_fn, req->cb_arg);
	if (!ctx) {
		derive_finish(lane, req, NULL, -ENOMEM);
		return;
	}
	ctx->req = req;
	if (req->is_snapshot) {
		spdk_lvol_create_snapshot(req->parent, req->name,
					  s3lvol_lvol_derive_cb, ctx);
	} else {
		spdk_lvol_create_clone(req->parent, req->name,
				       s3lvol_lvol_derive_cb, ctx);
	}
}

static int
derive_busy_poll(void *arg)
{
	struct derive_lane *lane = arg;
	struct derive_req *req = lane->inflight;

	spdk_poller_unregister(&lane->busy_poller);
	if (req) {
		derive_issue(lane, req);
	} else {
		derive_lane_kick(lane);
	}
	return SPDK_POLLER_BUSY;
}

static void
derive_busy_again(struct derive_lane *lane, struct derive_req *req)
{
	uint32_t waited_s;

	req->busy_retries++;
	if (req->busy_retries > DERIVE_BUSY_RETRY_MAX) {
		waited_s = (uint32_t)((uint64_t)DERIVE_BUSY_RETRY_MAX *
				      DERIVE_BUSY_RETRY_US / 1000000);
		SPDK_ERRLOG("lvol '%s': %s '%s' was still busy after %u s\n",
			    req->parent->name,
			    req->is_snapshot ? "snapshot" : "clone",
			    req->name, waited_s);
		derive_finish(lane, req, NULL, -EBUSY);
		return;
	}
	if (lane->busy_poller) {
		return;
	}
	lane->busy_poller = SPDK_POLLER_REGISTER(derive_busy_poll, lane,
						 DERIVE_BUSY_RETRY_US);
	if (!lane->busy_poller) {
		derive_finish(lane, req, NULL, -ENOMEM);
	}
}

static void
derive_lane_kick(struct derive_lane *lane)
{
	struct derive_req *req;

	if (!lane || lane->kicking) {
		return;
	}
	/* issue() can complete before it returns. A nested kick would free the
	 * lane, or skip the rest of the queue, while this loop still holds it. */
	lane->kicking = true;
	while (!lane->inflight && !lane->busy_poller) {
		req = TAILQ_FIRST(&lane->queue);
		if (!req) {
			break;
		}
		TAILQ_REMOVE(&lane->queue, req, link);
		derive_issue(lane, req);
	}
	lane->kicking = false;
	derive_lane_release(lane);
}

static int
derive_submit(struct s3lvol_lvstore *lvs, struct spdk_lvol *parent,
	      const char *name, bool is_snapshot,
	      s3lvol_lvol_op_cb cb_fn, void *cb_arg)
{
	struct derive_lane *lane;
	struct derive_req *req;

	if (s3lvol_lvstore_is_unloading(lvs)) {
		return -EBUSY;
	}

	req = calloc(1, sizeof(*req));
	if (!req) {
		return -ENOMEM;
	}
	req->lvs = lvs;
	req->parent = parent;
	req->is_snapshot = is_snapshot;
	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;
	spdk_strcpy_pad(req->name, name, sizeof(req->name) - 1, '\0');

	lane = derive_lane_ensure(parent);
	if (!lane) {
		free(req);
		return -ENOMEM;
	}

	/* Counted for the whole wait, not only the blobstore call. A decouple
	 * that saw zero here would detach while a snapshot was still queued,
	 * and that snapshot would miss the quiesce set. The callback drops it,
	 * including when spdk_lvol_create_* fails synchronously. */
	lvs->derive_inflight++;
	if (lane->inflight || lane->busy_poller) {
		TAILQ_INSERT_TAIL(&lane->queue, req, link);
		SPDK_NOTICELOG("lvol '%s': %s '%s' waits until the current "
			       "snapshot or clone of it finishes\n",
			       parent->name,
			       is_snapshot ? "snapshot" : "clone", name);
		return 0;
	}
	derive_issue(lane, req);
	return 0;
}

/* Everything create_snapshot needs to resume after a cancelled decouple.
 *
 * snapshot_name is copied rather than kept: the caller's string belongs to the
 * RPC request, which frees it as soon as the dispatching function returns -- and
 * with a cancellation in flight that happens long before the name is used. */
struct snapshot_after_cancel_ctx {
	struct s3lvol_lvstore *lvs;
	struct spdk_lvol      *lvol;
	char                   snapshot_name[SPDK_LVOL_NAME_MAX];
	s3lvol_lvol_op_cb      cb_fn;
	void                  *cb_arg;
};

static void
snapshot_after_cancel(void *cb_arg, int status)
{
	struct snapshot_after_cancel_ctx *c = cb_arg;
	int rc;

	/* The cancellation is what clears action_in_progress and empties the queue,
	 * so by here the volume must look untouched to derive_check. If it does not,
	 * the retry below would cancel nothing and refuse -- better to state the
	 * expectation than to loop on it. */
	assert(!s3lvol_lvol_decouple_pending(c->lvol));

	rc = s3lvol_lvol_create_snapshot(c->lvs, c->lvol, c->snapshot_name, NULL,
					 c->cb_fn, c->cb_arg);
	if (rc != 0 && c->cb_fn) {
		c->cb_fn(c->cb_arg, NULL, rc);
	}
	free(c);
}

int
s3lvol_lvol_create_snapshot(struct s3lvol_lvstore *lvs, struct spdk_lvol *lvol,
			    const char *snapshot_name,
			    bool *out_cancelled_decouple,
			    s3lvol_lvol_op_cb cb_fn, void *cb_arg)
{
	int rc;

	if (out_cancelled_decouple) {
		*out_cancelled_decouple = false;
	}

	/* Before derive_check, because a decouple in flight is exactly what it
	 * refuses -- and for the default import it always is one. Cancelling here
	 * turns "import, then snapshot" from impossible into ordinary; what it costs
	 * is that the volume keeps reading the export, which is the reference
	 * snapshot this is for. Reported through out_cancelled_decouple so the
	 * caller learns that the decouple it asked for is not going to happen. */
	if (s3lvol_lvol_decouple_pending(lvol)) {
		struct snapshot_after_cancel_ctx *c;

		c = calloc(1, sizeof(*c));
		if (!c) {
			return -ENOMEM;
		}
		c->lvs    = lvs;
		c->lvol   = lvol;
		c->cb_fn  = cb_fn;
		c->cb_arg = cb_arg;
		spdk_strcpy_pad(c->snapshot_name, snapshot_name,
				sizeof(c->snapshot_name) - 1, '\0');

		rc = s3lvol_decouple_cancel(lvol, snapshot_after_cancel, c);
		if (rc < 0) {
			free(c);
			return rc;
		}
		if (out_cancelled_decouple) {
			*out_cancelled_decouple = true;
		}
		if (rc == 1) {
			/* Accepted; snapshot_after_cancel() carries on from here. */
			return 0;
		}
		/* Cancelled synchronously (it was only queued), so fall through and
		 * take the snapshot now rather than bouncing through the callback. */
		free(c);
	}

	rc = derive_check(lvs, lvol, snapshot_name);
	if (rc != 0) {
		return rc;
	}

	/* Snapshotting a read-only blob is pointless: its content will never
	 * change again, and a clone is how to get another name. The blobstore
	 * would refuse too, but refusing here gives a reason one can
	 * articulate. */
	if (lvol->blob && spdk_blob_is_read_only(lvol->blob)) {
		SPDK_ERRLOG("lvol '%s' is already read-only (a snapshot?); "
			    "clone it instead\n", lvol->name);
		return -EPERM;
	}

	return derive_submit(lvs, lvol, snapshot_name, true, cb_fn, cb_arg);
}

static int
create_clone_common(struct s3lvol_lvstore *lvs, struct spdk_lvol *lvol,
		    const char *clone_name,
		    s3lvol_lvol_op_cb cb_fn, void *cb_arg)
{
	int rc;

	rc = derive_check(lvs, lvol, clone_name);
	if (rc != 0) {
		return rc;
	}

	/* Only snapshots can be cloned. The blobstore's
	 * spdk_bs_create_clone() also requires the parent to be read-only --
	 * otherwise clone and parent are simultaneously writable, anyone can
	 * modify a shared cluster, and neither side's data is defined any more.
	 * Blocking here is what lets the error message say why. */
	if (!lvol->blob || !spdk_blob_is_read_only(lvol->blob)) {
		SPDK_ERRLOG("lvol '%s' is not a snapshot; only a read-only lvol "
			    "can be cloned\n", lvol->name);
		return -EINVAL;
	}

	return derive_submit(lvs, lvol, clone_name, false, cb_fn, cb_arg);
}

int
s3lvol_lvol_create_clone(struct s3lvol_lvstore *lvs, struct spdk_lvol *lvol,
			 const char *clone_name,
			 s3lvol_lvol_op_cb cb_fn, void *cb_arg)
{
	return create_clone_common(lvs, lvol, clone_name, cb_fn, cb_arg);
}

static void
derive_inflight_put(struct s3lvol_lvstore *lvs)
{
	assert(lvs->derive_inflight > 0);
	/* assert() is absent from a release build. A wrapped size_t would look
	 * permanently busy to the decouple wait. */
	if (lvs->derive_inflight == 0) {
		SPDK_ERRLOG("lvstore '%s' derive count is already zero\n", lvs->name);
		return;
	}
	lvs->derive_inflight--;
}

bool
s3lvol_lvstore_derive_inflight(const struct s3lvol_lvstore *lvs)
{
	return lvs && lvs->derive_inflight != 0;
}

void
s3lvol_lvstore_import_clone_begin(struct s3lvol_lvstore *lvs)
{
	lvs->import_clone_inflight++;
}

void
s3lvol_lvstore_import_clone_end(struct s3lvol_lvstore *lvs)
{
	assert(lvs->import_clone_inflight > 0);
	if (lvs->import_clone_inflight == 0) {
		SPDK_ERRLOG("lvstore '%s' import-clone count is already zero\n",
			    lvs->name);
		return;
	}
	lvs->import_clone_inflight--;
}

bool
s3lvol_lvstore_import_clone_inflight(const struct s3lvol_lvstore *lvs)
{
	return lvs && lvs->import_clone_inflight != 0;
}

/* ==========================================================================
 * lvol deletion
 * ========================================================================== */

static void destroy_mark_pending(struct spdk_lvol *lvol,
				 enum s3lvol_pending_reason reason);

struct lvol_destroy_op {
	struct s3lvol_lvstore *owner;
	struct spdk_uuid       uuid;
};

struct lvol_destroy_waiter {
	struct s3lvol_lvstore *owner;
	char                   name[SPDK_LVOL_NAME_MAX];
	struct spdk_uuid       uuid;
	bool                   release_chain;
	spdk_lvol_op_complete  cb_fn;
	void                  *cb_arg;
	TAILQ_ENTRY(lvol_destroy_waiter) link;
};

static void lvol_destroy_queue_kick(struct s3lvol_lvstore *owner);

struct lvol_destroy_ctx {
	struct spdk_lvol        *lvol;
	struct lvol_destroy_op  *op;

	/* Where to look afterwards, and for what. All three are read *before* the
	 * blob goes away: once the destroy succeeds there is no lvol left to ask
	 * its name or what it used to read through to, and the registry entry that
	 * has to be dropped is keyed by exactly that. */
	struct s3lvol_lvstore   *owner;
	char                     name[SPDK_LVOL_NAME_MAX];
	char                     esnap_uuid[SPDK_UUID_STRING_LEN];

	/* The pending-delete mark is keyed by these, and both are unreadable by
	 * the time the completion runs -- the lvol is freed on success. Copied
	 * here so the callback can clear (or record) the right mark. */
	struct spdk_uuid         lvs_uuid;
	struct spdk_uuid         lvol_uuid;

	/* Cluster counts read before the destroy: the blob must still be open
	 * to read them, and is gone by the time the success callback runs, so
	 * the reclaimed counts can only be reported from there. */
	uint64_t                 allocated_clusters;
	uint64_t                 total_clusters;
	bool                     have_cluster_counts;
	bool                     is_snapshot;
	bool                     release_chain;

	spdk_lvol_op_complete    cb_fn;
	void                    *cb_arg;
};

static void
lvol_destroy_op_release(struct lvol_destroy_op *op)
{
	if (!op) {
		return;
	}
	assert(op->owner != NULL);
	assert(op->owner->destroy_op == op);
	op->owner->destroy_op = NULL;
	free(op);
}

static void
lvol_destroy_op_release_and_kick(struct lvol_destroy_op *op)
{
	struct s3lvol_lvstore *owner;

	if (!op) {
		return;
	}
	owner = op->owner;
	lvol_destroy_op_release(op);
	lvol_destroy_queue_kick(owner);
}

static int
lvol_destroy_op_acquire(struct spdk_lvol *lvol,
			 struct lvol_destroy_op **out, bool from_queue)
{
	struct s3lvol_lvstore *owner;
	struct lvol_destroy_op *op;

	*out = NULL;
	owner = lvol && lvol->lvol_store
		? s3lvol_lvstore_find_by_lvs(lvol->lvol_store) : NULL;
	if (!owner) {
		return 0;
	}
	if (s3lvol_lvstore_is_unloading(owner) || owner->destroy_completing ||
	    (owner->destroy_kicking && !from_queue)) {
		return -EBUSY;
	}
	if (owner->destroy_op) {
		if (lvol->blob && spdk_blob_is_read_only(lvol->blob)) {
			destroy_mark_pending(lvol, S3LVOL_PENDING_DESTROY_BUSY);
		}
		return -EBUSY;
	}
	op = calloc(1, sizeof(*op));
	if (!op) {
		return -ENOMEM;
	}
	op->owner = owner;
	spdk_uuid_copy(&op->uuid, &lvol->uuid);
	owner->destroy_op = op;
	*out = op;
	return 0;
}

/* Record the "a delete was asked for and refused" mark.
 *
 * Called only from the refusals in s3lvol_lvol_destroy() that clear on their own
 * -- an export pin (published or in flight), more than one clone, a running
 * decouple -- which is what makes the mark useful: the blocker goes away without
 * the caller doing anything, and --retry-pending comes back to finish the delete.
 * Keyed by uuid, so it cannot survive into a same-named object.
 *
 * Deliberately does not test snapshot-ness first. It cannot be answered reliably
 * with the blob closed, and these refusals fire before any blob check: an export
 * pin or a queued decouple is reported for a deactivated volume just the same.
 * spdk_blob_is_read_only() needs the blob open, and spdk_blob_get_clones() only
 * finds blobs that something still references as a parent -- after a re-attach a
 * snapshot whose last clone was deleted has no entry at all
 * (bs_blob_list_add() at blobstore.c:3780 rebuilds the registry from each blob's
 * parent_id), so it would answer "not a snapshot" for exactly the case the mark
 * is for.
 *
 * The asymmetry decides it: marking something that is not a snapshot costs one
 * retried delete the caller did ask for, while not marking loses the request
 * entirely. Only the three blockers above reach here anyway -- an ordinary
 * volume's "deactivate it first" refusal is answered in the RPC layer and never
 * gets this far. */
static void
destroy_mark_pending(struct spdk_lvol *lvol, enum s3lvol_pending_reason reason)
{
	struct s3lvol_lvstore *owner;

	if (!lvol || !lvol->lvol_store) {
		return;
	}
	owner = s3lvol_lvstore_find_by_lvs(lvol->lvol_store);
	s3lvol_snapshot_pending_set(&lvol->lvol_store->uuid, &lvol->uuid,
				    owner ? s3lvol_lvstore_get_name(owner) : NULL,
				    lvol->name, reason);
}

/* Deleting the last volume that read an export is what ends this node's
 * dependency on it. The imports registry has to hear about that here, while the
 * lvstore is still loaded -- see s3lvol_imports_recheck(). */
static void
s3lvol_lvol_destroyed(void *cb_arg, int lvolerrno)
{
	struct lvol_destroy_ctx *ctx = cb_arg;
	struct s3lvol_lvstore *owner = ctx->owner;
	struct lvol_destroy_op *op = ctx->op;

	/* Keep callbacks inside a completion guard. They may issue another delete
	 * or unload synchronously; the former is queued and the latter is refused
	 * until this completion has stopped using the lvstore. */
	if (owner) {
		owner->destroy_completing = true;
	}

	if (lvolerrno == 0) {
		/* A delete that finally went through clears any pending mark. */
		s3lvol_snapshot_pending_clear(&ctx->lvs_uuid, &ctx->lvol_uuid);
		/* The one line a search can find for a successful delete. Nothing else
		 * prints it: the unregister is silent on success, the object deletes
		 * that follow are fire-and-forget and log only their failures, and the
		 * RPC answer travels to the caller, not the log. So "did the delete
		 * actually go through" was previously answerable only by asking again
		 * or counting objects; a production post-mortem needs better. The
		 * reclaimed cluster counts are printed here, not before the delete,
		 * so the claim only ever accompanies an actual success. */
		if (ctx->have_cluster_counts) {
			SPDK_NOTICELOG("Deleted lvol '%s/%s', reclaimed %" PRIu64
				       " of %" PRIu64 " clusters\n",
				       ctx->owner ? s3lvol_lvstore_get_name(ctx->owner) : "(null)",
				       ctx->name,
				       ctx->allocated_clusters, ctx->total_clusters);
		} else {
			SPDK_NOTICELOG("Deleted lvol '%s/%s'\n",
				       ctx->owner ? s3lvol_lvstore_get_name(ctx->owner) : "(null)",
				       ctx->name);
		}

		if (ctx->esnap_uuid[0] != '\0') {
			/* Wait for an unused hidden template to finish reaping
			 * before completing the caller's delete: reaping acquires
			 * the lvstore destroy reservation, and answering earlier
			 * would make the caller's next delete or unload race it. */
			lvol_destroy_op_release(ctx->op);
			ctx->op = NULL;
			s3lvol_import_template_reap_if_unused(ctx->owner,
							      ctx->esnap_uuid,
							      ctx->cb_fn,
							      ctx->cb_arg);
			free(ctx);
			if (owner) {
				owner->destroy_completing = false;
				lvol_destroy_queue_kick(owner);
			}
			return;
		}
	} else {
		if (ctx->release_chain && ctx->lvol) {
			ctx->lvol->action_in_progress = false;
			s3lvol_decouple_kick_queue();
		}
		/* The refusal paths in s3lvol_lvol_destroy() log before returning, but
		 * an asynchronous failure -- the unregister, or spdk_lvol_destroy --
		 * lands here instead and would otherwise be silent. A blocked
		 * snapshot delete records the intent so --ls can show it.
		 *
		 * Recorded as FAILED rather than as one of the reference blockers:
		 * the pre-checks all passed, so whatever stopped this is not a
		 * reference count and would stop it again. The poller leaves such
		 * an entry alone and an explicit retry is needed. */
		if (ctx->is_snapshot) {
			s3lvol_snapshot_pending_set(&ctx->lvs_uuid,
						    &ctx->lvol_uuid,
						    ctx->owner
						    ? s3lvol_lvstore_get_name(ctx->owner)
						    : NULL,
						    ctx->name,
						    S3LVOL_PENDING_FAILED);
		}
		SPDK_ERRLOG("Failed to delete lvol '%s/%s': %s\n",
			    ctx->owner ? s3lvol_lvstore_get_name(ctx->owner) : "(null)",
			    ctx->name, spdk_strerror(-lvolerrno));
	}

	if (ctx->cb_fn) {
		ctx->cb_fn(ctx->cb_arg, lvolerrno);
	}
	free(ctx);
	if (owner) {
		lvol_destroy_op_release(op);
		owner->destroy_completing = false;
		lvol_destroy_queue_kick(owner);
	}
}

static void
s3lvol_lvol_bdev_unregistered(void *cb_arg, int bdeverrno)
{
	struct lvol_destroy_ctx *ctx = cb_arg;

	if (bdeverrno != 0) {
		if (ctx->release_chain && ctx->lvol) {
			ctx->lvol->action_in_progress = false;
			s3lvol_decouple_kick_queue();
		}
		if (ctx->is_snapshot) {
			s3lvol_snapshot_pending_set(&ctx->lvs_uuid, &ctx->lvol_uuid,
						    ctx->owner
						    ? s3lvol_lvstore_get_name(ctx->owner)
						    : NULL,
						    ctx->name,
						    S3LVOL_PENDING_FAILED);
		}
		SPDK_ERRLOG("Failed to unregister bdev: %d\n", bdeverrno);
		if (ctx->cb_fn) {
			ctx->cb_fn(ctx->cb_arg, bdeverrno);
		}
		lvol_destroy_op_release_and_kick(ctx->op);
		free(ctx);
		return;
	}

	/* The bdev is unregistered; the lvol can be deleted now. */
	spdk_lvol_destroy(ctx->lvol, s3lvol_lvol_destroyed, ctx);
}

struct snapshot_export_release_ctx {
	struct spdk_lvol      *lvol;
	struct lvol_destroy_op *op;
	spdk_lvol_op_complete  cb_fn;
	void                  *cb_arg;
};

static int
snapshot_destroy_check_clones(struct spdk_lvol *lvol)
{
	struct spdk_blob_store *bs;
	struct spdk_lvol *clone_lvol;
	spdk_blob_id clone_id = SPDK_BLOBID_INVALID;
	size_t clone_count = 1;
	int rc;

	if (!lvol->blob) {
		return 0;
	}
	bs = lvol->lvol_store->blobstore;
	rc = spdk_blob_get_clones(bs, lvol->blob_id, &clone_id, &clone_count);
	if (rc != 0 && rc != -ENOMEM) {
		SPDK_ERRLOG("cannot tell how many clones snapshot '%s' has (%s); "
			    "refusing to delete it\n", lvol->name,
			    spdk_strerror(-rc));
		return -EBUSY;
	}
	if (rc == 0 && clone_count == 1) {
		TAILQ_FOREACH(clone_lvol, &lvol->lvol_store->lvols, link) {
			if (clone_lvol->blob_id == clone_id) {
				break;
			}
		}
		if (!clone_lvol || !clone_lvol->blob) {
			SPDK_ERRLOG("snapshot '%s' has clone blob %" PRIu64
				    " but that clone is not open; refusing to "
				    "destroy against an incomplete lvol topology\n",
				    lvol->name, clone_id);
			destroy_mark_pending(lvol,
					     S3LVOL_PENDING_DESTROY_BUSY);
			return -EBUSY;
		}
	}
	if (clone_count > 1) {
		SPDK_ERRLOG("lvol '%s' is a snapshot with %zu clones; blobstore can "
			    "only merge a snapshot into a single clone\n",
			    lvol->name, clone_count);
		destroy_mark_pending(lvol, S3LVOL_PENDING_CLONE_COUNT);
		return -EBUSY;
	}
	return 0;
}

static int s3lvol_lvol_destroy_impl(struct spdk_lvol *lvol,
				    spdk_lvol_op_complete cb_fn, void *cb_arg,
				    bool release_chain,
				    struct lvol_destroy_op *op);

static void
snapshot_export_released(void *cb_arg, int status)
{
	struct snapshot_export_release_ctx *ctx = cb_arg;
	spdk_lvol_op_complete cb_fn = ctx->cb_fn;
	void *op_arg = ctx->cb_arg;
	struct spdk_lvol *lvol = ctx->lvol;
	int rc;

	if (status != 0) {
		lvol->action_in_progress = false;
		s3lvol_decouple_kick_queue();
		destroy_mark_pending(lvol, S3LVOL_PENDING_FAILED);
		if (cb_fn) {
			cb_fn(op_arg, status);
		}
		lvol_destroy_op_release_and_kick(ctx->op);
		free(ctx);
		return;
	}

	/* There may be several exports of one snapshot. Re-entering releases the
	 * next one; once none remain it follows the ordinary destroy path. */
	struct lvol_destroy_op *op = ctx->op;

	free(ctx);
	rc = s3lvol_lvol_destroy_impl(lvol, cb_fn, op_arg, true, op);
	if (rc != 0) {
		lvol->action_in_progress = false;
		s3lvol_decouple_kick_queue();
		if (cb_fn) {
			cb_fn(op_arg, rc);
		}
		lvol_destroy_op_release_and_kick(op);
	}
}

static int
s3lvol_lvol_destroy_impl(struct spdk_lvol *lvol,
			 spdk_lvol_op_complete cb_fn, void *cb_arg,
			 bool release_chain, struct lvol_destroy_op *op)
{
	struct s3lvol_lvstore *owner;
	struct s3lvol_export *pin;
	int rc;

	if (!lvol) {
		return -EINVAL;
	}
	if (!release_chain && s3lvol_lvol_is_import_template(lvol)) {
		SPDK_ERRLOG("lvol '%s' is an import template; it is removed when "
			    "its last clone goes away\n", lvol->name);
		return -EPERM;
	}

	/* A snapshot another machine is reading through must not go away. Deleting it
	 * would release its clusters, and the objects behind them would then be
	 * deleted by an overwrite or by GC -- leaving an importer reading holes that
	 * are not holes, and unable to open its clone at all after a restart.
	 *
	 * A live lease therefore defers this explicit delete. Once no reader remains,
	 * the path below releases every export before destroying the snapshot; export
	 * lifetime never ends merely because wall-clock time passed. */
	owner = lvol ? s3lvol_lvstore_find_by_lvs(lvol->lvol_store) : NULL;

	/* An export that has not published its manifest yet is not in the registry,
	 * so the pin check below cannot see it -- and it is holding a bare
	 * spdk_lvol pointer it dereferences after the drain completes.
	 *
	 * That window existed while rcow_export_snapshot answered only on
	 * completion, but the caller was blocked on the reply and had no chance to
	 * act on it. Now that the uuid comes back immediately, the caller is
	 * explicitly free to do other things while the export runs, so the window
	 * has to be closed here rather than merely reported by
	 * rcow_get_snapshot_status. */
	if (owner && s3lvol_export_inflight_pinning(owner, lvol->name)) {
		SPDK_ERRLOG("lvol '%s' is being exported right now; wait for "
			    "rcow_get_snapshot_status to stop reporting INPROGRESS "
			    "before deleting it\n", lvol->name);
		destroy_mark_pending(lvol, S3LVOL_PENDING_EXPORT_INFLIGHT);
		return -EBUSY;
	}

	pin = owner ? s3lvol_export_pinning(owner, lvol->name) : NULL;
	if (pin) {
		struct s3lvol_export_entry info;

		s3lvol_export_get(pin, &info);
		SPDK_ERRLOG("lvol '%s' is the snapshot behind export %s, which another "
			    "node may still be reading through; delete is deferred "
			    "until its lease is no longer live\n",
			    lvol->name, info.export_uuid);
		destroy_mark_pending(lvol, S3LVOL_PENDING_EXPORT);
		return -EBUSY;
	}

	/* Do not mistake another operation's action flag for the release chain's
	 * own serialization. Only a continuation may bypass it. */
	if (lvol->action_in_progress && !release_chain) {
		SPDK_ERRLOG("another operation is in progress on lvol '%s'; it cannot "
			    "be deleted yet\n", lvol->name);
		destroy_mark_pending(lvol, S3LVOL_PENDING_DECOUPLE);
		return -EBUSY;
	}
	/* action_in_progress covers only the volume being decoupled. The quiesce
	 * set also names every other reader of that export, and it is walked
	 * across reactor turns. A delete admitted here would unregister one of
	 * those bdevs while the walk still has to quiesce it. A release-chain
	 * continuation already passed this check and has revoked an export, so
	 * it must finish; the quiesce walk re-resolves by name and will not
	 * touch a bdev that continuation has already freed. */
	if (!release_chain && owner &&
	    s3lvol_lvol_import_finalizing(owner, lvol)) {
		SPDK_ERRLOG("lvol '%s' still reads an export whose decouple is "
			    "detaching it; it cannot be deleted until that "
			    "finishes\n", lvol->name);
		destroy_mark_pending(lvol, S3LVOL_PENDING_DECOUPLE);
		return -EBUSY;
	}
	rc = snapshot_destroy_check_clones(lvol);
	if (rc != 0) {
		return rc;
	}

	/* An explicit snapshot delete also revokes every export of that snapshot.
	 * The release is deliberately internal: callers own snapshot lifetime, not
	 * the ref-export/lease/esnap dependency graph below it.
	 *
	 * A live remote lease was refused above. A same-process esnap reader is
	 * checked by s3lvol_export_release(); if its background decouple has not
	 * finished yet, record the delete and let the pending poller retry. */
	if (owner) {
		struct s3lvol_export *exp =
			s3lvol_export_first_ref_for_snapshot(owner, lvol->name);

		if (exp) {
			struct snapshot_export_release_ctx *release_ctx;
			struct s3lvol_export_entry info;
			int rc;

			s3lvol_export_get(exp, &info);
			release_ctx = calloc(1, sizeof(*release_ctx));
			if (!release_ctx) {
				return -ENOMEM;
			}
			release_ctx->lvol = lvol;
			release_ctx->op = op;
			release_ctx->cb_fn = cb_fn;
			release_ctx->cb_arg = cb_arg;

			/* Hold action_in_progress across the entire release chain and
			 * final unregister. The delete-specific release entry point knows
			 * that this flag belongs to its own operation. Drop a queued
			 * decouple now: it does not hold the flag, and the drain would
			 * otherwise start it during the S3 round-trips below. */
			lvol->action_in_progress = true;
			s3lvol_decouple_dequeue_lvol(lvol);
			rc = s3lvol_export_release_for_delete(
				owner, info.export_uuid, snapshot_export_released,
				release_ctx);
			if (rc != 0) {
				lvol->action_in_progress = false;
				s3lvol_decouple_kick_queue();
				free(release_ctx);
				if (rc == -EBUSY) {
					destroy_mark_pending(lvol,
							 S3LVOL_PENDING_EXPORT);
				}
				return rc;
			}

			return 0;
		}
	}

	struct lvol_destroy_ctx *ctx;

	/* A snapshot with *more than one* clone cannot be deleted, and that has to be
	 * established here rather than left to blobstore.
	 *
	 * The order further down is: unregister the bdev, and destroy the lvol from
	 * the unregister's callback. blobstore's own refusal therefore arrives after
	 * the bdev is already gone and the lvol already closed, with no way back --
	 * the delete reports failure, and what it leaves behind is a snapshot that
	 * cannot be activated any more, in an lvstore that can no longer be unloaded
	 * at all, because spdk_lvol_close() on an already-closed lvol answers -EINVAL
	 * and lvs_unload_close_lvols() treats that as "not every lvol could be
	 * closed".
	 *
	 * A failed delete has to leave the volume exactly as it was. Checking first
	 * is what does that; rolling the unregister back afterwards would mean
	 * re-registering a bdev whose consumers have already been told it is gone.
	 * This mirrors the export pin check above, which refuses before touching
	 * anything for the same reason.
	 *
	 * The threshold is > 1, not > 0, and that distinction was originally wrong
	 * here. bs_is_blob_deletable() (blobstore.c:8714) refuses unconditionally
	 * only above one clone; at exactly one it sets *update_clone and *merges* the
	 * snapshot into that clone, and spdk_lvol_destroy() cooperates by looking the
	 * clone's lvol up beforehand so it can be fixed up afterwards. Refusing at
	 * one clone therefore rejected something the layers below implement, and
	 * since every snapshot of a live volume has exactly one clone, it made
	 * snapshots undeletable until the volume itself was deleted -- turning a
	 * chain of N snapshots into something that could only be dismantled from the
	 * leaf end. That was a regression, not a safety property.
	 *
	 * Everything else bs_is_blob_deletable() can refuse depends on open_ref,
	 * which is not knowable from here and which the normal path handles by
	 * closing the lvol first. Only the unconditional case is worth pre-empting.
	 *
	 * Querying with ids == NULL asks for the count alone: blobstore then always
	 * takes its -ENOMEM branch after filling *count in, and answers 0 with
	 * count == 0 when the blob is not a snapshot at all. So no separate
	 * spdk_blob_is_snapshot() test is needed. lvol->blob_id rather than
	 * spdk_blob_get_id(lvol->blob), because blob_id stays valid even once the
	 * blob is closed -- which is what upstream does at lvol.c:1584. */
	/* snapshot_destroy_check_clones() runs before any export is released, so a
	 * synchronous clone-count refusal leaves every manifest intact. Once the
	 * release chain has started there is no rollback: an asynchronous blob
	 * failure leaves the snapshot without the export that was already revoked. */

	/* Past the check above, so this volume is not materialising anything -- but it
	 * may be *waiting* to. A queued decouple deliberately does not hold
	 * action_in_progress, since it can sit behind a run that takes minutes, so the
	 * delete is allowed and the queue entry has to go instead. Done here rather
	 * than in the completion path because the queue holds this lvol pointer, and
	 * by then it is freed. */
	s3lvol_decouple_dequeue_lvol(lvol);

	/* Section 12.0.4 constraint 1 requires -EBUSY while the bdev is still
	 * claimed, and never a forced removal.
	 *
	 * But SPDK has no public interface to query claim state (enum
	 * spdk_bdev_claim_type lives only in bdev_module.h, with no getter), and
	 * the upstream vbdev_lvol simply calls spdk_bdev_unregister
	 * (vbdev_lvol.c:686).
	 *
	 * Today we rely on the bdev layer's own protection:
	 * spdk_bdev_unregister() waits for every open descriptor to close before
	 * actually destructing, so an unreleased claim never silently loses
	 * data. Giving an explicit -EBUSY plus a "please
	 * nvmf_subsystem_remove_ns" hint at the RPC layer would require keeping
	 * our own record of namespace attachments -- deferred to the RPC-layer
	 * implementation.
	 */
	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		return -ENOMEM;
	}
	ctx->lvol   = lvol;
	ctx->op     = op;
	ctx->owner  = owner;
	ctx->cb_fn  = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->release_chain = release_chain;

	/* Copied now: the destroy frees the lvol and its name with it. */
	snprintf(ctx->name, sizeof(ctx->name), "%s", lvol->name);

	/* Snapshot (read-only blob) deletions carry the pending-delete mark when
	 * they cannot complete; recorded here because the blob is gone by the
	 * time the completion callback runs. */
	ctx->is_snapshot = lvol->blob != NULL && spdk_blob_is_read_only(lvol->blob);

	/* The mark's key, for the same reason: on success the lvol is freed, so
	 * the completion cannot read either uuid off it any more. */
	if (lvol->lvol_store) {
		spdk_uuid_copy(&ctx->lvs_uuid, &lvol->lvol_store->uuid);
	}
	spdk_uuid_copy(&ctx->lvol_uuid, &lvol->uuid);

	/* Recorded now, for the same reason the owner is: after the destroy the
	 * parent chain is gone. A clone reaches the export through its snapshot,
	 * so the uuid has to come from that chain rather than only this blob.
	 *
	 * After decouple the hidden template is local, so the esnap walk is
	 * empty and the public delete path cannot name the template. The export
	 * uuid is still the suffix of its name, which is what reap matches. */
	(void)s3lvol_lvol_import_uuid(lvol, ctx->esnap_uuid,
				     sizeof(ctx->esnap_uuid));
	if (ctx->esnap_uuid[0] == '\0') {
		(void)s3lvol_lvol_template_export_uuid(lvol, ctx->esnap_uuid,
						       sizeof(ctx->esnap_uuid));
	}

	/* Capture the cluster counts before the destroy: the blob must still be
	 * open to read them, and is gone by the time s3lvol_lvol_destroyed()
	 * runs. Printing them from the success callback (rather than here) keeps
	 * "reclaimed" honest when an asynchronous destroy fails. */
	if (lvol->blob != NULL) {
		ctx->allocated_clusters =
			spdk_blob_get_num_allocated_clusters(lvol->blob);
		ctx->total_clusters =
			spdk_blob_get_num_clusters(lvol->blob);
		ctx->have_cluster_counts = true;
	}

	if (lvol->bdev) {
		vbdev_s3lvol_bdev_unregister(lvol, s3lvol_lvol_bdev_unregistered, ctx);
		return 0;
	}

	spdk_lvol_destroy(lvol, s3lvol_lvol_destroyed, ctx);
	return 0;
}

static int
lvol_destroy_enqueue(struct spdk_lvol *lvol, bool release_chain,
		     spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct s3lvol_lvstore *owner;
	struct lvol_destroy_waiter *w;

	if (!lvol || !lvol->lvol_store || !cb_fn) {
		return -EBUSY;
	}
	owner = s3lvol_lvstore_find_by_lvs(lvol->lvol_store);
	if (!owner || s3lvol_lvstore_is_unloading(owner)) {
		return -EBUSY;
	}
	if (owner->destroy_op &&
	    spdk_uuid_compare(&owner->destroy_op->uuid, &lvol->uuid) == 0) {
		return -EBUSY;
	}
	TAILQ_FOREACH(w, &owner->destroy_queue, link) {
		if (spdk_uuid_compare(&w->uuid, &lvol->uuid) == 0) {
			return -EBUSY;
		}
	}
	w = calloc(1, sizeof(*w));
	if (!w) {
		return -ENOMEM;
	}
	w->owner = owner;
	snprintf(w->name, sizeof(w->name), "%s", lvol->name);
	spdk_uuid_copy(&w->uuid, &lvol->uuid);
	w->release_chain = release_chain;
	w->cb_fn = cb_fn;
	w->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&owner->destroy_queue, w, link);
	return 0;
}

static void
lvol_destroy_queue_kick(struct s3lvol_lvstore *owner)
{
	struct lvol_destroy_waiter *w;
	struct spdk_lvol *lvol;
	struct lvol_destroy_op *op;
	int rc;

	if (!owner || owner->destroy_kicking) {
		return;
	}
	owner->destroy_kicking = true;
	while (!owner->destroy_op &&
	       (w = TAILQ_FIRST(&owner->destroy_queue)) != NULL) {
		TAILQ_REMOVE(&owner->destroy_queue, w, link);
		lvol = s3lvol_lvol_find(owner, w->name);
		if (!lvol || spdk_uuid_compare(&lvol->uuid, &w->uuid) != 0) {
			w->cb_fn(w->cb_arg, -ENOENT);
			free(w);
			continue;
		}
		rc = lvol_destroy_op_acquire(lvol, &op, true);
		if (rc != 0) {
			w->cb_fn(w->cb_arg, rc);
			free(w);
			continue;
		}
		rc = s3lvol_lvol_destroy_impl(lvol, w->cb_fn, w->cb_arg,
					      w->release_chain, op);
		if (rc != 0) {
			lvol_destroy_op_release_and_kick(op);
			w->cb_fn(w->cb_arg, rc);
		}
		free(w);
	}
	owner->destroy_kicking = false;
}

int
s3lvol_lvol_destroy(struct spdk_lvol *lvol,
		    spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct lvol_destroy_op *op;
	int rc;

	if (!lvol) {
		return -EINVAL;
	}
	if (s3lvol_lvol_is_import_template(lvol)) {
		SPDK_ERRLOG("lvol '%s' is an import template; it is removed when "
			    "its last clone goes away\n", lvol->name);
		return -EPERM;
	}
	rc = lvol_destroy_op_acquire(lvol, &op, false);
	if (rc == -EBUSY && lvol->blob && !spdk_blob_is_read_only(lvol->blob)) {
		return lvol_destroy_enqueue(lvol, false, cb_fn, cb_arg);
	}
	if (rc != 0) {
		return rc;
	}
	rc = s3lvol_lvol_destroy_impl(lvol, cb_fn, cb_arg, false, op);
	if (rc != 0) {
		lvol_destroy_op_release_and_kick(op);
	}
	return rc;
}

int
s3lvol_lvol_destroy_locked(struct spdk_lvol *lvol,
			   spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct lvol_destroy_op *op;
	int rc;

	if (!lvol) {
		return -EINVAL;
	}
	rc = lvol_destroy_op_acquire(lvol, &op, false);
	if (rc == -EBUSY) {
		return lvol_destroy_enqueue(lvol, true, cb_fn, cb_arg);
	}
	if (rc != 0) {
		return rc;
	}
	rc = s3lvol_lvol_destroy_impl(lvol, cb_fn, cb_arg, true, op);
	if (rc != 0) {
		lvol_destroy_op_release_and_kick(op);
	}
	return rc;
}

/* ==========================================================================
 * lvol lookup
 * ========================================================================== */

struct spdk_lvol *
s3lvol_lvol_find(struct s3lvol_lvstore *lvs, const char *name)
{
	struct spdk_lvol *lvol;

	if (!lvs || !lvs->lvs || !name) {
		return NULL;
	}

	/* The blobstore's lvols list holds **every opened** lvol, snapshots and
	 * clones included (they differ from ordinary volumes only in the blob's
	 * read-only bit and parent/child relationships). So this single lookup
	 * serves resize / delete / snapshot / clone alike; no separate tables
	 * needed. */
	TAILQ_FOREACH(lvol, &lvs->lvs->lvols, link) {
		if (strcmp(lvol->name, name) == 0) {
			return lvol;
		}
	}

	return NULL;
}

struct spdk_lvol *
s3lvol_lvol_find_any(const char *name)
{
	struct s3lvol_lvstore *lvs;
	struct spdk_lvol *found = NULL;

	if (!name) {
		return NULL;
	}

	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		struct spdk_lvol *lvol = s3lvol_lvol_find(lvs, name);

		if (lvol) {
			if (found) {
				return NULL; /* ambiguous */
			}
			found = lvol;
		}
	}
	return found;
}

struct s3lvol_lvstore *
s3lvol_lvstore_of_lvol(struct spdk_lvol *lvol)
{
	struct s3lvol_lvstore *lvs;

	if (!lvol || !lvol->lvol_store) {
		return NULL;
	}

	TAILQ_FOREACH(lvs, &g_lvstores, link) {
		if (lvs->lvs == lvol->lvol_store) {
			return lvs;
		}
	}
	return NULL;
}

/* ==========================================================================
 * lvol resize
 *
 * **Only growth is supported.** Shrinking is doable at the blobstore layer,
 * but is actively refused here:
 *
 *   1. It irreversibly loses data, and an RPC is a too-easy entry point for a
 *      mistyped argument;
 *   2. whether the chunks past the new boundary should have their S3 objects
 *      deleted depends on whether the blobstore passes unmap down to the
 *      bs_dev when releasing clusters (lvols are created with
 *      LVOL_CLEAR_WITH_UNMAP here, which suggests it does), but that chain is
 *      **unverified**. Guessing wrong orphans the objects. Nothing scans the
 *      prefix to reclaim them, so they are paid for forever.
 *
 *      A scan that did exist would not be "delete every data object absent
 *      from the chunk map". The live set is all four of these:
 *
 *        1. everything under <lvs>/meta/ -- super block, checkpoint, owner,
 *           imports.json, exports.json
 *        2. the unreclaimed segments under <lvs>/wal/
 *        3. <lvs>/data/<uuid> present in the chunk map
 *        4. when <lvs>/exports/<uuid>.json exists:
 *             a. dense layout: everything under <lvs>/exports/<uuid>/
 *             b. ref layout: every <lvs>/data/<uuid> that manifest names,
 *                even after that uuid has left the chunk map
 *
 *      4b is the case intuition misses. A ref manifest names this lvstore's
 *      objects, not copies of them. Deleting the exported snapshot merges its
 *      clusters into the remaining clone; once that clone overwrites them,
 *      create-once issues a new uuid and the old one leaves the chunk map,
 *      while an importer still holds the old manifest text. The imports
 *      registry caches that text and loads it on attach without re-GETting.
 *      Deleting those objects by rule 3 alone makes the importer read zeroes,
 *      and only a checksum can catch it.
 *
 *      Copying the objects into the export and rewriting the manifest into
 *      dense form does not fix that. The importer cached the ref manifest,
 *      and the export read path treats a parsed manifest as immutable, so the
 *      rewrite would still point it at objects about to be deleted. Rule 4b
 *      needs no copy and no refresh: a manifest that is still there keeps the
 *      objects it names alive. The dense layout stays for cross-bucket and
 *      cross-region exports, where the importer cannot read this bucket.
 *
 *      The scan also has no paged prefix list to start from. An explicit
 *      snapshot delete releases that snapshot's ref exports internally once
 *      no live lease remains, so a successful delete removes the manifest
 *      before those objects can become orphans. Rule 4b remains the rule for
 *      a crash or an incomplete state in which a live ref manifest outlived
 *      its source snapshot.
 *
 * Reconsider lifting the guard once a real machine confirms unmap propagates.
 * ========================================================================== */

struct lvol_resize_ctx {
	struct spdk_lvol        *lvol;
	spdk_lvol_op_complete    cb_fn;
	void                    *cb_arg;
};

static void
s3lvol_lvol_resize_cb(void *cb_arg, int lvolerrno)
{
	struct lvol_resize_ctx *ctx = cb_arg;
	struct spdk_lvol *lvol = ctx->lvol;
	spdk_lvol_op_complete cb_fn = ctx->cb_fn;
	void *user_arg = ctx->cb_arg;
	uint64_t total_size;
	int rc = lvolerrno;

	free(ctx);

	if (rc != 0) {
		SPDK_ERRLOG("Failed to resize lvol '%s': %s\n",
			    lvol->name, spdk_strerror(-rc));
		goto out;
	}

	/* The blob is the source of truth, so the new bdev size is read back from
	 * it rather than taken from what the caller asked for: spdk_lvol_resize()
	 * rounds up to a whole number of clusters. */
	total_size = spdk_blob_get_num_clusters(lvol->blob) *
		     spdk_bs_get_cluster_size(lvol->lvol_store->blobstore);

	rc = spdk_bdev_notify_blockcnt_change(lvol->bdev,
					      total_size / lvol->bdev->blocklen);
	if (rc != 0) {
		/* The blob grew but the bdev did not, so the two now disagree and
		 * the extra space is unreachable. Reported rather than papered
		 * over; a re-attach rebuilds blockcnt from the blob and fixes it. */
		SPDK_ERRLOG("lvol '%s' was resized to %" PRIu64 " bytes but the bdev "
			    "could not be notified (%d); re-attach the lvstore to "
			    "resynchronise\n", lvol->name, total_size, rc);
		goto out;
	}

	SPDK_NOTICELOG("Resized lvol '%s' to %" PRIu64 " MiB (%" PRIu64 " blocks)\n",
		       lvol->name, total_size / (1024 * 1024),
		       lvol->bdev->blockcnt);

out:
	if (cb_fn) {
		cb_fn(user_arg, rc);
	}
}

int
s3lvol_lvol_resize(struct spdk_lvol *lvol, uint64_t size_bytes,
		   spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct lvol_resize_ctx *ctx;
	uint64_t cluster_sz, current_size;

	if (!lvol || !lvol->blob || size_bytes == 0) {
		return -EINVAL;
	}
	/* Upstream asserts on this. Here it is a real possibility rather than a
	 * programming error: a snapshot whose bdev registration failed is still
	 * in the lvstore's list and can be named in an RPC. */
	if (!lvol->bdev) {
		SPDK_ERRLOG("lvol '%s' has no bdev; nothing to resize\n", lvol->name);
		return -EINVAL;
	}
	if (spdk_blob_is_read_only(lvol->blob)) {
		/* Snapshots are read-only by construction. Growing one would make
		 * the clones that share its clusters disagree about where their
		 * backing device ends. */
		SPDK_ERRLOG("lvol '%s' is read-only (a snapshot?) and cannot be "
			    "resized\n", lvol->name);
		return -EPERM;
	}

	cluster_sz = spdk_bs_get_cluster_size(lvol->lvol_store->blobstore);
	current_size = spdk_blob_get_num_clusters(lvol->blob) * cluster_sz;

	/* Compared after rounding up, so asking for one byte more than the current
	 * size is a no-op rather than an error -- the request is already satisfied,
	 * which is what the caller wanted. */
	if (spdk_divide_round_up(size_bytes, cluster_sz) * cluster_sz < current_size) {
		SPDK_ERRLOG("lvol '%s' is %" PRIu64 " MiB; shrinking it to %" PRIu64
			    " MiB is not supported\n", lvol->name,
			    current_size / (1024 * 1024), size_bytes / (1024 * 1024));
		return -ENOTSUP;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		return -ENOMEM;
	}
	ctx->lvol   = lvol;
	ctx->cb_fn  = cb_fn;
	ctx->cb_arg = cb_arg;

	spdk_lvol_resize(lvol, size_bytes, s3lvol_lvol_resize_cb, ctx);
	return 0;
}
