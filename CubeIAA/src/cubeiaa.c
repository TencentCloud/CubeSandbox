/* SPDX-License-Identifier: Apache-2.0 */
/*
 * cubeiaa core: file format, sparse-extent chunking and the parallel
 * compress / decompress drivers. Engines live in eng_*.c.
 *
 * File layout (all integers little-endian):
 *
 *   header   64 bytes
 *   index    chunk_count entries of 24 bytes
 *   data     chunk payloads, in index order
 *
 * Header:
 *    0  u8[8]  magic "CUBEIAC1"
 *    8  u16    format version (1)
 *   10  u16    header size (64)
 *   12  u32    flags, bit 0 = chunk offsets are explicit (holes preserved)
 *   16  u32    chunk size used when the file was written
 *   20  u32    chunk count
 *   24  u64    original file size
 *   32  u64    index offset (64)
 *   40  u64    data offset
 *   48  u32    engine that produced the file (informational)
 *   52  u32    CRC32 of the header with this field zeroed
 *   56  u64    reserved
 *
 * Index entry:
 *    0  u64    offset of the chunk in the original file
 *    8  u32    uncompressed length
 *   12  u32    stored length
 *   16  u32    flags (CUBEIAA_CHUNK_STORED / CUBEIAA_CHUNK_ZERO)
 *   20  u32    CRC32 of the uncompressed chunk
 *
 * A stored chunk is either a raw DEFLATE stream or, when STORED, the
 * uncompressed bytes. A ZERO chunk has no payload. Whatever the header and
 * index do not cover is a hole, so a sparse input stays sparse.
 */
#define _GNU_SOURCE
#include "cubeiaa.h"
#include "eng_internal.h"

#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <pthread.h>
#include <stdarg.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <time.h>
#include <unistd.h>
#include <linux/fiemap.h>
#include <linux/fs.h>
#include <zlib.h>

#define HDR_FLAG_SPARSE 0x1u
#define MAX_THREADS 64
#define REGION_PAGE 4096u /* a region starts and ends on a 4 KiB page */
#define BATCH_BYTES (256u << 20)

/* ---------------------------------------------------------------- util */

void cubeiaa_set_err(char *err, size_t err_size, const char *fmt, ...)
{
    if (!err || err_size == 0)
        return;
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(err, err_size, fmt, ap);
    va_end(ap);
}

static void put_u16(uint8_t *p, uint16_t v)
{
    p[0] = (uint8_t)(v & 0xff);
    p[1] = (uint8_t)(v >> 8);
}

static void put_u32(uint8_t *p, uint32_t v)
{
    for (int i = 0; i < 4; i++)
        p[i] = (uint8_t)(v >> (8 * i));
}

static void put_u64(uint8_t *p, uint64_t v)
{
    for (int i = 0; i < 8; i++)
        p[i] = (uint8_t)(v >> (8 * i));
}

static uint16_t get_u16(const uint8_t *p)
{
    return (uint16_t)(p[0] | ((uint16_t)p[1] << 8));
}

static uint32_t get_u32(const uint8_t *p)
{
    uint32_t v = 0;
    for (int i = 3; i >= 0; i--)
        v = (v << 8) | p[i];
    return v;
}

static uint64_t get_u64(const uint8_t *p)
{
    uint64_t v = 0;
    for (int i = 7; i >= 0; i--)
        v = (v << 8) | p[i];
    return v;
}

uint32_t cubeiaa_crc32(const uint8_t *buf, size_t len)
{
    return (uint32_t)crc32(0L, buf, (uInt)len);
}

static int is_zero(const uint8_t *p, size_t n)
{
    size_t i = 0;
    for (; i + sizeof(uint64_t) <= n; i += sizeof(uint64_t)) {
        uint64_t v;
        memcpy(&v, p + i, sizeof(v));
        if (v)
            return 0;
    }
    for (; i < n; i++)
        if (p[i])
            return 0;
    return 1;
}

static double now_sec(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (double)ts.tv_sec + (double)ts.tv_nsec / 1e9;
}

static int read_full(int fd, uint8_t *buf, size_t len, uint64_t off)
{
    while (len > 0) {
        ssize_t n = pread(fd, buf, len, (off_t)off);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            return -1;
        }
        if (n == 0) {
            errno = EIO;
            return -1;
        }
        buf += n;
        off += (uint64_t)n;
        len -= (size_t)n;
    }
    return 0;
}

static int write_full(int fd, const uint8_t *buf, size_t len, uint64_t off)
{
    while (len > 0) {
        ssize_t n = pwrite(fd, buf, len, (off_t)off);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            return -1;
        }
        buf += n;
        off += (uint64_t)n;
        len -= (size_t)n;
    }
    return 0;
}

static uint64_t file_size(int fd)
{
    struct stat st;
    if (fstat(fd, &st) != 0)
        return 0;
    return (uint64_t)st.st_size;
}

/* ------------------------------------------------------------- options */

void cubeiaa_default_opts(cubeiaa_opts_t *opts)
{
    memset(opts, 0, sizeof(*opts));
    opts->engine = CUBEIAA_ENGINE_AUTO;
    opts->dynamic_huffman = 0;
    opts->level = 1;
    opts->zlib_32k_window = 0;
    opts->chunk_size = CUBEIAA_DEFAULT_CHUNK_SIZE;
    opts->jobs = 0;
    opts->verify = 1;
}

const char *cubeiaa_engine_name(int engine)
{
    switch (engine) {
    case CUBEIAA_ENGINE_IAA:
        return "iaa";
    case CUBEIAA_ENGINE_SW:
        return "sw";
    case CUBEIAA_ENGINE_ZLIB:
        return "zlib";
    default:
        return "auto";
    }
}

const char *cubeiaa_strerror(int rc)
{
    switch (rc) {
    case CUBEIAA_OK:
        return "ok";
    case CUBEIAA_E_ARG:
        return "invalid argument";
    case CUBEIAA_E_IO:
        return "I/O error";
    case CUBEIAA_E_FORMAT:
        return "not a valid cubeiaa file";
    case CUBEIAA_E_ENGINE:
        return "compression engine failure";
    case CUBEIAA_E_NOSUPPORT:
        return "not supported";
    case CUBEIAA_E_CRC:
        return "checksum mismatch";
    case CUBEIAA_E_NOMEM:
        return "out of memory";
    case CUBEIAA_E_STOPPED:
        return "stopped before the end";
    default:
        return "unknown error";
    }
}

int cubeiaa_engine_available(int engine)
{
    switch (engine) {
    case CUBEIAA_ENGINE_IAA:
#if CUBEIAA_WITH_QPL
        return cubeiaa_qpl_available();
#else
        return 0;
#endif
    case CUBEIAA_ENGINE_SW:
#if CUBEIAA_WITH_QPL
        return 1;
#else
        return 0;
#endif
    case CUBEIAA_ENGINE_ZLIB:
        return 1;
    default:
        return 0;
    }
}

/* AUTO resolves to IAA when a device answers, and to zlib otherwise. */
static int resolve_engine(int requested, int *engine)
{
    if (requested == CUBEIAA_ENGINE_AUTO) {
        *engine = cubeiaa_engine_available(CUBEIAA_ENGINE_IAA) ? CUBEIAA_ENGINE_IAA
                                                               : CUBEIAA_ENGINE_ZLIB;
        return CUBEIAA_OK;
    }
    if (!cubeiaa_engine_available(requested)) {
        return CUBEIAA_E_NOSUPPORT;
    }
    *engine = requested;
    return CUBEIAA_OK;
}

/* With engine AUTO, a silent fallback to zlib would look like a slow IAA, so
 * say it once. */
