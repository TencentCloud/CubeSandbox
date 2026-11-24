// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

const settingMasterKey = "secret_master_key"

// ── System-level settings (t_system_setting) ────────────────────────────────

// GetSystemSetting returns the setting value; an empty result means absent.
func (s *Store) GetSystemSetting(ctx context.Context, key string) (string, error) {
	return scanString(s.db.WithContext(ctx).Raw(
		"SELECT setting_value FROM t_system_setting WHERE setting_key = ? LIMIT 1", key,
	).Row(), fmt.Sprintf("get system setting %q", key))
}

// GetOrCreateSystemSetting returns the existing value, creating it if absent.
func (s *Store) GetOrCreateSystemSetting(ctx context.Context, key, value string) (string, error) {
	if err := s.db.WithContext(ctx).Exec(
		insertIgnorePrefix()+" INTO t_system_setting (setting_key, setting_value) VALUES (?, ?)"+onConflictDoNothing(),
		key, value,
	).Error; err != nil {
		return "", err
	}
	return s.GetSystemSetting(ctx, key)
}

// SetSystemSetting upserts a system-level setting value.
func (s *Store) SetSystemSetting(ctx context.Context, key, value string) error {
	return s.db.WithContext(ctx).Exec(
		upsertSettingSQL("t_system_setting"),
		key, value,
	).Error
}

// ── AgentHub-level settings (t_agenthub_setting) ────────────────────────────

// GetSetting returns the setting value; an empty result means absent.
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	return scanString(s.db.WithContext(ctx).Raw(
		"SELECT setting_value FROM t_agenthub_setting WHERE setting_key = ? LIMIT 1", key,
	).Row(), fmt.Sprintf("get agenthub setting %q", key))
}

// GetOrCreateSetting returns the existing value, creating it if absent.
func (s *Store) GetOrCreateSetting(ctx context.Context, key, value string) (string, error) {
	if err := s.db.WithContext(ctx).Exec(
		insertIgnorePrefix()+" INTO t_agenthub_setting (setting_key, setting_value) VALUES (?, ?)"+onConflictDoNothing(),
		key, value,
	).Error; err != nil {
		return "", err
	}
	return s.GetSetting(ctx, key)
}

// SetSetting upserts a setting value.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	return s.db.WithContext(ctx).Exec(
		upsertSettingSQL("t_agenthub_setting"),
		key, value,
	).Error
}

// SetSettingsTx upserts multiple AgentHub settings atomically in one
// transaction, rolling back the whole batch on any failure.
func (s *Store) SetSettingsTx(ctx context.Context, kv map[string]string) error {
	if len(kv) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for key, value := range kv {
			if err := tx.Exec(upsertSettingSQL("t_agenthub_setting"), key, value).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ── System users (t_system_user) ────────────────────────────────────────────

// GetUserPassword returns the stored hash; an empty result means absent.
func (s *Store) GetUserPassword(ctx context.Context, username string) (string, error) {
	return scanString(s.db.WithContext(ctx).Raw(
		"SELECT password FROM t_system_user WHERE username = ? LIMIT 1", username,
	).Row(), "get user password")
}

// SetUserPassword updates the password hash for a user.
func (s *Store) SetUserPassword(ctx context.Context, username, passwordHash string) error {
	result := s.db.WithContext(ctx).Exec(
		"UPDATE t_system_user SET password = ? WHERE username = ?",
		passwordHash, username,
	)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errors.New("user not found")
	}
	return nil
}

// scanString reads one nullable string column; empty means absent.
func scanString(row interface{ Scan(...any) error }, what string) (string, error) {
	var v sql.NullString
	if err := row.Scan(&v); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("%s: %w", what, err)
	}
	return v.String, nil
}
