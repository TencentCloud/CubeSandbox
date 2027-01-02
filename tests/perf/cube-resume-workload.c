// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>

#define PAGE_SIZE 4096ULL
#define DISK_IO_SIZE (256ULL * 1024ULL)
#define DISK_WRITE_CHUNK (1024ULL * 1024ULL)
static uint8_t *mem_area;
static uint64_t mem_size;
static uint64_t prepared_total;
static uint64_t data_seed;
static uint32_t *random_order;
static uint64_t random_order_blocks;
static const char *disk_path;

static size_t io_align(void) {
    long sys_page = sysconf(_SC_PAGESIZE);
    size_t align = (size_t)PAGE_SIZE;
    if (sys_page > 0 && (size_t)sys_page > align) {
        size_t candidate = (size_t)sys_page;
        if ((candidate & (candidate - 1)) == 0 && DISK_IO_SIZE % candidate == 0) {
            align = candidate;
        }
    }
    return align;
}

static uint64_t pattern64(uint64_t word_idx) {
    uint64_t x = word_idx ^ data_seed ^ 0x9e3779b97f4a7c15ULL;
    x ^= x >> 30; x *= 0xbf58476d1ce4e5b9ULL;
    x ^= x >> 27; x *= 0x94d049bb133111ebULL;
    return x ^ (x >> 31);
}

static void fill(void *p, uint64_t n, uint64_t base) {
    uint64_t *w = p;
    uint64_t start = base / sizeof(uint64_t);
    uint64_t count = n / sizeof(uint64_t);
    for (uint64_t i = 0; i < count; i++) w[i] = pattern64(start + i);
}

static int verify(const void *p, uint64_t n, uint64_t base, uint64_t *sum) {
    const uint64_t *w = p;
    uint64_t start = base / sizeof(uint64_t);
    uint64_t count = n / sizeof(uint64_t);
    uint64_t acc = *sum;
    for (uint64_t i = 0; i < count; i++) {
        uint64_t expected = pattern64(start + i);
        if (w[i] != expected) return -1;
        acc = (acc * 1315423911ULL) ^ w[i];
    }
    *sum = acc;
    return 0;
}

static uint64_t rng(uint64_t *s) {
    uint64_t x = *s;
    x ^= x >> 12; x ^= x << 25; x ^= x >> 27;
    *s = x; return x * 2685821657736338717ULL;
}

static int parse_u64(const char *s, uint64_t *out) {
    if (!s || s[0] < '0' || s[0] > '9') return -1;
    errno = 0;
    char *end = NULL;
    unsigned long long v = strtoull(s, &end, 10);
    if (errno != 0 || end == s || *end != '\0') return -1;
    *out = (uint64_t)v;
    return 0;
}

