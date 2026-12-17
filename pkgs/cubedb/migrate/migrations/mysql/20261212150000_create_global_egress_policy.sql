-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cluster-wide global egress policy (ops-agent pull source of truth).

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

CREATE TABLE IF NOT EXISTS `t_cube_cluster_global_egress_policy` (
  `id`         bigint unsigned NOT NULL AUTO_INCREMENT,
  `created_at` datetime(3)     DEFAULT NULL,
  `updated_at` datetime(3)     DEFAULT NULL,
  `deleted_at` datetime(3)     DEFAULT NULL,
  `scope`      varchar(64)     NOT NULL DEFAULT 'cluster' COMMENT 'policy scope singleton key',
  `revision`   bigint          NOT NULL DEFAULT 1 COMMENT 'monotonic revision bumped on every update',
  `spec_json`  longtext        NOT NULL COMMENT 'JSON-encoded globalegress.Spec',
  `updated_by` varchar(128)    NOT NULL DEFAULT '' COMMENT 'operator that last wrote the policy',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uniq_global_egress_scope` (`scope`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='cluster-wide platform global egress policy';

SELECT RELEASE_LOCK('cubemaster_migration_20261212150000_create_global_egress_policy');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

DROP TABLE IF EXISTS `t_cube_cluster_global_egress_policy`;

SELECT RELEASE_LOCK('cubemaster_migration_20261212150000_create_global_egress_policy');
