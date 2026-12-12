-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Template image job announced_started (PostgreSQL). See the MySQL twin.

-- +goose NO TRANSACTION
-- +goose Up

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261211020954_job_started', 60);

SELECT cubemaster_assert_table_exists('t_cube_template_image_job');

SELECT cubemaster_add_column_if_missing('t_cube_template_image_job', 'announced_started', 'boolean NOT NULL DEFAULT false');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261211020954_job_started'));

-- +goose Down

SELECT cubemaster_acquire_migration_lock('cubemaster_migration_20261211020954_job_started', 60);

SELECT cubemaster_drop_column_if_exists('t_cube_template_image_job', 'announced_started');

SELECT pg_advisory_unlock(hashtext('cubemaster_migration_20261211020954_job_started'));
