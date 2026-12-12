-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Template image job announced_started (MySQL).
--
-- announced_started = 1 means template.lifecycle.build.started was published
-- for this job. build.failed must only be published for a job that has a start
-- event to pair with, and this is the only durable record of that fact: the
-- delete-time force-fail path used to re-derive it from the artifact state,
-- which changes after the start was announced.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261211020954_job_started', 60);

CALL cubemaster_assert_table_exists('t_cube_template_image_job');

CALL cubemaster_add_column_if_missing(
  't_cube_template_image_job',
  'announced_started',
  "tinyint(1) NOT NULL DEFAULT 0 COMMENT '1 = template.lifecycle.build.started was published for this job'"
);

SELECT RELEASE_LOCK('cubemaster_migration_20261211020954_job_started');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261211020954_job_started', 60);

CALL cubemaster_drop_column_if_exists('t_cube_template_image_job', 'announced_started');

SELECT RELEASE_LOCK('cubemaster_migration_20261211020954_job_started');
