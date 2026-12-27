-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Pause bindings pin the rootfs artifact their sandbox runs on (MySQL).
--
-- A paused sandbox only resumes on the exact rootfs its memory snapshot was
-- taken on, so the artifact must outlive template deletion or rebuild while
-- the binding exists. NULL means the binding predates this column and has not
-- been backfilled yet (the artifact GC backfills it from t_cube_sandbox_spec
-- at the start of every pass); an empty string means the sandbox uses no
-- Master-managed artifact.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212100000_pause_rootfs_artifact', 60);

CALL cubemaster_assert_table_exists('t_cube_pause_snapshot');

CALL cubemaster_add_column_if_missing(
  't_cube_pause_snapshot',
  'rootfs_artifact_id',
  "varchar(128) DEFAULT NULL COMMENT 'rootfs artifact pinned by this pause; NULL until backfilled, empty when none'"
);

CALL cubemaster_add_index_if_missing(
  't_cube_pause_snapshot',
  'idx_pause_snapshot_rootfs_artifact',
  'ADD INDEX `idx_pause_snapshot_rootfs_artifact` (`rootfs_artifact_id`)'
);

SELECT RELEASE_LOCK('cubemaster_migration_20261212100000_pause_rootfs_artifact');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212100000_pause_rootfs_artifact', 60);

CALL cubemaster_drop_index_if_exists('t_cube_pause_snapshot', 'idx_pause_snapshot_rootfs_artifact');

CALL cubemaster_drop_column_if_exists('t_cube_pause_snapshot', 'rootfs_artifact_id');

SELECT RELEASE_LOCK('cubemaster_migration_20261212100000_pause_rootfs_artifact');
