// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubelet

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAppSnapshotContextUsesConfiguredTimeout(t *testing.T) {
	const timeoutInSec = 2
	start := time.Now()
	ctx, cancel := appSnapshotContext(context.Background(), timeoutInSec)
	defer cancel()

	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("AppSnapshot context has no deadline")
	}
	remaining := deadline.Sub(start)
	if remaining < time.Duration(timeoutInSec)*time.Second || remaining > time.Duration(timeoutInSec)*time.Second+time.Second {
		t.Fatalf("AppSnapshot deadline offset = %v, want about %ds", remaining, timeoutInSec)
	}
}

func TestAppSnapshotContextPreservesEarlierParentDeadline(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()

	ctx, cancel := appSnapshotContext(parent, 300)
	defer cancel()

	select {
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("AppSnapshot context error = %v, want context.Canceled", ctx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("AppSnapshot context did not preserve parent cancellation")
	}
}

func TestListContextUsesTimeoutAndPreservesCallerDeadline(t *testing.T) {
	start := time.Now()
	ctx, cancel := listContext(context.Background(), 2*time.Second)
	defer cancel()

	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("listContext has no deadline")
	}
	remaining := deadline.Sub(start)
	if remaining < 1500*time.Millisecond || remaining > 3*time.Second {
		t.Fatalf("listContext deadline offset = %v, want ~2s", remaining)
	}

	parent, cancelParent := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelParent()
	bounded, cancelBounded := listContext(parent, 5*time.Second)
	defer cancelBounded()

	boundedDeadline, ok := bounded.Deadline()
	if !ok {
		t.Fatal("bounded listContext has no deadline")
	}
	if boundedDeadline.Sub(start) > 500*time.Millisecond {
		t.Fatalf("listContext did not preserve earlier parent deadline: %v", boundedDeadline.Sub(start))
	}

	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	canceledCtx, cancelChild := listContext(canceled, 5*time.Second)
	defer cancelChild()
	select {
	case <-canceledCtx.Done():
		if !errors.Is(canceledCtx.Err(), context.Canceled) {
			t.Fatalf("canceledCtx error = %v, want context.Canceled", canceledCtx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("listContext did not propagate parent cancellation")
	}
}
