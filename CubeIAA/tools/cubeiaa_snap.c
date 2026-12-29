/* SPDX-License-Identifier: Apache-2.0 */
//
// cubeiaa snap: the pages a VM has modified, compressed where the memory lies.
//
// The hypervisor has the guest memory mapped and has the VM stopped for the
// snapshot. It names the ranges of memory the VM has modified since it was
// restored on a socket, as the Diff snapshot of Firecracker holds the pages
// that are dirty (Sabre, OSDI 2024), and this command reads them through
// /proc/<pid>/mem of the hypervisor and writes the stream, as compress writes
// it. The rest of the memory is left in the image the snapshot is taken
// against; a range that is all zeros is recorded as zero, for it differs from
// that image all the same. Nothing is written to the disk uncompressed and no
// clone of an earlier image is read. The file is not synced and does not end
// at the size of the memory: the hypervisor is kept waiting for neither, the
// caller makes the image of the stream.

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <poll.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>

#include "cubeiaa.h"
#include "cubeiaa_serve.h"
#include "cubeiaa_snap.h"

#define PROG "cubeiaa"

static double now_sec(void)
{
    struct timespec ts;

    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (double)ts.tv_sec + (double)ts.tv_nsec / 1e9;
}

static uint32_t get32(const uint8_t *p)
{
    return (uint32_t)p[0] | (uint32_t)p[1] << 8 | (uint32_t)p[2] << 16 | (uint32_t)p[3] << 24;
}

static uint64_t get64(const uint8_t *p)
{
    return (uint64_t)get32(p) | (uint64_t)get32(p + 4) << 32;
}

static void on_signal(int sig)
{
    (void)sig;
    cubeiaa_request_stop();
}

static int recv_regions(int cfd, cubeiaa_region_t **regions_out, uint32_t *nregions_out,
                        uint64_t *mem_bytes_out, char *err, size_t err_size)
{
    uint8_t *buf = malloc(SNAP_HEAD_BYTES + (size_t)SNAP_DIRTY_MAX_REGIONS * SNAP_REGION_BYTES);
    cubeiaa_region_t *regions;
    uint32_t n;
    ssize_t len;
    int status = -1;

    if (!buf) {
        snprintf(err, err_size, "out of memory");
        return -1;
    }
    do {
        len = recv(cfd, buf, SNAP_HEAD_BYTES + (size_t)SNAP_DIRTY_MAX_REGIONS * SNAP_REGION_BYTES,
                   MSG_CMSG_CLOEXEC);
    } while (len < 0 && errno == EINTR);
    if (len < 0) {
        snprintf(err, err_size, "recvmsg: %s", strerror(errno));
        goto out;
    }
    if (len < (ssize_t)SNAP_HEAD_BYTES || get32(buf) != SNAP_MAGIC ||
        get32(buf + 4) != SNAP_VERSION || get32(buf + 12) != SNAP_HEAD_BYTES) {
        snprintf(err, err_size, "the message from the hypervisor is not what snap expects");
        goto out;
    }
    n = get32(buf + 8);
    /* What a VM has modified may be nothing. */
    if (n > SNAP_DIRTY_MAX_REGIONS ||
        len != (ssize_t)(SNAP_HEAD_BYTES + n * SNAP_REGION_BYTES)) {
        snprintf(err, err_size, "the hypervisor named %u memory ranges, at most %u are taken", n,
                 SNAP_DIRTY_MAX_REGIONS);
        goto out;
    }
    regions = n ? calloc(n, sizeof(*regions)) : NULL;
    if (n && !regions) {
        snprintf(err, err_size, "out of memory");
        goto out;
    }
    for (uint32_t i = 0; i < n; i++) {
        const uint8_t *e = buf + SNAP_HEAD_BYTES + i * SNAP_REGION_BYTES;

        /* On the wire a region is the address it is mapped at in the
         * hypervisor, its length and where it starts in the image. */
        regions[i].source = get64(e);
        regions[i].length = get64(e + 8);
        regions[i].offset = get64(e + 16);
    }
    *regions_out = regions;
    *nregions_out = n;
    *mem_bytes_out = get64(buf + 16);
    status = 0;
out:
    free(buf);
    return status;
}

/* One byte: R when the file is written, E when it is not, and then the reason
 * as the next message. */
static void answer(int cfd, int ok, const char *why)
{
    if (write(cfd, ok ? "R" : "E", 1) != 1)
        return;
    if (!ok && why)
        (void)!write(cfd, why, strlen(why) < 255 ? strlen(why) : 255);
}

