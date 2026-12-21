/* SPDX-License-Identifier: Apache-2.0 */
/* cubeiaa command line tool. */
#define _GNU_SOURCE
#include "cubeiaa.h"
#include "cubeiaa_snap.h"
#include "cubeiaa_serve.h"

#include <errno.h>
#include <fcntl.h>
#include <getopt.h>
#include <inttypes.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define PROG "cubeiaa"

static void usage(FILE *out)
{
    fprintf(out,
            "Usage: %s <command> [options] <args>\n"
            "\n"
            "Commands:\n"
            "  engines                        list the engines and whether they work here\n"
            "  compress   <in> <out>          compress a (sparse) file into the cubeiaa format\n"
            "  decompress <in> <out>          restore a cubeiaa file\n"
            "  verify     <in> [reference]    check every chunk, and compare with reference\n"
            "  info       <in>                print the header fields and totals\n"
            "  serve -s <socket> <in>        write the pages a snapshot holds compressed into the\n"
            "                                 VM's memory before the VM starts\n"
            "  snap -s <socket> <out>         compress the pages a VM has modified, where the memory\n"
            "                                 lies, into the stream <out>\n"
            "\n"
            "Options:\n"
            "  -e, --engine auto|iaa|sw|zlib  engine (default auto: iaa when available, else zlib)\n"
            "  -m, --huffman fixed|dynamic    Huffman mode for iaa and sw (default fixed)\n"
            "  -l, --level N                  zlib level 1..9 (default 1)\n"
            "  -w, --window 4K|32K            zlib LZ77 window (default 4K, the largest that\n"
            "                                 IAA can decompress)\n"
            "  -c, --chunk SIZE               chunk size, 64K..256M (default 4M)\n"
            "  -j, --jobs N                   parallel jobs (default: number of CPUs)\n"
            "      --no-verify                skip the chunk CRC check when decompressing\n"
            "      --atomic                   decompress: write beside <out> and put the result in\n"
            "                                 place of <out> only once it is complete\n"
            "Options of serve and snap:\n"
            "  -s, --sock PATH                Unix socket to wait the hypervisor on\n"
            "      --wait SECONDS              give up waiting for the hypervisor after that long\n"
            "                                 (default 300; 0 waits for ever)\n"
            "      --no-readahead              serve: do not read the stream into the page cache at the start\n"
            "      --no-sync                   with --atomic: put the restored file in place without the\n"
            "                                 fsync\n"
            "\n"
            "compress and decompress end cleanly on SIGTERM, SIGINT and SIGHUP: the chunk in\n"
            "hand is finished, then they leave.\n",
            PROG);
}

static int parse_size(const char *s, uint64_t *out)
{
    char *end = NULL;
    unsigned long long v = strtoull(s, &end, 0);
    uint64_t mult = 1;

    if (end == s || v == 0)
        return -1;
    switch (*end) {
    case 'k':
    case 'K':
        mult = 1ULL << 10;
        end++;
        break;
    case 'm':
    case 'M':
        mult = 1ULL << 20;
        end++;
        break;
    case 'g':
    case 'G':
        mult = 1ULL << 30;
        end++;
        break;
    default:
        break;
    }
    if (strncmp(end, "ib", 2) == 0 || strncmp(end, "iB", 2) == 0 || strncmp(end, "IB", 2) == 0)
        end += 2;
    else if (*end == 'b' || *end == 'B')
        end++;
    if (*end != '\0' || v > UINT64_MAX / mult)
        return -1;
    *out = v * mult;
    return 0;
}

static int parse_engine(const char *s)
{
    if (strcmp(s, "auto") == 0)
        return CUBEIAA_ENGINE_AUTO;
    if (strcmp(s, "iaa") == 0)
        return CUBEIAA_ENGINE_IAA;
    if (strcmp(s, "sw") == 0)
        return CUBEIAA_ENGINE_SW;
    if (strcmp(s, "zlib") == 0)
        return CUBEIAA_ENGINE_ZLIB;
    return -1;
}

