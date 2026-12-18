-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Template image job announced_started (MySQL).
--
-- announced_started = 1 means template.lifecycle.build.started was claimed
-- (and published) for this job. The claim is single-shot and refuses a row
-- that already ended, so a resumed or force-deleted job cannot publish a
-- second or orphaned start. build.failed is not gated on this flag.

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
