// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubelet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// snapshotReplicationTargetSendTimeout caps how long the fan-out producer waits
// to enqueue a chunk to one target before detaching it as stalled.
var snapshotReplicationTargetSendTimeout = 30 * time.Second

// openSnapshotTransferClientFn is a test seam over grpcconn.GetWorkerConn.
var openSnapshotTransferClientFn = func(ctx context.Context, ep string) (cubebox.CubeboxMgrClient, io.Closer, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, ep)
	if err != nil {
		return nil, nil, err
	}
	return cubebox.NewCubeboxMgrClient(conn.Value()), conn, nil
}

// SnapshotReplicationResult captures the per-target outcome of streaming a
// committed snapshot package from an origin Cubelet to a target Cubelet.
type SnapshotReplicationResult struct {
	Response *cubebox.ImportSnapshotPackageResponse
	Err      error
}

type snapshotTargetSink struct {
	ep      string
	cancel  context.CancelFunc
	ch      chan *cubebox.SnapshotPackageChunk
	mu      sync.Mutex
	dead    bool
	deadErr error
}

func (s *snapshotTargetSink) markDead(err error) bool {
	s.mu.Lock()
	transitioned := !s.dead
	if transitioned {
		s.dead = true
		s.deadErr = err
	}
	s.mu.Unlock()
	return transitioned
}

func (s *snapshotTargetSink) state() (bool, error) {
	s.mu.Lock()
	dead, err := s.dead, s.deadErr
	s.mu.Unlock()
	return dead, err
}

func runTargetImport(s *snapshotTargetSink, st cubebox.CubeboxMgr_ImportSnapshotPackageClient) SnapshotReplicationResult {
	var (
		earlyRsp      *cubebox.ImportSnapshotPackageResponse
		earlyCloseErr error
		earlyEOF      bool
		sendErr       error
	)
	for chunk := range s.ch {
		if err := st.Send(chunk); err != nil {
			if errors.Is(err, io.EOF) {
				// Server closed early (e.g. SendAndClose with business error);
				// CloseAndRecv retrieves the real response or gRPC status.
				earlyEOF = true
				s.markDead(nil)
				earlyRsp, earlyCloseErr = st.CloseAndRecv()
			} else {
				sendErr = fmt.Errorf("send chunk to %s: %w", s.ep, err)
				s.markDead(sendErr)
				s.cancel()
			}
			break
		}
	}
	for range s.ch {
	}

	if _, deadErr := s.state(); deadErr != nil {
		return SnapshotReplicationResult{Err: deadErr}
	}
	if sendErr != nil {
		return SnapshotReplicationResult{Err: sendErr}
	}

	rsp, closeErr := earlyRsp, earlyCloseErr
	if !earlyEOF {
		rsp, closeErr = st.CloseAndRecv()
	}
	if closeErr != nil {
		if _, deadErr := s.state(); deadErr != nil {
			return SnapshotReplicationResult{Err: deadErr}
		}
		return SnapshotReplicationResult{Err: fmt.Errorf("ImportSnapshotPackage close on %s: %w", s.ep, closeErr)}
	}
	if rsp == nil || rsp.GetRet() == nil {
		return SnapshotReplicationResult{Err: fmt.Errorf("ImportSnapshotPackage on %s returned empty response", s.ep)}
	}
	if int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
		msg := strings.TrimSpace(rsp.GetRet().GetRetMsg())
		if msg == "" {
			msg = fmt.Sprintf("ret_code=%d", int(rsp.GetRet().GetRetCode()))
		}
		return SnapshotReplicationResult{Response: rsp, Err: fmt.Errorf("ImportSnapshotPackage on %s failed: %s", s.ep, msg)}
	}
	return SnapshotReplicationResult{Response: rsp}
}

