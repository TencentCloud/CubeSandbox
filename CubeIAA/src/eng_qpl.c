/* SPDX-License-Identifier: Apache-2.0 */
/*
 * Intel IAA offload through the Intel Query Processing Library (QPL).
 * Every chunk is one standalone DEFLATE job, so any DEFLATE decoder
 * (zlib, IAA, the QPL software path) can read what any engine wrote.
 */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE /* CPU_SET, sched_setaffinity */
#endif
#include "eng_internal.h"

#include <dirent.h>
#include <pthread.h>
#include <sched.h>
#include <stdatomic.h>
#include <stdio.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>
#include <stdlib.h>
#include <string.h>
#include <qpl/qpl.h>

typedef struct {
    cubeiaa_eng_t base;
    qpl_job *job;
    uint8_t *job_buf;
    int dynamic;
} qpl_eng_t;

/* NUMA node whose IAA devices a job should use.
 *
 * QPL 1.x submits a job only to the devices of the node the calling thread
 * runs on. A thread on a socket without an enabled IAA device gets no device
 * and the job fails with QPL_STS_NOT_SUPPORTED_BY_WQ, also when job->numa_id
 * names a node that has devices. So the node is chosen here and, when the
 * thread is not on it, the thread is moved there for the time of the job, see
 * iaa_pin(). The node is the one this thread runs on when it has enabled
 * devices, otherwise the first one that has. CUBEIAA_IAA_NUMA=<node> overrides
 * this. */
static int32_t iaa_numa_node(void)
{
    static int32_t nodes[8];
    static int n_nodes = -1;
    static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
    uint32_t cpu = 0, node = 0;

    if (n_nodes < 0) {
        const char *env = getenv("CUBEIAA_IAA_NUMA");

        pthread_mutex_lock(&lock);
        if (n_nodes < 0) {
            n_nodes = 0;
            if (env && *env) {
                nodes[n_nodes++] = (int32_t)atoi(env);
            } else {
                DIR *dir = opendir("/sys/bus/dsa/devices");
                struct dirent *ent;

                while (dir && (ent = readdir(dir)) != NULL && n_nodes < 8) {
                    char path[320];
                    char buf[32];
                    FILE *f;
                    int32_t n;

                    if (strncmp(ent->d_name, "iax", 3) != 0)
                        continue;
                    snprintf(path, sizeof(path), "/sys/bus/dsa/devices/%s/state",
                             ent->d_name);
                    f = fopen(path, "r");
                    if (!f)
                        continue;
                    int enabled = fgets(buf, sizeof(buf), f) != NULL &&
                                  strncmp(buf, "enabled", 7) == 0;
                    fclose(f);
                    if (!enabled)
                        continue;
                    snprintf(path, sizeof(path), "/sys/bus/dsa/devices/%s/numa_node",
                             ent->d_name);
                    f = fopen(path, "r");
                    if (!f || fscanf(f, "%d", &n) != 1)
                        n = -1;
                    if (f)
                        fclose(f);
                    if (n < 0)
                        continue;
                    int seen = 0;
                    for (int i = 0; i < n_nodes; i++)
                        seen |= nodes[i] == n;
                    if (!seen)
                        nodes[n_nodes++] = n;
                }
                if (dir)
                    closedir(dir);
            }
        }
        pthread_mutex_unlock(&lock);
        if (n_nodes == 0)
            return -1; /* nothing enabled: let QPL decide and report */
    }
    if (syscall(SYS_getcpu, &cpu, &node, NULL) == 0) {
        for (int i = 0; i < n_nodes; i++)
            if (nodes[i] == (int32_t)node)
                return nodes[i];
    }
    return nodes[0];
}

/* CUBEIAA_DEBUG=1 prints the status of every job that fails. */
static int debug_enabled(void)
{
    static int cached = -1;
    if (cached < 0) {
        const char *v = getenv("CUBEIAA_DEBUG");
        cached = (v && *v && strcmp(v, "0") != 0);
    }
    return cached;
}

