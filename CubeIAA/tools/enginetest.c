/* SPDX-License-Identifier: Apache-2.0 */
/*
 * cubeiaa-enginetest: which engine can read what another engine wrote.
 *
 * Every synthetic buffer is compressed by every available engine and each
 * result is decompressed by every available engine, in one process. Before
 * an IAA decompression a known-good buffer is compressed and decompressed on
 * the device; when that fails the device is reported as unavailable.
 */
#define _GNU_SOURCE
#include "cubeiaa.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define SAMPLE_LEN (256u << 10)
#define PAGE (4u << 10)
#define WORD_COUNT 24

typedef struct {
    const char *name;
    uint8_t *data;
    uint32_t len;
} sample_t;

static uint32_t rng = 2463534242u;

static uint32_t rnd(void)
{
    rng ^= rng << 13;
    rng ^= rng >> 17;
    rng ^= rng << 5;
    return rng;
}

static void fill_random(uint8_t *p, uint32_t n)
{
    for (uint32_t i = 0; i < n; i++)
        p[i] = (uint8_t)rnd();
}

static void fill_text(uint8_t *p, uint32_t n)
{
    static const char *words[WORD_COUNT] = {
        "the",     "quick", "brown",  "fox",     "jumps",   "over",
        "lazy",    "dog",   "memory", "snapshot", "sandbox", "compress",
        "inflate", "engine", "queue", "chunk",   "hypervisor", "restore",
        "pause",   "resume", "template", "kernel", "page",   "fault",
    };
    uint32_t w = 0;

    memset(p, 0, n);
    while (w < n) {
        const char *s = words[rnd() % WORD_COUNT];
        size_t l = strlen(s);
        if (w + l + 1 > n)
            break;
        memcpy(p + w, s, l);
        w += (uint32_t)l;
        p[w++] = (rnd() % 8) ? ' ' : '\n';
    }
}

/* A buffer that looks like guest memory: zero pages, text pages, a few
 * random pages and copies of one template page. */
static void fill_vmem(uint8_t *p, uint32_t n)
{
    static uint8_t templ[PAGE];

    fill_text(templ, PAGE);
    memset(p, 0, n);
    for (uint32_t off = 0; off + PAGE <= n; off += PAGE) {
        uint32_t kind = rnd() % 10;
        if (kind < 4)
            continue; /* stays zero */
        if (kind < 7)
            fill_text(p + off, PAGE);
        else if (kind < 9)
            memcpy(p + off, templ, PAGE);
        else
            fill_random(p + off, PAGE);
    }
}

static sample_t make(const char *name, uint32_t len)
{
    sample_t s = {name, malloc(len ? len : 1), len};
    if (!s.data)
        exit(2);
    return s;
}

/* Encoder variants: the zlib engine once with each window. */
typedef struct {
    int engine;
    const char *name;
    cubeiaa_opts_t opts;
} variant_t;

static int iaa_healthy(void)
{
    static uint8_t zeros[64u << 10], comp[32u << 10], out[64u << 10];
    static int reported;
    cubeiaa_codec_t *c = NULL;
    uint32_t n = 0;
    int ok = 0;

    if (cubeiaa_codec_open(&c, CUBEIAA_ENGINE_IAA) == CUBEIAA_OK) {
        if (cubeiaa_compress_buf(c, zeros, sizeof(zeros), comp, sizeof(comp), &n) == CUBEIAA_OK &&
            cubeiaa_decompress_buf(c, comp, n, out, sizeof(out), &n) == CUBEIAA_OK &&
            n == sizeof(zeros) && memcmp(out, zeros, n) == 0)
            ok = 1;
        else if (!reported)
            fprintf(stderr, "cubeiaa-enginetest: IAA device does not answer (status %d)\n",
                    cubeiaa_codec_last_status(c));
        cubeiaa_codec_close(c);
    }
    if (!ok)
        reported = 1;
    return ok;
}

