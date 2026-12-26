/* SPDX-License-Identifier: Apache-2.0 */
/* cubeiaa serve: wait for a hypervisor to connect, then write the pages a VM
 * has modified, as a snapshot holds them compressed, into the memory of the
 * VM before it starts.
 *
 * The image holds only the pages a VM has modified since it was restored from
 * a raw image, as snap writes it. The hypervisor maps that image as the VM's
 * memory, as it does for a VM restored from a raw snapshot, and sends the
 * message snap gets, with the magic 0x445A434C ("LZCD"), and the regions of
 * its memory, without descriptors. This process decodes every chunk of the
 * image and writes it through /proc/<pid>/mem of the hypervisor where its
 * offset lies in that memory: the pages the guest had modified are then in
 * place, and the others are still the image's. A chunk that is recorded as
 * zero writes zeros, for those pages were zeroed by the guest and must not be
 * left with what the image holds. It answers 'R' once everything is written,
 * and leaves.
 *
 * Protocol, all little-endian, on a sequenced-packet Unix socket. The
 * hypervisor sends one message:
 *   u32 magic   0x445A434C ("LZCD")
 *   u32 version 1
 *   u32 regions number of entries that follow the fixed part
 *   u32 bytes   size of the fixed part, 32
 *   u64 mem_bytes  size of the guest memory
 *   u64 reserved   0
 *   regions times: u64 address in the hypervisor, u64 length, u64 offset of
 *   that range in the image.
 * This process then asks the hypervisor to remap the ranges the chunks are
 * written to as anonymous memory (ask_map_anon), which it acknowledges one
 * batch at a time, and answers with one byte: 'R' once everything is written,
 * or 'E' followed by the reason when it is not. */
#define _GNU_SOURCE
#include "cubeiaa_serve.h"

#include "cubeiaa_snap.h"

#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

#define PROG "cubeiaa"
#define PAGE 4096UL

struct region {
    uint64_t hva;        /* where the VM maps this range */
    uint64_t len;
    uint64_t file_offset; /* where the range lies in the original memory image */
};

static double now_sec(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec + ts.tv_nsec / 1e9;
}

static uint32_t get32(const uint8_t *p)
{
    return (uint32_t)p[0] | (uint32_t)p[1] << 8 | (uint32_t)p[2] << 16 | (uint32_t)p[3] << 24;
}

static uint64_t get64(const uint8_t *p)
{
    return (uint64_t)get32(p) | (uint64_t)get32(p + 4) << 32;
}

int serve_listen_on(const char *path, char *err, size_t err_size)
{
    struct sockaddr_un un;
    int fd;

    if (strlen(path) >= sizeof(un.sun_path)) {
        snprintf(err, err_size, "socket path %s is longer than %zu bytes", path,
                 sizeof(un.sun_path) - 1);
        return -1;
    }
    fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_CLOEXEC, 0);
    if (fd < 0) {
        snprintf(err, err_size, "socket: %s", strerror(errno));
        return -1;
    }
    memset(&un, 0, sizeof(un));
    un.sun_family = AF_UNIX;
    strncpy(un.sun_path, path, sizeof(un.sun_path) - 1);
    unlink(path); /* left behind by an earlier run */
    if (bind(fd, (struct sockaddr *)&un, sizeof(un)) != 0 || listen(fd, 1) != 0) {
        snprintf(err, err_size, "listen on %s: %s", path, strerror(errno));
        close(fd);
        return -1;
    }
    return fd;
}

static int pwrite_all(int fd, const void *buf, size_t len, off_t off)
{
    const uint8_t *p = buf;

    while (len > 0) {
        ssize_t n = pwrite(fd, p, len, off);

        if (n < 0) {
            if (errno == EINTR)
                continue;
            return -1;
        }
        if (n == 0) {
            errno = EIO;
            return -1;
        }
        p += n;
        off += n;
        len -= (size_t)n;
    }
    return 0;
}

/* Ask the kernel to read the entire stream into the page cache, while the
 * hypervisor is waited for: the stream is one short sequence of chunks, and
 * the decode that follows reads it from one end to the other without a wait
 * for the disk at every chunk. Nothing is kept in this process: the pages are
 * the page cache of the file and are the kernel's to drop. */