static void warn_if_iaa_silent(int requested)
{
#if CUBEIAA_WITH_QPL
    static int warned;
    if (requested == CUBEIAA_ENGINE_AUTO && !cubeiaa_engine_available(CUBEIAA_ENGINE_IAA) &&
        !warned) {
        warned = 1;
        fprintf(stderr, "cubeiaa: warning: IAA does not answer, using zlib\n");
    }
#else
    (void)requested;
#endif
}

static int engine_new(int engine, const cubeiaa_opts_t *opts, cubeiaa_eng_t **out)
{
    switch (engine) {
    case CUBEIAA_ENGINE_IAA:
#if CUBEIAA_WITH_QPL
        return cubeiaa_qpl_new(out, opts, 1);
#else
        return CUBEIAA_E_NOSUPPORT;
#endif
    case CUBEIAA_ENGINE_SW:
#if CUBEIAA_WITH_QPL
        return cubeiaa_qpl_new(out, opts, 0);
#else
        return CUBEIAA_E_NOSUPPORT;
#endif
    case CUBEIAA_ENGINE_ZLIB:
        return cubeiaa_zlib_new(out, opts);
    default:
        return CUBEIAA_E_NOSUPPORT;
    }
}

static int resolve_jobs(int jobs)
{
    if (jobs > 0)
        return jobs > MAX_THREADS ? MAX_THREADS : jobs;
    long n = sysconf(_SC_NPROCESSORS_ONLN);
    if (n < 1)
        n = 1;
    if (n > MAX_THREADS)
        n = MAX_THREADS;
    return (int)n;
}

static uint32_t batch_chunks(int nthreads, uint32_t chunk_size)
{
    uint32_t n = BATCH_BYTES / chunk_size;
    if (n < (uint32_t)nthreads + 2)
        n = (uint32_t)nthreads + 2;
    if (n > 256)
        n = 256;
    return n;
}

/* -------------------------------------------------------- buffer codec */

struct cubeiaa_codec {
    cubeiaa_eng_t *eng;
};

int cubeiaa_codec_open(cubeiaa_codec_t **codec, int engine)
{
    return cubeiaa_codec_open_opts(codec, engine, NULL);
}

int cubeiaa_codec_open_opts(cubeiaa_codec_t **codec, int engine, const cubeiaa_opts_t *opts)
{
    cubeiaa_opts_t defaults;
    cubeiaa_eng_t *eng = NULL;
    int rc;

    if (!opts) {
        cubeiaa_default_opts(&defaults);
        opts = &defaults;
    }
    if (engine == CUBEIAA_ENGINE_AUTO) {
        rc = resolve_engine(CUBEIAA_ENGINE_AUTO, &engine);
        if (rc != CUBEIAA_OK)
            return rc;
    }
    rc = engine_new(engine, opts, &eng);
    if (rc != CUBEIAA_OK)
        return rc;
    cubeiaa_codec_t *c = calloc(1, sizeof(*c));
    if (!c) {
        eng->destroy(eng);
        return CUBEIAA_E_NOMEM;
    }
    c->eng = eng;
    *codec = c;
    return CUBEIAA_OK;
}

void cubeiaa_codec_close(cubeiaa_codec_t *codec)
{
    if (!codec)
        return;
    if (codec->eng)
        codec->eng->destroy(codec->eng);
    free(codec);
}

int cubeiaa_compress_buf(cubeiaa_codec_t *codec, const uint8_t *in, uint32_t in_len,
                         uint8_t *out, uint32_t out_cap, uint32_t *out_len)
{
    return codec->eng->compress(codec->eng, in, in_len, out, out_cap, out_len);
}

int cubeiaa_decompress_buf(cubeiaa_codec_t *codec, const uint8_t *in, uint32_t in_len,
                           uint8_t *out, uint32_t out_cap, uint32_t *out_len)
{
    return codec->eng->decompress(codec->eng, in, in_len, out, out_cap, out_len);
}

int cubeiaa_codec_last_status(const cubeiaa_codec_t *codec)
{
    return codec && codec->eng ? codec->eng->last_status : 0;
}

/* -------------------------------------------------------------- chunks */

typedef struct {
    cubeiaa_chunk_t c;
    uint64_t data_off; /* offset of the payload in the compressed file */
    uint8_t *buf;      /* payload while compressing */
} chunk_t;

typedef struct {
    uint64_t *extents; /* (offset, length) pairs */
    uint32_t count;
    uint32_t cap;
} extent_list_t;

static int extents_add(extent_list_t *l, uint64_t off, uint64_t len)
{
    if (l->count == l->cap) {
        uint32_t cap = l->cap ? l->cap * 2 : 64;
        uint64_t *tmp = realloc(l->extents, (size_t)cap * 2 * sizeof(uint64_t));
        if (!tmp)
            return -1;
        l->extents = tmp;
        l->cap = cap;
    }
    l->extents[2 * l->count] = off;
    l->extents[2 * l->count + 1] = len;
    l->count++;
    return 0;
}

/* Extents separated by a gap no wider than this are compressed as one range.
 * The gap is a hole and reads as zeros, which cost little to read and nothing
 * to store; without the merge every small extent of a memory image would be a
 * chunk of its own. */
#define CUBEIAA_EXTENT_GAP_MERGE (64u * 1024u)

static int extents_merge(extent_list_t *l, uint64_t off, uint64_t len)
{
    if (l->count > 0) {
        uint32_t prev = 2 * (l->count - 1);
        uint64_t prev_end = l->extents[prev] + l->extents[prev + 1];

        if (off >= prev_end && off - prev_end <= CUBEIAA_EXTENT_GAP_MERGE) {
            l->extents[prev + 1] = off + len - l->extents[prev];
            return 0;
        }
    }
    return extents_add(l, off, len);
}

/* Merges the sorted extents of b into the sorted extents of a. The result is
 * sorted, and extents that overlap, touch or are less than
 * CUBEIAA_EXTENT_GAP_MERGE apart are one. Returns -1 when out of memory, a is
 * unchanged then. */
static int extents_union(extent_list_t *a, const extent_list_t *b)
{
    uint32_t n = a->count + b->count, i = 0, j = 0, k = 0;
    uint64_t *merged, *old = a->extents;

    if (b->count == 0)
        return 0;
    merged = malloc((size_t)n * 2 * sizeof(uint64_t));
    if (!merged)
        return -1;
    while (i < a->count || j < b->count) {
        uint64_t off, len;
        int from_a = j >= b->count || (i < a->count && old[2 * i] <= b->extents[2 * j]);

        if (from_a) {
            off = old[2 * i];
            len = old[2 * i + 1];
            i++;
        } else {
            off = b->extents[2 * j];
            len = b->extents[2 * j + 1];
            j++;
        }
        if (k > 0 && off <= merged[2 * (k - 1)] + merged[2 * (k - 1) + 1] + CUBEIAA_EXTENT_GAP_MERGE) {
            uint64_t end = off + len;
            if (end > merged[2 * (k - 1)] + merged[2 * (k - 1) + 1])
                merged[2 * (k - 1) + 1] = end - merged[2 * (k - 1)];
            continue;
        }
        merged[2 * k] = off;
        merged[2 * k + 1] = len;
        k++;
    }
    a->extents = merged;
    a->count = k;
    a->cap = n;
    free(old);
    return 0;
}

enum { FIEMAP_BATCH = 256 };

