// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package refcount

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func openStore(t *testing.T, path, bootID string) *Store {
	t.Helper()
	db, err := bolt.Open(path, 0600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	s, err := New(db)
	require.NoError(t, err)
	s.bootID = bootID
	return s
}

func TestAcquireRemountsAfterHostReboot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rc.db")
	s := openStore(t, path, "boot-1")
	for i, id := range []string{"a", "b"} {
		res, err := s.Acquire("ns", "vol", id, "s3")
		require.NoError(t, err)
		require.EqualValues(t, i, res.Before)
	}
	reports, err := s.TakeCreateReports("ns", "a", []string{"vol"})
	require.NoError(t, err)
	require.Equal(t, []string{"vol"}, reports)
	require.NoError(t, s.db.Close())

	s = openStore(t, path, "boot-2")

	// The mount from boot-1 is gone: the plugin must mount again, even when
	// the first remount attempt fails and is rolled back.
	for range 2 {
		res, err := s.Acquire("ns", "vol", "c", "s3")
		require.NoError(t, err)
		require.Zero(t, res.Before)
		require.EqualValues(t, 3, res.After)
		_, err = s.Release("ns", "vol", "c")
		require.NoError(t, err)
	}
	_, err = s.Acquire("ns", "vol", "c", "s3")
	require.NoError(t, err)
	require.NoError(t, s.MarkMounted("ns", "vol"))

	// The volume is still referenced on this node: no second +1 report.
	reports, err = s.TakeCreateReports("ns", "c", []string{"vol"})
	require.NoError(t, err)
	require.Empty(t, reports)

	res, err := s.Acquire("ns", "vol", "d", "s3")
	require.NoError(t, err)
	require.EqualValues(t, 3, res.Before)
}

func TestAcquireTrustsRecordWithoutBootID(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "rc.db"), "boot-2")
	legacy, err := json.Marshal(map[string]any{
		"count": 1, "sandbox_ids": map[string]struct{}{"a": {}}, "driver": "s3",
	})
	require.NoError(t, err)
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(BucketName)).Put(key("ns", "vol"), legacy)
	}))

	res, err := s.Acquire("ns", "vol", "b", "s3")
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Before)
	rec, _, err := s.GetRecord("ns", "vol")
	require.NoError(t, err)
	require.Equal(t, "boot-2", rec.BootID)
}

func TestAcquireWithoutCurrentBootIDKeepsCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rc.db")
	s := openStore(t, path, "boot-1")
	_, err := s.Acquire("ns", "vol", "a", "s3")
	require.NoError(t, err)
	require.NoError(t, s.db.Close())

	s = openStore(t, path, "")
	res, err := s.Acquire("ns", "vol", "b", "s3")
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Before)
	require.NoError(t, s.MarkMounted("ns", "vol"))
	rec, ok, err := s.GetRecord("ns", "vol")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "boot-1", rec.BootID, "unreadable boot id must not wipe the stored one")
	require.NoError(t, s.db.Close())

	s = openStore(t, path, "boot-2")
	res, err = s.Acquire("ns", "vol", "c", "s3")
	require.NoError(t, err)
	require.EqualValues(t, 0, res.Before)
}

// A failed last Detach after a host reboot must not make the restored record
// look mounted in the new boot.
func TestRestoreAfterHostRebootKeepsStaleBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rc.db")
	s := openStore(t, path, "boot-1")
	_, err := s.Acquire("ns", "vol", "a", "s3")
	require.NoError(t, err)
	require.NoError(t, s.db.Close())

	s = openStore(t, path, "boot-2")
	rr, err := s.Release("ns", "vol", "a")
	require.NoError(t, err)
	require.EqualValues(t, 0, rr.After)
	require.Equal(t, "boot-1", rr.BootID)
	require.NoError(t, s.Restore("ns", "vol", "a", "s3", rr.ReportPending, rr.BootID))

	rec, ok, err := s.GetRecord("ns", "vol")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, rec.Count)
	require.Equal(t, "boot-1", rec.BootID)

	res, err := s.Acquire("ns", "vol", "b", "s3")
	require.NoError(t, err)
	require.EqualValues(t, 0, res.Before, "plugin must remount the volume lost in the reboot")
	require.EqualValues(t, 2, res.After)
}

// Restoring a holder while others remain leaves the record's boot untouched.
func TestRestoreWithRemainingHoldersKeepsBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rc.db")
	s := openStore(t, path, "boot-1")
	_, err := s.Acquire("ns", "vol", "a", "s3")
	require.NoError(t, err)
	_, err = s.Acquire("ns", "vol", "b", "s3")
	require.NoError(t, err)
	require.NoError(t, s.db.Close())

	s = openStore(t, path, "boot-2")
	rr, err := s.Release("ns", "vol", "a")
	require.NoError(t, err)
	require.EqualValues(t, 1, rr.After)
	require.NoError(t, s.Restore("ns", "vol", "a", "s3", rr.ReportPending, rr.BootID))

	rec, ok, err := s.GetRecord("ns", "vol")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 2, rec.Count)
	require.Equal(t, "boot-1", rec.BootID)
}

func TestTakeCreateReportsForRequestReplayAndSharing(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "rc.db"), "boot-1")

	_, err := s.Acquire("ns", "vol", "sb-1", "s3")
	require.NoError(t, err)

	// First claim consumes ReportPending and binds ReportRequestID.
	reports, err := s.TakeCreateReportsForRequest("ns", "sb-1", "req-1", []string{"vol"})
	require.NoError(t, err)
	require.Equal(t, []string{"vol"}, reports)

	// Same requestID replays the +1 after a lost reply.
	reports, err = s.TakeCreateReportsForRequest("ns", "sb-1", "req-1", []string{"vol"})
	require.NoError(t, err)
	require.Equal(t, []string{"vol"}, reports)

	// Different requestID does not duplicate +1.
	reports, err = s.TakeCreateReportsForRequest("ns", "sb-1", "req-2", []string{"vol"})
	require.NoError(t, err)
	require.Empty(t, reports)

	// Second sandbox on the same node does not emit a second +1.
	_, err = s.Acquire("ns", "vol", "sb-2", "s3")
	require.NoError(t, err)
	reports, err = s.TakeCreateReportsForRequest("ns", "sb-2", "req-3", []string{"vol"})
	require.NoError(t, err)
	require.Empty(t, reports)

	// Release all holders: last detach is reported and record is removed.
	rr, err := s.Release("ns", "vol", "sb-1")
	require.NoError(t, err)
	require.False(t, rr.LastReportedDetach())
	rr, err = s.Release("ns", "vol", "sb-2")
	require.NoError(t, err)
	require.True(t, rr.LastReportedDetach())

	// Next attach starts fresh with ReportPending=true.
	_, err = s.Acquire("ns", "vol", "sb-3", "s3")
	require.NoError(t, err)
	reports, err = s.TakeCreateReportsForRequest("ns", "sb-3", "req-4", []string{"vol"})
	require.NoError(t, err)
	require.Equal(t, []string{"vol"}, reports)
}