static void read_package_ahead(const char *path)
{
    struct stat st;
    int fd = open(path, O_RDONLY);

    if (fd < 0)
        return;
    if (fstat(fd, &st) == 0 && st.st_size > 0)
        (void)readahead(fd, 0, (size_t)st.st_size);
    close(fd);
}

int peer_pid(int cfd, pid_t *pid_out, char *err, size_t err_size)
{
    struct ucred cred;
    socklen_t len = sizeof(cred);

    if (getsockopt(cfd, SOL_SOCKET, SO_PEERCRED, &cred, &len) != 0) {
        snprintf(err, err_size, "SO_PEERCRED: %s", strerror(errno));
        return -1;
    }
    *pid_out = cred.pid;
    return 0;
}

/* What the hypervisor sends: the message snap gets, with its magic, and no
 * descriptor. */
static int recv_dirty_hello(int cfd, struct region **regions_out, uint32_t *nregions_out,
                            uint64_t *mem_bytes_out, char *err, size_t err_size)
{
    uint8_t *buf;
    struct region *regions = NULL;
    uint32_t n;
    ssize_t len;
    int status = -1;

    buf = malloc(SNAP_HEAD_BYTES + (size_t)SNAP_DIRTY_MAX_REGIONS * SNAP_REGION_BYTES);
    if (!buf) {
        snprintf(err, err_size, "out of memory");
        return -1;
    }
    do {
        len = recv(cfd, buf, SNAP_HEAD_BYTES + (size_t)SNAP_DIRTY_MAX_REGIONS * SNAP_REGION_BYTES, 0);
    } while (len < 0 && errno == EINTR);
    if (len < 0) {
        snprintf(err, err_size, "recv: %s", strerror(errno));
        goto out;
    }
    if (len < (ssize_t)SNAP_HEAD_BYTES || get32(buf) != SNAP_DIRTY_MAGIC ||
        get32(buf + 4) != SNAP_VERSION || get32(buf + 12) != SNAP_HEAD_BYTES) {
        snprintf(err, err_size, "the message from the hypervisor is not what serve expects");
        goto out;
    }
    n = get32(buf + 8);
    if (n == 0 || n > SNAP_DIRTY_MAX_REGIONS ||
        len != (ssize_t)(SNAP_HEAD_BYTES + n * SNAP_REGION_BYTES)) {
        snprintf(err, err_size, "the hypervisor named %u memory regions", n);
        goto out;
    }
    regions = calloc(n, sizeof(*regions));
    if (!regions) {
        snprintf(err, err_size, "out of memory");
        goto out;
    }
    for (uint32_t i = 0; i < n; i++) {
        const uint8_t *e = buf + SNAP_HEAD_BYTES + i * SNAP_REGION_BYTES;

        regions[i].hva = get64(e);
        regions[i].len = get64(e + 8);
        regions[i].file_offset = get64(e + 16);
        if (regions[i].len == 0 ||
            (regions[i].hva | regions[i].len | regions[i].file_offset) & (PAGE - 1)) {
            snprintf(err, err_size, "memory region %u is not made of whole pages", i);
            goto out;
        }
    }
    *regions_out = regions;
    *nregions_out = n;
    *mem_bytes_out = get64(buf + 16);
    status = 0;
out:
    if (status != 0)
        free(regions);
    free(buf);
    return status;
}

/* The region of the hypervisor's memory in which the image offset lies. */
static const struct region *region_of_offset(const struct region *regions, uint32_t n, uint64_t off)
{
    for (uint32_t i = 0; i < n; i++)
        if (off >= regions[i].file_offset && off - regions[i].file_offset < regions[i].len)
            return &regions[i];
    return NULL;
}

static void put32(uint8_t *p, uint32_t v)
{
    p[0] = (uint8_t)v;
    p[1] = (uint8_t)(v >> 8);
    p[2] = (uint8_t)(v >> 16);
    p[3] = (uint8_t)(v >> 24);
}

static void put64(uint8_t *p, uint64_t v)
{
    put32(p, (uint32_t)v);
    put32(p + 4, (uint32_t)(v >> 32));
}

