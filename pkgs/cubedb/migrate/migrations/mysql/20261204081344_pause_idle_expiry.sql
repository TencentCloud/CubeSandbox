-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0

-- +goose NO TRANSACTION
-- +goose Up
CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261204081344_pause_idle_expiry', 60);
CALL cubemaster_assert_table_exists('t_cube_pause_snapshot');
CALL cubemaster_add_column_if_missing('t_cube_pause_snapshot', 'idle_policy_id', 'varchar(64) NULL');
CALL cubemaster_add_column_if_missing('t_cube_pause_snapshot', 'idle_kill_due_at_ms', 'bigint NULL');
CALL cubemaster_add_index_if_missing('t_cube_pause_snapshot', 'idx_pause_idle_due',
  'ADD INDEX `idx_pause_idle_due` (`status`, `idle_kill_due_at_ms`, `snapshot_id`)');
SELECT RELEASE_LOCK('cubemaster_migration_20261204081344_pause_idle_expiry');

-- +goose Down
CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261204081344_pause_idle_expiry', 60);
CALL cubemaster_drop_index_if_exists('t_cube_pause_snapshot', 'idx_pause_idle_due');
CALL cubemaster_drop_column_if_exists('t_cube_pause_snapshot', 'idle_kill_due_at_ms');
CALL cubemaster_drop_column_if_exists('t_cube_pause_snapshot', 'idle_policy_id');
SELECT RELEASE_LOCK('cubemaster_migration_20261204081344_pause_idle_expiry');
