-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Freeze the origin node's machine-type label on pause snapshots so cross-node
-- resume keeps machine-type matching after the origin node is removed.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261215040914_pause_origin_mtype', 60);

CALL cubemaster_assert_table_exists('t_cube_pause_snapshot');

CALL cubemaster_add_column_if_missing(
  't_cube_pause_snapshot',
  'origin_machine_type',
  "varchar(64) NOT NULL DEFAULT '' COMMENT 'frozen origin machine-type label at pause'"
);

SELECT RELEASE_LOCK('cubemaster_migration_20261215040914_pause_origin_mtype');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261215040914_pause_origin_mtype', 60);

CALL cubemaster_drop_column_if_exists('t_cube_pause_snapshot', 'origin_machine_type');

SELECT RELEASE_LOCK('cubemaster_migration_20261215040914_pause_origin_mtype');