/* Data extents of the file from FIEMAP.
 *
 * FIEMAP is preferred over SEEK_DATA / SEEK_HOLE, which on XFS misses pages
 * of a reflinked file once something has been written into a shared extent:
 * the pages around the write that are still shared with the origin and not in
 * the page cache are reported as holes although they read back as data.
 *
 * Without the sync flag FIEMAP does not see what was just written either: on
 * XFS it stays outside the extent map until it is written back. So the pages
 * in the page cache are listed as well, see list_extents().
 *
 * A memory image is exactly such a file: the hypervisor overlays the pages the
 * guest wrote onto a clone of the image it restored from and does not sync.
 * From the extents alone such an image loses pages, so the pages in the page
 * cache are listed as well.
 *
 * Returns -1 when FIEMAP is not available or fails; the caller falls back. */
static int list_extents_fiemap(int fd, uint64_t size, extent_list_t *out, uint32_t flags)
{
    struct fiemap *fm = calloc(1, sizeof(*fm) + FIEMAP_BATCH * sizeof(struct fiemap_extent));
    uint64_t start = 0;

    /* out is the caller's from here on, on every path: what it points to is
     * never left dangling. */
    memset(out, 0, sizeof(*out));
    if (!fm)
        return -1;
    for (;;) {
        uint32_t i;
        int last = 0;

        memset(fm, 0, sizeof(*fm) + FIEMAP_BATCH * sizeof(struct fiemap_extent));
        fm->fm_start = start;
        fm->fm_length = size - start;
        fm->fm_flags = flags;
        fm->fm_extent_count = FIEMAP_BATCH;
        if (ioctl(fd, FS_IOC_FIEMAP, fm) != 0)
            goto fail;
        for (i = 0; i < fm->fm_mapped_extents; i++) {
            const struct fiemap_extent *e = &fm->fm_extents[i];
            uint64_t off = e->fe_logical;
            uint64_t len = e->fe_length;

            if (e->fe_flags & FIEMAP_EXTENT_LAST)
                last = 1;
            start = e->fe_logical + e->fe_length;
            if (off >= size)
                continue;
            if (len > size - off)
                len = size - off;
            /* Every extent FIEMAP reports holds data: written, shared with
             * another file, delayed allocation or unwritten. Holes are the
             * gaps between the extents. */
            if (extents_merge(out, off, len) != 0)
                goto fail;
        }
        if (last || fm->fm_mapped_extents == 0 || start >= size)
            break;
    }
    free(fm);
    return 0;
fail:
    free(fm);
    free(out->extents);
    out->extents = NULL;
    out->count = out->cap = 0;
    return -1;
}

static int list_extents_seek(int fd, uint64_t size, extent_list_t *out);

/* Runs of pages of the file that are in the page cache, as sorted extents.
 * The file is mapped read-only for mincore(); nothing is read from it.
 * Returns -1 when that is not possible. */
static int list_resident(int fd, uint64_t size, extent_list_t *out)
{
    long page = sysconf(_SC_PAGESIZE);
    size_t pages, i;
    uint64_t run = 0;
    void *map;
    uint8_t *vec;
    int in_run = 0, rc = 0;

    memset(out, 0, sizeof(*out));
    if (page <= 0 || size == 0)
        return 0;
    pages = (size + (uint64_t)page - 1) / (uint64_t)page;
    map = mmap(NULL, size, PROT_READ, MAP_SHARED, fd, 0);
    if (map == MAP_FAILED)
        return -1;
    vec = malloc(pages);
    if (!vec || mincore(map, size, vec) != 0) {
        rc = -1;
        goto out;
    }
    for (i = 0; i <= pages; i++) {
        if (i < pages && (vec[i] & 1)) {
            if (!in_run) {
                run = i;
                in_run = 1;
            }
            continue;
        }
        if (in_run) {
            uint64_t off = run * (uint64_t)page, len = i * (uint64_t)page - off;
            in_run = 0;
            if (len > size - off)
                len = size - off;
            if (extents_add(out, off, len) != 0) {
                rc = -1;
                goto out;
            }
        }
    }
out:
    free(vec);
    munmap(map, size);
    if (rc != 0)
        free(out->extents);
    return rc;
}

/* Data extents, by the method the filesystem supports best.
 *
 * Without a sync where that is safe. What the hypervisor just wrote into a
 * memory image is in the page cache, and a sync would write it to disk for
 * nothing and only make the pause wait for it, because the encoded stream
 * replaces the image.
 *
 * So the pages in the page cache are listed first and the extent map, without
 * the sync flag, right after. In that order nothing is missed: a page that is
 * written back and evicted in between is in the map; a page still waiting to
 * be written is in the page cache; and a page of a shared extent is in the map
 * whichever of its two contents it has now, and the file is read through the
 * page cache, so the current one is read. Nothing writes to the image while it
 * is compressed.
 *
 * Without mincore, or without FIEMAP, the extent map is synced as before. */
static int list_extents(int fd, uint64_t size, extent_list_t *out)
{
    extent_list_t resident;

    if (list_resident(fd, size, &resident) == 0) {
        int rc = list_extents_fiemap(fd, size, out, 0);
        if (rc == 0)
            rc = extents_union(out, &resident);
        free(resident.extents);
        if (rc == 0)
            return 0;
        free(out->extents);
        out->extents = NULL;
    }
    if (list_extents_fiemap(fd, size, out, FIEMAP_FLAG_SYNC) == 0)
        return 0;
    return list_extents_seek(fd, size, out);
}

/* The fallback: data extents from SEEK_DATA / SEEK_HOLE. Returns -1 when they
 * are unavailable as well; the caller then uses one extent covering the whole
 * file. */
static int list_extents_seek(int fd, uint64_t size, extent_list_t *out)
{
    uint64_t pos = 0;

    memset(out, 0, sizeof(*out));
    while (pos < size) {
        off_t data = lseek(fd, (off_t)pos, SEEK_DATA);
        off_t hole;
        uint64_t end;

        if (data < 0) {
            if (errno == ENXIO)
                break; /* only holes up to the end of the file */
            goto fail;
        }
        if ((uint64_t)data >= size)
            break;
        hole = lseek(fd, data, SEEK_HOLE);
        if (hole < 0)
            goto fail;
        end = (uint64_t)hole > size ? size : (uint64_t)hole;
        if (extents_merge(out, (uint64_t)data, end - (uint64_t)data) != 0)
            goto fail;
        pos = end;
    }
    return 0;
fail:
    free(out->extents);
    return -1;
}

static int build_chunks(int fd, uint64_t size, uint32_t chunk_size, chunk_t **out,
                        uint32_t *out_count)
{
    extent_list_t list;
    const uint64_t *ext;
    uint32_t n_ext, k = 0;
    uint64_t total = 0;
    chunk_t *chunks;

    if (list_extents(fd, size, &list) != 0) {
        /* Neither FIEMAP nor SEEK_DATA: one extent covering the whole file. */
        memset(&list, 0, sizeof(list));
        if (extents_add(&list, 0, size) != 0)
            return CUBEIAA_E_NOMEM;
    }
    ext = list.extents;
    n_ext = list.count;
    for (uint32_t i = 0; i < n_ext; i++)
        total += (ext[2 * i + 1] + chunk_size - 1) / chunk_size;
    if (total > UINT32_MAX) {
        free(list.extents);
        return CUBEIAA_E_ARG;
    }
    chunks = calloc(total ? (size_t)total : 1, sizeof(chunk_t));
    if (!chunks) {
        free(list.extents);
        return CUBEIAA_E_NOMEM;
    }
    for (uint32_t i = 0; i < n_ext; i++) {
        uint64_t off = ext[2 * i], len = ext[2 * i + 1];
        while (len > 0) {
            uint32_t n = len > chunk_size ? chunk_size : (uint32_t)len;
            chunks[k].c.offset = off;
            chunks[k].c.raw_len = n;
            k++;
            off += n;
            len -= n;
        }
    }
    free(list.extents);
    *out = chunks;
    *out_count = (uint32_t)total;
    return CUBEIAA_OK;
}

