// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubeproxy

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// PurgeRouteCache is best effort: it returns a failure for logging and counts
// it, and does nothing else (no background retry).
func TestPurgeRouteCacheCountsFailures(t *testing.T) {
	origList, origDo := listAdminURLsFn, doDeleteFn
	t.Cleanup(func() { listAdminURLsFn, doDeleteFn = origList, origDo })
	listAdminURLsFn = func(context.Context, string) []string { return []string{"http://a:8082"} }

	fail := true
	calls := 0
	doDeleteFn = func(context.Context, string, string) error {
		calls++
		if fail {
			return errors.New("replica unreachable")
		}
		return nil
	}

	before := testutil.ToFloat64(purgeFailuresTotal)
	if err := PurgeRouteCache(context.Background(), "sb-1", "10.0.0.1"); err == nil {
		t.Fatal("a failed purge must be returned to the caller")
	}
	if got := testutil.ToFloat64(purgeFailuresTotal) - before; got != 1 {
		t.Fatalf("failure counter += %v, want 1", got)
	}
	if calls != purgeAttempts {
		t.Fatalf("delete calls = %d, want only InvalidateBackendCache's %d attempts", calls, purgeAttempts)
	}

	fail = false
	before = testutil.ToFloat64(purgeFailuresTotal)
	if err := PurgeRouteCache(context.Background(), "sb-1", "10.0.0.1"); err != nil {
		t.Fatalf("PurgeRouteCache: %v", err)
	}
	if got := testutil.ToFloat64(purgeFailuresTotal) - before; got != 0 {
		t.Fatalf("a successful purge must not be counted, counter += %v", got)
	}
}
