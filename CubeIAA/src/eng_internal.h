/* SPDX-License-Identifier: Apache-2.0 */
#ifndef CUBEIAA_ENG_INTERNAL_H
#define CUBEIAA_ENG_INTERNAL_H

#include "cubeiaa.h"

/* One compression context, used by a single thread at a time. */
typedef struct cubeiaa_eng cubeiaa_eng_t;
struct cubeiaa_eng {
    int (*compress)(cubeiaa_eng_t *eng, const uint8_t *in, uint32_t in_len,
                    uint8_t *out, uint32_t out_cap, uint32_t *out_len);
    int (*decompress)(cubeiaa_eng_t *eng, const uint8_t *in, uint32_t in_len,
                      uint8_t *out, uint32_t out_cap, uint32_t *out_len);
    void (*destroy)(cubeiaa_eng_t *eng);
    int last_status; /* engine-specific status of the last operation */
};

int cubeiaa_zlib_new(cubeiaa_eng_t **out, const cubeiaa_opts_t *opts);
int cubeiaa_qpl_new(cubeiaa_eng_t **out, const cubeiaa_opts_t *opts, int hardware);
#ifdef CUBEIAA_WITH_QPL
/* Jobs that QPL did not take at the first attempt, since the last reset: how
 * many were taken on a later attempt, and how many never. */
void cubeiaa_hw_retry_reset(void);
void cubeiaa_hw_retry_counts(uint32_t *retries, uint32_t *giveups);
#else
static inline void cubeiaa_hw_retry_reset(void)
{
}

static inline void cubeiaa_hw_retry_counts(uint32_t *retries, uint32_t *giveups)
{
    *retries = 0;
    *giveups = 0;
}
#endif

int cubeiaa_qpl_available(void);

void cubeiaa_set_err(char *err, size_t err_size, const char *fmt, ...)
    __attribute__((format(printf, 3, 4)));

#endif /* CUBEIAA_ENG_INTERNAL_H */
