-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0
--
-- Template image job builder_id (MySQL).
--
-- builder_id records the CubeTemplateCenter instance holding the per-job
-- DB session lock (tc_job_<job_id>) while executing a build. The reconciler
-- only probes per-job liveness locks for rows with a non-empty builder_id,
-- keeping rolling upgrades with older replicas safe.

-- +goose NO TRANSACTION
-- +goose Up

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261229080000_job_builder', 60);

CALL cubemaster_assert_table_exists('t_cube_template_image_job');

CALL cubemaster_add_column_if_missing(
  't_cube_template_image_job',
  'builder_id',
  "varchar(64) NOT NULL DEFAULT '' COMMENT 'CubeTemplateCenter instance holding the per-job liveness lock'"
);

SELECT RELEASE_LOCK('cubemaster_migration_20261229080000_job_builder');

-- +goose Down

CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261229080000_job_builder', 60);

CALL cubemaster_drop_column_if_exists('t_cube_template_image_job', 'builder_id');

SELECT RELEASE_LOCK('cubemaster_migration_20261229080000_job_builder');
