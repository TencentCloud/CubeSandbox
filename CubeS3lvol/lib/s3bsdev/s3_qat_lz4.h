/* Copyright (c) 2026 Tencent Inc.
 * SPDX-License-Identifier: Apache-2.0 */
#ifndef S3LVOL_QAT_LZ4_H
#define S3LVOL_QAT_LZ4_H

/* qlz4_init() errors; the caller keeps using liblz4. */
#define QLZ4_ENOLIB  (-1) /* qatlib not installed */
#define QLZ4_EMEM    (-2) /* usdm memory init failed */
#define QLZ4_ESTART  (-3) /* no device / VF, or no permission */
#define QLZ4_ENOINST (-4) /* no dc instance */
#define QLZ4_EINST   (-5) /* no dc instance could be started */

/* Loads qatlib (dlopen) and starts up to max_inst dc instances; returns how
 * many (>0) or one of the QLZ4_E* errors. */
int qlz4_init(int level, int max_inst);
const char *qlz4_strerror(int rc);
/* Raw LZ4 block (liblz4 LZ4_compress_default compatible); <0 means use software. */
int qlz4_compress(const void *src, int src_len, void *dst, int dst_cap);
/* Decompress a raw LZ4 block; returns the decompressed size or <0 (use software). */
int qlz4_decompress(const void *src, int src_len, void *dst, int dst_cap);

#endif
