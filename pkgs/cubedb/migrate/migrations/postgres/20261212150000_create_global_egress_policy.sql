-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Cluster-wide global egress policy (ops-agent pull source of truth). (PostgreSQL)

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

CREATE TABLE IF NOT EXISTS t_cube_cluster_global_egress_policy (
  id         bigserial PRIMARY KEY,
  created_at timestamptz,
  updated_at timestamptz,
  deleted_at timestamptz,
  scope      varchar(64)  NOT NULL DEFAULT 'cluster',
  revision   bigint       NOT NULL DEFAULT 1,
  spec_json  text         NOT NULL,
  updated_by varchar(128) NOT NULL DEFAULT '',
  CONSTRAINT uniq_global_egress_scope UNIQUE (scope)
);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212150000_create_global_egress_policy'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261212150000_create_global_egress_policy', 60);

DROP TABLE IF EXISTS t_cube_cluster_global_egress_policy;

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261212150000_create_global_egress_policy'));