static void print_stats(const char *op, const cubeiaa_opts_t *o, const cubeiaa_stats_t *s)
{
    double secs = s->seconds > 0 ? s->seconds : 1e-9;
    double mbs = (double)s->raw_bytes / secs / 1e6;
    double ratio = s->comp_bytes > 0 ? (double)s->raw_bytes / (double)s->comp_bytes : 0.0;

    printf("%s engine=%s huffman=%s window=%s chunk=%u jobs=%d chunks=%u stored=%u zero=%u "
           "file_size=%" PRIu64 " raw_bytes=%" PRIu64 " comp_bytes=%" PRIu64 " "
           "out_bytes=%" PRIu64 " ratio=%.3f time_ms=%.1f raw_MB_s=%.0f retried=%u giveups=%u\n",
           op, s->engine_name, o->dynamic_huffman ? "dynamic" : "fixed",
           o->zlib_32k_window ? "32K" : "4K", o->chunk_size, o->jobs, s->chunks, s->stored_chunks, s->zero_chunks, s->file_size, s->raw_bytes,
           s->comp_bytes, s->out_bytes, ratio, s->seconds * 1e3, mbs, s->hw_retries, s->hw_giveups);
}

static int pread_full(int fd, uint8_t *buf, size_t len, uint64_t off)
{
    while (len > 0) {
        ssize_t n = pread(fd, buf, len, (off_t)off);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            return -1;
        }
        if (n == 0)
            return 1; /* end of file: count as zeros */
        buf += n;
        off += (uint64_t)n;
        len -= (size_t)n;
    }
    return 0;
}

static int is_zero(const uint8_t *p, size_t n)
{
    for (size_t i = 0; i < n; i++)
        if (p[i])
            return 0;
    return 1;
}

/* Check that [start, end) of fd reads as zeros. */
static int check_zeros(int fd, uint64_t start, uint64_t end, uint64_t *first_bad)
{
    uint8_t buf[1u << 20];

    while (start < end) {
        size_t n = end - start < sizeof(buf) ? (size_t)(end - start) : sizeof(buf);
        int rc = pread_full(fd, buf, n, start);
        if (rc < 0)
            return -1;
        if (rc == 1)
            return 0; /* the rest of the file is a hole */
        if (!is_zero(buf, n)) {
            if (first_bad)
                *first_bad = start;
            return 1;
        }
        start += n;
    }
    return 0;
}

static int cmd_engines(void)
{
    static const int engines[] = {CUBEIAA_ENGINE_IAA, CUBEIAA_ENGINE_SW, CUBEIAA_ENGINE_ZLIB};

    for (size_t i = 0; i < sizeof(engines) / sizeof(engines[0]); i++)
        printf("%-5s %s\n", cubeiaa_engine_name(engines[i]),
               cubeiaa_engine_available(engines[i]) ? "yes" : "no");
    return 0;
}

static int open_checked(const char *path, cubeiaa_header_t *header, cubeiaa_chunk_t **index,
                        char *err, size_t err_size)
{
    int fd = open(path, O_RDONLY);
    int rc;

    if (fd < 0) {
        snprintf(err, err_size, "open %s: %s", path, strerror(errno));
        return -1;
    }
    rc = cubeiaa_read_header(fd, header, err, err_size);
    if (rc != CUBEIAA_OK)
        goto fail;
    *index = calloc(header->chunk_count ? header->chunk_count : 1, sizeof(cubeiaa_chunk_t));
    if (!*index) {
        snprintf(err, err_size, "out of memory");
        rc = CUBEIAA_E_NOMEM;
        goto fail;
    }
    rc = cubeiaa_read_index(fd, header, *index, err, err_size);
    if (rc != CUBEIAA_OK)
        goto fail;
    return fd;
fail:
    close(fd);
    if (rc == CUBEIAA_OK)
        rc = CUBEIAA_E_IO;
    return -1;
}

