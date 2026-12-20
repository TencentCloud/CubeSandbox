-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- PostgreSQL twin: freeze the origin node's machine-type label on pause snapshots.

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261215040914_pause_origin_mtype', 60);

SELECT cubemaster_assert_table_exists('t_cube_pause_snapshot');

SELECT cubemaster_add_column_if_missing(
  't_cube_pause_snapshot',
  'origin_machine_type',
  $$varchar(64) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_pause_snapshot.origin_machine_type IS 'frozen origin machine-type label at pause';

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261215040914_pause_origin_mtype'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261215040914_pause_origin_mtype', 60);

SELECT cubemaster_drop_column_if_exists('t_cube_pause_snapshot', 'origin_machine_type');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261215040914_pause_origin_mtype'));
