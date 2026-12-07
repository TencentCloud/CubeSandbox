// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/crypto"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao/driver/mysql"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao/driver/postgres"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/migrate"
	"gorm.io/gorm"
)

// Store wraps the database connection and provides access to all data operations.
type Store struct {
	db *gorm.DB
}

// New opens the database connection, runs migrations, and bootstraps the master key.
func New(ctx context.Context, cfg dao.Config) (*Store, error) {
	// Register the MySQL + PostgreSQL drivers (idempotent via init()).
	_ = mysql.DriverName
	_ = postgres.DriverName

	gormDB, err := dao.Open(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	if migrate.AutoMigrationEnabled() {
		logging.G(ctx).Info("running database migrations")
		if err := dao.Migrate(ctx); err != nil {
			return nil, fmt.Errorf("schema migration failed: %w", err)
		}
	} else {
		logging.G(ctx).Warn("CUBE_AUTO_MIGRATION=false: skipping schema migration; DDL must be applied out-of-band by a privileged account")
	}

	s := &Store{db: gormDB}

	// Bootstrap the encryption master key from the settings table.
	if err := s.bootstrapMasterKey(ctx); err != nil {
		return nil, fmt.Errorf("bootstrap master key: %w", err)
	}

	// Seed the default admin account.
	if err := s.seedDefaultAdmin(ctx); err != nil {
		return nil, fmt.Errorf("seed default admin: %w", err)
	}

	logging.G(ctx).Info("database initialised")
	return s, nil
}

// DB returns the underlying *gorm.DB for direct use by business code.
func (s *Store) DB() *gorm.DB {
	return s.db
}

// NewFromDB wraps an open database. It does not migrate or seed.
func NewFromDB(db *gorm.DB) *Store {
	return &Store{db: db}
}

// Close releases the database connection.
func (s *Store) Close() error {
	return dao.Close()
}

// bootstrapMasterKey loads the master key from system settings, then the
// legacy table, or creates one. A missing system-settings table stops startup.
func (s *Store) bootstrapMasterKey(ctx context.Context) error {
	// 1. Try the new system settings table.
	b64, err := s.GetSystemSetting(ctx, "secret_master_key")
	if err != nil {
		return fmt.Errorf("read master key from t_system_setting: %w", err)
	}

	if b64 == "" {
		// Fall back to the legacy table when the system setting is empty.
		b64, err = s.GetSetting(ctx, "secret_master_key")
		if err != nil {
			return fmt.Errorf("read master key from t_agenthub_setting: %w", err)
		}
	}

	if b64 != "" {
		if err := crypto.InstallMasterKey(b64); err != nil {
			return fmt.Errorf("install master key: %w", err)
		}
		logging.G(ctx).Info("master encryption key loaded from database")
		return nil
	}

	// 3. No existing key anywhere — generate and persist to t_system_setting.
	generated, err := crypto.GenerateMasterKeyB64()
	if err != nil {
		return fmt.Errorf("generate master key: %w", err)
	}
	b64, err = s.GetOrCreateSystemSetting(ctx, "secret_master_key", generated)
	if err != nil {
		return err
	}
	if err := crypto.InstallMasterKey(b64); err != nil {
		return fmt.Errorf("install master key: %w", err)
	}
	logging.G(ctx).Info("master encryption key generated and persisted to t_system_setting")
	return nil
}

// BootstrapJWTSecret returns JWT_SECRET when set, without overwriting the
// stored secret. Otherwise it reuses or creates one.
func (s *Store) BootstrapJWTSecret(ctx context.Context, envSecret string) (string, error) {
	if envSecret != "" {
		return envSecret, nil
	}
	// Concurrent starts converge on one secret.
	generated, err := crypto.GenerateMasterKeyB64()
	if err != nil {
		return "", fmt.Errorf("generate JWT secret: %w", err)
	}
	winner, err := s.GetOrCreateSystemSetting(ctx, "jwt_secret", generated)
	if err != nil {
		return "", fmt.Errorf("persist JWT secret: %w", err)
	}
	if winner == generated {
		logging.G(ctx).Info("JWT secret auto-generated and persisted to database (t_system_setting)")
	} else {
		logging.G(ctx).Info("JWT secret loaded from database (t_system_setting)")
	}
	return winner, nil
}

// seedDefaultAdmin creates the default admin/admin account in t_system_user.
func (s *Store) seedDefaultAdmin(ctx context.Context) error {
	hash, err := crypto.HashPassword("admin")
	if err != nil {
		return fmt.Errorf("hash default password: %w", err)
	}
	result := s.db.WithContext(ctx).Exec(
		insertIgnorePrefix()+" INTO t_system_user (username, password) VALUES (?, ?)"+onConflictDoNothing(),
		"admin", hash,
	)
	if result.Error != nil {
		return fmt.Errorf("seed admin: %w", result.Error)
	}
	return nil
}
