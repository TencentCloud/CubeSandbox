-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cross-node restart schema: the node inventory index and the snapshot rootfs
-- capture mode. Every statement is idempotent.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

CALL cubemaster_assert_table_exists('t_cube_sandbox_spec');

CALL cubemaster_add_index_if_missing(
  't_cube_sandbox_spec',
  'idx_sandbox_spec_host_id',
  'ADD INDEX `idx_sandbox_spec_host_id` (`host_id`)'
);

CALL cubemaster_assert_table_exists('t_cube_snapshot');

CALL cubemaster_add_column_if_missing(
  't_cube_snapshot',
  'rootfs_capture',
  "varchar(16) NOT NULL DEFAULT '' COMMENT 'fs_frozen | vm_paused | live; empty means unknown'"
);

SELECT RELEASE_LOCK('cubemaster_migration_20261130073146_cross_node_restart');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

CALL cubemaster_drop_column_if_exists('t_cube_snapshot', 'rootfs_capture');
CALL cubemaster_drop_index_if_exists('t_cube_sandbox_spec', 'idx_sandbox_spec_host_id');

SELECT RELEASE_LOCK('cubemaster_migration_20261130073146_cross_node_restart');
