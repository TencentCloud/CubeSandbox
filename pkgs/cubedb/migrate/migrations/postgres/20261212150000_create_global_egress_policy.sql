-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cluster-wide global egress policy (ops-agent pull source of truth) and
-- per-node applied policy status columns on t_cube_node_registration. (PostgreSQL)

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

CREATE TABLE IF NOT EXISTS t_cube_cluster_global_egress_policy (
  id                     bigserial PRIMARY KEY,
  created_at             timestamptz,
  updated_at             timestamptz,
  deleted_at             timestamptz,
  scope                  varchar(64)  NOT NULL DEFAULT 'cluster',
  enabled                boolean      NOT NULL DEFAULT true,
  deny_out_json          text         NOT NULL,
  allow_out_json         text         NOT NULL,
  auto_allow_default_dns boolean      NOT NULL DEFAULT true,
  auto_deny_node_local   boolean      NOT NULL DEFAULT true,
  revision               bigint       NOT NULL DEFAULT 1,
  source                 varchar(32)  NOT NULL DEFAULT 'bootstrap',
  updated_by             varchar(128) NOT NULL DEFAULT '',
  CONSTRAINT uniq_global_egress_scope UNIQUE (scope)
);

SELECT cubemaster_add_column_if_missing('t_cube_node_registration', 'global_egress_revision', 'bigint NOT NULL DEFAULT 0');
SELECT cubemaster_add_column_if_missing('t_cube_node_registration', 'global_egress_deny_count', 'integer NOT NULL DEFAULT 0');
SELECT cubemaster_add_column_if_missing('t_cube_node_registration', 'global_egress_allow_count', 'integer NOT NULL DEFAULT 0');
SELECT cubemaster_add_column_if_missing('t_cube_node_registration', 'global_egress_last_error', $$varchar(512) NOT NULL DEFAULT ''$$);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212150000_create_global_egress_policy'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

SELECT cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_last_error');
SELECT cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_allow_count');
SELECT cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_deny_count');
SELECT cubemaster_drop_column_if_exists('t_cube_node_registration', 'global_egress_revision');
DROP TABLE IF EXISTS t_cube_cluster_global_egress_policy;

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212150000_create_global_egress_policy'));
