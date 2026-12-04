-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0

-- +goose NO TRANSACTION
-- +goose Up
SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261204081344_pause_idle_expiry', 60);
ALTER TABLE t_cube_pause_snapshot ADD COLUMN IF NOT EXISTS idle_policy_id varchar(64);
ALTER TABLE t_cube_pause_snapshot ADD COLUMN IF NOT EXISTS idle_kill_due_at_ms bigint;
CREATE INDEX IF NOT EXISTS idx_pause_idle_due ON t_cube_pause_snapshot (status, idle_kill_due_at_ms, snapshot_id);
SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261204081344_pause_idle_expiry'));

-- +goose Down
SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261204081344_pause_idle_expiry', 60);
DROP INDEX IF EXISTS idx_pause_idle_due;
ALTER TABLE t_cube_pause_snapshot DROP COLUMN IF EXISTS idle_kill_due_at_ms;
ALTER TABLE t_cube_pause_snapshot DROP COLUMN IF EXISTS idle_policy_id;
SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261204081344_pause_idle_expiry'));
