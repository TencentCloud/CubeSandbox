// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/ttrpc"
	shimextv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

// useForkSnapshotPath reports whether the shim's declared capabilities (which
// Cubelet resolves from capabilities.json or the frozen legacy version table)
// route a memory snapshot through the fork-based ShimExt RPCs. It is the single
// switch between the fork scheme and the legacy Task.Update/CLI schemes; the
// legacy paths never enter this file.
func useForkSnapshotPath(resolved capability.Resolved, mode snapshotmode.Mode) bool {
	if !mode.HasMemory() {
		return false
	}
	return resolved.Capabilities.Has(capability.CapExtSnapshotFork, capability.LevelInitial)
}

// useForkSnapshotPathForType keeps sparse-full commits (the no-base Tier-3
// fallback) on the existing capture flow: VmFork writes every guest region
// for SparseFull (no zero-chunk skipping), while the inline path writes only
// non-zero chunks. Such commits fall through to the coordinated or legacy
// path exactly as before this change.
func useForkSnapshotPathForType(resolved capability.Resolved, mode snapshotmode.Mode, snapshotType string) bool {
	if normalizeSnapshotType(snapshotType) == snapshotTypeSparseFull {
		return false
	}
	return useForkSnapshotPath(resolved, mode)
}

// shimExtSocketRoot is the shim's per-sandbox runtime directory; tests point
// it at a temp dir to serve a fake ShimExt service.
var shimExtSocketRoot = "/run/vc/vm"

func shimExtSocketPath(sandboxID string) (string, error) {
	if sandboxID == "" || sandboxID == "." || sandboxID == ".." || strings.ContainsAny(sandboxID, "/\\") {
		return "", fmt.Errorf("invalid sandbox id %q for shim ext socket", sandboxID)
	}
	return filepath.Join(shimExtSocketRoot, sandboxID, "shim-ext.sock"), nil
}

func dialShimExtService(ctx context.Context, sandboxID string) (shimextv1.ShimExtServiceService, func(), error) {
	sock, err := shimExtSocketPath(sandboxID)
	if err != nil {
		return nil, nil, err
	}
	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return nil, nil, fmt.Errorf("shim ext socket: %w", err)
	}
	client := ttrpc.NewClient(conn)
	return shimextv1.NewShimExtServiceClient(client), func() { client.Close() }, nil
}

func (s *service) snapshotPauseWithShimExt(ctx context.Context, sandboxID, snapshotID string) error {
	client, closeFn, err := dialShimExtService(ctx, sandboxID)
	if err != nil {
		return err
	}
	defer closeFn()
	callCtx, cancel := context.WithTimeout(ctx, snapshotResumeTimeout)
	defer cancel()
	if _, err := client.SnapshotPause(callCtx, &shimextv1.SnapshotPauseRequest{SnapshotId: snapshotID}); err != nil {
		return fmt.Errorf("snapshot pause: %w", err)
	}
	return nil
}

// snapshotWithShimExt starts the fork-based snapshot. The RPC blocks in the
// shim until the VMM reports SnapshotComplete or SnapshotFail; the caller runs
// it concurrently with the rootfs commit and resumes the sandbox as soon as
// the rootfs work is done.
func (s *service) snapshotWithShimExt(
	ctx context.Context,
	sandboxID, snapshotID, path, memoryDevPath, snapshotType string,
) (uint64, error) {
	client, closeFn, err := dialShimExtService(ctx, sandboxID)
	if err != nil {
		return 0, err
	}
	defer closeFn()
	callCtx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		callCtx, cancel = context.WithTimeout(ctx, snapshotDefaultWorkTimeout)
		defer cancel()
	}
	resp, err := client.Snapshot(callCtx, &shimextv1.SnapshotRequest{
		SnapshotId:     snapshotID,
		DestinationUrl: path,
		MemoryVolUrl:   snapshotMemoryVolURL(memoryDevPath),
		SnapshotType:   normalizeSnapshotType(snapshotType),
	})
	if err != nil {
		return 0, fmt.Errorf("snapshot fork: %w", err)
	}
	return resp.GetWrittenBytes(), nil
}

func (s *service) resumeSnapshotWithShimExt(ctx context.Context, sandboxID, snapshotID string) error {
	client, closeFn, err := dialShimExtService(ctx, sandboxID)
	if err != nil {
		return err
	}
	defer closeFn()
	callCtx, cancel := context.WithTimeout(ctx, snapshotResumeTimeout)
	defer cancel()
	if _, err := client.SnapshotResume(callCtx, &shimextv1.SnapshotResumeRequest{SnapshotId: snapshotID}); err != nil {
		return fmt.Errorf("snapshot resume: %w", err)
	}
	return nil
}

func (s *service) snapshotRenewWithShimExt(ctx context.Context, sandboxID, snapshotID string) error {
	client, closeFn, err := dialShimExtService(ctx, sandboxID)
	if err != nil {
		return err
	}
	defer closeFn()
	callCtx, cancel := context.WithTimeout(ctx, snapshotResumeTimeout)
	defer cancel()
	if _, err := client.SnapshotRenew(callCtx, &shimextv1.SnapshotRenewRequest{SnapshotId: snapshotID}); err != nil {
		return fmt.Errorf("snapshot renew: %w", err)
	}
	return nil
}