/* Ask the hypervisor to remap the target ranges of all chunks as anonymous
 * MAP_PRIVATE pages before we write to /proc/<pid>/mem. Otherwise every write
 * into an unfaulted MAP_PRIVATE file page triggers do_cow_fault(), which reads
 * the old base page (plus readahead) from disk only for us to overwrite it.
 *
 * Wire message: byte 0 = 'M', bytes 1..3 = 0, bytes 4..7 = count (u32 LE),
 * followed by `count` (hva: u64 LE, len: u64 LE) pairs; sent in batches of at
 * most SNAP_DIRTY_MAX_REGIONS. The hypervisor answers one byte 'K' per batch. */
static int ask_map_anon(int cfd, const cubeiaa_reader_t *reader, const struct region *regions,
                        uint32_t nregions, char *err, size_t err_size)
{
    uint32_t nchunks = cubeiaa_reader_chunks(reader);
    struct { uint64_t hva, len; } *spans = NULL;
    uint8_t *msg = NULL;
    uint32_t nspans = 0;
    int status = -1;

    if (nchunks == 0)
        return 0;
    spans = malloc((size_t)nchunks * sizeof(*spans));
    msg = malloc(8 + (size_t)SNAP_DIRTY_MAX_REGIONS * 16);
    if (!spans || !msg) {
        snprintf(err, err_size, "out of memory");
        goto out;
    }
    for (uint32_t i = 0; i < nchunks; i++) {
        uint64_t off = cubeiaa_reader_chunk_offset(reader, i);
        uint32_t len = cubeiaa_reader_chunk_length(reader, i);
        const struct region *r = region_of_offset(regions, nregions, off);
        uint64_t hva;

        if (!r || off + len > r->file_offset + r->len) {
            snprintf(err, err_size,
                     "chunk %u lies at %" PRIu64 ", outside the memory the hypervisor named", i, off);
            goto out;
        }
        hva = r->hva + (off - r->file_offset);
        if (nspans > 0 && spans[nspans - 1].hva + spans[nspans - 1].len == hva) {
            spans[nspans - 1].len += len;
        } else {
            spans[nspans].hva = hva;
            spans[nspans].len = len;
            nspans++;
        }
    }
    for (uint32_t base = 0; base < nspans; base += SNAP_DIRTY_MAX_REGIONS) {
        uint32_t batch = nspans - base;
        size_t mlen;
        char ack = 0;
        ssize_t n;

        if (batch > SNAP_DIRTY_MAX_REGIONS)
            batch = SNAP_DIRTY_MAX_REGIONS;
        msg[0] = 'M';
        msg[1] = msg[2] = msg[3] = 0;
        put32(msg + 4, batch);
        for (uint32_t j = 0; j < batch; j++) {
            put64(msg + 8 + (size_t)j * 16, spans[base + j].hva);
            put64(msg + 8 + (size_t)j * 16 + 8, spans[base + j].len);
        }
        mlen = 8 + (size_t)batch * 16;
        do {
            n = send(cfd, msg, mlen, MSG_NOSIGNAL);
        } while (n < 0 && errno == EINTR);
        if (n != (ssize_t)mlen) {
            snprintf(err, err_size, "send map-anon request: %s", strerror(errno));
            goto out;
        }
        do {
            n = recv(cfd, &ack, 1, 0);
        } while (n < 0 && errno == EINTR);
        if (n != 1 || ack != 'K') {
            snprintf(err, err_size, "hypervisor did not accept map-anon request (got %c)",
                     n == 1 ? ack : '?');
            goto out;
        }
    }
    status = 0;
out:
    free(msg);
    free(spans);
    return status;
}

/* Write what the VM has modified into the memory of the hypervisor before the
 * VM starts. The image must not be larger than the memory. `written` and
 * `software_chunks` say how many bytes were written and how many chunks the
 * accelerator did not take. */