static int cmd_info(const char *path)
{
    cubeiaa_header_t h;
    cubeiaa_chunk_t *index = NULL;
    char err[256];
    uint64_t raw = 0, comp = 0;
    uint32_t zero = 0, stored = 0;
    int fd = open_checked(path, &h, &index, err, sizeof(err));

    if (fd < 0) {
        fprintf(stderr, "%s: %s: %s\n", PROG, path, err);
        return 1;
    }
    for (uint32_t i = 0; i < h.chunk_count; i++) {
        raw += index[i].raw_len;
        comp += index[i].comp_len;
        if (index[i].flags & CUBEIAA_CHUNK_ZERO)
            zero++;
        else if (index[i].flags & CUBEIAA_CHUNK_STORED)
            stored++;
    }
    printf("file=%s version=%u engine=%s chunk_size=%u chunks=%u stored=%u zero=%u "
           "orig_size=%" PRIu64 " data_offset=%" PRIu64 " file_size=%" PRIu64 " "
           "raw_bytes=%" PRIu64 " comp_bytes=%" PRIu64 " ratio=%.3f\n",
           path, CUBEIAA_VERSION, cubeiaa_engine_name((int)h.engine), h.chunk_size,
           h.chunk_count, stored, zero, h.orig_size, h.data_offset,
           (uint64_t)lseek(fd, 0, SEEK_END), raw, comp, comp ? (double)raw / (double)comp : 0.0);
    free(index);
    close(fd);
    return 0;
}