int main(void)
{
    static const int order[] = {CUBEIAA_ENGINE_IAA, CUBEIAA_ENGINE_SW, CUBEIAA_ENGINE_ZLIB};
    int engines[3], n_engines = 0;
    variant_t encoders[4];
    int n_encoders = 0;
    uint8_t *comp = malloc(SAMPLE_LEN), *out = malloc(SAMPLE_LEN);
    sample_t samples[16];
    int n = 0;

    if (!comp || !out)
        return 2;
    for (size_t i = 0; i < sizeof(order) / sizeof(order[0]); i++)
        if (cubeiaa_engine_available(order[i]))
            engines[n_engines++] = order[i];

    for (int e = 0; e < n_engines; e++) {
        cubeiaa_default_opts(&encoders[n_encoders].opts);
        encoders[n_encoders].engine = engines[e];
        encoders[n_encoders].name = cubeiaa_engine_name(engines[e]);
        n_encoders++;
        if (engines[e] == CUBEIAA_ENGINE_ZLIB) {
            cubeiaa_default_opts(&encoders[n_encoders].opts);
            encoders[n_encoders].opts.zlib_32k_window = 1;
            encoders[n_encoders].engine = CUBEIAA_ENGINE_ZLIB;
            encoders[n_encoders].name = "zlib-32K";
            n_encoders++;
        }
    }

    samples[n++] = make("zeros", SAMPLE_LEN);
    memset(samples[n - 1].data, 0, SAMPLE_LEN);
    samples[n++] = make("random", SAMPLE_LEN);
    fill_random(samples[n - 1].data, SAMPLE_LEN);
    samples[n++] = make("text", SAMPLE_LEN);
    fill_text(samples[n - 1].data, SAMPLE_LEN);
    samples[n++] = make("guest-memory-like", SAMPLE_LEN);
    fill_vmem(samples[n - 1].data, SAMPLE_LEN);

    static const uint32_t periods[] = {1, 8, 32, 100, 258, 1000, 4096};
    static char pnames[7][16];
    for (size_t i = 0; i < sizeof(periods) / sizeof(periods[0]); i++) {
        uint8_t base[4096];
        fill_random(base, periods[i]);
        snprintf(pnames[i], sizeof(pnames[i]), "periodic-%u", periods[i]);
        samples[n++] = make(pnames[i], SAMPLE_LEN);
        for (uint32_t j = 0; j < SAMPLE_LEN; j++)
            samples[n - 1].data[j] = base[j % periods[i]];
    }

    static const uint32_t dists[] = {100, 4096, 4097, 8192, 32768};
    static char dnames[5][16];
    for (size_t i = 0; i < sizeof(dists) / sizeof(dists[0]); i++) {
        snprintf(dnames[i], sizeof(dnames[i]), "two-copies-%u", dists[i]);
        samples[n++] = make(dnames[i], dists[i] * 2);
        fill_random(samples[n - 1].data, dists[i]);
        memcpy(samples[n - 1].data + dists[i], samples[n - 1].data, dists[i]);
    }

    printf("engines:");
    for (int i = 0; i < n_engines; i++)
        printf(" %s", cubeiaa_engine_name(engines[i]));
    printf("\n");
    printf("%-20s %8s  %-9s %8s %s\n", "buffer", "bytes", "written by", "bytes", "read by");

    for (int s = 0; s < n; s++) {
        for (int e = 0; e < n_encoders; e++) {
            cubeiaa_codec_t *ce = NULL;
            uint32_t clen = 0;
            int rc;

            if (cubeiaa_codec_open_opts(&ce, encoders[e].engine, &encoders[e].opts) != CUBEIAA_OK)
                continue;
            rc = cubeiaa_compress_buf(ce, samples[s].data, samples[s].len, comp, samples[s].len - 1,
                                      &clen);
            cubeiaa_codec_close(ce);
            printf("%-20s %8u  %-9s ", e == 0 ? samples[s].name : "", samples[s].len,
                   encoders[e].name);
            if (rc != CUBEIAA_OK) {
                printf("%8s  (not compressible, stored raw)\n", "-");
                continue;
            }
            printf("%8u ", clen);
            for (int d = 0; d < n_engines; d++) {
                cubeiaa_codec_t *cd = NULL;
                uint32_t olen = 0;

                if (engines[d] == CUBEIAA_ENGINE_IAA && !iaa_healthy()) {
                    printf("  %s:device-unavailable", cubeiaa_engine_name(engines[d]));
                    continue;
                }
                if (cubeiaa_codec_open_opts(&cd, engines[d], &encoders[0].opts) != CUBEIAA_OK) {
                    printf("  %s:unavailable", cubeiaa_engine_name(engines[d]));
                    continue;
                }
                rc = cubeiaa_decompress_buf(cd, comp, clen, out, samples[s].len, &olen);
                if (rc == CUBEIAA_OK && olen == samples[s].len &&
                    memcmp(out, samples[s].data, olen) == 0)
                    printf("  %s:ok", cubeiaa_engine_name(engines[d]));
                else if (rc == CUBEIAA_OK)
                    printf("  %s:WRONG(%u bytes)", cubeiaa_engine_name(engines[d]), olen);
                else
                    printf("  %s:error(status=%d)", cubeiaa_engine_name(engines[d]),
                           cubeiaa_codec_last_status(cd));
                cubeiaa_codec_close(cd);
            }
            printf("\n");
        }
    }
    return 0;
}
