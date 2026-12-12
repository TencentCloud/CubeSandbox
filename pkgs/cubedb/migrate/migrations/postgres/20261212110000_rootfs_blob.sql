-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Layered EROFS rootfs artifacts (PostgreSQL). See the MySQL twin.

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212110000_rootfs_blob', 60);

SELECT cubemaster_assert_table_exists('t_cube_rootfs_artifact');

SELECT cubemaster_add_column_if_missing('t_cube_rootfs_artifact', 'rootfs_format', $$varchar(16) NOT NULL DEFAULT 'ext4'$$);
COMMENT ON COLUMN t_cube_rootfs_artifact.rootfs_format IS 'rootfs format: ext4 or erofs';

SELECT cubemaster_add_column_if_missing('t_cube_rootfs_artifact', 'rootfs_manifest', 'text');
COMMENT ON COLUMN t_cube_rootfs_artifact.rootfs_manifest IS 'canonical rootfs manifest json (erofs only)';

SELECT cubemaster_add_column_if_missing('t_cube_rootfs_artifact', 'rootfs_manifest_digest', $$varchar(80) NOT NULL DEFAULT ''$$);
COMMENT ON COLUMN t_cube_rootfs_artifact.rootfs_manifest_digest IS 'sha256 of the canonical rootfs manifest (erofs only)';

CREATE TABLE IF NOT EXISTS t_cube_rootfs_blob (
  id bigserial NOT NULL,
  blob_key varchar(255) NOT NULL,
  role varchar(16) NOT NULL DEFAULT '',
  converter_id varchar(128) NOT NULL DEFAULT '',
  diff_id varchar(80) NOT NULL DEFAULT '',
  sha256 varchar(80) NOT NULL DEFAULT '',
  size_bytes bigint NOT NULL DEFAULT 0,
  compressed_size_bytes bigint NOT NULL DEFAULT 0,
  object_key varchar(512) NOT NULL DEFAULT '',
  status varchar(32) NOT NULL DEFAULT 'AVAILABLE',
  delete_pending_at timestamp DEFAULT NULL,
  lease_until timestamp DEFAULT NULL,
  delete_attempts integer NOT NULL DEFAULT 0,
  created_at timestamp DEFAULT NULL,
  updated_at timestamp DEFAULT NULL,
  PRIMARY KEY (id)
);
CREATE UNIQUE INDEX IF NOT EXISTS uniq_rootfs_blob_key ON t_cube_rootfs_blob (blob_key);
CREATE INDEX IF NOT EXISTS idx_rootfs_blob_status ON t_cube_rootfs_blob (status, delete_pending_at);

CREATE TABLE IF NOT EXISTS t_cube_rootfs_artifact_blob (
  id bigserial NOT NULL,
  artifact_id varchar(128) NOT NULL,
  blob_index integer NOT NULL,
  role varchar(16) NOT NULL DEFAULT '',
  blob_key varchar(255) NOT NULL,
  created_at timestamp DEFAULT NULL,
  PRIMARY KEY (id)
);
CREATE UNIQUE INDEX IF NOT EXISTS uniq_rootfs_artifact_blob_index ON t_cube_rootfs_artifact_blob (artifact_id, blob_index);
CREATE INDEX IF NOT EXISTS idx_rootfs_artifact_blob_key ON t_cube_rootfs_artifact_blob (blob_key);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212110000_rootfs_blob'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212110000_rootfs_blob', 60);

DROP TABLE IF EXISTS t_cube_rootfs_artifact_blob;
DROP TABLE IF EXISTS t_cube_rootfs_blob;

SELECT cubemaster_drop_column_if_exists('t_cube_rootfs_artifact', 'rootfs_manifest_digest');
SELECT cubemaster_drop_column_if_exists('t_cube_rootfs_artifact', 'rootfs_manifest');
SELECT cubemaster_drop_column_if_exists('t_cube_rootfs_artifact', 'rootfs_format');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212110000_rootfs_blob'));