/* ------------------------------------------------------------ threads */

typedef struct {
    int fd;
    int fout;
    const cubeiaa_opts_t *opts;
    int engine;
    chunk_t *chunks;
    uint32_t base;
    uint32_t count;
    atomic_uint next;
    atomic_int stopped; /* a thread saw that a stop was requested */
    const cubeiaa_region_t *regions; /* where the chunks are read from, see compress_to */
    uint32_t nregions;
    pthread_mutex_t lock;
    char err[256];
} work_t;

static const cubeiaa_region_t *region_of(const cubeiaa_region_t *regions, uint32_t n,
                                         uint64_t off);

static int run_threads(void *(*fn)(void *), void *arg, int nthreads)
{
    pthread_t th[MAX_THREADS];
    int n = nthreads > MAX_THREADS ? MAX_THREADS : nthreads;
    int rc = 0;

    for (int i = 0; i < n; i++) {
        if (pthread_create(&th[i], NULL, fn, arg) != 0) {
            n = i;
            rc = -1;
            break;
        }
    }
    for (int i = 0; i < n; i++) {
        void *ret = NULL;
        pthread_join(th[i], &ret);
        if (ret)
            rc = -1;
    }
    return rc;
}

static void work_fail(work_t *w, const char *fmt, ...)
{
    va_list ap;
    pthread_mutex_lock(&w->lock);
    if (w->err[0] == '\0') {
        va_start(ap, fmt);
        vsnprintf(w->err, sizeof(w->err), fmt, ap);
        va_end(ap);
    }
    pthread_mutex_unlock(&w->lock);
}

/* Set by cubeiaa_request_stop(). sig_atomic_t is all a handler may write. */
static volatile sig_atomic_t stop_requested;

void cubeiaa_request_stop(void)
{
    stop_requested = 1;
}

int cubeiaa_stop_requested(void)
{
    return stop_requested != 0;
}

/* True when the work is to end before the next chunk. The chunk in a thread's
 * hands is always finished: its job is in flight at the accelerator. */
static int asked_to_stop(work_t *w)
{
    if (!cubeiaa_stop_requested())
        return 0;
    atomic_store(&w->stopped, 1);
    work_fail(w, "stopped before the end: asked to stop");
    return 1;
}

/* Why a batch failed: the engines when a chunk failed, a stop when the work
 * was asked to end. */
static int batch_failed(work_t *w)
{
    return atomic_load(&w->stopped) ? CUBEIAA_E_STOPPED : CUBEIAA_E_ENGINE;
}

static void *compress_worker(void *arg)
{
    work_t *w = arg;
    cubeiaa_eng_t *eng = NULL;
    int failed = 1;
    int rc = engine_new(w->engine, w->opts, &eng);

    if (rc != CUBEIAA_OK) {
        work_fail(w, "cannot create the %s engine: %s", cubeiaa_engine_name(w->engine),
                  cubeiaa_strerror(rc));
        return (void *)1;
    }
    for (;;) {
        uint32_t i;
        if (asked_to_stop(w))
            goto out;
        i = atomic_fetch_add(&w->next, 1);
        if (i >= w->count)
            break;
        chunk_t *c = &w->chunks[w->base + i];
        uint8_t *raw = malloc(c->c.raw_len);
        uint8_t *out = malloc(c->c.raw_len);
        int erc;

        if (!raw || !out) {
            work_fail(w, "out of memory");
            goto out;
        }
        {
            uint64_t src = c->c.offset;
            const cubeiaa_region_t *r = NULL;

            if (w->regions) {
                r = region_of(w->regions, w->nregions, c->c.offset);
                src = r ? r->source + (c->c.offset - r->offset) : 0;
            }
            if ((w->regions && !r) || read_full(w->fd, raw, c->c.raw_len, src) != 0) {
                work_fail(w, "read failed at offset %" PRIu64 ": %s", c->c.offset,
                          strerror(errno));
                goto out;
            }
        }
        c->c.crc = cubeiaa_crc32(raw, c->c.raw_len);
        if (is_zero(raw, c->c.raw_len)) {
            c->c.flags |= CUBEIAA_CHUNK_ZERO;
            c->c.comp_len = 0;
            c->buf = NULL;
            free(out);
        } else {
            uint32_t clen = 0;
            erc = eng->compress(eng, raw, c->c.raw_len, out, c->c.raw_len - 1, &clen);
            if (erc == CUBEIAA_OK && clen > 0 && clen < c->c.raw_len) {
                uint8_t *shrunk = realloc(out, clen);
                c->buf = shrunk ? shrunk : out;
                c->c.comp_len = clen;
            } else {
                memcpy(out, raw, c->c.raw_len);
                c->buf = out;
                c->c.comp_len = c->c.raw_len;
                c->c.flags |= CUBEIAA_CHUNK_STORED;
            }
        }
        free(raw);
    }
    failed = 0;
out:
    eng->destroy(eng);
    return failed ? (void *)1 : NULL;
}

static void *decompress_worker(void *arg)
{
    work_t *w = arg;
    cubeiaa_eng_t *eng = NULL;
    int failed = 1;
    int rc = engine_new(w->engine, w->opts, &eng);

    if (rc != CUBEIAA_OK) {
        work_fail(w, "cannot create the %s engine: %s", cubeiaa_engine_name(w->engine),
                  cubeiaa_strerror(rc));
        return (void *)1;
    }
    for (;;) {
        uint32_t i;
        if (asked_to_stop(w))
            goto out;
        i = atomic_fetch_add(&w->next, 1);
        if (i >= w->count)
            break;
        chunk_t *c = &w->chunks[w->base + i];
        int erc;

        if (c->c.flags & CUBEIAA_CHUNK_ZERO)
            continue;
        uint8_t *cbuf = malloc(c->c.comp_len);
        if (!cbuf) {
            work_fail(w, "out of memory");
            goto out;
        }
        if (read_full(w->fd, cbuf, c->c.comp_len, c->data_off) != 0) {
            work_fail(w, "read failed at offset %" PRIu64 ": %s", c->data_off,
                      strerror(errno));
            free(cbuf);
            goto out;
        }
        if (c->c.flags & CUBEIAA_CHUNK_STORED) {
            /* A chunk that did not compress is written as it was read. It has
             * the same checksum as any other chunk, and damage in it is just
             * as fatal: check it, or the bytes go straight into guest memory. */
            if (w->opts->verify && cubeiaa_crc32(cbuf, c->c.comp_len) != c->c.crc) {
                work_fail(w, "chunk at offset %" PRIu64 ": %s", c->c.offset,
                          cubeiaa_strerror(CUBEIAA_E_CRC));
                free(cbuf);
                goto out;
            }
            erc = write_full(w->fout, cbuf, c->c.comp_len, c->c.offset) == 0 ? CUBEIAA_OK
                                                                           : CUBEIAA_E_IO;
            if (erc != CUBEIAA_OK)
                work_fail(w, "write failed at offset %" PRIu64 ": %s", c->c.offset,
                          strerror(errno));
        } else {
            uint8_t *raw = malloc(c->c.raw_len);
            uint32_t n = 0;
            if (!raw) {
                work_fail(w, "out of memory");
                free(cbuf);
                goto out;
            }
            erc = eng->decompress(eng, cbuf, c->c.comp_len, raw, c->c.raw_len, &n);
            if (erc == CUBEIAA_OK && n != c->c.raw_len)
                erc = CUBEIAA_E_FORMAT;
            if (erc == CUBEIAA_OK && w->opts->verify &&
                cubeiaa_crc32(raw, c->c.raw_len) != c->c.crc)
                erc = CUBEIAA_E_CRC;
            if (erc == CUBEIAA_OK) {
                if (write_full(w->fout, raw, c->c.raw_len, c->c.offset) != 0) {
                    erc = CUBEIAA_E_IO;
                    work_fail(w, "write failed at offset %" PRIu64 ": %s", c->c.offset,
                              strerror(errno));
                }
            } else {
                work_fail(w, "chunk at offset %" PRIu64 ": %s", c->c.offset,
                          cubeiaa_strerror(erc));
            }
            free(raw);
        }
        free(cbuf);
        if (erc != CUBEIAA_OK)
            goto out;
    }
    failed = 0;
out:
    eng->destroy(eng);
    return failed ? (void *)1 : NULL;
}

