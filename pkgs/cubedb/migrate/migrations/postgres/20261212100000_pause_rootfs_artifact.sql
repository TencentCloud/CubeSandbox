-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Pause bindings pin the rootfs artifact their sandbox runs on (PostgreSQL).
-- See the MySQL twin for the NULL / empty-string semantics.

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212100000_pause_rootfs_artifact', 60);

SELECT cubemaster_assert_table_exists('t_cube_pause_snapshot');

SELECT cubemaster_add_column_if_missing('t_cube_pause_snapshot', 'rootfs_artifact_id', 'varchar(128) DEFAULT NULL');
COMMENT ON COLUMN t_cube_pause_snapshot.rootfs_artifact_id IS 'rootfs artifact pinned by this pause; NULL until backfilled, empty when none';

SELECT cubemaster_add_index_if_missing(
  't_cube_pause_snapshot',
  'idx_pause_snapshot_rootfs_artifact',
  'CREATE INDEX idx_pause_snapshot_rootfs_artifact ON t_cube_pause_snapshot (rootfs_artifact_id)'
);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212100000_pause_rootfs_artifact'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212100000_pause_rootfs_artifact', 60);

SELECT cubemaster_drop_index_if_exists('t_cube_pause_snapshot', 'idx_pause_snapshot_rootfs_artifact');

SELECT cubemaster_drop_column_if_exists('t_cube_pause_snapshot', 'rootfs_artifact_id');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212100000_pause_rootfs_artifact'));
