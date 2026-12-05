// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"strings"
	"testing"
)

func TestBootstrapJWTSecretRejectsEmptyStoredSecret(t *testing.T) {
	env := newTestStore(t)
	defer env.teardown()
	s := env.store
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"empty string", func(t *testing.T) {
			if err := s.SetSystemSetting(ctx, "jwt_secret", ""); err != nil {
				t.Fatalf("SetSystemSetting: %v", err)
			}
		}},
		{"NULL", func(t *testing.T) {
			if err := s.SetSystemSetting(ctx, "jwt_secret", "seed"); err != nil {
				t.Fatalf("SetSystemSetting: %v", err)
			}
			if err := s.DB().WithContext(ctx).Exec(
				"UPDATE t_system_setting SET setting_value = NULL WHERE setting_key = ?", "jwt_secret",
			).Error; err != nil {
				t.Fatalf("set jwt_secret to NULL: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			secret, err := s.BootstrapJWTSecret(ctx, "")
			if err == nil {
				t.Fatal("BootstrapJWTSecret accepted an empty secret")
			}
			if secret != "" {
				t.Errorf("secret = %q, want empty on failure", secret)
			}
			if !strings.Contains(err.Error(), "empty secret") {
				t.Errorf("error = %q, want it to mention the empty secret", err)
			}
		})
	}
}
