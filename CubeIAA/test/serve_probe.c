/* SPDX-License-Identifier: Apache-2.0 */
/* serve_probe: stands in for the hypervisor in the test of `cubeiaa snap`
 * and of `cubeiaa serve`.
 *
 *   serve_probe <socket> <expected image> snapdirty
 *   serve_probe <socket> <expected image> snapdirty0
 *   serve_probe <socket> <expected image> snapdirtybad
 *   serve_probe <socket> <expected image> dirtyfill
 *
 * `snapdirty` is the hypervisor's side of `cubeiaa snap`: it maps 12 MiB of
 * guest memory, modifies five ranges of it as a guest would, names them on
 * the socket and waits for the answer. What the snapshot must hold, those
 * ranges over zeros, is written to <expected image>, followed by the ranges
 * themselves as 16 bytes each, for the check that follows. With `snapdirty0`
 * the VM has modified nothing; with `snapdirtybad` one range is not made of
 * whole pages and the answer must be a refusal.
 * `dirtyfill` is the hypervisor's side of `cubeiaa serve`: it maps 12 MiB of
 * memory holding another image, names it on the socket, does what serve asks
 * of it until the answer comes, and then checks that the modified ranges hold
 * what was snapshotted and that not one byte outside them is touched. The
 * ranges are read from the end of the file `snapdirty` wrote.
 *
 * Exit status 0 when all is as it should be. */
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>

#define PAGE 4096UL
#define SERVE_HEAD_BYTES 32U
#define SNAP_MAGIC 0x53435A4CU      /* what snap expects, "LZCS" */
#define SNAP_DIRTY_MAGIC 0x445A434CU /* what serve expects, "LZCD" */
#define DIRTY_MAX_REGIONS 2048U
#define MIB (1024ULL * 1024)

static uint64_t seed;

