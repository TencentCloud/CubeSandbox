// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

type fakeRow struct {
	val any
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	ns := dest[0].(*sql.NullString)
	*ns = r.val.(sql.NullString)
	return nil
}

func TestScanString(t *testing.T) {
	cases := []struct {
		name    string
		row     fakeRow
		want    string
		wantErr bool
	}{
		{"absent", fakeRow{err: sql.ErrNoRows}, "", false},
		{"null", fakeRow{val: sql.NullString{Valid: false}}, "", false},
		{"empty", fakeRow{val: sql.NullString{Valid: true, String: ""}}, "", false},
		{"value", fakeRow{val: sql.NullString{Valid: true, String: "secret"}}, "secret", false},
		{"driver error", fakeRow{err: errors.New("dial tcp")}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scanString(tc.row, "read key")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("scanString swallowed the error")
				}
				if !strings.Contains(err.Error(), "read key") {
					t.Errorf("error = %q, want the context %q", err, "read key")
				}
				return
			}
			if err != nil {
				t.Fatalf("scanString returned an error: %v", err)
			}
			if got != tc.want {
				t.Errorf("scanString = %q, want %q", got, tc.want)
			}
		})
	}
}
