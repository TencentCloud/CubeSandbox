-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261215101500_build_event', 60);

CREATE TABLE IF NOT EXISTS t_cube_template_build_event (
  id bigserial PRIMARY KEY,
  job_id varchar(128) NOT NULL,
  created_at timestamptz NOT NULL,
  component varchar(32) NOT NULL,
  code varchar(48) NOT NULL DEFAULT '',
  phase varchar(64) NOT NULL,
  step varchar(64) NOT NULL DEFAULT '',
  level varchar(16) NOT NULL,
  node_id varchar(128) NOT NULL DEFAULT '',
  node_ip varchar(64) NOT NULL DEFAULT '',
  stream varchar(16) NOT NULL DEFAULT '',
  message varchar(512) NOT NULL,
  budget_ms bigint NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_build_event_cursor ON t_cube_template_build_event (job_id,id);

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261215101500_build_event'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261215101500_build_event', 60);
DROP TABLE IF EXISTS t_cube_template_build_event;
SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261215101500_build_event'));