static int fill_dirty(int cfd, const char *path, pid_t pid, const struct region *regions,
                      uint32_t nregions, uint64_t mem_bytes, const cubeiaa_opts_t *opts,
                      cubeiaa_stats_t *st, uint64_t *written, uint32_t *software_chunks, char *err,
                      size_t err_size)
{
    cubeiaa_reader_t *reader = NULL, *software = NULL;
    uint8_t *buf = NULL;
    char mem[64], why[128] = "";
    uint32_t nchunks, cap = 0, in_software = 0;
    uint64_t total = 0;
    int mfd = -1, rc;

    memset(st, 0, sizeof(*st));
    if (cubeiaa_reader_open(&reader, path, opts, err, err_size) != CUBEIAA_OK)
        return -1;
    st->file_size = cubeiaa_reader_size(reader);
    nchunks = st->chunks = cubeiaa_reader_chunks(reader);
    for (uint32_t i = 0; i < nchunks; i++) {
        uint32_t len = cubeiaa_reader_chunk_length(reader, i), stored = cubeiaa_reader_chunk_stored(reader, i);

        if (len > cap)
            cap = len;
        st->raw_bytes += len;
        if (stored == 0)
            st->zero_chunks++;
        else {
            st->comp_bytes += stored;
            if (stored == len)
                st->stored_chunks++;
        }
    }
    if (st->file_size > mem_bytes) {
        snprintf(err, err_size, "the image is %" PRIu64 " bytes, the memory given is %" PRIu64,
                 st->file_size, mem_bytes);
        goto bad;
    }
    buf = malloc(cap ? cap : PAGE);
    if (!buf) {
        snprintf(err, err_size, "out of memory");
        goto bad;
    }
    snprintf(mem, sizeof(mem), "/proc/%ld/mem", (long)pid);
    mfd = open(mem, O_RDWR);
    if (mfd < 0) {
        snprintf(err, err_size, "cannot write the memory of the hypervisor (pid %ld): %s",
                 (long)pid, strerror(errno));
        goto bad;
    }
    if (ask_map_anon(cfd, reader, regions, nregions, err, err_size) != 0)
        goto bad;
    rc = CUBEIAA_OK;
    for (uint32_t i = 0; i < nchunks && rc == CUBEIAA_OK; i++) {
        uint64_t off = cubeiaa_reader_chunk_offset(reader, i);
        uint32_t len = cubeiaa_reader_chunk_length(reader, i), got = 0;
        const struct region *r = region_of_offset(regions, nregions, off);
        uint64_t hva;

        if (!r || off + len > r->file_offset + r->len) {
            snprintf(err, err_size,
                     "chunk %u lies at %" PRIu64 ", outside the memory the hypervisor named", i, off);
            rc = CUBEIAA_E_FORMAT;
            break;
        }
        hva = r->hva + (off - r->file_offset);
        rc = cubeiaa_reader_decode(reader, i, buf, cap, &got);
        if (rc == CUBEIAA_E_ENGINE || rc == CUBEIAA_E_NOSUPPORT) {
            /* The accelerator did not take the job. The VM is waiting for
             * this chunk before it may start, and nothing else can give it a
             * correct one: decode it in software. */
            cubeiaa_opts_t sw;

            cubeiaa_default_opts(&sw);
            sw.engine = CUBEIAA_ENGINE_ZLIB;
            sw.verify = opts->verify;
            if (!software &&
                cubeiaa_reader_open(&software, path, &sw, why, sizeof(why)) != CUBEIAA_OK) {
                snprintf(err, err_size,
                         "the accelerator did not decode chunk %u (%s) and the software engine "
                         "cannot be started: %s",
                         i, cubeiaa_strerror(rc), why);
                break;
            }
            rc = cubeiaa_reader_decode(software, i, buf, cap, &got);
            in_software++;
        }
        if (rc != CUBEIAA_OK) {
            snprintf(err, err_size, "chunk %u at offset %" PRIu64 ": %s", i, off,
                     cubeiaa_strerror(rc));
            break;
        }
        if (got != len) {
            snprintf(err, err_size, "chunk %u at offset %" PRIu64 " came back as %u bytes, not %u",
                     i, off, got, len);
            rc = CUBEIAA_E_FORMAT;
            break;
        }
        if (pwrite_all(mfd, buf, len, (off_t)hva) != 0) {
            snprintf(err, err_size, "cannot write the memory of the hypervisor at %llx: %s",
                     (unsigned long long)hva, strerror(errno));
            rc = CUBEIAA_E_IO;
            break;
        }
        total += len;
    }
    st->out_bytes = total;
    *written = total;
    *software_chunks = in_software;
    cubeiaa_reader_close(software);
    cubeiaa_reader_close(reader);
    free(buf);
    close(mfd);
    return rc == CUBEIAA_OK ? 0 : -1;
bad:
    cubeiaa_reader_close(reader);
    free(buf);
    if (mfd >= 0)
        close(mfd);
    return -1;
}