static int run_batch(void *(*fn)(void *), work_t *w, uint32_t base, uint32_t count,
                     int nthreads)
{
    int rc;

    w->base = base;
    w->count = count;
    atomic_store(&w->next, 0);
    rc = run_threads(fn, w, nthreads);
    if (rc != 0 && w->err[0] == '\0')
        snprintf(w->err, sizeof(w->err), "worker thread failed");
    return rc;
}

/* ------------------------------------------------------------ compress */

static int write_header_index(int fd, const chunk_t *chunks, uint32_t count,
                              uint32_t chunk_size, uint64_t orig_size, int engine)
{
    uint8_t hdr[CUBEIAA_HEADER_SIZE];
    uint8_t *index = malloc((size_t)count * CUBEIAA_INDEX_ENTRY_SIZE);
    int rc = CUBEIAA_OK;

    if (!index && count > 0)
        return CUBEIAA_E_NOMEM;
    for (uint32_t i = 0; i < count; i++) {
        uint8_t *e = index + (size_t)i * CUBEIAA_INDEX_ENTRY_SIZE;
        put_u64(e, chunks[i].c.offset);
        put_u32(e + 8, chunks[i].c.raw_len);
        put_u32(e + 12, chunks[i].c.comp_len);
        put_u32(e + 16, chunks[i].c.flags);
        put_u32(e + 20, chunks[i].c.crc);
    }

    memset(hdr, 0, sizeof(hdr));
    memcpy(hdr, CUBEIAA_MAGIC, 8);
    put_u16(hdr + 8, (uint16_t)CUBEIAA_VERSION);
    put_u16(hdr + 10, (uint16_t)CUBEIAA_HEADER_SIZE);
    put_u32(hdr + 12, HDR_FLAG_SPARSE);
    put_u32(hdr + 16, chunk_size);
    put_u32(hdr + 20, count);
    put_u64(hdr + 24, orig_size);
    put_u64(hdr + 32, CUBEIAA_HEADER_SIZE);
    put_u64(hdr + 40, CUBEIAA_HEADER_SIZE + (uint64_t)count * CUBEIAA_INDEX_ENTRY_SIZE);
    put_u32(hdr + 48, (uint32_t)engine);
    put_u32(hdr + 52, cubeiaa_crc32(hdr, sizeof(hdr)));

    if (write_full(fd, hdr, sizeof(hdr), 0) != 0 ||
        (count > 0 && write_full(fd, index, (size_t)count * CUBEIAA_INDEX_ENTRY_SIZE,
                                 CUBEIAA_HEADER_SIZE) != 0))
        rc = CUBEIAA_E_IO;
    free(index);
    return rc;
}

/* Where offset `off` of the image lies when the image is read by regions. */
static const cubeiaa_region_t *region_of(const cubeiaa_region_t *regions, uint32_t n,
                                         uint64_t off)
{
    uint32_t lo = 0, hi = n;

    while (lo < hi) {
        uint32_t mid = lo + (hi - lo) / 2;

        if (regions[mid].offset + regions[mid].length <= off)
            lo = mid + 1;
        else
            hi = mid;
    }
    return lo < n && off >= regions[lo].offset ? &regions[lo] : NULL;
}

static int build_region_chunks(const cubeiaa_region_t *regions, uint32_t n, uint32_t chunk_size,
                               chunk_t **out, uint32_t *out_count)
{
    uint64_t total = 0;
    chunk_t *chunks;
    uint32_t k = 0;

    for (uint32_t i = 0; i < n; i++) {
        uint64_t first = regions[i].offset / chunk_size;
        uint64_t last = (regions[i].offset + regions[i].length - 1) / chunk_size;
        total += last - first + 1;
    }
    if (total > UINT32_MAX)
        return CUBEIAA_E_ARG;
    chunks = calloc(total ? (size_t)total : 1, sizeof(chunk_t));
    if (!chunks)
        return CUBEIAA_E_NOMEM;
    for (uint32_t i = 0; i < n; i++) {
        uint64_t off = regions[i].offset, rest = regions[i].length;

        while (rest > 0) {
            /* Chunks end where the grid of the image ends, so that a chunk
             * never straddles two regions and its offset is a multiple of the
             * chunk size wherever a region starts on the grid. */
            uint64_t to_grid = chunk_size - off % chunk_size;
            uint32_t take = rest > to_grid ? (uint32_t)to_grid : (uint32_t)rest;

            chunks[k].c.offset = off;
            chunks[k].c.raw_len = take;
            k++;
            off += take;
            rest -= take;
        }
    }
    *out = chunks;
    *out_count = k;
    return CUBEIAA_OK;
}

/* Compress the chunks of an image to fout. With regions, the image is not
 * read from the offsets of its chunks in w->fd but from where the region that
 * holds the chunk says; without, a chunk is read at its own offset. */
static int compress_to(int fd, int fout, chunk_t *chunks, uint32_t nchunks, uint64_t file_size,
                       const cubeiaa_region_t *regions, uint32_t nregions, int engine,
                       const char *out_path, const cubeiaa_opts_t *opts, cubeiaa_stats_t *s,
                       char *err, size_t err_size)
{
    uint64_t cursor;
    int nthreads, rc;

    memset(s, 0, sizeof(*s));
    cubeiaa_hw_retry_reset();
    s->engine = engine;
    s->engine_name = cubeiaa_engine_name(engine);
    s->file_size = file_size;
    s->chunks = nchunks;

    nthreads = resolve_jobs(opts->jobs);
    cursor = CUBEIAA_HEADER_SIZE + (uint64_t)nchunks * CUBEIAA_INDEX_ENTRY_SIZE;
    uint32_t batch = batch_chunks(nthreads, opts->chunk_size);
    work_t w;
    memset(&w, 0, sizeof(w));
    w.fd = fd;
    w.opts = opts;
    w.engine = engine;
    w.chunks = chunks;
    w.regions = regions;
    w.nregions = nregions;
    pthread_mutex_init(&w.lock, NULL);

    rc = CUBEIAA_OK;
    for (uint32_t base = 0; base < nchunks && rc == CUBEIAA_OK; base += batch) {
        uint32_t count = nchunks - base < batch ? nchunks - base : batch;
        if (run_batch(compress_worker, &w, base, count, nthreads) != 0) {
            cubeiaa_set_err(err, err_size, "%s", w.err);
            rc = batch_failed(&w);
            break;
        }
        for (uint32_t i = base; i < base + count; i++) {
            chunk_t *c = &chunks[i];
            c->data_off = cursor;
            s->raw_bytes += c->c.raw_len;
            if (c->c.flags & CUBEIAA_CHUNK_ZERO) {
                s->zero_chunks++;
                continue;
            }
            if (write_full(fout, c->buf, c->c.comp_len, cursor) != 0) {
                cubeiaa_set_err(err, err_size, "write %s: %s", out_path, strerror(errno));
                rc = CUBEIAA_E_IO;
                break;
            }
            if (c->c.flags & CUBEIAA_CHUNK_STORED)
                s->stored_chunks++;
            s->comp_bytes += c->c.comp_len;
            cursor += c->c.comp_len;
            free(c->buf);
            c->buf = NULL;
        }
    }
    pthread_mutex_destroy(&w.lock);

    if (rc == CUBEIAA_OK) {
        cubeiaa_hw_retry_counts(&s->hw_retries, &s->hw_giveups);
        rc = write_header_index(fout, chunks, nchunks, opts->chunk_size, file_size, engine);
        if (rc != CUBEIAA_OK)
            cubeiaa_set_err(err, err_size, "write %s: %s", out_path, cubeiaa_strerror(rc));
    }
    s->out_bytes = cursor;
    return rc;
}