/* CPUs of a NUMA node, read from /sys/devices/system/node/nodeN/cpulist. */
static int node_cpu_set(int32_t node, cpu_set_t *set)
{
    char path[96], buf[4096], *p;
    FILE *f;
    int cpus = 0;

    snprintf(path, sizeof(path), "/sys/devices/system/node/node%d/cpulist", (int)node);
    f = fopen(path, "r");
    if (!f)
        return -1;
    p = fgets(buf, sizeof(buf), f);
    fclose(f);
    if (!p)
        return -1;

    CPU_ZERO(set);
    while (*p >= '0' && *p <= '9') {
        char *end;
        long first = strtol(p, &end, 10);
        long last = first;

        p = end;
        if (*p == '-') {
            last = strtol(p + 1, &end, 10);
            p = end;
        }
        for (; first <= last && first < CPU_SETSIZE; first++) {
            CPU_SET((int)first, set);
            cpus++;
        }
        if (*p == ',')
            p++;
        else
            break;
    }
    return cpus > 0 ? 0 : -1;
}

typedef struct {
    cpu_set_t saved;
    int moved;
} iaa_pin_t;

/* Move the calling thread to the node that iaa_numa_node() chose when it is
 * running elsewhere, for the time of one job; iaa_unpin() puts it back.
 *
 * The thread stays inside its current affinity mask when that still contains
 * a CPU of the target node. When it does not (the thread was pinned to another
 * socket), it goes to any CPU of the target node for the job, because that is
 * the only way to reach a device. A cgroup cpuset cannot be left this way:
 * the kernel rejects the request and the job then fails as before.
 * CUBEIAA_IAA_NO_MIGRATE=1 disables the move. */
static int iaa_pin(iaa_pin_t *pin)
{
    uint32_t cpu = 0, node = 0;
    cpu_set_t want, cur, both;
    int32_t target;

    pin->moved = 0;
    if (syscall(SYS_getcpu, &cpu, &node, NULL) != 0)
        return 0;

    target = iaa_numa_node();
    if (target < 0 || (int32_t)node == target)
        return 0;

    if (node_cpu_set(target, &want) != 0)
        return 0;
    if (sched_getaffinity(0, sizeof(cur), &cur) != 0)
        return 0;
    CPU_AND(&both, &want, &cur);
    if (CPU_COUNT(&both) > 0)
        want = both;

    if (sched_setaffinity(0, sizeof(want), &want) != 0)
        return 0;
    pin->saved = cur;
    pin->moved = 1;

    /* sched_setaffinity() normally returns once the thread has moved. Wait
     * for it anyway, because the job goes to the wrong node otherwise. */
    for (int i = 0; i < 4000; i++) {
        if (syscall(SYS_getcpu, &cpu, &node, NULL) != 0)
            break;
        if (CPU_ISSET((int)cpu, &want))
            break;
        sched_yield();
    }
    return 1;
}

static void iaa_unpin(iaa_pin_t *pin)
{
    if (pin->moved)
        sched_setaffinity(0, sizeof(pin->saved), &pin->saved);
}

static int no_migrate(void)
{
    static int cached = -1;
    if (cached < 0) {
        const char *v = getenv("CUBEIAA_IAA_NO_MIGRATE");
        cached = (v && *v && strcmp(v, "0") != 0);
    }
    return cached;
}

/* Jobs that QPL did not take at the first attempt, and that it still did not
 * take after all the retries, since the last cubeiaa_hw_retry_reset(). */
static atomic_uint submit_retries;
static atomic_uint submit_giveups;

void cubeiaa_hw_retry_reset(void)
{
    atomic_store(&submit_retries, 0u);
    atomic_store(&submit_giveups, 0u);
}

void cubeiaa_hw_retry_counts(uint32_t *retries, uint32_t *giveups)
{
    if (retries)
        *retries = atomic_load(&submit_retries);
    if (giveups)
        *giveups = atomic_load(&submit_giveups);
}

/* How often a job that QPL did not take is executed again, and the pauses in
 * between: 8 times at once, then 56 times after a yield, then up to 150 ms of
 * sleeping. */
#define SUBMIT_RETRIES 200

static void submit_pause(int attempt)
{
    if (attempt < 8)
        return;
    if (attempt < 64) {
        sched_yield();
        return;
    }
    usleep(attempt >= 150 ? 1000 : 100);
}