int cmd_serve(const struct serve_args *args)
{
    struct region *regions = NULL;
    cubeiaa_stats_t st;
    uint64_t mem_bytes = 0, written = 0;
    uint32_t nregions = 0, software_chunks = 0;
    pid_t pid = 0;
    char err[256];
    int lfd = -1, cfd = -1, status = 1, filled = 0;
    int engine = args->opts->engine;
    double t0 = now_sec();

    if (args->readahead)
        read_package_ahead(args->path);
    lfd = serve_listen_on(args->sock, err, sizeof(err));
    if (lfd < 0) {
        fprintf(stderr, "%s: serve: %s\n", PROG, err);
        goto out;
    }
    fprintf(stderr, "%s: serve: waiting on %s\n", PROG, args->sock);
    for (;;) {
        struct pollfd p = {.fd = lfd, .events = POLLIN};
        int ready;

        /* Asked to stop while waiting: there is nothing to finish. */
        if (cubeiaa_stop_requested()) {
            fprintf(stderr, "%s: serve: asked to stop while waiting\n", PROG);
            goto stopped;
        }
        ready = poll(&p, 1, args->wait ? (int)(args->wait * 1000u) : -1);

        if (ready < 0) {
            if (errno == EINTR)
                continue;
            fprintf(stderr, "%s: serve: poll: %s\n", PROG, strerror(errno));
            goto out;
        }
        if (ready == 0) {
            /* Nothing came: the VM was not started. Waiting for ever would
             * only leave this process behind. */
            fprintf(stderr, "%s: serve: no hypervisor came within %u s, leaving\n", PROG,
                    args->wait);
            goto stopped;
        }
        cfd = accept4(lfd, NULL, NULL, SOCK_CLOEXEC);
        if (cfd >= 0)
            break;
        if (errno != EINTR) {
            fprintf(stderr, "%s: serve: accept: %s\n", PROG, strerror(errno));
            goto out;
        }
    }
    signal(SIGPIPE, SIG_IGN);
    if (recv_dirty_hello(cfd, &regions, &nregions, &mem_bytes, err, sizeof(err)) != 0 ||
        peer_pid(cfd, &pid, err, sizeof(err)) != 0) {
        fprintf(stderr, "%s: serve: %s\n", PROG, err);
        if (write(cfd, "E", 1) == 1)
            (void)!write(cfd, err, strlen(err) < 255 ? strlen(err) : 255);
        goto out;
    }
    /* How long the writing takes is counted from here, not from the start:
     * the hypervisor comes when the VM is started. */
    t0 = now_sec();
    if (fill_dirty(cfd, args->path, pid, regions, nregions, mem_bytes, args->opts, &st, &written,
                   &software_chunks, err, sizeof(err)) != 0) {
        fprintf(stderr, "%s: serve: %s\n", PROG, err);
        if (write(cfd, "E", 1) == 1)
            (void)!write(cfd, err, strlen(err) < 255 ? strlen(err) : 255);
        goto out;
    }
    filled = 1;
    status = write(cfd, "R", 1) == 1 ? 0 : 1;
    goto out;
stopped:
    status = 0;
out:
    if (engine == CUBEIAA_ENGINE_AUTO)
        engine = cubeiaa_engine_available(CUBEIAA_ENGINE_IAA) ? CUBEIAA_ENGINE_IAA
                                                              : CUBEIAA_ENGINE_ZLIB;
    /* Nothing to tell when the hypervisor's message was not understood. */
    if (filled) {
        printf("serve engine=%s image_bytes=%" PRIu64 " chunks=%u zero_chunks=%u "
               "raw_bytes=%" PRIu64 " comp_bytes=%" PRIu64 " written_bytes=%" PRIu64
               " regions=%u software_chunks=%u seconds=%.3f\n",
               cubeiaa_engine_name(engine), st.file_size, st.chunks, st.zero_chunks, st.raw_bytes,
               st.comp_bytes, written, nregions, software_chunks, now_sec() - t0);
        fflush(stdout);
    }
    if (lfd >= 0)
        unlink(args->sock);
    if (cfd >= 0)
        close(cfd);
    free(regions);
    if (lfd >= 0)
        close(lfd);
    return status;
}