static int resolve_compress_engine(const cubeiaa_opts_t *opts, int *engine, char *err,
                                   size_t err_size)
{
    int rc;

    if (opts->chunk_size < CUBEIAA_MIN_CHUNK_SIZE || opts->chunk_size > CUBEIAA_MAX_CHUNK_SIZE)
        return CUBEIAA_E_ARG;
    rc = resolve_engine(opts->engine, engine);
    if (rc != CUBEIAA_OK)
        cubeiaa_set_err(err, err_size, "engine %s is not available on this host",
                        cubeiaa_engine_name(opts->engine));
    else
        warn_if_iaa_silent(opts->engine);
    return rc;
}

int cubeiaa_compress_file(const char *in_path, const char *out_path,
                          const cubeiaa_opts_t *opts, cubeiaa_stats_t *stats, char *err,
                          size_t err_size)
{
    cubeiaa_opts_t defaults;
    cubeiaa_stats_t s;
    struct stat st;
    chunk_t *chunks = NULL;
    uint32_t nchunks = 0;
    int fd = -1, fout = -1, engine = CUBEIAA_ENGINE_ZLIB;
    double t0 = now_sec();
    int rc;

    if (!opts) {
        cubeiaa_default_opts(&defaults);
        opts = &defaults;
    }
    rc = resolve_compress_engine(opts, &engine, err, err_size);
    if (rc != CUBEIAA_OK)
        return rc;

    fd = open(in_path, O_RDONLY);
    if (fd < 0) {
        cubeiaa_set_err(err, err_size, "open %s: %s", in_path, strerror(errno));
        return CUBEIAA_E_IO;
    }
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
        cubeiaa_set_err(err, err_size, "%s is not a regular file", in_path);
        rc = CUBEIAA_E_ARG;
        goto out;
    }
    rc = build_chunks(fd, (uint64_t)st.st_size, opts->chunk_size, &chunks, &nchunks);
    if (rc != CUBEIAA_OK) {
        cubeiaa_set_err(err, err_size, "cannot map %s: %s", in_path, cubeiaa_strerror(rc));
        goto out;
    }

    fout = open(out_path, O_WRONLY | O_CREAT | O_TRUNC, 0644);
    if (fout < 0) {
        cubeiaa_set_err(err, err_size, "open %s: %s", out_path, strerror(errno));
        rc = CUBEIAA_E_IO;
        goto out;
    }
    rc = compress_to(fd, fout, chunks, nchunks, (uint64_t)st.st_size, NULL, 0, engine, out_path,
                     opts, &s, err, err_size);
    s.seconds = now_sec() - t0;
    if (rc == CUBEIAA_OK && stats)
        *stats = s;

out:
    if (chunks) {
        for (uint32_t i = 0; i < nchunks; i++)
            free(chunks[i].buf);
        free(chunks);
    }
    if (fout >= 0)
        close(fout);
    if (fd >= 0)
        close(fd);
    return rc;
}

int cubeiaa_compress_spans(int in_fd, const cubeiaa_region_t *regions, uint32_t nregions,
                           uint64_t file_size, const char *out_path,
                           const cubeiaa_opts_t *opts, cubeiaa_stats_t *stats, char *err,
                           size_t err_size)
{
    cubeiaa_opts_t defaults;
    cubeiaa_stats_t s;
    chunk_t *chunks = NULL;
    uint32_t nchunks = 0;
    int fout = -1, engine = CUBEIAA_ENGINE_ZLIB;
    double t0 = now_sec();
    int rc;

    if (!opts) {
        cubeiaa_default_opts(&defaults);
        opts = &defaults;
    }
    rc = resolve_compress_engine(opts, &engine, err, err_size);
    if (rc != CUBEIAA_OK)
        return rc;
    if (nregions > 0 && regions == NULL) {
        cubeiaa_set_err(err, err_size, "no regions to compress");
        return CUBEIAA_E_ARG;
    }
    for (uint32_t i = 0; i < nregions; i++) {
        if (regions[i].length == 0 || (regions[i].offset | regions[i].length | regions[i].source) &
                                       (REGION_PAGE - 1) ||
            regions[i].offset > file_size || regions[i].length > file_size - regions[i].offset ||
            (i > 0 && regions[i].offset < regions[i - 1].offset + regions[i - 1].length)) {
            cubeiaa_set_err(err, err_size, "region %u does not lie whole in the image", i);
            return CUBEIAA_E_ARG;
        }
    }
    rc = build_region_chunks(regions, nregions, opts->chunk_size, &chunks, &nchunks);
    if (rc != CUBEIAA_OK) {
        cubeiaa_set_err(err, err_size, "cannot cut the image into chunks: %s",
                        cubeiaa_strerror(rc));
        return rc;
    }

    fout = open(out_path, O_WRONLY | O_CREAT | O_TRUNC, 0644);
    if (fout < 0) {
        cubeiaa_set_err(err, err_size, "open %s: %s", out_path, strerror(errno));
        rc = CUBEIAA_E_IO;
        goto out;
    }
    rc = compress_to(in_fd, fout, chunks, nchunks, file_size, regions, nregions, engine,
                     out_path, opts, &s, err, err_size);
    s.seconds = now_sec() - t0;
    if (rc == CUBEIAA_OK && stats)
        *stats = s;

out:
    if (chunks) {
        for (uint32_t i = 0; i < nchunks; i++)
            free(chunks[i].buf);
        free(chunks);
    }
    if (fout >= 0)
        close(fout);
    return rc;
}

/* ---------------------------------------------------------- decompress */

int cubeiaa_read_header(int fd, cubeiaa_header_t *header, char *err, size_t err_size)
{
    uint8_t hdr[CUBEIAA_HEADER_SIZE];

    if (read_full(fd, hdr, sizeof(hdr), 0) != 0) {
        cubeiaa_set_err(err, err_size, "file too short to hold a cubeiaa header");
        return CUBEIAA_E_FORMAT;
    }
    if (memcmp(hdr, CUBEIAA_MAGIC, 8) != 0) {
        cubeiaa_set_err(err, err_size, "bad magic: not a cubeiaa file");
        return CUBEIAA_E_FORMAT;
    }
    if (get_u16(hdr + 8) != CUBEIAA_VERSION || get_u16(hdr + 10) != CUBEIAA_HEADER_SIZE) {
        cubeiaa_set_err(err, err_size, "unsupported format version %u", get_u16(hdr + 8));
        return CUBEIAA_E_FORMAT;
    }
    uint32_t stored = get_u32(hdr + 52);
    put_u32(hdr + 52, 0);
    if (cubeiaa_crc32(hdr, sizeof(hdr)) != stored) {
        cubeiaa_set_err(err, err_size, "header checksum mismatch");
        return CUBEIAA_E_FORMAT;
    }
    memset(header, 0, sizeof(*header));
    header->flags = get_u32(hdr + 12);
    header->chunk_size = get_u32(hdr + 16);
    header->chunk_count = get_u32(hdr + 20);
    header->orig_size = get_u64(hdr + 24);
    header->index_offset = get_u64(hdr + 32);
    header->data_offset = get_u64(hdr + 40);
    header->engine = get_u32(hdr + 48);
    return CUBEIAA_OK;
}

