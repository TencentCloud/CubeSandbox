// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"

	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func TestRecoveredFiltersAttachInBackgroundOnce(t *testing.T) {
	controller := newRecoverTestController(t)
	adapter := controller.tapAdapter.(*fakeTapDeviceAdapter)
	cubevsAdapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	orphan := &tapDevice{Name: tapName("10.30.0.8"), Index: 8, IP: net.ParseIP("10.30.0.8").To4()}
	adapter.listResult = map[string]*tapDevice{orphan.IP.String(): orphan}

	if err := controller.recover(); err != nil {
		t.Fatal(err)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 0 {
		t.Fatalf("AttachFilter during recover = %d, want 0", got)
	}
	ifindexes := controller.recoveredFilterIfindexes()
	if len(ifindexes) != 1 || ifindexes[0] != orphan.Index {
		t.Fatalf("recovered ifindexes = %v", ifindexes)
	}

	controller.initialGlobalEgressSynced = true
	controller.attachRecoveredFilters(ifindexes)
	if cubevsAdapter.legacyDenyUnpins != 1 {
		t.Fatal("successful recovery did not retire the legacy pin")
	}
	if got := cubevsAdapter.attachFilterCount(); got != 1 {
		t.Fatalf("AttachFilter after background = %d, want 1", got)
	}
	controller.attachRecoveredFilters(ifindexes)
	if got := cubevsAdapter.attachFilterCount(); got != 1 {
		t.Fatalf("second background pass AttachFilter = %d, want 1", got)
	}
}

func TestLegacyDenyPinRequiresSuccessfulSyncAndAttachments(t *testing.T) {
	c, fake := newGlobalEgressController(t)
	fake.syncGlobalPolicyErr = errors.New("initial sync failed")
	if err := c.syncInitialGlobalEgressPolicy(cubeletconfig.ResolvedGlobalEgressPolicy{}); err != nil {
		t.Fatal(err)
	}
	c.startAsyncAttachFilters()
	c.attachRecoveredFilters([]int{8})
	fake.syncGlobalPolicyErr = nil
	if err := c.syncInitialGlobalEgressPolicy(cubeletconfig.ResolvedGlobalEgressPolicy{}); err != nil {
		t.Fatal(err)
	}
	fake.attachFilterErr = errors.New("attach failed")
	c.attachRecoveredFilters([]int{8, 9})
	if fake.legacyDenyUnpins != 0 {
		t.Fatal("retired legacy pin after incomplete migration")
	}

	c.startAsyncAttachFilters()
	if fake.legacyDenyUnpins != 1 {
		t.Fatal("successful startup without TAPs should retire the legacy pin")
	}
}

func TestAcquireTapAttachesUnrecordedFilterAndKeepsDevice(t *testing.T) {
	controller := newCreateTestController(t, nil)
	adapter := controller.tapAdapter.(*createTestTapDeviceAdapter)
	cubevsAdapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	entry := mustReadyEntry(t, tapName("10.30.0.9"), 9, "10.30.0.9")
	if err := controller.tapPool.Add(entry); err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp("", "cube-test-tap-*")
	if err != nil {
		t.Fatal(err)
	}
	controller.poolTapFD(entry.TapName, file)
	cubevsAdapter.attachFilterErr = errors.New("attach failed")

	if _, _, err := controller.acquireTap("sandbox-attach"); err == nil {
		t.Fatal("acquireTap succeeded with AttachFilter failure")
	}
	if got := cubevsAdapter.attachFilterCount(); got != 1 {
		t.Fatalf("AttachFilter calls = %d, want 1", got)
	}
	if adapter.destroyCount != 0 {
		t.Fatalf("Destroy calls = %d, want 0", adapter.destroyCount)
	}
	if controller.filterAttached(entry.TapIfIndex) {
		t.Fatal("failed AttachFilter was recorded")
	}
	poolState, owner, ok := controller.tapPool.StateByName(entry.TapName)
	if !ok || poolState != TapPoolReady || owner != "" {
		t.Fatalf("tap state=%s owner=%s ok=%v, want Ready without owner", poolState, owner, ok)
	}
	if !controller.hasPooledTapFD(entry.TapName) {
		t.Fatal("idle fd was not returned to the pool")
	}

	cubevsAdapter.attachFilterErr = nil
	tap, gotEntry, err := controller.acquireTap("sandbox-attach")
	if err != nil {
		t.Fatal(err)
	}
	if tap.Index != entry.TapIfIndex || gotEntry != entry {
		t.Fatalf("acquired tap=%#v entry=%#v", tap, gotEntry)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 2 {
		t.Fatalf("AttachFilter calls after retry = %d, want 2", got)
	}
	if !controller.filterAttached(entry.TapIfIndex) {
		t.Fatal("successful AttachFilter was not recorded")
	}

	if err := controller.tapPool.ReleaseReservation(entry, "sandbox-attach"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := controller.acquireTap("sandbox-again"); err != nil {
		t.Fatal(err)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 2 {
		t.Fatalf("AttachFilter calls after record hit = %d, want 2", got)
	}
}

func TestAcquireCreatedTapDoesNotAttachTwiceUntilDestroy(t *testing.T) {
	controller := newCreateTestController(t, nil)
	adapter := controller.tapAdapter.(*createTestTapDeviceAdapter)
	cubevsAdapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)

	tap, entry, err := controller.acquireTap("sandbox-create")
	if err != nil {
		t.Fatal(err)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 0 {
		t.Fatalf("AttachFilter calls after Create = %d, want 0", got)
	}
	if !controller.filterAttached(tap.Index) {
		t.Fatal("Create did not record AttachFilter")
	}
	if err := controller.tapPool.ReleaseReservation(entry, "sandbox-create"); err != nil {
		t.Fatal(err)
	}
	again, againEntry, err := controller.acquireTap("sandbox-create-again")
	if err != nil {
		t.Fatal(err)
	}
	if again.Index != tap.Index {
		t.Fatalf("second acquire ifindex = %d, want %d", again.Index, tap.Index)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 0 {
		t.Fatalf("AttachFilter calls on recorded tap = %d, want 0", got)
	}
	if err := controller.tapPool.ReleaseReservation(againEntry, "sandbox-create-again"); err != nil {
		t.Fatal(err)
	}

	if err := controller.destroyTapIndex(tap.Index); err != nil {
		t.Fatal(err)
	}
	if controller.filterAttached(tap.Index) {
		t.Fatal("Destroy left the attach record")
	}
	if adapter.destroyCount != 1 {
		t.Fatalf("Destroy calls = %d, want 1", adapter.destroyCount)
	}
	if _, _, err := controller.acquireTap("sandbox-after-destroy"); err != nil {
		t.Fatal(err)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 1 {
		t.Fatalf("AttachFilter calls after Destroy = %d, want 1", got)
	}
}

func TestAcquireTapUsesHealthyTAPAfterAttachFailure(t *testing.T) {
	controller := newCreateTestController(t, nil)
	adapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	failed := mustReadyEntry(t, tapName("10.30.0.9"), 9, "10.30.0.9")
	healthy := mustReadyEntry(t, tapName("10.30.0.10"), 10, "10.30.0.10")
	for _, entry := range []*TapPoolEntry{failed, healthy} {
		if err := controller.tapPool.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	controller.markFilterAttached(healthy.TapIfIndex)
	adapter.attachFilterErr = errors.New("attach failed")

	for _, owner := range []string{"first", "second"} {
		_, entry, err := controller.acquireTap(owner)
		if err != nil || entry != healthy {
			t.Fatalf("acquire for %s = %v, %v, want healthy TAP", owner, entry, err)
		}
		if err := controller.tapPool.ReleaseReservation(entry, owner); err != nil {
			t.Fatal(err)
		}
	}
	if got := adapter.attachFilterCount(); got != 1 {
		t.Fatalf("AttachFilter calls = %d, want 1", got)
	}
	if state, owner, ok := controller.tapPool.StateByName(failed.TapName); !ok || state != TapPoolReady || owner != "" {
		t.Fatalf("failed TAP state=%s owner=%s exists=%v, want unowned Ready", state, owner, ok)
	}
	if failed.RetryCount != 1 || failed.LastError != "attach filter ifindex 9: attach failed" {
		t.Fatalf("failed TAP diagnostics: retry count=%d, last error=%q", failed.RetryCount, failed.LastError)
	}
	// A later request can use the failed TAP once it supports attaching again.
	busy, err := controller.tapPool.Acquire("keep-healthy-busy")
	if err != nil || busy != healthy {
		t.Fatalf("reserve healthy TAP = %v, %v", busy, err)
	}
	t.Cleanup(func() {
		if err := controller.tapPool.ReleaseReservation(busy, "keep-healthy-busy"); err != nil {
			t.Error(err)
		}
	})
	adapter.attachFilterErr = nil
	if _, entry, err := controller.acquireTap("after-repair"); err != nil || entry != failed {
		t.Fatalf("acquire after repair = %v, %v, want recovered TAP", entry, err)
	}
	if failed.RetryCount != 1 || failed.LastError == "" {
		t.Fatalf("a reservation cleared the diagnostics: retry count=%d, last error=%q", failed.RetryCount, failed.LastError)
	}
	if err := controller.tapPool.CommitActive(failed, "after-repair"); err != nil {
		t.Fatal(err)
	}
	if failed.RetryCount != 0 || failed.LastError != "" {
		t.Fatalf("active TAP diagnostics: retry count=%d, last error=%q", failed.RetryCount, failed.LastError)
	}
}

func TestAcquireTapBoundsAttachFailures(t *testing.T) {
	controller := newCreateTestController(t, nil)
	adapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	entries := []*TapPoolEntry{
		mustReadyEntry(t, tapName("10.30.0.9"), 9, "10.30.0.9"),
		mustReadyEntry(t, tapName("10.30.0.10"), 10, "10.30.0.10"),
		mustReadyEntry(t, tapName("10.30.0.11"), 11, "10.30.0.11"),
		mustReadyEntry(t, tapName("10.30.0.12"), 12, "10.30.0.12"),
	}
	for _, entry := range entries {
		if err := controller.tapPool.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	attachErr := errors.New("attach failed")
	adapter.attachFilterErr = attachErr
	if _, _, err := controller.acquireTap("all-fail"); !errors.Is(err, attachErr) {
		t.Fatalf("acquire error = %v, want attach error", err)
	}
	if got := adapter.attachFilterCount(); got != 3 {
		t.Fatalf("AttachFilter calls = %d, want 3", got)
	}
	for _, entry := range entries {
		if state, owner, ok := controller.tapPool.StateByName(entry.TapName); !ok || state != TapPoolReady || owner != "" {
			t.Fatalf("tap %s state=%s owner=%s exists=%v, want unowned Ready", entry.TapName, state, owner, ok)
		}
	}
}

func TestAsyncAttachFilterFailureDoesNotStick(t *testing.T) {
	controller := newCreateTestController(t, nil)
	cubevsAdapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	entry := mustReadyEntry(t, tapName("10.30.0.11"), 11, "10.30.0.11")
	if err := controller.tapPool.Add(entry); err != nil {
		t.Fatal(err)
	}
	cubevsAdapter.attachFilterErr = errors.New("attach failed")

	controller.attachRecoveredFilters([]int{entry.TapIfIndex})
	if controller.filterAttached(entry.TapIfIndex) {
		t.Fatal("failed background attach was recorded")
	}
	cubevsAdapter.attachFilterErr = nil
	if _, _, err := controller.acquireTap("sandbox-retry"); err != nil {
		t.Fatal(err)
	}
	if got := cubevsAdapter.attachFilterCount(); got != 2 {
		t.Fatalf("AttachFilter calls = %d, want 2", got)
	}
}

func TestStartAsyncAttachFiltersDoesNotWait(t *testing.T) {
	controller := newCreateTestController(t, nil)
	cubevsAdapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	entry := mustReadyEntry(t, tapName("10.30.0.12"), 12, "10.30.0.12")
	if err := controller.tapPool.Add(entry); err != nil {
		t.Fatal(err)
	}
	cubevsAdapter.attachFilterEntered = make(chan struct{}, 1)
	cubevsAdapter.attachFilterRelease = make(chan struct{})

	returned := make(chan struct{})
	go func() {
		controller.startAsyncAttachFilters()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("startAsyncAttachFilters waited for AttachFilter")
	}
	select {
	case <-cubevsAdapter.attachFilterEntered:
	case <-time.After(time.Second):
		t.Fatal("background AttachFilter did not start")
	}
	close(cubevsAdapter.attachFilterRelease)
}

func TestAttachFiltersWithLimitCapsConcurrency(t *testing.T) {
	controller := newCreateTestController(t, nil)
	cubevsAdapter := controller.cubevsAdapter.(*fakeCubeVSAdapter)
	cubevsAdapter.attachFilterEntered = make(chan struct{}, 32)
	release := make(chan struct{})
	cubevsAdapter.attachFilterRelease = release

	ifindexes := make([]int, 20)
	for i := range ifindexes {
		ifindexes[i] = i + 1
	}
	done := make(chan struct{})
	go func() {
		controller.attachFiltersWithLimit(ifindexes)
		close(done)
	}()
	for i := 0; i < recoverAttachFilterConcurrency; i++ {
		select {
		case <-cubevsAdapter.attachFilterEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("worker %d did not start", i)
		}
	}
	select {
	case <-cubevsAdapter.attachFilterEntered:
		t.Fatal("AttachFilter concurrency exceeded the limit")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("limited AttachFilter did not finish")
	}
	if got := cubevsAdapter.attachFilterMaxInFlight(); got != recoverAttachFilterConcurrency {
		t.Fatalf("max in flight = %d, want %d", got, recoverAttachFilterConcurrency)
	}
	if got := cubevsAdapter.attachFilterCount(); got != len(ifindexes) {
		t.Fatalf("AttachFilter calls = %d, want %d", got, len(ifindexes))
	}
}