// ReplicateSnapshotPackage streams a local snapshot package once from sourceEp
// via ExportSnapshotPackage and fans chunks out concurrently to targetEps via
// ImportSnapshotPackage. Per-target failures and stalls are isolated; a source
// error cancels all active targets so no partial stream is committed.
func ReplicateSnapshotPackage(
	ctx context.Context,
	sourceEp string,
	targetEps []string,
	req *cubebox.ExportSnapshotPackageRequest,
) map[string]SnapshotReplicationResult {
	results := make(map[string]SnapshotReplicationResult, len(targetEps))
	var resultsMu sync.Mutex
	record := func(ep string, res SnapshotReplicationResult) {
		resultsMu.Lock()
		results[ep] = res
		resultsMu.Unlock()
	}

	seen := make(map[string]struct{}, len(targetEps))
	sinks := make([]*snapshotTargetSink, 0, len(targetEps))
	var wg sync.WaitGroup

	// Open target import streams first so unreachable targets fail before
	// reading the source snapshot from disk.
	for _, rawEp := range targetEps {
		ep := strings.TrimSpace(rawEp)
		if ep == "" {
			continue
		}
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}

		client, closer, dialErr := openSnapshotTransferClientFn(ctx, ep)
		if dialErr != nil {
			record(ep, SnapshotReplicationResult{Err: ret.Err(errorcode.ErrorCode_ConnHostFailed, fmt.Sprintf("connect target cubelet %s: %v", ep, dialErr))})
			continue
		}
		targetCtx, targetCancel := context.WithCancel(ctx)
		importStream, openErr := client.ImportSnapshotPackage(telemetry.InjectGRPC(targetCtx))
		if openErr != nil {
			targetCancel()
			_ = closer.Close()
			record(ep, SnapshotReplicationResult{Err: fmt.Errorf("open ImportSnapshotPackage on %s: %w", ep, openErr)})
			continue
		}

		sink := &snapshotTargetSink{
			ep:     ep,
			cancel: targetCancel,
			ch:     make(chan *cubebox.SnapshotPackageChunk, 8),
		}
		sinks = append(sinks, sink)
		wg.Add(1)
		go func(s *snapshotTargetSink, c io.Closer, st cubebox.CubeboxMgr_ImportSnapshotPackageClient) {
			defer wg.Done()
			defer s.cancel()
			defer c.Close()
			record(s.ep, runTargetImport(s, st))
		}(sink, closer, importStream)
	}
	if len(sinks) == 0 {
		return results
	}

	abortSinks := func(cause error) map[string]SnapshotReplicationResult {
		for _, s := range sinks {
			// Skip canceling a sink that already closed early (earlyEOF):
			// its goroutine is finishing CloseAndRecv to surface the target's
			// real business error rather than a synthetic context.Canceled.
			if s.markDead(cause) {
				s.cancel()
			}
			close(s.ch)
		}
		wg.Wait()
		return results
	}

	srcClient, srcCloser, err := openSnapshotTransferClientFn(ctx, sourceEp)
	if err != nil {
		return abortSinks(ret.Err(errorcode.ErrorCode_ConnHostFailed, fmt.Sprintf("connect source cubelet %s: %v", sourceEp, err)))
	}
	defer srcCloser.Close()

	exportCtx, exportCancel := context.WithCancel(ctx)
	defer exportCancel()
	exportStream, err := srcClient.ExportSnapshotPackage(telemetry.InjectGRPC(exportCtx), req)
	if err != nil {
		return abortSinks(fmt.Errorf("open ExportSnapshotPackage on %s: %w", sourceEp, err))
	}

	var exportErr error
	for {
		chunk, recvErr := exportStream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			exportErr = fmt.Errorf("ExportSnapshotPackage from %s: %w", sourceEp, recvErr)
			break
		}
		alive := 0
		for _, s := range sinks {
			if dead, _ := s.state(); dead {
				continue
			}
			timer := time.NewTimer(snapshotReplicationTargetSendTimeout)
			select {
			case s.ch <- chunk:
				alive++
			case <-timer.C:
				s.markDead(fmt.Errorf("target cubelet %s stalled while receiving snapshot chunk (timeout=%s)", s.ep, snapshotReplicationTargetSendTimeout))
				s.cancel()
			case <-ctx.Done():
				exportErr = ctx.Err()
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if exportErr != nil {
				break
			}
		}
		if exportErr != nil || alive == 0 {
			break
		}
	}

	if exportErr != nil {
		return abortSinks(exportErr)
	}
	exportCancel()
	for _, s := range sinks {
		close(s.ch)
	}
	wg.Wait()
	return results
}
