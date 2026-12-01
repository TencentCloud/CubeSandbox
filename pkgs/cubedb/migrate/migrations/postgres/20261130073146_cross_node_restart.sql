-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- PostgreSQL twin of the cross-node restart schema migration.

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

SELECT cubemaster_assert_table_exists('t_cube_sandbox_status');
SELECT cubemaster_assert_table_exists('t_cube_sandbox_spec');

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'owner_epoch',
  'bigint NOT NULL DEFAULT 0'
);
COMMENT ON COLUMN t_cube_sandbox_status.owner_epoch IS 'ownership generation; a lower report is a stale copy that lost the sandbox';

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'restore_source',
  $$varchar(16) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_sandbox_status.restore_source IS 'snapshot | template | empty';

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'evacuated_from',
  $$varchar(64) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_sandbox_status.evacuated_from IS 'node the sandbox was moved away from';

SELECT cubemaster_add_index_if_missing(
  't_cube_sandbox_spec',
  'idx_sandbox_spec_host_id',
  'CREATE INDEX idx_sandbox_spec_host_id ON t_cube_sandbox_spec (host_id)'
);

SELECT cubemaster_assert_table_exists('t_cube_snapshot');

SELECT cubemaster_add_column_if_missing(
  't_cube_snapshot',
  'rootfs_capture',
  $$varchar(16) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_snapshot.rootfs_capture IS 'fs_frozen | vm_paused | live; empty means unknown';

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261130073146_cross_node_restart'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

SELECT cubemaster_drop_column_if_exists('t_cube_snapshot', 'rootfs_capture');
SELECT cubemaster_drop_index_if_exists('t_cube_sandbox_spec', 'idx_sandbox_spec_host_id');
SELECT cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'evacuated_from');
SELECT cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'restore_source');
SELECT cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'owner_epoch');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261130073146_cross_node_restart'));
