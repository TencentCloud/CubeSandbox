-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cross-node restart schema. Every statement is idempotent; content is frozen
-- once applied anywhere.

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

-- Not soft-deleted: a row lives until the node acks its own reclaim or the node
-- is deleted, so a control-plane purge can never lose the intent.
CREATE TABLE IF NOT EXISTS `t_cube_node_pending_reclaim` (
  `id`          bigint unsigned NOT NULL AUTO_INCREMENT,
  `node_id`     varchar(128) NOT NULL,
  `sandbox_id`  varchar(64)  NOT NULL,
  `owner_epoch` bigint       NOT NULL DEFAULT 0 COMMENT 'generation the node still holds',
  `reason`      varchar(16)  NOT NULL DEFAULT '' COMMENT 'moved | deleted',
  `kind`        varchar(16)  NOT NULL DEFAULT 'sandbox' COMMENT 'sandbox | pause_package',
  `volume_ids`  text         NULL COMMENT 'JSON array of plugin volumes the sandbox referenced',
  `rootfs_name` varchar(256) NOT NULL DEFAULT '' COMMENT 'exact shared-namespace object name',
  `backend`     varchar(16)  NOT NULL DEFAULT '',
  `created_at`  datetime(3)  NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_pending_reclaim_node_sandbox` (`node_id`, `sandbox_id`),
  KEY `idx_pending_reclaim_node` (`node_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='sandboxes a lost node still holds; cleared on ack or node delete';

CALL cubemaster_assert_table_exists('t_cube_snapshot');

CALL cubemaster_add_column_if_missing(
  't_cube_snapshot',
  'rootfs_capture',
  "varchar(16) NOT NULL DEFAULT '' COMMENT 'fs_frozen | vm_paused | live; empty means unknown'"
);

CREATE TABLE IF NOT EXISTS `t_cube_node_disposition` (
  `node_id`             varchar(128) NOT NULL,
  `state`               varchar(32)  NOT NULL DEFAULT '',
  `since`               datetime(3)  NOT NULL,
  `incident_id`         varchar(128) NOT NULL DEFAULT '',
  `isolated_by_watcher` tinyint(1)   NOT NULL DEFAULT 0,
  `last_alert_at`       datetime(3)  NULL,
  `version`             bigint       NOT NULL DEFAULT 0,
  `updated_at`          datetime(3)  NOT NULL,
  PRIMARY KEY (`node_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='CubeOps node disposition state machine';

SELECT RELEASE_LOCK('cubemaster_migration_20261130073146_cross_node_restart');

-- +goose Down
-- Tests and emergency only; drops data. A new CubeOps/Master must drain
-- t_cube_node_pending_reclaim before the ownership columns disappear, or a
-- returning node would be reclaimed twice.

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

DROP TABLE IF EXISTS `t_cube_node_disposition`;
CALL cubemaster_drop_column_if_exists('t_cube_snapshot', 'rootfs_capture');
DROP TABLE IF EXISTS `t_cube_node_pending_reclaim`;
CALL cubemaster_drop_index_if_exists('t_cube_sandbox_spec', 'idx_sandbox_spec_host_id');
CALL cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'evacuated_from');
CALL cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'restore_source');
CALL cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'owner_epoch');

SELECT RELEASE_LOCK('cubemaster_migration_20261130073146_cross_node_restart');