int cubeiaa_read_index(int fd, const cubeiaa_header_t *header, cubeiaa_chunk_t *chunks,
                       char *err, size_t err_size)
{
    size_t len = (size_t)header->chunk_count * CUBEIAA_INDEX_ENTRY_SIZE;
    uint8_t *index = malloc(len ? len : 1);
    uint64_t cursor;
    int rc = CUBEIAA_OK;

    if (!index)
        return CUBEIAA_E_NOMEM;
    if (header->index_offset != CUBEIAA_HEADER_SIZE ||
        header->data_offset != CUBEIAA_HEADER_SIZE + (uint64_t)len) {
        cubeiaa_set_err(err, err_size, "index offset is inconsistent with the chunk count");
        rc = CUBEIAA_E_FORMAT;
        goto out;
    }
    if (len > 0 && read_full(fd, index, len, header->index_offset) != 0) {
        cubeiaa_set_err(err, err_size, "index is truncated");
        rc = CUBEIAA_E_FORMAT;
        goto out;
    }
    cursor = header->data_offset;
    for (uint32_t i = 0; i < header->chunk_count && rc == CUBEIAA_OK; i++) {
        const uint8_t *e = index + (size_t)i * CUBEIAA_INDEX_ENTRY_SIZE;
        cubeiaa_chunk_t *c = &chunks[i];

        c->offset = get_u64(e);
        c->raw_len = get_u32(e + 8);
        c->comp_len = get_u32(e + 12);
        c->flags = get_u32(e + 16);
        c->crc = get_u32(e + 20);
        if (c->raw_len == 0 || c->raw_len > header->chunk_size ||
            c->offset > header->orig_size ||
            c->offset + c->raw_len > header->orig_size) {
            cubeiaa_set_err(err, err_size, "chunk %u lies outside of the original file", i);
            rc = CUBEIAA_E_FORMAT;
        } else if (c->flags & CUBEIAA_CHUNK_ZERO) {
            if (c->comp_len != 0) {
                cubeiaa_set_err(err, err_size, "zero chunk %u carries data", i);
                rc = CUBEIAA_E_FORMAT;
            }
        } else if (c->comp_len == 0 || c->comp_len > c->raw_len) {
            cubeiaa_set_err(err, err_size, "chunk %u has a bad stored length", i);
            rc = CUBEIAA_E_FORMAT;
        } else if ((c->flags & CUBEIAA_CHUNK_STORED) && c->comp_len != c->raw_len) {
            cubeiaa_set_err(err, err_size, "stored chunk %u has a bad length", i);
            rc = CUBEIAA_E_FORMAT;
        }
        cursor += c->comp_len;
    }
    if (rc == CUBEIAA_OK && cursor > file_size(fd)) {
        cubeiaa_set_err(err, err_size, "chunk data is truncated");
        rc = CUBEIAA_E_FORMAT;
    }
out:
    free(index);
    return rc;
}

int cubeiaa_decompress_file(const char *in_path, const char *out_path,
                            const cubeiaa_opts_t *opts, cubeiaa_stats_t *stats, char *err,
                            size_t err_size)
{
    cubeiaa_opts_t defaults;
    cubeiaa_stats_t s;
    cubeiaa_header_t header;
    chunk_t *chunks = NULL;
    int fd = -1, fout = -1, engine = CUBEIAA_ENGINE_ZLIB, nthreads;
    uint64_t cursor;
    double t0 = now_sec();
    int rc;

    if (!opts) {
        cubeiaa_default_opts(&defaults);
        opts = &defaults;
    }
    memset(&s, 0, sizeof(s));
    cubeiaa_hw_retry_reset();
    rc = resolve_engine(opts->engine, &engine);
    if (rc != CUBEIAA_OK) {
        cubeiaa_set_err(err, err_size, "engine %s is not available on this host",
                        cubeiaa_engine_name(opts->engine));
        return rc;
    }
    s.engine = engine;
    s.engine_name = cubeiaa_engine_name(engine);
    warn_if_iaa_silent(opts->engine);

    fd = open(in_path, O_RDONLY);
    if (fd < 0) {
        cubeiaa_set_err(err, err_size, "open %s: %s", in_path, strerror(errno));
        return CUBEIAA_E_IO;
    }
    rc = cubeiaa_read_header(fd, &header, err, err_size);
    if (rc != CUBEIAA_OK)
        goto out;
    if (header.chunk_count > UINT32_MAX / sizeof(chunk_t)) {
        rc = CUBEIAA_E_FORMAT;
        goto out;
    }
    chunks = calloc(header.chunk_count ? header.chunk_count : 1, sizeof(chunk_t));
    if (!chunks) {
        rc = CUBEIAA_E_NOMEM;
        goto out;
    }
    {
        cubeiaa_chunk_t *index = calloc(header.chunk_count ? header.chunk_count : 1,
                                        sizeof(cubeiaa_chunk_t));
        if (!index) {
            rc = CUBEIAA_E_NOMEM;
            goto out;
        }
        rc = cubeiaa_read_index(fd, &header, index, err, err_size);
        for (uint32_t i = 0; i < header.chunk_count; i++)
            chunks[i].c = index[i];
        free(index);
    }
    if (rc != CUBEIAA_OK)
        goto out;
    cursor = header.data_offset;
    for (uint32_t i = 0; i < header.chunk_count; i++) {
        chunks[i].data_off = cursor;
        cursor += chunks[i].c.comp_len;
    }

    fout = open(out_path, O_WRONLY | O_CREAT | O_TRUNC, 0644);
    if (fout < 0) {
        cubeiaa_set_err(err, err_size, "open %s: %s", out_path, strerror(errno));
        rc = CUBEIAA_E_IO;
        goto out;
    }
    if (ftruncate(fout, (off_t)header.orig_size) != 0) {
        cubeiaa_set_err(err, err_size, "ftruncate %s: %s", out_path, strerror(errno));
        rc = CUBEIAA_E_IO;
        goto out;
    }

    nthreads = resolve_jobs(opts->jobs);
    uint32_t batch = batch_chunks(nthreads, header.chunk_size ? header.chunk_size : CUBEIAA_DEFAULT_CHUNK_SIZE);
    work_t w;
    memset(&w, 0, sizeof(w));
    w.fd = fd;
    w.fout = fout;
    w.opts = opts;
    w.engine = engine;
    w.chunks = chunks;
    pthread_mutex_init(&w.lock, NULL);
    for (uint32_t base = 0; base < header.chunk_count; base += batch) {
        uint32_t count = header.chunk_count - base < batch ? header.chunk_count - base : batch;
        if (run_batch(decompress_worker, &w, base, count, nthreads) != 0) {
            cubeiaa_set_err(err, err_size, "%s", w.err);
            rc = batch_failed(&w);
            pthread_mutex_destroy(&w.lock);
            goto out;
        }
    }
    pthread_mutex_destroy(&w.lock);
    for (uint32_t i = 0; i < header.chunk_count; i++) {
        s.raw_bytes += chunks[i].c.raw_len;
        s.comp_bytes += chunks[i].c.comp_len;
        if (chunks[i].c.flags & CUBEIAA_CHUNK_ZERO)
            s.zero_chunks++;
        else if (chunks[i].c.flags & CUBEIAA_CHUNK_STORED)
            s.stored_chunks++;
    }
    s.chunks = header.chunk_count;
    s.file_size = header.orig_size;
    cubeiaa_hw_retry_counts(&s.hw_retries, &s.hw_giveups);
    s.out_bytes = header.orig_size;
    s.seconds = now_sec() - t0;
    if (stats)
        *stats = s;

out:
    free(chunks);
    if (fout >= 0)
        close(fout);
    if (fd >= 0)
        close(fd);
    return rc;
}

