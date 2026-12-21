/* SPDX-License-Identifier: Apache-2.0 */
/*
 * cubeiaa - chunked DEFLATE compression for sparse memory images, with
 * optional Intel IAA (In-Memory Analytics Accelerator) offload through QPL.
 */
#ifndef CUBEIAA_H
#define CUBEIAA_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define CUBEIAA_MAGIC "CUBEIAC1"
#define CUBEIAA_VERSION 1u
#define CUBEIAA_HEADER_SIZE 64u
#define CUBEIAA_INDEX_ENTRY_SIZE 24u

#define CUBEIAA_DEFAULT_CHUNK_SIZE (4u << 20)
#define CUBEIAA_MIN_CHUNK_SIZE (64u << 10)
#define CUBEIAA_MAX_CHUNK_SIZE (256u << 20)

/* Per-chunk flags, stored in the index entry. */
#define CUBEIAA_CHUNK_STORED 0x80000000u /* incompressible: bytes are stored raw */
#define CUBEIAA_CHUNK_ZERO 0x40000000u   /* all zeros: nothing stored, restored as a hole */

typedef enum {
    CUBEIAA_OK = 0,
    CUBEIAA_E_ARG = 1,
    CUBEIAA_E_IO = 2,
    CUBEIAA_E_FORMAT = 3,
    CUBEIAA_E_ENGINE = 4,
    CUBEIAA_E_NOSUPPORT = 5,
    CUBEIAA_E_CRC = 6,
    CUBEIAA_E_NOMEM = 7,
    CUBEIAA_E_STOPPED = 8, /* asked to stop before the end, see cubeiaa_request_stop */
} cubeiaa_rc_t;

typedef enum {
    CUBEIAA_ENGINE_AUTO = 0,
    CUBEIAA_ENGINE_IAA = 1,  /* Intel IAA device through QPL */
    CUBEIAA_ENGINE_SW = 2,   /* QPL software path */
    CUBEIAA_ENGINE_ZLIB = 3, /* zlib, always available as the fallback */
} cubeiaa_engine_t;

typedef struct {
    int engine;          /* cubeiaa_engine_t; AUTO picks IAA when available */
    int dynamic_huffman; /* IAA/SW: 1 = dynamic Huffman, 0 = fixed Huffman */
    int level;           /* zlib level 1..9, used by the zlib engine only */
    int zlib_32k_window; /* zlib engine: 1 = 32K LZ77 window. 0 (default) = 4K
                          * window, the largest that IAA can decompress */
    uint32_t chunk_size; /* uncompressed bytes per chunk */
    int jobs;            /* parallel jobs; 0 = auto */
    int verify;          /* decompress: verify the CRC32 of every chunk */
} cubeiaa_opts_t;

typedef struct {
    int engine;         /* engine actually used */
    const char *engine_name;
    uint64_t file_size; /* original file size */
    uint64_t raw_bytes; /* bytes read from the data extents of the input */
    uint64_t comp_bytes; /* stored bytes of all chunks (without header and index) */
    uint64_t out_bytes;  /* size of the compressed file, or of the restored file */
    uint32_t chunks;
    uint32_t stored_chunks;
    uint32_t zero_chunks;
    double seconds;
    uint32_t hw_retries; /* jobs the accelerator did not take at once and took later */
    uint32_t hw_giveups; /* jobs it still did not take after all the retries */
} cubeiaa_stats_t;

/* On-disk header, all fields little-endian. */
typedef struct {
    uint32_t flags;
    uint32_t chunk_size;
    uint32_t chunk_count;
    uint32_t engine;
    uint64_t orig_size;
    uint64_t index_offset;
    uint64_t data_offset;
} cubeiaa_header_t;

typedef struct {
    uint64_t offset; /* offset of the chunk in the original file */
    uint32_t raw_len;
    uint32_t comp_len;
    uint32_t flags;
    uint32_t crc; /* CRC32 of the uncompressed chunk */
} cubeiaa_chunk_t;

void cubeiaa_default_opts(cubeiaa_opts_t *opts);
/* 1 when the engine works on this host. IAA is probed with a small job. */
int cubeiaa_engine_available(int engine);
const char *cubeiaa_engine_name(int engine);
const char *cubeiaa_strerror(int rc);

int cubeiaa_compress_file(const char *in_path, const char *out_path,
                          const cubeiaa_opts_t *opts, cubeiaa_stats_t *stats,
                          char *err, size_t err_size);
int cubeiaa_decompress_file(const char *in_path, const char *out_path,
                            const cubeiaa_opts_t *opts, cubeiaa_stats_t *stats,
                            char *err, size_t err_size);
/* A range of an image that is not a file, and where it is read from. */
typedef struct {
    uint64_t offset; /* where the range lies in the image */
    uint64_t length;
    uint64_t source; /* where it is read from in the descriptor */
} cubeiaa_region_t;
/* cubeiaa_compress_spans is cubeiaa_compress_file for what a VM has modified
 * since it was restored, an image that lies in a descriptor which has no
 * extents to ask, such as the memory of a process seen through /proc/<pid>/mem.
 * The regions are the ranges of guest memory the VM has modified, in order and
 * not overlapping, and need not reach the end of the image. in_fd stays open;
 * it is read at source + (offset of the chunk - offset of its region), in
 * whole pages. What lies in no region is left out, as it is still in the image
 * the VM was restored from; a range that is all zeros is recorded as zero, for
 * it is a change all the same and has to be written over the image when the VM
 * is restored. There may be no region at all: the image is then empty. The
 * result is a cubeiaa file as cubeiaa_compress_file writes it. */