static int cmd_verify(const char *path, const char *ref_path, int engine)
{
    cubeiaa_header_t h;
    cubeiaa_chunk_t *index = NULL;
    cubeiaa_codec_t *codec = NULL;
    char err[256];
    uint64_t raw = 0, comp = 0, cursor = 0, bad = 0;
    uint32_t zero = 0, stored = 0;
    int refd = -1, rc, status = 1;

    int fd = open_checked(path, &h, &index, err, sizeof(err));
    if (fd < 0) {
        fprintf(stderr, "%s: %s: %s\n", PROG, path, err);
        return 1;
    }
    rc = cubeiaa_codec_open(&codec, engine);
    if (rc != CUBEIAA_OK) {
        fprintf(stderr, "%s: cannot open the %s engine: %s\n", PROG,
                cubeiaa_engine_name(engine), cubeiaa_strerror(rc));
        goto out;
    }
    if (ref_path) {
        struct stat st;
        refd = open(ref_path, O_RDONLY);
        if (refd < 0 || fstat(refd, &st) != 0) {
            fprintf(stderr, "%s: open %s: %s\n", PROG, ref_path, strerror(errno));
            goto out;
        }
        if ((uint64_t)st.st_size != h.orig_size) {
            fprintf(stderr, "%s: %s is %" PRIu64 " bytes, the cubeiaa file says %" PRIu64 "\n",
                    PROG, ref_path, (uint64_t)st.st_size, h.orig_size);
            goto out;
        }
    }

    for (uint32_t i = 0; i < h.chunk_count; i++) {
        cubeiaa_chunk_t *c = &index[i];
        uint8_t *cbuf, *out;
        uint32_t n = 0;

        if (c->offset < cursor) {
            fprintf(stderr, "%s: chunk %u overlaps the previous chunk\n", PROG, i);
            goto out;
        }
        if (refd >= 0) {
            rc = check_zeros(refd, cursor, c->offset, &bad);
            if (rc != 0) {
                fprintf(stderr, "%s: reference is not zero in [%" PRIu64 ", %" PRIu64 ")\n",
                        PROG, cursor, c->offset);
                goto out;
            }
        }
        raw += c->raw_len;
        if (c->flags & CUBEIAA_CHUNK_ZERO) {
            zero++;
            if (refd >= 0 && check_zeros(refd, c->offset, c->offset + c->raw_len, &bad) != 0) {
                fprintf(stderr, "%s: reference is not zero in the zero chunk at %" PRIu64 "\n",
                        PROG, c->offset);
                goto out;
            }
            cursor = c->offset + c->raw_len;
            continue;
        }
        if (c->flags & CUBEIAA_CHUNK_STORED)
            stored++;
        cbuf = malloc(c->comp_len);
        out = malloc(c->raw_len);
        if (!cbuf || !out) {
            fprintf(stderr, "%s: out of memory\n", PROG);
            goto out;
        }
        if (pread_full(fd, cbuf, c->comp_len, h.data_offset + comp) != 0) {
            fprintf(stderr, "%s: chunk %u is truncated\n", PROG, i);
            free(cbuf);
            free(out);
            goto out;
        }
        if (c->flags & CUBEIAA_CHUNK_STORED) {
            memcpy(out, cbuf, c->raw_len);
            n = c->raw_len;
        } else {
            rc = cubeiaa_decompress_buf(codec, cbuf, c->comp_len, out, c->raw_len, &n);
        }
        comp += c->comp_len;
        free(cbuf);
        if (rc != CUBEIAA_OK || n != c->raw_len) {
            fprintf(stderr, "%s: chunk %u at %" PRIu64 ": %s\n", PROG, i, c->offset,
                    cubeiaa_strerror(rc == CUBEIAA_OK ? CUBEIAA_E_FORMAT : rc));
            free(out);
            goto out;
        }
        if (cubeiaa_crc32(out, c->raw_len) != c->crc) {
            fprintf(stderr, "%s: chunk %u at %" PRIu64 ": checksum mismatch\n", PROG, i,
                    c->offset);
            free(out);
            goto out;
        }
        if (refd >= 0) {
            uint8_t *ref = malloc(c->raw_len);
            if (!ref || pread_full(refd, ref, c->raw_len, c->offset) != 0 ||
                memcmp(ref, out, c->raw_len) != 0) {
                fprintf(stderr, "%s: chunk %u at %" PRIu64 " differs from %s\n", PROG, i,
                        c->offset, ref_path);
                free(ref);
                free(out);
                goto out;
            }
            free(ref);
        }
        free(out);
        cursor = c->offset + c->raw_len;
    }
    if (refd >= 0 && check_zeros(refd, cursor, h.orig_size, &bad) != 0) {
        fprintf(stderr, "%s: reference is not zero after the last chunk\n", PROG);
        goto out;
    }
    printf("verify engine=%s chunks=%u stored=%u zero=%u raw_bytes=%" PRIu64
           " comp_bytes=%" PRIu64 " reference=%s result=ok\n",
           cubeiaa_engine_name(engine == CUBEIAA_ENGINE_AUTO
                                   ? (cubeiaa_engine_available(CUBEIAA_ENGINE_IAA)
                                          ? CUBEIAA_ENGINE_IAA
                                          : CUBEIAA_ENGINE_ZLIB)
                                   : engine),
           h.chunk_count, stored, zero, raw, comp, ref_path ? ref_path : "-");
    status = 0;
out:
    cubeiaa_codec_close(codec);
    free(index);
    if (refd >= 0)
        close(refd);
    close(fd);
    return status;
}

/* --atomic: the restored file is written beside the one it replaces and takes
 * its place, with a rename, once all of it is on disk. Whoever looks at the
 * file in the meantime sees either the old one or the complete new one, and
 * the copy being written (<out>.cubeiaa-decoding) shows that it is not done. */
/* What ends the work early. A process that dies with a job in flight at the
 * accelerator can leave its work queue hanging (see cubeiaa_request_stop), so
 * these signals are not left to kill the process: the work is asked to stop. */
static void on_signal(int sig)
{
    (void)sig;
    cubeiaa_request_stop();
}

static void stop_cleanly_on_signals(void)
{
    struct sigaction sa;

    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = on_signal;
    sigemptyset(&sa.sa_mask);
    sa.sa_flags = SA_RESTART;
    sigaction(SIGTERM, &sa, NULL);
    sigaction(SIGINT, &sa, NULL);
    sigaction(SIGHUP, &sa, NULL);
}

/* The same, without the sync: the restored file is complete at once for
 * everybody who reads it, and the data reaches the disk when the kernel writes
 * dirty pages back. For a file that nothing is kept on: after a crash it may
 * be shorter or zero where it was not written yet. */
