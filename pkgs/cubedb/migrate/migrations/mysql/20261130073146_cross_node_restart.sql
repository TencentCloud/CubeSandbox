-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cross-node restart schema: ownership generation/provenance on the sandbox
-- status row, the node inventory index, and the snapshot rootfs capture mode.
-- Every statement is idempotent; content is frozen once applied anywhere.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

CALL cubemaster_assert_table_exists('t_cube_sandbox_status');
CALL cubemaster_assert_table_exists('t_cube_sandbox_spec');

CALL cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'owner_epoch',
  "bigint NOT NULL DEFAULT 0 COMMENT 'ownership generation; a lower report is a stale copy that lost the sandbox'"
);
CALL cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'restore_source',
  "varchar(16) NOT NULL DEFAULT '' COMMENT 'snapshot | template | empty'"
);
CALL cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'evacuated_from',
  "varchar(64) NOT NULL DEFAULT '' COMMENT 'node the sandbox was moved away from'"
);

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
CALL cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'evacuated_from');
CALL cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'restore_source');
CALL cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'owner_epoch');

SELECT RELEASE_LOCK('cubemaster_migration_20261130073146_cross_node_restart');