/* True when QPL did not hand the job to a device: every work queue it tried
 * was full (QPL_STS_QUEUES_ARE_BUSY_ERR) or it found none to take the job
 * (QPL_STS_NOT_SUPPORTED_BY_WQ), which happens when many processes use the
 * devices at once. Nothing was consumed, so the same job can be executed
 * again: a job that was not taken is not an error in the data, and it is
 * retried here instead of failing the chunk. */
static int not_submitted(qpl_status st, const qpl_job *job)
{
    return (st == QPL_STS_QUEUES_ARE_BUSY_ERR || st == QPL_STS_NOT_SUPPORTED_BY_WQ) &&
           job->total_in == 0 && job->total_out == 0;
}

static void note_submit_attempt(const char *what, qpl_status st, int attempt, int last)
{
    if (attempt == 0)
        atomic_fetch_add(&submit_retries, 1u);
    if (last)
        atomic_fetch_add(&submit_giveups, 1u);
    if (debug_enabled() && (attempt < 3 || last))
        fprintf(stderr, "cubeiaa: qpl %s not submitted (status=%d), try %d%s\n", what, (int)st,
                attempt + 2, last ? ", giving up" : "");
}

static void qpl_eng_destroy(cubeiaa_eng_t *base)
{
    qpl_eng_t *eng = (qpl_eng_t *)base;
    if (eng->job)
        qpl_fini_job(eng->job);
    free(eng->job_buf);
    free(eng);
}

static int qpl_compress(cubeiaa_eng_t *base, const uint8_t *in, uint32_t in_len,
                        uint8_t *out, uint32_t out_cap, uint32_t *out_len)
{
    qpl_eng_t *eng = (qpl_eng_t *)base;
    qpl_job *job = eng->job;

    qpl_status st;
    int attempt;

    /* The fields are set again for every attempt, in case QPL left them
     * somewhere else after a job it did not take. */
    for (attempt = 0;; attempt++) {
        job->op = qpl_op_compress;
        job->level = qpl_default_level;
        job->flags = QPL_FLAG_FIRST | QPL_FLAG_LAST | QPL_FLAG_OMIT_VERIFY;
        if (eng->dynamic)
            job->flags |= QPL_FLAG_DYNAMIC_HUFFMAN;
        job->huffman_table = NULL;
        job->next_in_ptr = (uint8_t *)(uintptr_t)in;
        job->available_in = in_len;
        job->next_out_ptr = out;
        job->available_out = out_cap;
        job->numa_id = iaa_numa_node();

        iaa_pin_t pin;
        int pinned = no_migrate() ? 0 : iaa_pin(&pin);
        st = qpl_execute_job(job);
        if (pinned)
            iaa_unpin(&pin);
        if (st == QPL_STS_OK)
            break;
        if (!not_submitted(st, job)) {
            if (attempt > 0)
                note_submit_attempt("compress", st, attempt, 1);
            break;
        }
        if (attempt >= SUBMIT_RETRIES - 1) {
            note_submit_attempt("compress", st, attempt, 1);
            break;
        }
        note_submit_attempt("compress", st, attempt, 0);
        submit_pause(attempt);
    }
    ((qpl_eng_t *)base)->base.last_status = (int)st;
    if (st != QPL_STS_OK) {
        if (debug_enabled())
            fprintf(stderr, "cubeiaa: qpl compress status=%d in=%u out=%u\n", (int)st, in_len,
                    out_cap);
        return (st == QPL_STS_MORE_OUTPUT_NEEDED) ? CUBEIAA_E_NOSUPPORT : CUBEIAA_E_ENGINE;
    }
    *out_len = job->total_out;
    return CUBEIAA_OK;
}

