-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Layered EROFS rootfs artifacts (MySQL).
--
-- A rootfs artifact records its rootfs format and, for EROFS, its rootfs
-- manifest. Every stored object is a rootfs blob: layer blobs are keyed by
-- converter id + diffID and shared by artifacts; meta and inject blobs are
-- keyed by their artifact. The link table records which blobs an artifact
-- uses, in composite order.
--
-- A blob no artifact links waits in DELETE_PENDING for a grace period; a
-- build that reuses it takes a lease (lease_until) and revives it. The blob
-- GC moves an expired, unleased blob to DELETING, deletes the object through
-- CubeTemplateCenter, then deletes the row; failed deletes are counted in
-- delete_attempts.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212110000_rootfs_blob', 60);

CALL cubemaster_assert_table_exists('t_cube_rootfs_artifact');

CALL cubemaster_add_column_if_missing(
  't_cube_rootfs_artifact',
  'rootfs_format',
  "varchar(16) NOT NULL DEFAULT 'ext4' COMMENT 'rootfs format: ext4 or erofs'"
);

CALL cubemaster_add_column_if_missing(
  't_cube_rootfs_artifact',
  'rootfs_manifest',
  "mediumtext COMMENT 'canonical rootfs manifest json (erofs only)'"
);

CALL cubemaster_add_column_if_missing(
  't_cube_rootfs_artifact',
  'rootfs_manifest_digest',
  "varchar(80) NOT NULL DEFAULT '' COMMENT 'sha256 of the canonical rootfs manifest (erofs only)'"
);

CREATE TABLE IF NOT EXISTS `t_cube_rootfs_blob` (
  `id`                    bigint unsigned NOT NULL AUTO_INCREMENT,
  `blob_key`              varchar(255)    NOT NULL COMMENT 'layer/<converter id>/<diff id>, meta/<artifact id> or inject/<artifact id>',
  `role`                  varchar(16)     NOT NULL DEFAULT '' COMMENT 'layer, meta or inject',
  `converter_id`          varchar(128)    NOT NULL DEFAULT '' COMMENT 'converter that produced the blob',
  `diff_id`               varchar(80)     NOT NULL DEFAULT '' COMMENT 'OCI diff id of a layer blob',
  `sha256`                varchar(80)     NOT NULL DEFAULT '' COMMENT 'sha256 of the uncompressed blob',
  `size_bytes`            bigint          NOT NULL DEFAULT 0 COMMENT 'uncompressed size',
  `compressed_size_bytes` bigint          NOT NULL DEFAULT 0 COMMENT 'stored object size',
  `object_key`            varchar(512)    NOT NULL DEFAULT '' COMMENT 'artifact store key of the compressed object',
  `status`                varchar(32)     NOT NULL DEFAULT 'AVAILABLE' COMMENT 'AVAILABLE, DELETE_PENDING or DELETING',
  `delete_pending_at`     datetime(3)     DEFAULT NULL COMMENT 'when the blob lost its last artifact link',
  `lease_until`           datetime(3)     DEFAULT NULL COMMENT 'a build reusing the blob holds it until then',
  `delete_attempts`       int             NOT NULL DEFAULT 0 COMMENT 'failed object deletes in the current DELETING run',
  `created_at`            datetime(3)     DEFAULT NULL,
  `updated_at`            datetime(3)     DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uniq_rootfs_blob_key` (`blob_key`),
  KEY `idx_rootfs_blob_status` (`status`, `delete_pending_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='Stored objects of layered EROFS rootfs artifacts';

CREATE TABLE IF NOT EXISTS `t_cube_rootfs_artifact_blob` (
  `id`          bigint unsigned NOT NULL AUTO_INCREMENT,
  `artifact_id` varchar(128)    NOT NULL COMMENT 'rootfs artifact id',
  `blob_index`  int             NOT NULL COMMENT 'composite order: 0 meta, then layers bottom first, inject last',
  `role`        varchar(16)     NOT NULL DEFAULT '' COMMENT 'layer, meta or inject',
  `blob_key`    varchar(255)    NOT NULL COMMENT 'rootfs blob key',
  `created_at`  datetime(3)     DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uniq_rootfs_artifact_blob_index` (`artifact_id`, `blob_index`),
  KEY `idx_rootfs_artifact_blob_key` (`blob_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='Blobs of a layered EROFS rootfs artifact in composite order';

SELECT RELEASE_LOCK('cubemaster_migration_20261212110000_rootfs_blob');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212110000_rootfs_blob', 60);

DROP TABLE IF EXISTS `t_cube_rootfs_artifact_blob`;
DROP TABLE IF EXISTS `t_cube_rootfs_blob`;

CALL cubemaster_drop_column_if_exists('t_cube_rootfs_artifact', 'rootfs_manifest_digest');
CALL cubemaster_drop_column_if_exists('t_cube_rootfs_artifact', 'rootfs_manifest');
CALL cubemaster_drop_column_if_exists('t_cube_rootfs_artifact', 'rootfs_format');

SELECT RELEASE_LOCK('cubemaster_migration_20261212110000_rootfs_blob');
