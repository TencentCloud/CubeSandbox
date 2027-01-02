-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0

-- +goose NO TRANSACTION
-- +goose Up
CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261209120000_create_operation', 60);

CREATE TABLE IF NOT EXISTS sandbox_create_operation (
    key_hash VARCHAR(64) NOT NULL PRIMARY KEY,
    fingerprint VARCHAR(64) NOT NULL,
    owner VARCHAR(36) NOT NULL,
    state VARCHAR(12) NOT NULL,
    expires_at BIGINT NOT NULL,
    request_id VARCHAR(128) NOT NULL,
    sandbox_id VARCHAR(64) NOT NULL,
    node_id VARCHAR(255) NOT NULL,
    node_ip VARCHAR(255) NOT NULL,
    result TEXT NOT NULL,
    INDEX idx_create_operation_expiry (state, expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

SELECT RELEASE_LOCK('cubemaster_migration_20261209120000_create_operation');

-- +goose Down
CALL cubemaster_acquire_migration_lock('cubemaster_migration_20261209120000_create_operation', 60);

DROP TABLE IF EXISTS sandbox_create_operation;

SELECT RELEASE_LOCK('cubemaster_migration_20261209120000_create_operation');