int cmd_snap(const struct snap_args *args)
{
    cubeiaa_region_t *regions = NULL;
    cubeiaa_stats_t st;
    struct sigaction sa;
    pid_t pid = 0;
    uint64_t mem_bytes = 0;
    uint32_t nregions = 0;
    char err[512];
    int lfd = -1, cfd = -1, mfd = -1, status = 1;
    int engine = args->opts->engine;
    double t0 = now_sec();

    lfd = serve_listen_on(args->sock, err, sizeof(err));
    if (lfd < 0) {
        fprintf(stderr, "%s: snap: %s\n", PROG, err);
        goto out;
    }
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = on_signal;
    sigaction(SIGTERM, &sa, NULL);
    sigaction(SIGINT, &sa, NULL);
    sigaction(SIGHUP, &sa, NULL);
    fprintf(stderr, "%s: snap: waiting on %s\n", PROG, args->sock);
    for (;;) {
        struct pollfd p = {.fd = lfd, .events = POLLIN};
        int ready;

        /* Asked to stop while waiting: there is nothing to finish. */
        if (cubeiaa_stop_requested()) {
            fprintf(stderr, "%s: snap: asked to stop while waiting\n", PROG);
            status = 0;
            goto out;
        }
        ready = poll(&p, 1, args->wait ? (int)(args->wait * 1000u) : -1);
        if (ready < 0) {
            if (errno == EINTR)
                continue;
            fprintf(stderr, "%s: snap: poll: %s\n", PROG, strerror(errno));
            goto out;
        }
        if (ready == 0) {
            fprintf(stderr, "%s: snap: no hypervisor came within %u s, leaving\n", PROG,
                    args->wait);
            goto out;
        }
        cfd = accept4(lfd, NULL, NULL, SOCK_CLOEXEC);
        if (cfd >= 0)
            break;
        if (errno != EINTR) {
            fprintf(stderr, "%s: snap: accept: %s\n", PROG, strerror(errno));
            goto out;
        }
    }
    if (recv_regions(cfd, &regions, &nregions, &mem_bytes, err, sizeof(err)) != 0 ||
        peer_pid(cfd, &pid, err, sizeof(err)) != 0) {
        fprintf(stderr, "%s: snap: %s\n", PROG, err);
        answer(cfd, 0, err);
        goto out;
    }
    {
        char path[64];

        snprintf(path, sizeof(path), "/proc/%ld/mem", (long)pid);
        mfd = open(path, O_RDONLY);
        if (mfd < 0) {
            snprintf(err, sizeof(err), "cannot read the memory of the hypervisor (pid %ld): %s",
                     (long)pid, strerror(errno));
            fprintf(stderr, "%s: snap: %s\n", PROG, err);
            answer(cfd, 0, err);
            goto out;
        }
    }

    /* How long the compression takes is counted from here, not from the start:
     * the hypervisor comes when it is asked for a snapshot. */
    t0 = now_sec();
    if (cubeiaa_compress_spans(mfd, regions, nregions, mem_bytes, args->out, args->opts, &st, err,
                               sizeof(err)) != CUBEIAA_OK) {
        fprintf(stderr, "%s: snap: %s\n", PROG, err);
        answer(cfd, 0, err);
        goto out;
    }
    answer(cfd, 1, NULL);
    status = 0;

out:
    if (status == 0) {
        if (engine == CUBEIAA_ENGINE_AUTO)
            engine = cubeiaa_engine_available(CUBEIAA_ENGINE_IAA) ? CUBEIAA_ENGINE_IAA
                                                                  : CUBEIAA_ENGINE_ZLIB;
        printf("snap engine=%s image_bytes=%" PRIu64 " chunks=%u zero_chunks=%u stored_chunks=%u "
               "regions=%u raw_bytes=%" PRIu64 " comp_bytes=%" PRIu64 " seconds=%.3f\n",
               cubeiaa_engine_name(engine), st.file_size, st.chunks, st.zero_chunks, st.stored_chunks,
               nregions, st.raw_bytes, st.comp_bytes, now_sec() - t0);
        fflush(stdout);
    }
    if (lfd >= 0)
        unlink(args->sock);
    if (cfd >= 0)
        close(cfd);
    if (mfd >= 0)
        close(mfd);
    if (lfd >= 0)
        close(lfd);
    free(regions);
    return status;
}