/* ------------------------------------------------------ reading on demand */

struct cubeiaa_reader {
    int fd;
    cubeiaa_header_t header;
    chunk_t *chunks; /* header.chunk_count entries, by rising offset, data_off set */
    cubeiaa_codec_t *codec;
    int verify;
};

int cubeiaa_reader_open(cubeiaa_reader_t **reader, const char *path, const cubeiaa_opts_t *opts,
                        char *err, size_t err_size)
{
    cubeiaa_opts_t defaults;
    cubeiaa_reader_t *r;
    cubeiaa_chunk_t *index = NULL;
    uint64_t cursor;
    int engine = CUBEIAA_ENGINE_ZLIB, rc;

    if (!reader || !path)
        return CUBEIAA_E_ARG;
    if (!opts) {
        cubeiaa_default_opts(&defaults);
        opts = &defaults;
    }
    rc = resolve_engine(opts->engine, &engine);
    if (rc != CUBEIAA_OK) {
        cubeiaa_set_err(err, err_size, "engine %s is not available on this host",
                        cubeiaa_engine_name(opts->engine));
        return rc;
    }
    r = calloc(1, sizeof(*r));
    if (!r)
        return CUBEIAA_E_NOMEM;
    r->fd = -1;
    r->verify = opts->verify;
    r->fd = open(path, O_RDONLY);
    if (r->fd < 0) {
        cubeiaa_set_err(err, err_size, "open %s: %s", path, strerror(errno));
        rc = CUBEIAA_E_IO;
        goto out;
    }
    rc = cubeiaa_read_header(r->fd, &r->header, err, err_size);
    if (rc != CUBEIAA_OK)
        goto out;
    r->chunks = calloc(r->header.chunk_count ? (size_t)r->header.chunk_count : 1, sizeof(chunk_t));
    index = calloc(r->header.chunk_count ? (size_t)r->header.chunk_count : 1,
                   sizeof(cubeiaa_chunk_t));
    if (!r->chunks || !index) {
        rc = CUBEIAA_E_NOMEM;
        goto out;
    }
    rc = cubeiaa_read_index(r->fd, &r->header, index, err, err_size);
    if (rc != CUBEIAA_OK)
        goto out;
    cursor = r->header.data_offset;
    for (uint32_t i = 0; i < r->header.chunk_count; i++) {
        r->chunks[i].c = index[i];
        r->chunks[i].data_off = cursor;
        cursor += index[i].comp_len;
    }
    rc = cubeiaa_codec_open_opts(&r->codec, engine, opts);
    if (rc != CUBEIAA_OK) {
        cubeiaa_set_err(err, err_size, "cannot create the %s engine: %s",
                        cubeiaa_engine_name(engine), cubeiaa_strerror(rc));
        goto out;
    }
    *reader = r;
out:
    free(index);
    if (rc != CUBEIAA_OK)
        cubeiaa_reader_close(r);
    return rc;
}

void cubeiaa_reader_close(cubeiaa_reader_t *reader)
{
    if (!reader)
        return;
    if (reader->codec)
        cubeiaa_codec_close(reader->codec);
    if (reader->fd >= 0)
        close(reader->fd);
    free(reader->chunks);
    free(reader);
}

uint64_t cubeiaa_reader_size(const cubeiaa_reader_t *reader)
{
    return reader->header.orig_size;
}

uint32_t cubeiaa_reader_chunks(const cubeiaa_reader_t *reader)
{
    return reader->header.chunk_count;
}

/* The first chunk whose offset is at or after `off`, or the chunk count. */
static uint32_t chunk_from(const cubeiaa_reader_t *r, uint64_t off)
{
    uint32_t lo = 0, hi = r->header.chunk_count;

    while (lo < hi) {
        uint32_t mid = lo + (hi - lo) / 2;

        if (r->chunks[mid].c.offset < off)
            lo = mid + 1;
        else
            hi = mid;
    }
    return lo;
}

cubeiaa_at_t cubeiaa_reader_at(const cubeiaa_reader_t *reader, uint64_t off, uint32_t *index)
{
    uint32_t k = chunk_from(reader, off);

    /* k is the first chunk that starts at or after `off`: it holds `off` when
     * it starts exactly there, otherwise the chunk before it may. */
    if (k < reader->header.chunk_count && reader->chunks[k].c.offset == off) {
        *index = k;
    } else if (k > 0 && off < reader->chunks[k - 1].c.offset + reader->chunks[k - 1].c.raw_len) {
        *index = k - 1;
    } else {
        *index = k;
        return CUBEIAA_AT_HOLE;
    }
    return (reader->chunks[*index].c.flags & CUBEIAA_CHUNK_ZERO) ? CUBEIAA_AT_ZERO
                                                                 : CUBEIAA_AT_DATA;
}

uint64_t cubeiaa_reader_until(const cubeiaa_reader_t *reader, uint32_t index, cubeiaa_at_t at)
{
    if (at != CUBEIAA_AT_HOLE)
        return reader->chunks[index].c.offset + reader->chunks[index].c.raw_len;
    return index < reader->header.chunk_count ? reader->chunks[index].c.offset
                                              : reader->header.orig_size;
}

uint64_t cubeiaa_reader_chunk_offset(const cubeiaa_reader_t *reader, uint32_t index)
{
    return reader->chunks[index].c.offset;
}

uint32_t cubeiaa_reader_chunk_length(const cubeiaa_reader_t *reader, uint32_t index)
{
    return reader->chunks[index].c.raw_len;
}

uint32_t cubeiaa_reader_chunk_stored(const cubeiaa_reader_t *reader, uint32_t index)
{
    return reader->chunks[index].c.comp_len;
}

int cubeiaa_reader_decode(cubeiaa_reader_t *reader, uint32_t index, uint8_t *out,
                          uint32_t out_cap, uint32_t *out_len)
{
    chunk_t *c;
    uint8_t *cbuf;
    uint32_t n = 0;
    int rc;

    if (!reader || !out || !out_len || index >= reader->header.chunk_count)
        return CUBEIAA_E_ARG;
    c = &reader->chunks[index];
    if (out_cap < c->c.raw_len)
        return CUBEIAA_E_NOSUPPORT; /* the output buffer is too small, as for a buffer codec */
    if (c->c.flags & CUBEIAA_CHUNK_ZERO) {
        memset(out, 0, c->c.raw_len);
        *out_len = c->c.raw_len;
        return CUBEIAA_OK;
    }
    cbuf = malloc(c->c.comp_len);
    if (!cbuf)
        return CUBEIAA_E_NOMEM;
    if (read_full(reader->fd, cbuf, c->c.comp_len, c->data_off) != 0) {
        free(cbuf);
        return CUBEIAA_E_IO;
    }
    if (c->c.flags & CUBEIAA_CHUNK_STORED) {
        memcpy(out, cbuf, c->c.raw_len);
        n = c->c.raw_len;
        rc = CUBEIAA_OK;
    } else {
        rc = cubeiaa_decompress_buf(reader->codec, cbuf, c->c.comp_len, out, out_cap, &n);
    }
    free(cbuf);
    if (rc != CUBEIAA_OK)
        return rc;
    if (n != c->c.raw_len)
        return CUBEIAA_E_FORMAT;
    if (reader->verify && cubeiaa_crc32(out, c->c.raw_len) != c->c.crc)
        return CUBEIAA_E_CRC;
    *out_len = n;
    return CUBEIAA_OK;
}