// startForkSnapshotLeaseRenewal keeps the fork snapshot freeze lease alive
// while Cubelet owns the paused VM. It uses the ShimExt SnapshotRenew RPC,
// never the legacy Task.Update path.
func (s *service) startForkSnapshotLeaseRenewal(
	ctx context.Context,
	sandboxID, snapshotID string,
	invalidate context.CancelFunc,
) *snapshotFreezeLease {
	return newSnapshotFreezeLease(10*time.Second, func() error {
		renewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err := s.snapshotRenewWithShimExt(renewCtx, sandboxID, snapshotID)
		if err != nil {
			log.G(ctx).Warnf("failed to renew fork snapshot freeze for %s: %v", snapshotID, err)
		}
		return err
	}, invalidate)
}

// runForkSnapshotWithRootfs runs the fork snapshot transaction:
// SnapshotPause -> start lease renewal -> Snapshot RPC in a goroutine while
// the rootfs commit runs in the caller -> stop lease -> SnapshotResume ->
// join the Snapshot RPC result. SnapshotResume is legal while the forked dump
// is still writing its memory image, so the guest resumes as soon as the
// rootfs work finishes.
func runForkSnapshotWithRootfs(
	pause func() error,
	startLease func() func() error,
	snapshot func() error,
	rootfs func() error,
	resume func() error,
) (snapshotErr, rootfsErr, resumeErr error) {
	if snapshotErr = pause(); snapshotErr != nil {
		// A failed SnapshotPause can still have frozen the guest (lost reply):
		// the shim's resume is idempotent, so ask it to release the hold.
		resumeErr = resume()
		return
	}
	stopLease := startLease()
	snapshotCh := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("snapshot panic: %v", r)
			}
			snapshotCh <- err
		}()
		err = snapshot()
	}()
	func() {
		defer func() {
			if r := recover(); r != nil {
				rootfsErr = fmt.Errorf("rootfs panic: %v", r)
			}
			var leaseErr error
			if stopLease != nil {
				leaseErr = stopLease()
			}
			resumeErr = errors.Join(leaseErr, resume())
		}()
		rootfsErr = rootfs()
	}()
	snapshotErr = <-snapshotCh
	return
}

func (s *service) runCommitSandboxFork(
	ctx, frozenCtx context.Context,
	frozenCancel context.CancelFunc,
	cb *cubeboxstore.CubeBox,
	ct *commitTrace,
	rsp *cubebox.CommitSandboxResponse,
	layout snapshotWorkLayout,
	payload snapshotPayload,
	sourceRootfs *storage.CowSnapshotObject,
	backend, snapshotTypeForCmd string,
	capture snapshotmode.Capture,
	resolved capability.Resolved,
	rootfsObject **storage.CowSnapshotObject,
	memoryDeactivateStarted *bool,
	bindingErr *error,
) (snapshotErr, rootfsErr, resumeErr error) {
	return runForkSnapshotWithRootfs(
		func() error {
			if err := s.snapshotPauseWithShimExt(frozenCtx, rsp.SandboxID, rsp.TemplateID); err != nil {
				return snapshotCaptureError(err, resolved)
			}
			return nil
		},
		func() func() error {
			lease := s.startForkSnapshotLeaseRenewal(frozenCtx, rsp.SandboxID, rsp.TemplateID, frozenCancel)
			return lease.Stop
		},
		func() (err error) {
			captureCtx, phase := ct.startSubPhase(frozenCtx, telemetry.SpanTemplateCommitCapture,
				telemetry.Str(telemetry.AttrSnapshotType, snapshotTypeForCmd))
			defer endCommitPhase(phase, &err)
			if payload.HasMemory() {
				// Invalidate the previous incremental baseline once memory
				// capture is about to start.
				*bindingErr = persistRuntimeSnapshotBinding(
					captureCtx, s.cubeboxMgr.cubeboxManger, cb, "",
				)
				if *bindingErr != nil {
					return *bindingErr
				}
			}
			if _, err = s.snapshotWithShimExt(captureCtx, rsp.SandboxID, rsp.TemplateID,
				layout.MetaWork, payload.MemoryDevPath(), snapshotTypeForCmd); err != nil {
				return snapshotCaptureError(err, resolved)
			}
			// The memory image is complete only after the forked dump's
			// terminal event, so flush it here instead of racing the rootfs
			// commit against the dump child.
			if payload.HasMemory() && storage.IsCubestorBackend(backend) && payload.memory != nil && payload.memory.Name != "" {
				*memoryDeactivateStarted = true
				if err = storage.FlushObjectCacheFor(captureCtx, backend, payload.memory.Name, payload.memory.Kind); err != nil {
					return err
				}
			}
			return recordSnapshotPackage(layout.MetaWork, effectiveSandboxWritableLayer(cb), capture)
		},
		func() (err error) {
			rootfsCtx, phase := ct.startSubPhase(frozenCtx, telemetry.SpanTemplateCommitRootfs)
			defer endCommitPhase(phase, &err)
			*rootfsObject, err = storage.CommitRootfsFor(rootfsCtx, backend, sourceRootfs, rsp.TemplateID)
			if err != nil {
				return err
			}
			return frozenCtx.Err()
		},
		func() (err error) {
			resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotResumeTimeout)
			defer cancel()
			resumeSpanCtx, phase := ct.startSubPhase(resumeCtx, telemetry.SpanTemplateCommitResume)
			defer endCommitPhase(phase, &err)
			return s.resumeSnapshotWithShimExt(resumeSpanCtx, rsp.SandboxID, rsp.TemplateID)
		},
	)
}
