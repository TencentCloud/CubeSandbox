// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubelet

import (
	"context"
	"errors"
	"testing"
	"time"

	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc/metadata"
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

func TestAppSnapshotTimeoutExtendsForProbeBudget(t *testing.T) {
	tcpProbe := func(initialDelayMs, timeoutMs int32) *cubebox.AppSnapshotRequest {
		return &cubebox.AppSnapshotRequest{
			CreateRequest: &cubebox.RunCubeSandboxRequest{
				Containers: []*cubebox.ContainerConfig{{
					Probe: &cubebox.Probe{
						InitialDelayMs: initialDelayMs,
						TimeoutMs:      timeoutMs,
						ProbeHandler: &cubebox.ProbeHandler{
							TcpSocket: &cubebox.TCPSocketAction{Port: 8080},
						},
					},
				}},
			},
		}
	}

	if got := appSnapshotTimeout(120, nil); got != 120*time.Second {
		t.Fatalf("nil req timeout = %v, want 120s", got)
	}
	if got := appSnapshotTimeout(120, tcpProbe(0, 30_000)); got != 120*time.Second {
		t.Fatalf("configured timeout > probe+headroom: got %v, want 120s", got)
	}
	if got := appSnapshotTimeout(60, tcpProbe(10_000, 90_000)); got != 130*time.Second {
		t.Fatalf("probe+initialDelay+headroom > configured: got %v, want 130s", got)
	}
	multi := &cubebox.AppSnapshotRequest{
		CreateRequest: &cubebox.RunCubeSandboxRequest{
			Containers: []*cubebox.ContainerConfig{
				{Probe: &cubebox.Probe{TimeoutMs: 150_000, ProbeHandler: &cubebox.ProbeHandler{TcpSocket: &cubebox.TCPSocketAction{Port: 8080}}}},
				{Probe: &cubebox.Probe{TimeoutMs: 150_000, ProbeHandler: &cubebox.ProbeHandler{TcpSocket: &cubebox.TCPSocketAction{Port: 8081}}}},
			},
		},
	}
	if got := appSnapshotTimeout(300, multi); got != 330*time.Second {
		t.Fatalf("multi-container sequential probe sum+headroom: got %v, want 330s", got)
	}
	if got := appSnapshotTimeout(300, tcpProbe(0, 1_000_000_000)); got != maxAppSnapshotProbeExtension {
		t.Fatalf("oversized probe should clamp to %v, got %v", maxAppSnapshotProbeExtension, got)
	}
	if got := appSnapshotTimeout(1200, tcpProbe(0, 1_000_000_000)); got != 1200*time.Second {
		t.Fatalf("configured base > max extension should keep base 1200s, got %v", got)
	}
}

func TestWithBuildJobID(t *testing.T) {
	if md, ok := metadata.FromOutgoingContext(WithBuildJobID(context.Background(), "   ")); ok && len(md.Get(BuildJobIDMetadataKey)) > 0 {
		t.Fatalf("blank job ID should not attach metadata: %v", md)
	}
	ctx := WithBuildJobID(context.Background(), " job-42 ")
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		t.Fatal("expected outgoing metadata")
	}
	if got := md.Get(BuildJobIDMetadataKey); len(got) != 1 || got[0] != "job-42" {
		t.Fatalf("metadata %s = %v, want [job-42]", BuildJobIDMetadataKey, got)
	}
}