static uint64_t rnd(void)
{
    seed = seed * 6364136223846793005ULL + 1442695040888963407ULL;
    return seed >> 11;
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

static int connect_to(const char *path)
{
    struct sockaddr_un un;
    int sock = socket(AF_UNIX, SOCK_SEQPACKET, 0);

    if (sock < 0)
        return -1;
    memset(&un, 0, sizeof(un));
    un.sun_family = AF_UNIX;
    strncpy(un.sun_path, path, sizeof(un.sun_path) - 1);
    if (connect(sock, (struct sockaddr *)&un, sizeof(un)) != 0) {
        perror("connect");
        close(sock);
        return -1;
    }
    return sock;
}

/* The pages a VM has modified in 12 MiB of memory: the first three pages, two
 * pages from 32 KiB on, 2 MiB starting one page before the second 4 MiB chunk
 * (so that the range straddles the 4 MiB grid and splits into two non-whole
 * chunks), eight pages in the middle of the memory, and three pages near the
 * end that the VM has zeroed. Everything else is as the image the VM was
 * restored from holds it. */
#define DIRTY_MEM (12 * MIB)
#define BASE_BYTE 0xBB
static const struct { uint64_t off, len; } dirty[] = {
    {0, 3 * PAGE},
    {8 * PAGE, 2 * PAGE},
    {4 * MIB - PAGE, 2 * MIB},
    {8 * MIB, 8 * PAGE},
    {10 * MIB + 8 * PAGE, 3 * PAGE}, /* zeros */
};
#define NDIRTY (sizeof(dirty) / sizeof(dirty[0]))

static void fill_dirty_pages(uint8_t *m)
{
    for (size_t i = 0; i < NDIRTY; i++) {
        uint8_t *p, *end = m + dirty[i].off + dirty[i].len;

        if (i == NDIRTY - 1) {
            memset(m + dirty[i].off, 0, dirty[i].len);
            continue;
        }
        for (p = m + dirty[i].off; p < end; p += 8)
            *(uint64_t *)p = rnd();
    }
}

/* mode 0: the ranges as they are; mode 1: none at all (the VM has modified
 * nothing); mode 2: one range is not made of whole pages, and must be refused. */
static int snap_dirty_mode(const char *sock_path, const char *expect_path, int mode)
{
    uint8_t *buf = calloc(DIRTY_MAX_REGIONS + 1, 24);
    uint8_t *m;
    uint64_t base;
    size_t n = mode == 1 ? 0 : mode == 2 ? 1 : NDIRTY;
    int sock = -1, status = 1, fd;
    char why[256] = "", answer = 0;
    ssize_t got;

    if (!buf)
        return 1;
    m = mmap(NULL, DIRTY_MEM, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (m == MAP_FAILED) {
        perror("mmap");
        return 1;
    }
    fill_dirty_pages(m);
    base = (uint64_t)(uintptr_t)m;
    if ((fd = open(expect_path, O_WRONLY | O_CREAT | O_TRUNC, 0644)) >= 0) {
        /* What must come back, with the ranges marked at the end of the file
         * for the check that follows: 16 bytes per range (none when mode == 1). */
        size_t nrec = mode == 1 ? 0 : NDIRTY;
        uint8_t *expect = calloc(1, DIRTY_MEM + nrec * 16);

        if (expect) {
            for (size_t i = 0; i < nrec; i++)
                memcpy(expect + dirty[i].off, m + dirty[i].off, dirty[i].len);
            for (size_t i = 0; i < nrec; i++) {
                memcpy(expect + DIRTY_MEM + i * 16, &dirty[i].off, 8);
                memcpy(expect + DIRTY_MEM + i * 16 + 8, &dirty[i].len, 8);
            }
            if (write(fd, expect, DIRTY_MEM + nrec * 16) < 0)
                perror("write");
            free(expect);
        }
        close(fd);
    }
    memset(buf, 0, 32);
    put32(buf, SNAP_MAGIC);
    put32(buf + 4, 1); /* version */
    put32(buf + 8, n);
    put32(buf + 12, SERVE_HEAD_BYTES);
    put64(buf + 16, DIRTY_MEM);
    for (size_t i = 0; i < n; i++) {
        uint8_t *e = buf + SERVE_HEAD_BYTES + i * 24;

        put64(e, base + dirty[i].off);
        put64(e + 8, dirty[i].len + (mode == 2 ? 1 : 0));
        put64(e + 16, dirty[i].off);
    }
    if ((sock = connect_to(sock_path)) < 0)
        goto out;
    if (send(sock, buf, SERVE_HEAD_BYTES + n * 24, 0) != (ssize_t)(SERVE_HEAD_BYTES + n * 24)) {
        perror("send");
        goto out;
    }
    got = recv(sock, &answer, 1, 0);
    if (mode == 2) {
        if (got == 1 && answer == 'E') {
            printf("snap refused what is not made of whole pages\n");
            status = 0;
        } else {
            fprintf(stderr, "snap answered %c to a range that is not whole pages\n",
                    got == 1 ? answer : '?');
        }
    } else if (got == 1 && answer == 'R') {
        status = 0;
    } else {
        (void)!recv(sock, why, sizeof(why) - 1, 0);
        fprintf(stderr, "snap did not write the ranges: %s\n", why);
    }
out:
    if (sock >= 0)
        close(sock);
    munmap(m, DIRTY_MEM);
    free(buf);
    return status;
}

/* The hypervisor's side of serve: the memory is mapped and holds the image
 * the VM was restored from; once the answer comes, the modified ranges hold
 * what was snapshotted and nothing else has been touched. The ranges are read
 * from the end of the file snap_dirty_mode wrote. */
static int dirty_fill_mode(const char *sock_path, const char *expect_path)
{
    uint8_t buf[SERVE_HEAD_BYTES + 24], *m, *expect, *p;
    struct { uint64_t off, len; } ranges[NDIRTY];
    struct stat st;
    uint64_t base;
    size_t nranges = 0, bad = 0, bytes = 0;
    int sock = -1, fd, status = 1;
    char answer = 0;
    ssize_t got;

    if ((fd = open(expect_path, O_RDONLY)) < 0 || fstat(fd, &st) != 0 ||
        (st.st_size != (off_t)DIRTY_MEM && st.st_size != (off_t)(DIRTY_MEM + NDIRTY * 16))) {
        fprintf(stderr, "%s: not what snap_dirty_mode wrote\n", expect_path);
        return 1;
    }
    nranges = (size_t)(st.st_size - (off_t)DIRTY_MEM) / 16;
    expect = malloc(st.st_size);
    if (!expect || read(fd, expect, st.st_size) != st.st_size) {
        perror("read");
        return 1;
    }
    close(fd);
    if (nranges > 0)
        memcpy(ranges, expect + DIRTY_MEM, nranges * 16);
    m = mmap(NULL, DIRTY_MEM, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (m == MAP_FAILED) {
        perror("mmap");
        return 1;
    }
    memset(m, BASE_BYTE, DIRTY_MEM);
    base = (uint64_t)(uintptr_t)m;
    memset(buf, 0, sizeof(buf));
    put32(buf, SNAP_DIRTY_MAGIC);
    put32(buf + 4, 1); /* version */
    put32(buf + 8, 1);
    put32(buf + 12, SERVE_HEAD_BYTES);
    put64(buf + 16, DIRTY_MEM);
    put64(buf + SERVE_HEAD_BYTES, base);
    put64(buf + SERVE_HEAD_BYTES + 8, DIRTY_MEM);
    put64(buf + SERVE_HEAD_BYTES + 16, 0);
    if ((sock = connect_to(sock_path)) < 0)
        goto out;
    if (send(sock, buf, sizeof(buf), 0) != (ssize_t)sizeof(buf)) {
        perror("send");
        goto out;
    }
    {
        size_t rcap = 8 + (size_t)DIRTY_MAX_REGIONS * 16;
        uint8_t *rbuf = malloc(rcap);

        if (!rbuf)
            goto out;
        for (;;) {
            got = recv(sock, rbuf, rcap, 0);
            if (got == 1 && rbuf[0] == 'R') {
                answer = 'R';
                break;
            }
            if (got >= 8 && rbuf[0] == 'M') {
                uint32_t count = (uint32_t)rbuf[4] | ((uint32_t)rbuf[5] << 8) |
                                 ((uint32_t)rbuf[6] << 16) | ((uint32_t)rbuf[7] << 24);
                if (got != (ssize_t)(8 + (size_t)count * 16)) {
                    fprintf(stderr, "serve sent a truncated map-anon message\n");
                    free(rbuf);
                    goto out;
                }
                for (uint32_t i = 0; i < count; i++) {
                    const uint8_t *e = rbuf + 8 + (size_t)i * 16;
                    uint64_t hva = 0, len = 0;

                    memcpy(&hva, e, 8);
                    memcpy(&len, e + 8, 8);
                    if (mmap((void *)(uintptr_t)hva, (size_t)len, PROT_READ | PROT_WRITE,
                             MAP_PRIVATE | MAP_ANONYMOUS | MAP_FIXED, -1, 0) == MAP_FAILED) {
                        perror("mmap MAP_FIXED");
                        free(rbuf);
                        goto out;
                    }
                }
                if (send(sock, "K", 1, 0) != 1) {
                    perror("send K");
                    free(rbuf);
                    goto out;
                }
                continue;
            }
            fprintf(stderr, "serve answered %c (got=%zd)\n", got >= 1 ? (char)rbuf[0] : '?', got);
            free(rbuf);
            goto out;
        }
        free(rbuf);
    }
    if (answer != 'R') {
        goto out;
    }
    /* Every page: what the image has in the modified ranges, the image's own
     * byte everywhere else. */
    for (uint64_t off = 0; off < DIRTY_MEM; off += PAGE) {
        size_t i;
        int modified = 0;

        for (i = 0; i < nranges; i++)
            if (off >= ranges[i].off && off < ranges[i].off + ranges[i].len)
                modified = 1;
        if (modified) {
            bytes += PAGE;
            if (memcmp(m + off, expect + off, PAGE) != 0)
                bad++;
        } else {
            for (p = m + off; p < m + off + PAGE; p++)
                if (*p != BASE_BYTE)
                    break;
            if (p != m + off + PAGE)
                bad++;
        }
    }
    if (bad == 0) {
        printf("%zu ranges, %zu bytes written, the rest untouched\n", nranges, bytes);
        status = 0;
    } else {
        fprintf(stderr, "%zu pages are not what they should be\n", bad);
    }
out:
    if (sock >= 0)
        close(sock);
    munmap(m, DIRTY_MEM);
    free(expect);
    return status;
}

int main(int argc, char **argv)
{
    if (argc < 4) {
        fprintf(stderr, "usage: serve_probe <socket> <expected image> "
                        "snapdirty|snapdirty0|snapdirtybad|dirtyfill\n");
        return 2;
    }
    alarm(120); /* a serve that never answers would wait for ever */
    if (strcmp(argv[3], "snapdirty") == 0)
        return snap_dirty_mode(argv[1], argv[2], 0);
    if (strcmp(argv[3], "snapdirty0") == 0)
        return snap_dirty_mode(argv[1], argv[2], 1);
    if (strcmp(argv[3], "snapdirtybad") == 0)
        return snap_dirty_mode(argv[1], argv[2], 2);
    if (strcmp(argv[3], "dirtyfill") == 0)
        return dirty_fill_mode(argv[1], argv[2]);
    fprintf(stderr, "serve_probe: unknown mode %s\n", argv[3]);
    return 2;
}
