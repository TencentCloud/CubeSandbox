/* SPDX-License-Identifier: Apache-2.0 */
//

#ifndef CUBEIAA_SNAP_H
#define CUBEIAA_SNAP_H

#include <stdint.h>

#include "cubeiaa.h"

/* What the hypervisor sends snap, all little-endian: `magic`, `version`, the
 * number of regions, the size of this part (32), the size of the guest memory
 * and a reserved word; then, per region (24 bytes), the address it is mapped
 * at in the hypervisor, its length and where it starts in the image, all
 * little-endian. "LZCS" as the bytes go. The regions are the ranges of guest
 * memory the VM has modified since it was restored from the image the
 * snapshot is taken against; there may be as many as SNAP_DIRTY_MAX_REGIONS,
 * or none. */
#define SNAP_MAGIC 0x53435A4CU
#define SNAP_VERSION 1U
#define SNAP_HEAD_BYTES 32U
#define SNAP_REGION_BYTES 24U
#define SNAP_DIRTY_MAX_REGIONS 2048U
/* "LZCD" as the bytes go: what the hypervisor sends when those ranges are to
 * be written into the memory it maps before the VM starts (serve). The
 * message is the one snap gets; a region is then where a range of the
 * image lies in the hypervisor's memory. */
#define SNAP_DIRTY_MAGIC 0x445A434CU
/* How long snap waits for the hypervisor by default. */
#define SNAP_WAIT_DEFAULT 300u

struct snap_args {
    const char *sock; /* where to wait for the hypervisor to connect */
    const char *out;  /* the cubeiaa file to write */
    unsigned wait;    /* seconds to wait for the hypervisor, 0 for ever */
    const cubeiaa_opts_t *opts;
};

int cmd_snap(const struct snap_args *args);

#endif
