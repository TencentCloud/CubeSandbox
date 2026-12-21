/* SPDX-License-Identifier: Apache-2.0 */
/*
 * Software fallback: raw DEFLATE streams from zlib, the same format that
 * IAA produces, so chunks compressed by either engine are interchangeable.
 */
#include "eng_internal.h"

#include <stdlib.h>
#include <string.h>
#include <zlib.h>

typedef struct {
    cubeiaa_eng_t base;
    z_stream def;
    z_stream inf;
    int def_ready;
    int inf_ready;
    int level;
    int window_bits;
} zlib_eng_t;

static int zlib_compress(cubeiaa_eng_t *base, const uint8_t *in, uint32_t in_len,
                         uint8_t *out, uint32_t out_cap, uint32_t *out_len)
{
    zlib_eng_t *eng = (zlib_eng_t *)base;
    z_stream *s = &eng->def;

    if (!eng->def_ready) {
        memset(s, 0, sizeof(*s));
        if (deflateInit2(s, eng->level, Z_DEFLATED, eng->window_bits, 9, Z_DEFAULT_STRATEGY) !=
            Z_OK)
            return CUBEIAA_E_ENGINE;
        eng->def_ready = 1;
    } else if (deflateReset(s) != Z_OK) {
        return CUBEIAA_E_ENGINE;
    }
    s->next_in = (Bytef *)(uintptr_t)in;
    s->avail_in = in_len;
    s->next_out = out;
    s->avail_out = out_cap;
    int rc = deflate(s, Z_FINISH);
    eng->base.last_status = rc;
    if (rc == Z_BUF_ERROR)
        return CUBEIAA_E_NOSUPPORT; /* compressed output does not fit */
    if (rc != Z_STREAM_END)
        return CUBEIAA_E_ENGINE;
    *out_len = out_cap - s->avail_out;
    return CUBEIAA_OK;
}

static int zlib_decompress(cubeiaa_eng_t *base, const uint8_t *in, uint32_t in_len,
                           uint8_t *out, uint32_t out_cap, uint32_t *out_len)
{
    zlib_eng_t *eng = (zlib_eng_t *)base;
    z_stream *s = &eng->inf;

    if (!eng->inf_ready) {
        memset(s, 0, sizeof(*s));
        if (inflateInit2(s, -15) != Z_OK)
            return CUBEIAA_E_ENGINE;
        eng->inf_ready = 1;
    } else if (inflateReset(s) != Z_OK) {
        return CUBEIAA_E_ENGINE;
    }
    s->next_in = (Bytef *)(uintptr_t)in;
    s->avail_in = in_len;
    s->next_out = out;
    s->avail_out = out_cap;
    int rc = inflate(s, Z_FINISH);
    eng->base.last_status = rc;
    if (rc == Z_BUF_ERROR)
        return CUBEIAA_E_NOSUPPORT; /* output buffer too small */
    if (rc != Z_STREAM_END || s->avail_in != 0)
        return CUBEIAA_E_ENGINE;
    *out_len = out_cap - s->avail_out;
    return CUBEIAA_OK;
}

static void zlib_destroy(cubeiaa_eng_t *base)
{
    zlib_eng_t *eng = (zlib_eng_t *)base;
    if (eng->def_ready)
        deflateEnd(&eng->def);
    if (eng->inf_ready)
        inflateEnd(&eng->inf);
    free(eng);
}

int cubeiaa_zlib_new(cubeiaa_eng_t **out, const cubeiaa_opts_t *opts)
{
    zlib_eng_t *eng = calloc(1, sizeof(*eng));
    if (!eng)
        return CUBEIAA_E_NOMEM;
    eng->base.compress = zlib_compress;
    eng->base.decompress = zlib_decompress;
    eng->base.destroy = zlib_destroy;
    eng->level = (opts && opts->level > 0) ? opts->level : 1;
    /* IAA keeps 4 KiB of decompression history, so streams that reference
     * farther back than that cannot be decoded by IAA. The zlib engine
     * therefore uses a 4K window unless told otherwise. */
    eng->window_bits = (opts && opts->zlib_32k_window) ? -15 : -12;
    *out = &eng->base;
    return CUBEIAA_OK;
}