static int qpl_decompress(cubeiaa_eng_t *base, const uint8_t *in, uint32_t in_len,
                          uint8_t *out, uint32_t out_cap, uint32_t *out_len)
{
    qpl_eng_t *eng = (qpl_eng_t *)base;
    qpl_job *job = eng->job;

    qpl_status st;
    int attempt;

    for (attempt = 0;; attempt++) {   /* see qpl_compress() */
        job->op = qpl_op_decompress;
        job->flags = QPL_FLAG_FIRST | QPL_FLAG_LAST;
        job->huffman_table = NULL;
        job->next_in_ptr = (uint8_t *)(uintptr_t)in;
        job->available_in = in_len;
        job->next_out_ptr = out;
        job->available_out = out_cap;
        job->numa_id = iaa_numa_node();

        iaa_pin_t pin;
        int pinned = no_migrate() ? 0 : iaa_pin(&pin);
        st = qpl_execute_job(job);
        if (pinned)
            iaa_unpin(&pin);
        if (st == QPL_STS_OK)
            break;
        if (!not_submitted(st, job)) {
            if (attempt > 0)
                note_submit_attempt("decompress", st, attempt, 1);
            break;
        }
        if (attempt >= SUBMIT_RETRIES - 1) {
            note_submit_attempt("decompress", st, attempt, 1);
            break;
        }
        note_submit_attempt("decompress", st, attempt, 0);
        submit_pause(attempt);
    }
    ((qpl_eng_t *)base)->base.last_status = (int)st;
    if (st != QPL_STS_OK) {
        if (debug_enabled())
            fprintf(stderr, "cubeiaa: qpl decompress status=%d in=%u out=%u total_in=%u total_out=%u\n",
                    (int)st, in_len, out_cap, job->total_in, job->total_out);
        return (st == QPL_STS_MORE_OUTPUT_NEEDED) ? CUBEIAA_E_NOSUPPORT : CUBEIAA_E_ENGINE;
    }
    *out_len = job->total_out;
    return CUBEIAA_OK;
}

int cubeiaa_qpl_new(cubeiaa_eng_t **out, const cubeiaa_opts_t *opts, int hardware)
{
    qpl_path_t path = hardware ? qpl_path_hardware : qpl_path_software;
    uint32_t job_size = 0;
    const size_t alignment = 2u << 20; /* QPL wants job buffers hugepage aligned */

    if (qpl_get_job_size(path, &job_size) != QPL_STS_OK)
        return CUBEIAA_E_NOSUPPORT;

    qpl_eng_t *eng = calloc(1, sizeof(*eng));
    size_t buf_size = ((size_t)job_size + alignment - 1) & ~(alignment - 1);
    uint8_t *buf = aligned_alloc(alignment, buf_size);
    if (!eng || !buf) {
        free(eng);
        free(buf);
        return CUBEIAA_E_NOMEM;
    }
    if (qpl_init_job(path, (qpl_job *)buf) != QPL_STS_OK) {
        free(eng);
        free(buf);
        return CUBEIAA_E_NOSUPPORT;
    }
    eng->base.compress = qpl_compress;
    eng->base.decompress = qpl_decompress;
    eng->base.destroy = qpl_eng_destroy;
    eng->job = (qpl_job *)buf;
    eng->job_buf = buf;
    eng->dynamic = (opts && opts->dynamic_huffman) ? 1 : 0;
    *out = &eng->base;
    return CUBEIAA_OK;
}

/* True when a job can run on an IAA device: the work queues must have been
 * configured with accel-config. A success is cached; a failure is retried on
 * the next call, because a device can refuse jobs for a short while after an
 * earlier job failed. */
int cubeiaa_qpl_available(void)
{
    static int available;
    static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;

    pthread_mutex_lock(&lock);
    if (!available) {
        for (int tries = 0; tries < 5 && !available; tries++) {
            cubeiaa_eng_t *eng = NULL;
            uint8_t in[4096], out[8192];
            uint32_t out_len = 0;

            memset(in, 0, sizeof(in));
            memset(out, 0, sizeof(out));
            if (cubeiaa_qpl_new(&eng, NULL, 1) == CUBEIAA_OK) {
                if (eng->compress(eng, in, sizeof(in), out, sizeof(out), &out_len) ==
                        CUBEIAA_OK &&
                    out_len > 0 && out_len < sizeof(in))
                    available = 1;
                eng->destroy(eng);
            }
            if (!available) {
                /* Give a busy work queue time to drain before probing again. */
                struct timespec pause = {0, 20 * 1000 * 1000};
                nanosleep(&pause, NULL);
            }
        }
    }
    pthread_mutex_unlock(&lock);
    return available;
}