static int rename_without_sync(const char *tmp, const char *out, char *err, size_t err_size)
{
    if (rename(tmp, out) != 0) {
        snprintf(err, err_size, "put %s in place of %s: %s", tmp, out, strerror(errno));
        return CUBEIAA_E_IO;
    }
    return CUBEIAA_OK;
}

static int sync_and_rename(const char *tmp, const char *out, char *err, size_t err_size)
{
    int fd = open(tmp, O_RDONLY);
    int rc = CUBEIAA_OK;

    if (fd < 0 || fsync(fd) != 0) {
        snprintf(err, err_size, "sync %s: %s", tmp, strerror(errno));
        rc = CUBEIAA_E_IO;
    }
    if (fd >= 0)
        close(fd);
    if (rc == CUBEIAA_OK && rename(tmp, out) != 0) {
        snprintf(err, err_size, "put %s in place of %s: %s", tmp, out, strerror(errno));
        rc = CUBEIAA_E_IO;
    }
    if (rc != CUBEIAA_OK)
        unlink(tmp);
    return rc;
}

int main(int argc, char **argv)
{
    cubeiaa_opts_t opts;
    struct serve_args serve;
    struct snap_args snap;
    int atomic = 0, no_readahead = 0, no_sync = 0;
    const char *cmd;
    char err[256];
    int rc;

    memset(&serve, 0, sizeof(serve));
    serve.wait = SERVE_WAIT_DEFAULT;
    serve.readahead = 1;

    if (argc < 2) {
        usage(stderr);
        return 2;
    }
    cmd = argv[1];
    if (strcmp(cmd, "-h") == 0 || strcmp(cmd, "--help") == 0 || strcmp(cmd, "help") == 0) {
        usage(stdout);
        return 0;
    }
    if (strcmp(cmd, "engines") == 0)
        return cmd_engines();
    stop_cleanly_on_signals();

    cubeiaa_default_opts(&opts);
    static const struct option longopts[] = {
        {"engine", required_argument, NULL, 'e'}, {"huffman", required_argument, NULL, 'm'},
        {"level", required_argument, NULL, 'l'},  {"window", required_argument, NULL, 'w'},
        {"chunk", required_argument, NULL, 'c'},
        {"jobs", required_argument, NULL, 'j'},   {"no-verify", no_argument, NULL, 1},
        {"help", no_argument, NULL, 'h'},         {"sock", required_argument, NULL, 's'},
        {"atomic", no_argument, NULL, 3},         {"wait", required_argument, NULL, 4},
        {"no-readahead", no_argument, NULL, 5}, {"no-sync", no_argument, NULL, 6},
        {NULL, 0, NULL, 0},
    };
    optind = 2;
    int opt;
    while ((opt = getopt_long(argc, argv, "e:m:l:w:c:j:hs:", longopts, NULL)) != -1) {
        uint64_t size;
        switch (opt) {
        case 'e':
            opts.engine = parse_engine(optarg);
            if (opts.engine < 0) {
                fprintf(stderr, "%s: unknown engine %s\n", PROG, optarg);
                return 2;
            }
            break;
        case 'm':
            if (strcmp(optarg, "fixed") == 0)
                opts.dynamic_huffman = 0;
            else if (strcmp(optarg, "dynamic") == 0)
                opts.dynamic_huffman = 1;
            else {
                fprintf(stderr, "%s: unknown Huffman mode %s\n", PROG, optarg);
                return 2;
            }
            break;
        case 'l':
            opts.level = atoi(optarg);
            if (opts.level < 1 || opts.level > 9) {
                fprintf(stderr, "%s: level must be 1..9\n", PROG);
                return 2;
            }
            break;
        case 'w':
            if (strcmp(optarg, "4K") == 0 || strcmp(optarg, "4k") == 0)
                opts.zlib_32k_window = 0;
            else if (strcmp(optarg, "32K") == 0 || strcmp(optarg, "32k") == 0)
                opts.zlib_32k_window = 1;
            else {
                fprintf(stderr, "%s: window must be 4K or 32K\n", PROG);
                return 2;
            }
            break;
        case 'c':
            if (parse_size(optarg, &size) != 0 || size < CUBEIAA_MIN_CHUNK_SIZE ||
                size > CUBEIAA_MAX_CHUNK_SIZE) {
                fprintf(stderr, "%s: chunk size must be %uK..%uM\n", PROG,
                        CUBEIAA_MIN_CHUNK_SIZE >> 10, CUBEIAA_MAX_CHUNK_SIZE >> 20);
                return 2;
            }
            opts.chunk_size = (uint32_t)size;
            break;
        case 'j':
            opts.jobs = atoi(optarg);
            if (opts.jobs < 0) {
                fprintf(stderr, "%s: jobs must not be negative\n", PROG);
                return 2;
            }
            break;
        case 1:
            opts.verify = 0;
            break;
        case 's':
            serve.sock = optarg;
            break;
        case 3:
            atomic = 1;
            break;
        case 5:
            no_readahead = 1;
            break;
        case 6:
            no_sync = 1;
            break;
        case 4:
            serve.wait = (unsigned)atoi(optarg);
            if (serve.wait > 86400) {
                fprintf(stderr, "%s: wait must be at most a day\n", PROG);
                return 2;
            }
            break;
        default:
            usage(stderr);
            return 2;
        }
    }

    int nargs = argc - optind;
    if (strcmp(cmd, "compress") == 0 && nargs == 2) {
        cubeiaa_stats_t st;
        rc = cubeiaa_compress_file(argv[optind], argv[optind + 1], &opts, &st, err, sizeof(err));
        if (rc != CUBEIAA_OK) {
            fprintf(stderr, "%s: compress: %s\n", PROG, err);
            return 1;
        }
        print_stats("compress", &opts, &st);
        return 0;
    }
    if (strcmp(cmd, "decompress") == 0 && nargs == 2) {
        cubeiaa_stats_t st;
        char *tmp = NULL;
        const char *out = argv[optind + 1];

        if (atomic) {
            if (asprintf(&tmp, "%s.cubeiaa-decoding", out) < 0)
                return 1;
            out = tmp;
        }
        rc = cubeiaa_decompress_file(argv[optind], out, &opts, &st, err, sizeof(err));
        if (rc == CUBEIAA_OK && atomic)
            rc = no_sync ? rename_without_sync(out, argv[optind + 1], err, sizeof(err))
                         : sync_and_rename(out, argv[optind + 1], err, sizeof(err));
        if (rc != CUBEIAA_OK && atomic)
            unlink(out); /* the incomplete copy must not look like one still being written */
        free(tmp);
        if (rc != CUBEIAA_OK) {
            fprintf(stderr, "%s: decompress: %s\n", PROG, err);
            return 1;
        }
        print_stats("decompress", &opts, &st);
        return 0;
    }
    if (strcmp(cmd, "verify") == 0 && (nargs == 1 || nargs == 2))
        return cmd_verify(argv[optind], nargs == 2 ? argv[optind + 1] : NULL, opts.engine);
    if (strcmp(cmd, "info") == 0 && nargs == 1)
        return cmd_info(argv[optind]);
    if (strcmp(cmd, "serve") == 0 && nargs == 1) {
        if (!serve.sock) {
            fprintf(stderr, "%s: serve needs -s <socket>\n", PROG);
            return 2;
        }
        serve.path = argv[optind];
        serve.opts = &opts;
        serve.readahead = !no_readahead;
        return cmd_serve(&serve);
    }
    if (strcmp(cmd, "snap") == 0 && nargs == 1) {
        if (!serve.sock) {
            fprintf(stderr, "%s: snap needs -s <socket>\n", PROG);
            return 2;
        }
        memset(&snap, 0, sizeof(snap));
        snap.sock = serve.sock;
        snap.out = argv[optind];
        snap.wait = serve.wait ? serve.wait : SNAP_WAIT_DEFAULT;
        snap.opts = &opts;
        return cmd_snap(&snap);
    }

    usage(stderr);
    return 2;
}
