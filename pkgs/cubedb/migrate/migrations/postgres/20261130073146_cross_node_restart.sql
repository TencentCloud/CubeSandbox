-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- PostgreSQL twin of the cross-node restart migration.

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

SELECT cubemaster_assert_table_exists('t_cube_sandbox_status');
SELECT cubemaster_assert_table_exists('t_cube_sandbox_spec');

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'owner_epoch',
  'bigint NOT NULL DEFAULT 0'
);
COMMENT ON COLUMN t_cube_sandbox_status.owner_epoch IS 'ownership generation; a lower report is a stale copy that lost the sandbox';

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'restore_source',
  $$varchar(16) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_sandbox_status.restore_source IS 'snapshot | template | empty';

SELECT cubemaster_add_column_if_missing(
  't_cube_sandbox_status',
  'evacuated_from',
  $$varchar(64) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_sandbox_status.evacuated_from IS 'node the sandbox was moved away from';

SELECT cubemaster_add_index_if_missing(
  't_cube_sandbox_spec',
  'idx_sandbox_spec_host_id',
  'CREATE INDEX idx_sandbox_spec_host_id ON t_cube_sandbox_spec (host_id)'
);

CREATE TABLE IF NOT EXISTS t_cube_node_pending_reclaim (
  id          bigserial    PRIMARY KEY,
  node_id     varchar(128) NOT NULL,
  sandbox_id  varchar(64)  NOT NULL,
  owner_epoch bigint       NOT NULL DEFAULT 0,
  reason      varchar(16)  NOT NULL DEFAULT '',
  kind        varchar(16)  NOT NULL DEFAULT 'sandbox',
  volume_ids  text         NULL,
  rootfs_name varchar(256) NOT NULL DEFAULT '',
  backend     varchar(16)  NOT NULL DEFAULT '',
  created_at  timestamp(3) NOT NULL
);
COMMENT ON TABLE t_cube_node_pending_reclaim IS 'sandboxes a lost node still holds; cleared on ack or node delete';
COMMENT ON COLUMN t_cube_node_pending_reclaim.owner_epoch IS 'generation the node still holds';
COMMENT ON COLUMN t_cube_node_pending_reclaim.reason IS 'moved | deleted';
COMMENT ON COLUMN t_cube_node_pending_reclaim.kind IS 'sandbox | pause_package';
CREATE UNIQUE INDEX IF NOT EXISTS uk_pending_reclaim_node_sandbox
  ON t_cube_node_pending_reclaim (node_id, sandbox_id);
CREATE INDEX IF NOT EXISTS idx_pending_reclaim_node
  ON t_cube_node_pending_reclaim (node_id);

SELECT cubemaster_assert_table_exists('t_cube_snapshot');

SELECT cubemaster_add_column_if_missing(
  't_cube_snapshot',
  'rootfs_capture',
  $$varchar(16) NOT NULL DEFAULT ''$$
);
COMMENT ON COLUMN t_cube_snapshot.rootfs_capture IS 'fs_frozen | vm_paused | live; empty means unknown';

CREATE TABLE IF NOT EXISTS t_cube_node_disposition (
  node_id             varchar(128) PRIMARY KEY,
  state               varchar(32)  NOT NULL DEFAULT '',
  since               timestamp(3) NOT NULL,
  incident_id         varchar(128) NOT NULL DEFAULT '',
  isolated_by_watcher boolean      NOT NULL DEFAULT false,
  last_alert_at       timestamp(3) NULL,
  version             bigint       NOT NULL DEFAULT 0,
  updated_at          timestamp(3) NOT NULL
);
COMMENT ON TABLE t_cube_node_disposition IS 'CubeOps node disposition state machine';

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261130073146_cross_node_restart'));

-- +goose Down
-- Tests and emergency only; drops data. A new CubeOps/Master must drain
-- t_cube_node_pending_reclaim before the ownership columns disappear, or a
-- returning node would be reclaimed twice.

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261130073146_cross_node_restart', 60);

DROP TABLE IF EXISTS t_cube_node_disposition;
SELECT cubemaster_drop_column_if_exists('t_cube_snapshot', 'rootfs_capture');
DROP TABLE IF EXISTS t_cube_node_pending_reclaim;
SELECT cubemaster_drop_index_if_exists('t_cube_sandbox_spec', 'idx_sandbox_spec_host_id');
SELECT cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'evacuated_from');
SELECT cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'restore_source');
SELECT cubemaster_drop_column_if_exists('t_cube_sandbox_status', 'owner_epoch');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261130073146_cross_node_restart'));