static int write_all(int fd, const void *buf, size_t len) {
    const uint8_t *p = buf;
    while (len > 0) {
        ssize_t n = write(fd, p, len);
        if (n < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (n == 0) return -1;
        p += (size_t)n;
        len -= (size_t)n;
    }
    return 0;
}

static int pread_all(int fd, void *buf, size_t len, uint64_t off) {
    if (off > (uint64_t)INT64_MAX || len > (uint64_t)INT64_MAX - off) {
        errno = EOVERFLOW;
        return -1;
    }
    uint8_t *p = buf;
    while (len > 0) {
        ssize_t n = pread(fd, p, len, (off_t)off);
        if (n < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (n == 0) return -1;
        p += (size_t)n;
        off += (uint64_t)n;
        len -= (size_t)n;
    }
    return 0;
}

static ssize_t read_line(int fd, char *buf, size_t cap) {
    size_t used = 0;
    while (used + 1 < cap) {
        ssize_t n = read(fd, buf + used, cap - 1 - used);
        if (n < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (n == 0) break;
        used += (size_t)n;
        if (memchr(buf, '\n', used) != NULL) break;
    }
    if (used == 0 || memchr(buf, '\n', used) == NULL ||
        memchr(buf, '\0', used) != NULL) {
        return -1;
    }
    buf[used] = '\0';
    return (ssize_t)used;
}

static int make_disk(uint64_t bytes) {
    if (bytes == 0 || bytes % DISK_IO_SIZE != 0 || bytes > (uint64_t)INT64_MAX) {
        errno = EINVAL;
        return -1;
    }
    int fd = open(disk_path, O_CREAT | O_TRUNC | O_WRONLY | O_DIRECT, 0600);
    if (fd < 0) return -1;
    void *buf = NULL;
    if (posix_memalign(&buf, io_align(), DISK_WRITE_CHUNK) != 0) {
        close(fd);
        return -1;
    }
    for (uint64_t off = 0; off < bytes; off += DISK_WRITE_CHUNK) {
        uint64_t n = bytes - off < DISK_WRITE_CHUNK ? bytes - off : DISK_WRITE_CHUNK;
        fill(buf, n, off);
        if (write_all(fd, buf, (size_t)n) != 0) {
            free(buf);
            close(fd);
            return -1;
        }
    }
    int rc = fsync(fd);
    free(buf);
    if (close(fd) != 0 && rc == 0) rc = -1;
    return rc;
}

static int read_work(const char *kind, const char *style, uint64_t bytes,
                     uint64_t total, uint64_t seed, uint64_t *sum) {
    int disk = !strcmp(kind, "disk");
    int mem = !strcmp(kind, "memory");
    if (!disk && !mem) return -1;
    int random_mode = !strcmp(style, "random");
    int seq_mode = !strcmp(style, "sequential");
    if (!random_mode && !seq_mode) return -1;
    int fd = -1;
    void *block = NULL;
    uint64_t unit = disk ? DISK_IO_SIZE : PAGE_SIZE;
    if (bytes == 0 || total == 0 || total != prepared_total ||
        bytes > total || bytes % unit || total % unit || seed != data_seed) {
        return -1;
    }
    uint64_t count = bytes / unit, blocks = total / unit;
    if (blocks == 0 || blocks > UINT32_MAX) return -1;
    if (disk) {
        fd = open(disk_path, O_RDONLY | O_DIRECT);
        if (fd < 0) goto fail;
        if (posix_memalign(&block, io_align(), DISK_IO_SIZE) != 0) {
            block = NULL;
            goto fail;
        }
    } else if (!mem_area || total > mem_size) {
        return -1;
    }
    if (random_mode && (!random_order || random_order_blocks != blocks)) {
        goto fail;
    }
    for (uint64_t i = 0; i < count; i++) {
        uint64_t off = (uint64_t)(random_mode ? random_order[i] : i) * unit;
        if (disk) {
            if (pread_all(fd, block, (size_t)unit, off) != 0 ||
                verify(block, unit, off, sum) != 0) goto fail;
        } else if (verify(mem_area + off, unit, off, sum) != 0) {
            goto fail;
        }
    }
    free(block); if (fd >= 0) close(fd); return 0;
fail:
    free(block); if (fd >= 0) close(fd); return -1;
}

static int client(const char *sock, char **argv) {
    struct sockaddr_un a = {.sun_family = AF_UNIX};
    if (!sock[0] || strlen(sock) >= sizeof(a.sun_path)) return 2;
    int fd = socket(AF_UNIX, SOCK_STREAM, 0);
    if (fd < 0) return 2;
    snprintf(a.sun_path, sizeof(a.sun_path), "%s", sock);
    if (connect(fd, (struct sockaddr *)&a, sizeof(a)) != 0) {
        close(fd);
        return 2;
    }
    char req[256], reply[128];
    int req_len = snprintf(req, sizeof(req), "%s %s %s %s %s\n",
                           argv[3], argv[4], argv[5], argv[6], argv[7]);
    if (req_len <= 0 || (size_t)req_len >= sizeof(req) ||
        write_all(fd, req, (size_t)req_len) != 0) {
        close(fd);
        return 2;
    }
    ssize_t n = read_line(fd, reply, sizeof(reply));
    close(fd);
    if (n <= 0) return 2;
    fputs(reply, stdout);
    return strncmp(reply, "OK ", 3) ? 1 : 0;
}

int main(int argc, char **argv) {
    signal(SIGPIPE, SIG_IGN);
    if (argc >= 3 && !strcmp(argv[1], "client")) {
        if (argc != 8) return 2;
        return client(argv[2], argv);
    }
    if (argc != 7 || strcmp(argv[1], "serve")) return 2;
    const char *sock_path = argv[2], *kind = argv[3];
    uint64_t total = 0;
    if (parse_u64(argv[4], &total) != 0 || total == 0) {
        fprintf(stderr, "invalid dataset size\n");
        return 2;
    }
    disk_path = argv[5];
    if (parse_u64(argv[6], &data_seed) != 0) {
        fprintf(stderr, "invalid data seed\n");
        return 2;
    }
    struct sockaddr_un a = {.sun_family = AF_UNIX};
    if (!sock_path[0] || strlen(sock_path) >= sizeof(a.sun_path)) {
        fprintf(stderr, "invalid socket path\n");
        return 2;
    }
    int is_memory = !strcmp(kind, "memory");
    int is_disk = !strcmp(kind, "disk");
    if (!is_memory && !is_disk) {
        fprintf(stderr, "invalid resource kind: %s\n", kind);
        return 2;
    }
    uint64_t unit = is_disk ? DISK_IO_SIZE : PAGE_SIZE;
    if (total % unit != 0) {
        fprintf(stderr, "%s dataset must be aligned to %llu bytes\n",
                kind, (unsigned long long)unit);
        return 2;
    }
    if ((is_memory && total > SIZE_MAX) || (is_disk && total > (uint64_t)INT64_MAX)) {
        fprintf(stderr, "dataset size out of bounds\n");
        return 2;
    }
    random_order_blocks = total / unit;
    if (random_order_blocks == 0 || random_order_blocks > UINT32_MAX ||
        random_order_blocks > SIZE_MAX / sizeof(*random_order)) {
        fprintf(stderr, "invalid dataset block count\n");
        return 2;
    }
    if (is_memory) {
        mem_size = total;
        mem_area = malloc((size_t)mem_size);
        if (!mem_area) { perror("malloc"); return 1; }
        fill(mem_area, mem_size, 0);
    } else {
        if (make_disk(total) != 0) { perror("O_DIRECT disk preparation"); return 1; }
    }
    prepared_total = total;
    random_order = malloc((size_t)random_order_blocks * sizeof(*random_order));
    if (!random_order) { perror("random order allocation"); return 1; }
    for (uint64_t i = 0; i < random_order_blocks; i++) random_order[i] = (uint32_t)i;
    uint64_t random_state = data_seed ? data_seed : 1;
    for (uint64_t i = random_order_blocks - 1; i > 0; i--) {
        uint64_t j = rng(&random_state) % (i + 1);
        uint32_t t = random_order[i]; random_order[i] = random_order[j]; random_order[j] = t;
    }
    unlink(sock_path);
    int s = socket(AF_UNIX, SOCK_STREAM, 0);
    if (s < 0) { perror("socket"); return 1; }
    snprintf(a.sun_path, sizeof(a.sun_path), "%s", sock_path);
    mode_t old_mask = umask(0177);
    int bind_rc = bind(s, (struct sockaddr *)&a, sizeof(a));
    umask(old_mask);
    if (bind_rc != 0) {
        perror("socket");
        close(s);
        return 1;
    }
    if (chmod(sock_path, 0600) != 0 || listen(s, 8) != 0) {
        perror("socket");
        close(s);
        unlink(sock_path);
        return 1;
    }
    for (;;) {
        int c = accept(s, NULL, NULL);
        if (c < 0) {
            if (errno == EINTR || errno == ECONNABORTED ||
                errno == EAGAIN || errno == EWOULDBLOCK) {
                continue;
            }
            perror("accept");
            close(s);
            unlink(sock_path);
            return 1;
        }
        char req[256] = {0}, style[16], req_kind[16], extra[4];
        char s_bytes[32], s_total[32], s_seed[32];
        uint64_t bytes = 0, req_total = 0, seed = 0, sum = 0;
        ssize_t n = read_line(c, req, sizeof(req));
        int parsed = n > 0 &&
            sscanf(req, "%15s %15s %31s %31s %31s %3s",
                   req_kind, style, s_bytes, s_total, s_seed, extra) == 5 &&
            parse_u64(s_bytes, &bytes) == 0 &&
            parse_u64(s_total, &req_total) == 0 &&
            parse_u64(s_seed, &seed) == 0;
        int ok = parsed && !strcmp(req_kind, kind) &&
            read_work(req_kind, style, bytes, req_total, seed, &sum) == 0;
        char reply[128];
        int len = snprintf(reply, sizeof(reply), ok ? "OK %llu\n" : "ERROR verify\n",
                           (unsigned long long)sum);
        if (len > 0 && (size_t)len < sizeof(reply)) {
            (void)write_all(c, reply, (size_t)len);
        }
        close(c);
    }
}