int cubeiaa_compress_spans(int in_fd, const cubeiaa_region_t *regions, uint32_t nregions,
                           uint64_t file_size, const char *out_path,
                           const cubeiaa_opts_t *opts, cubeiaa_stats_t *stats,
                           char *err, size_t err_size);

/* Ending before the end.
 *
 * A job that an accelerator has taken is left to finish, and every engine is
 * closed only once its job has: a process that dies with a job in flight can
 * leave the device's work queue waiting for that job for ever: on Linux 6.8
 * with idxd, a process killed while decompressing makes every later close of a
 * queue of that device hang in its drain. So a program that
 * has to end early, on a signal for instance, asks for it here instead of
 * exiting: the threads finish the chunk in their hands, close their engines,
 * and the file functions return CUBEIAA_E_STOPPED.
 *
 * cubeiaa_request_stop() only sets a flag, so a signal handler may call it. */
void cubeiaa_request_stop(void);
int cubeiaa_stop_requested(void);

int cubeiaa_read_header(int fd, cubeiaa_header_t *header, char *err, size_t err_size);
/* chunks must hold header->chunk_count entries. */
int cubeiaa_read_index(int fd, const cubeiaa_header_t *header, cubeiaa_chunk_t *chunks,
                       char *err, size_t err_size);

/* Reading a file on demand: open it once, then find the chunk that holds an
 * offset of the original file and decode that chunk alone. One reader decodes
 * with one engine context, so it must be used by one thread at a time. */
typedef struct cubeiaa_reader cubeiaa_reader_t;

typedef enum {
    CUBEIAA_AT_HOLE = 0, /* nothing is stored here: the original file had a hole */
    CUBEIAA_AT_ZERO,     /* a chunk that was all zeros */
    CUBEIAA_AT_DATA,     /* a stored chunk, compressed or not */
} cubeiaa_at_t;

int cubeiaa_reader_open(cubeiaa_reader_t **reader, const char *path, const cubeiaa_opts_t *opts,
                        char *err, size_t err_size);
void cubeiaa_reader_close(cubeiaa_reader_t *reader);
/* Size of the original file and number of chunks in the index. */
uint64_t cubeiaa_reader_size(const cubeiaa_reader_t *reader);
uint32_t cubeiaa_reader_chunks(const cubeiaa_reader_t *reader);
/* What lies at offset `off` of the original file. For CUBEIAA_AT_ZERO and
 * CUBEIAA_AT_DATA `*index` is the chunk that holds it; for CUBEIAA_AT_HOLE it is
 * the first chunk stored after it, or the chunk count when there is none. */
cubeiaa_at_t cubeiaa_reader_at(const cubeiaa_reader_t *reader, uint64_t off, uint32_t *index);
/* Where what lies at `off` ends: the end of that chunk, or for a hole the start
 * of the next chunk or the end of the file. */
uint64_t cubeiaa_reader_until(const cubeiaa_reader_t *reader, uint32_t index, cubeiaa_at_t at);
/* Offset in the original file and uncompressed length of chunk `index`. */
uint64_t cubeiaa_reader_chunk_offset(const cubeiaa_reader_t *reader, uint32_t index);
uint32_t cubeiaa_reader_chunk_length(const cubeiaa_reader_t *reader, uint32_t index);
/* Bytes the chunk takes up in the cubeiaa file: 0 for a zero chunk. */
uint32_t cubeiaa_reader_chunk_stored(const cubeiaa_reader_t *reader, uint32_t index);
/* Decode chunk `index` into `out`, which must hold its uncompressed length.
 * The CRC of the chunk is checked when the options ask for it.
 * Returns CUBEIAA_OK with `*out_len` set, or CUBEIAA_E_ARG, CUBEIAA_E_IO,
 * CUBEIAA_E_FORMAT, CUBEIAA_E_CRC or what the engine returned. */
int cubeiaa_reader_decode(cubeiaa_reader_t *reader, uint32_t index, uint8_t *out,
                          uint32_t out_cap, uint32_t *out_len);

/* Single-buffer codec: one context per thread.
 *
 * The iaa engine needs an enabled IAA device on the NUMA node the calling
 * thread runs on. When there is none, cubeiaa moves the thread to a node that
 * has one for the time of each compress/decompress call and puts it back
 * afterwards; set CUBEIAA_IAA_NO_MIGRATE=1 to switch that off. */
typedef struct cubeiaa_codec cubeiaa_codec_t;
int cubeiaa_codec_open(cubeiaa_codec_t **codec, int engine);
/* Same, with options for the engine (zlib level and window). */
int cubeiaa_codec_open_opts(cubeiaa_codec_t **codec, int engine, const cubeiaa_opts_t *opts);
void cubeiaa_codec_close(cubeiaa_codec_t *codec);
/* Both return CUBEIAA_OK, CUBEIAA_E_ENGINE, or CUBEIAA_E_NOSUPPORT when the
 * output buffer is too small. */
int cubeiaa_compress_buf(cubeiaa_codec_t *codec, const uint8_t *in, uint32_t in_len,
                         uint8_t *out, uint32_t out_cap, uint32_t *out_len);
int cubeiaa_decompress_buf(cubeiaa_codec_t *codec, const uint8_t *in, uint32_t in_len,
                           uint8_t *out, uint32_t out_cap, uint32_t *out_len);
/* Status of the last operation as the engine reported it: a qpl_status value
 * for iaa and sw, a zlib return code for zlib. */
int cubeiaa_codec_last_status(const cubeiaa_codec_t *codec);
uint32_t cubeiaa_crc32(const uint8_t *buf, size_t len);

#ifdef __cplusplus
}
#endif

#endif /* CUBEIAA_H */
