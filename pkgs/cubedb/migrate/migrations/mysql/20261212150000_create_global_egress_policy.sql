-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cluster-wide global egress policy (ops-agent pull source of truth) and
-- per-node applied policy status columns on t_cube_node_registration.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

CREATE TABLE IF NOT EXISTS `t_cube_cluster_global_egress_policy` (
  `id`                     bigint unsigned NOT NULL AUTO_INCREMENT,
  `created_at`             datetime(3)     DEFAULT NULL,
  `updated_at`             datetime(3)     DEFAULT NULL,
  `deleted_at`             datetime(3)     DEFAULT NULL,
  `scope`                  varchar(64)     NOT NULL DEFAULT 'cluster' COMMENT 'policy scope singleton key',
  `enabled`                tinyint(1)      NOT NULL DEFAULT 1 COMMENT 'enable or disable global egress policy enforcement',
  `deny_out_json`          longtext        NOT NULL COMMENT 'JSON array of canonical IPv4 CIDRs',
  `allow_out_json`         longtext        NOT NULL COMMENT 'JSON array of canonical IPv4 CIDRs or port-scoped targets',
  `auto_allow_default_dns` tinyint(1)      NOT NULL DEFAULT 1 COMMENT 'auto-expand default_dns_servers into global_allow_out',
  `auto_deny_node_local`   tinyint(1)      NOT NULL DEFAULT 1 COMMENT 'auto-append node-local CIDRs into global_deny_out',
  `revision`               bigint          NOT NULL DEFAULT 1 COMMENT 'monotonic revision bumped on every update',
  `source`                 varchar(32)     NOT NULL DEFAULT 'bootstrap' COMMENT 'bootstrap or runtime; upgrades never overwrite runtime',
  `updated_by`             varchar(128)    NOT NULL DEFAULT '' COMMENT 'operator that last wrote the policy',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uniq_global_egress_scope` (`scope`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='cluster-wide platform global egress policy';

CALL cubemaster_add_column_if_missing(
  't_cube_node_registration',
  'global_egress_revision',
  "bigint NOT NULL DEFAULT 0 COMMENT 'last global egress policy revision successfully applied by cubelet'"
);

CALL cubemaster_add_column_if_missing(
  't_cube_node_registration',
  'global_egress_deny_count',
  "int NOT NULL DEFAULT 0 COMMENT 'number of entries synced into global_deny_out BPF map'"
);

CALL cubemaster_add_column_if_missing(
  't_cube_node_registration',
  'global_egress_allow_count',
  "int NOT NULL DEFAULT 0 COMMENT 'number of entries synced into global_allow_out BPF map'"
);

CALL cubemaster_add_column_if_missing(
  't_cube_node_registration',
  'global_egress_last_error',
  "varchar(512) NOT NULL DEFAULT '' COMMENT 'last global egress policy sync error reported by cubelet'"
);

SELECT RELEASE_LOCK('cubemaster_migration_20261212150000_create_global_egress_policy');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

CALL cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_last_error');
CALL cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_allow_count');
CALL cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_deny_count');
CALL cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_revision');
DROP TABLE IF EXISTS `t_cube_cluster_global_egress_policy`;

SELECT RELEASE_LOCK('cubemaster_migration_20261212150000_create_global_egress_policy');
