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
-- A generated column (rather than a PostgreSQL partial index) mirrors the
-- template-alias migration so the cross-dialect schema-alignment test sees
-- identical column sets and index signatures in both dialects.
--
-- MySQL counterpart: mysql/20261216090000_add_sandbox_name.sql

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261216090000_sbx_name', 60);

SELECT cubemaster_assert_table_exists('t_cube_sandbox_spec');

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_spec',
  'name',
  'varchar(64) DEFAULT NULL'
);

-- Generated column: non-NULL only for live rows. Tombstones (deleted_at set)
-- release the name immediately, so a killed sandbox's name can be reused by
-- a recreate without waiting for the (default-off) tombstone purge.
SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_spec',
  'name_key',
  'varchar(64) GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN name ELSE NULL END) STORED'
);

SELECT cubemaster_add_index_if_missing(
  't_cube_sandbox_spec',
  'uk_sandbox_spec_name',
  'CREATE UNIQUE INDEX uk_sandbox_spec_name ON t_cube_sandbox_spec (name_key)'
);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261216090000_sbx_name'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261216090000_sbx_name', 60);

SELECT cubemaster_drop_index_if_exists(
  't_cube_sandbox_spec',
  'uk_sandbox_spec_name'
);

SELECT cubemaster_drop_column_if_exists(
  't_cube_sandbox_spec',
  'name_key'
);

SELECT cubemaster_drop_column_if_exists(
  't_cube_sandbox_spec',
  'name'
);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261216090000_sbx_name'));
