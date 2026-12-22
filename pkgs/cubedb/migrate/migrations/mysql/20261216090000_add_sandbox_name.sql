-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Add the caller-specified sandbox name (stable routing key, issue #2005).
--
-- `name` is optional: NULL means the caller did not request a stable name.
-- Uniqueness for live sandboxes is enforced through the STORED generated
-- column name_key, which is non-NULL only for rows whose deleted_at is NULL.
-- A plain UNIQUE index on `name` would hit the soft-delete + unique-key trap
-- (see docs/guide/soft-delete-purge.md): tombstoned rows would keep occupying
-- the name forever, since soft_delete_purge is off by default.
--
-- Generated columns must reference other columns of the same row; MySQL has
-- no partial indexes, so this mirrors the template-alias migration pattern
-- and keeps the index signature identical to the PostgreSQL counterpart.
--
-- PostgreSQL counterpart: postgres/20261216090000_add_sandbox_name.sql

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261216090000_sbx_name', 60);

CALL cubemaster_add_column_if_missing(
  't_cube_sandbox_spec',
  'name',
  'varchar(64) DEFAULT NULL'
);

CALL cubemaster_add_column_if_missing(
  't_cube_sandbox_spec',
  'name_key',
  'varchar(64) GENERATED ALWAYS AS (CASE WHEN `deleted_at` IS NULL THEN `name` ELSE NULL END) STORED'
);

CALL cubemaster_add_index_if_missing(
  't_cube_sandbox_spec',
  'uk_sandbox_spec_name',
  'ADD UNIQUE INDEX `uk_sandbox_spec_name` (`name_key`)'
);

SELECT RELEASE_LOCK('cubemaster_migration_20261216090000_sbx_name');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261216090000_sbx_name', 60);

CALL cubemaster_drop_index_if_exists(
  't_cube_sandbox_spec',
  'uk_sandbox_spec_name'
);

CALL cubemaster_drop_column_if_exists(
  't_cube_sandbox_spec',
  'name_key'
);

CALL cubemaster_drop_column_if_exists(
  't_cube_sandbox_spec',
  'name'
);

SELECT RELEASE_LOCK('cubemaster_migration_20261216090000_sbx_name');
