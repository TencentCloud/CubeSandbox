/* SPDX-License-Identifier: Apache-2.0 */
/* cubeiaa command line tool: `serve`, which writes the pages a snapshot holds
 * compressed into the memory of the VM before it starts. */

#ifndef CUBEIAA_SERVE_H
#define CUBEIAA_SERVE_H

#include <sys/types.h>
#include <stdint.h>

#include "cubeiaa.h"

/* How long serve waits for the hypervisor by default. A serve whose VM never
 * comes, because the sandbox could not start, leaves by itself after that. */
#define SERVE_WAIT_DEFAULT 300u

struct serve_args {
    const char *path;    /* the cubeiaa file */
    const char *sock;    /* where to wait for the hypervisor to connect */
    unsigned wait;       /* seconds to wait for the hypervisor, 0 for ever */
    int readahead;       /* read the entire stream into the page cache at the start */
    const cubeiaa_opts_t *opts;
};

int cmd_serve(const struct serve_args *args);

/* The process on the other end of an accepted connection, from its
 * credentials; -1 with the reason in err. */
int peer_pid(int cfd, pid_t *pid, char *err, size_t err_size);

/* A sequenced-packet socket to wait for the hypervisor on; -1 with the reason
 * in err. */
int serve_listen_on(const char *path, char *err, size_t err_size);

#endif
