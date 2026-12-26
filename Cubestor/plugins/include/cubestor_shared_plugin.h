/* Copyright (C) 2026 Tencent. All rights reserved.
 * Author: Chengguang Xu <charliecgxu@tencent.com>
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/* C ABI for an external cubestor shared store.
 * The directory implementation inside cubestord does not use this table.
 * A plugin exports cubestor_shared_plugin_v1 and fills every function pointer.
 * Volume operations are ranged reads and writes. The v1 table does not expose
 * a file descriptor, pread, or flock.
 *
 * Control operations are a second optional symbol,
 * cubestor_shared_plugin_control_v1. A plugin that omits it can still serve
 * reads and writes. Create, remove, resize, lock, zero-range, and namespace
 * sync then fail with ENOTSUP.
 */

#ifndef CUBESTOR_SHARED_PLUGIN_H
#define CUBESTOR_SHARED_PLUGIN_H

#include <stddef.h>
#include <stdint.h>

#define CUBESTOR_SHARED_PLUGIN_ABI 1
#define CUBESTOR_SHARED_CAP_FALLBACK 1u
#define CUBESTOR_SHARED_CAP_FAST_CLONE (1u << 2)
struct cubestor_shared_plugin_v1 {
    uint32_t abi_version;
    /* config is plugin-defined text. Return 0 or an errno. A second init
     * without shutdown returns EBUSY. */
    int (*init)(const char *config, char *err, size_t err_len);
    void (*shutdown)(void);
    int (*capabilities)(uint32_t *caps);
    /* Call callback(name, user_data) once for each export. Omit staging names
     * beginning with ".import.". The callbacks are synchronous; a non-zero
     * callback return stops enumeration and becomes list_volumes' return code. */
    int (*list_volumes)(int (*callback)(const char *name, void *user_data),
                        void *user_data);
    int (*open_volume)(const char *name, int writable, void **volume, char *err, size_t err_len);
    int (*read_at)(void *volume, uint64_t offset, void *buf, size_t len);
    int (*write_at)(void *volume, uint64_t offset, const void *buf, size_t len);
    /* Backend object size in bytes, not the virtual size in the image header. */
    int (*get_size)(void *volume, uint64_t *out);
    int (*sync_data)(void *volume);
    void (*close_volume)(void *volume);
};

int cubestor_shared_plugin_v1(const struct cubestor_shared_plugin_v1 **out);

#define CUBESTOR_SHARED_PLUGIN_CONTROL_ABI 1

struct cubestor_shared_plugin_control_v1 {
    uint32_t abi_version;
    int (*create_volume)(const char *name, uint64_t length, void **volume, char *err,
                         size_t err_len);
    /* *removed is 1 when a file was unlinked and 0 when it was already absent. */
    int (*remove_volume)(const char *name, int *removed, char *err, size_t err_len);
    int (*set_size)(void *volume, uint64_t size_bytes);
    /* nonblock != 0 returns EAGAIN when another holder has the lock. */
    int (*lock_exclusive)(void *volume, int nonblock);
    int (*unlock)(void *volume);
    /* The range must read back as zero; freeing physical space is optional. */
    int (*zero_range)(void *volume, uint64_t offset, uint64_t length);
    /* Persist create/rename/remove metadata. Backends without a directory may no-op. */
    int (*sync_namespace)(void);
};

int cubestor_shared_plugin_control_v1(const struct cubestor_shared_plugin_control_v1 **out);

#define CUBESTOR_SHARED_PLUGIN_CLONE_ABI 1

struct cubestor_shared_plugin_clone_v1 {
    uint32_t abi_version;
    /* Clone an existing volume to a new name (e.g., via FICLONE or copy_file_range).
     * Return 0 on success, ENOTSUP if fast clone is unsupported, or another errno. */
    int (*clone_volume)(const char *src, const char *dst, char *err, size_t err_len);
};

int cubestor_shared_plugin_clone_v1(const struct cubestor_shared_plugin_clone_v1 **out);

#define CUBESTOR_SHARED_PLUGIN_RENAME_ABI 1

/* Optional extension. Plugins without this symbol still load; rename returns ENOTSUP. */
struct cubestor_shared_plugin_rename_v1 {
    uint32_t abi_version;
    /* Atomically move src to dst, returning EEXIST without changing either
     * name if dst exists. Return ENOTSUP if atomic no-replace is unavailable;
     * never emulate it with a lookup followed by rename. Staging names
     * beginning with ".import." are valid for create, remove and rename. */
    int (*rename_volume_noreplace)(const char *src, const char *dst, char *err, size_t err_len);
};

int cubestor_shared_plugin_rename_v1(const struct cubestor_shared_plugin_rename_v1 **out);

#define CUBESTOR_SHARED_PLUGIN_LINK_ABI 1

struct cubestor_shared_plugin_link_v1 {
    uint32_t abi_version;
    /* Create an O(1) metadata hard link dst -> src for deferred shared clone.
     * Return 0 on success, EEXIST if dst exists, ENOENT if src is absent,
     * ENOTSUP/EXDEV if hard links are unsupported, or another errno. */
    int (*link_volume)(const char *src, const char *dst, char *err, size_t err_len);
    /* Ensure `name` is backed by a private (unshared) object before any write.
     * Must be idempotent: if `name` is already private (e.g. st_nlink == 1),
     * return 0 without copying. Return 0 on success or an errno. */
    int (*materialize_volume)(const char *name, char *err, size_t err_len);
};

int cubestor_shared_plugin_link_v1(const struct cubestor_shared_plugin_link_v1 **out);

#endif
