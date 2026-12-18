-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
-- Freeze builder facts independently of the physical hf1 package name.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261215094500_replica_origin', 60);

CALL cubemaster_assert_table_exists('t_cube_template_replica');

CALL cubemaster_add_column_if_missing(
  't_cube_template_replica',
  'origin_host_facts_json',
  "varchar(1024) NOT NULL DEFAULT '' COMMENT 'frozen origin CPU and kernel facts at build'"
);

CALL cubemaster_add_column_if_missing(
  't_cube_template_replica',
  'origin_machine_type',
  "varchar(64) NOT NULL DEFAULT '' COMMENT 'frozen origin machine-type label at build'"
);

SELECT RELEASE_LOCK('cubemaster_migration_20261215094500_replica_origin');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261215094500_replica_origin', 60);

CALL cubemaster_drop_column_if_exists('t_cube_template_replica', 'origin_machine_type');
CALL cubemaster_drop_column_if_exists('t_cube_template_replica', 'origin_host_facts_json');

SELECT RELEASE_LOCK('cubemaster_migration_20261215094500_replica_origin');
