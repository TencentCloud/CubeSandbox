// SPDX-License-Identifier: Apache-2.0

// These tests run in a dedicated Master test process via run.py. Exercise
// the real worker pool and Cubelet authentication interceptors with the
// Master SQLite admission fixture and an instrumented Cubebox service.
package sandbox

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	managementwire "github.com/tencentcloud/CubeSandbox/CubeMaster/scripts/management_tls"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	nodecode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// Count accepts to rule out a reconnect between the List warmup and rejection.
type wireListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *wireListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

type volumeWireService struct {
	cubebox.UnimplementedCubeboxMgrServer
	node    *managementauth.Store
	creates atomic.Int32
	updates atomic.Int32
	revoked atomic.Bool
}

func (*volumeWireService) List(context.Context, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	return &cubebox.ListCubeSandboxResponse{}, nil
}

func (s *volumeWireService) Create(_ context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	s.creates.Add(1)
	if req.RequestID == "handler-rejection" {
		return nil, status.Error(codes.Unauthenticated, "invalid client identity")
	}
	return &cubebox.RunCubeSandboxResponse{
		RequestID: req.RequestID, SandboxID: "sb",
		Ret:     &nodecode.Ret{RetCode: nodecode.ErrorCode_Success},
		ExtInfo: map[string][]byte{refcount.ExtInfoKey: []byte(`[{"volume_id":"shared","referenced":1}]`)},
	}, nil
}

func (s *volumeWireService) Update(_ context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
	if s.updates.Add(1) != 1 || req.GetAnnotations()[constants.CubeAnnotationsUpdateAction] != updateActionAttachVolume {
		return nil, status.Error(codes.Internal, "unexpected call")
	}
	// The attach reached the handler. Revoke before replying so the next
	// status probe is rejected at the gate on this very connection.
	changed, err := s.node.Reload()
	if err != nil || !changed {
		return nil, status.Errorf(codes.Internal, "node reload changed=%v err=%v", changed, err)
	}
	s.revoked.Store(true)
	return nil, status.Error(codes.Unauthenticated, "invalid client identity")
}

type volumeWire struct {
	listener                 *wireListener
	ctx                      context.Context
	addr                     string
	svc                      *volumeWireService
	master                   *managementauth.Store
	masterDir, nextMasterDir string
}

func listenVolumeWire(t *testing.T, patches *gomonkey.Patches) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	patches.ApplyFuncReturn(config.GetConfig, &config.Config{CubeletConf: &config.CubeletConf{
		CommonTimeoutInsec: 5, CreateTimeoutInsec: 5,
		Grpc: &config.GrpcConf{
			GrpcPort:                   l.Addr().(*net.TCPAddr).Port,
			CleanConnTaskIntervalInMin: 1, CleanConnTaskRoutinePoolSize: 1, ConnExpireTimeInSec: 120,
		},
	}})
	return l
}

// Plaintext has no authenticated receipt. A matching status from a handler
// cannot establish non-execution or authorize a reservation release.
func TestManagementPlaintextHandlerRejection(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	db, id, c := newGuardedCreateFixture(t, patches)
	l := listenVolumeWire(t, patches)
	server := managementwire.NewServer(nil)
	svc := &volumeWireService{}
	cubebox.RegisterCubeboxMgrServer(server, svc)
	go server.Serve(l)
	t.Cleanup(server.Stop)
	addr := l.Addr().String()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	grpcconn.Init(ctx)
	defer grpcconn.CloseWorkerConn(addr)

	c.cubeletReq.RequestID = "handler-rejection"
	_, err := createWithVolumeAdmission(ctx, addr, c.cubeletReq, nil)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.EqualValues(t, 1, svc.creates.Load())
	var row models.VolumeRecord
	require.NoError(t, db.First(&row, id).Error)
	require.EqualValues(t, 1, row.InFlightCreates)
	_, err = admission.BeginDelete(ctx, db, id)
	require.ErrorIs(t, err, admission.ErrBusy)
}

func startVolumeWire(t *testing.T, patches *gomonkey.Patches) *volumeWire {
	t.Helper()
	l := listenVolumeWire(t, patches)
	addr := l.Addr().String()
	writeNamed := func(p *authtest.Pair, revision uint64) {
		p.WriteWith(t, revision, addr, func(_, node *x509.Certificate) {
			node.IPAddresses = nil
			node.DNSNames = []string{"n01.cubelet.invalid"}
		})
		authtest.EditBundle(t, p.MasterDir, func(fields map[string]any) {
			fields["namedNodes"] = fields["nodes"]
			delete(fields, "nodes")
		})
	}
	pin := func(dir string, role managementauth.Role) *managementauth.Store {
		t.Helper()
		require.NoError(t, managementauth.Pin(dir, role, dir+".state"))
		store, err := managementauth.DirectoryFlag(dir).Open(role, nil)
		require.NoError(t, err)
		return store
	}
	pair := authtest.New(t)
	writeNamed(pair, 1)
	oldLeaf := sha256.Sum256(pair.MasterDER)
	master := pin(pair.MasterDir, managementauth.Master)
	node := pin(pair.NodeDir, managementauth.Node)
	server := managementwire.NewServer(node)
	svc := &volumeWireService{node: node}
	cubebox.RegisterCubeboxMgrServer(server, svc)
	listener := &wireListener{Listener: l}
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, grpcconn.InitTLS(ctx, master))
	t.Cleanup(func() { grpcconn.CloseWorkerConn(addr) })
	_, err := cubelet.List(ctx, addr, &cubebox.ListCubeSandboxRequest{})
	require.NoError(t, err)

	// The node has no watcher. Each test publishes this staged revocation at
	// its chosen point, while the Master keeps using the warmed connection.
	next := *pair
	next.MasterDir = t.TempDir()
	writeNamed(&next, 2)
	authtest.EditBundle(t, next.NodeDir, func(fields map[string]any) {
		fields["revokedPeerLeafSHA256"] = []string{fmt.Sprintf("%x", oldLeaf)}
	})
	return &volumeWire{
		listener: listener, ctx: ctx, addr: addr, svc: svc, master: master,
		masterDir: pair.MasterDir, nextMasterDir: next.MasterDir,
	}
}

func (w *volumeWire) revoke(t *testing.T) {
	t.Helper()
	changed, err := w.svc.node.Reload()
	require.NoError(t, err)
	require.True(t, changed)
}

func TestManagementVolumeWireRevocation(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	db, id, c := newGuardedCreateFixture(t, patches)
	read := func(id uint) models.VolumeRecord {
		t.Helper()
		var row models.VolumeRecord
		require.NoError(t, db.First(&row, id).Error)
		return row
	}
	w := startVolumeWire(t, patches)
	ctx, addr, svc := w.ctx, w.addr, w.svc
	// The client still trusts the peer. Cancellation after reservation but
	// before dispatch is local, so it needs no receipt from either node.
	t.Run("cancel-before-send", func(t *testing.T) {
		v := models.VolumeRecord{VolumeID: "cancelled", Name: "cancelled", Driver: "s3"}
		require.NoError(t, db.Create(&v).Error)
		attempt, cancel := context.WithCancel(ctx)
		defer cancel()
		var reserved int64
		req := &cubebox.RunCubeSandboxRequest{RequestID: "cancel-before-send"}
		_, err := createWithDispatchGuard(attempt, addr, req, []string{v.VolumeID}, func() error {
			reserved = read(v.ID).InFlightCreates
			cancel()
			return nil
		})
		require.EqualValues(t, 1, reserved)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, svc.creates.Load())
		require.Zero(t, read(v.ID).InFlightCreates)
	})
	w.revoke(t)
	var reserved int64
	_, err := createWithDispatchGuard(ctx, addr, c.cubeletReq, nil, func() error {
		reserved = read(id).InFlightCreates
		return nil
	})
	require.EqualValues(t, 1, reserved)
	require.Equal(t, codes.Unauthenticated, status.Code(err), "%v", err)
	require.Zero(t, svc.creates.Load())
	require.EqualValues(t, 1, w.listener.accepted.Load())
	pending := read(id).InFlightCreates
	t.Logf("gate denial: status=%v handler_calls=0 in_flight_creates=%d -> %d", err, reserved, pending)

	// A fresh client certificate permits a separate successful attempt.
	require.NoError(t, os.Rename(filepath.Join(w.nextMasterDir, "bundle.json"), filepath.Join(w.masterDir, "bundle.json")))
	_, err = w.master.Reload()
	require.NoError(t, err)
	snapshot, err := w.master.Current()
	require.NoError(t, err)
	require.EqualValues(t, 2, snapshot.Revision())
	c.cubeletReq.RequestID = "retry"
	result, err := createWithVolumeAdmission(ctx, addr, c.cubeletReq, nil)
	require.NoError(t, err)
	require.Equal(t, "sb", result.createdSandboxID)
	require.EqualValues(t, 1, svc.creates.Load())
	require.EqualValues(t, 1, read(id).RefCount)
	refcount.ApplyEvents(ctx, db, []refcount.Event{{VolumeID: "shared", Referenced: 0}})
	row := read(id)
	require.Zero(t, row.RefCount)
	_, deleteErr := admission.BeginDelete(ctx, db, id)
	t.Logf("after retry and detach: refcount=%d in_flight_creates=%d BeginDelete=%v", row.RefCount, row.InFlightCreates, deleteErr)

	// The same wire status from an entered handler must preserve its guard.
	other := models.VolumeRecord{VolumeID: "other", Name: "other", Driver: "s3"}
	require.NoError(t, db.Create(&other).Error)
	_, err = createWithVolumeAdmission(ctx, addr, &cubebox.RunCubeSandboxRequest{RequestID: "handler-rejection"}, []string{"other"})
	require.Equal(t, codes.Unauthenticated, status.Code(err), "%v", err)
	require.EqualValues(t, 2, svc.creates.Load())
	require.EqualValues(t, 1, read(other.ID).InFlightCreates)
	_, err = admission.BeginDelete(ctx, db, other.ID)
	require.ErrorIs(t, err, admission.ErrBusy)
	t.Logf("handler denial: pending=1 BeginDelete=%v", err)

	require.NoError(t, deleteErr)
	require.Zero(t, pending)
	require.Zero(t, row.InFlightCreates)
}

// Observe real status RPCs even when the gate refuses them before the handler.
type probeRecorder struct {
	cubebox.CubeboxMgrClient
	t      *testing.T
	probes []string
}

func (r *probeRecorder) Update(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, opts ...grpc.CallOption) (*cubebox.UpdateCubeSandboxResponse, error) {
	rsp, err := r.CubeboxMgrClient.Update(ctx, req, opts...)
	if req.GetAnnotations()[constants.CubeAnnotationsUpdateAction] == updateActionAttachVolumeStatus {
		require.Equal(r.t, codes.Unauthenticated, status.Code(err))
		require.True(r.t, grpcconn.RejectedBeforeHandler(err))
		r.probes = append(r.probes, req.RequestID)
	}
	return rsp, err
}

func TestManagementHotplugWireRevocation(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	db, sharedID, _ := newGuardedCreateFixture(t, patches)
	other := models.VolumeRecord{VolumeID: "other", Name: "other", Driver: "s3"}
	require.NoError(t, db.Create(&other).Error)
	require.NoError(t, db.Exec("CREATE TABLE guard_history (volume_id TEXT, pending INTEGER)").Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER record_guard AFTER UPDATE OF in_flight_creates ON t_cube_volume
	    BEGIN INSERT INTO guard_history VALUES (NEW.volume_id, NEW.in_flight_creates); END`).Error)
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{Containers: []*types.Container{{Name: "sandbox"}}}, nil
	})
	w := startVolumeWire(t, patches)
	ctx, svc := w.ctx, w.svc
	conn, err := grpcconn.GetWorkerConn(ctx, w.addr)
	require.NoError(t, err)
	defer conn.Close()
	recorder := &probeRecorder{CubeboxMgrClient: cubebox.NewCubeboxMgrClient(conn.Value()), t: t}
	patches.ApplyFunc(cubebox.NewCubeboxMgrClient, func(cc grpc.ClientConnInterface) cubebox.CubeboxMgrClient {
		require.Same(t, conn.Value(), cc)
		return recorder
	})
	attach := func(requestID, volumeID string, id uint) int64 {
		t.Helper()
		ret := attachVolumeOnNode(ctx, &types.AttachVolumeRequest{
			RequestID: requestID, VolumeID: volumeID, SandboxID: "sb", ContainerPath: "/data",
		}, "node", "127.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), ret.RetCode, ret.RetMsg)
		var row models.VolumeRecord
		require.NoError(t, db.First(&row, id).Error)
		require.Zero(t, row.RefCount)
		t.Logf("%s: handler_calls=%d pending=%d ret=%s", requestID, svc.updates.Load(), row.InFlightCreates, ret.RetMsg)
		return row.InFlightCreates
	}
	require.EqualValues(t, 1, attach("entered-then-probe-denied", "shared", sharedID))
	require.True(t, svc.revoked.Load())
	wantProbes := []string{"entered-then-probe-denied"}
	require.Equal(t, wantProbes, recorder.probes)
	shared := attach("denied-same-volume", "shared", sharedID)
	clean := attach("denied-clean-volume", "other", other.ID)
	require.Equal(t, wantProbes, recorder.probes)
	t.Logf("refused status probes=%v", recorder.probes)
	require.EqualValues(t, 1, w.listener.accepted.Load())
	require.EqualValues(t, 1, svc.updates.Load())
	_, err = admission.BeginDelete(ctx, db, sharedID)
	require.ErrorIs(t, err, admission.ErrBusy)
	_, deleteErr := admission.BeginDelete(ctx, db, other.ID)
	var transitions []string
	require.NoError(t, db.Raw("SELECT volume_id || '=' || pending FROM guard_history ORDER BY rowid").Scan(&transitions).Error)
	t.Logf("guard transitions=%v BeginDelete(shared)=%v BeginDelete(other)=%v", transitions, err, deleteErr)
	require.Equal(t, []string{"shared=1", "shared=2", "shared=1", "other=1", "other=0"}, transitions)
	require.EqualValues(t, 1, shared)
	require.Zero(t, clean)
	require.NoError(t, deleteErr)
}

// SQLite triggers inject a failed release or a changed resume marker during settlement.
func TestManagementResumeWireRevocation(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	db, _, _ := newGuardedCreateFixture(t, patches)
	require.NoError(t, db.AutoMigrate(&models.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	defer pausesnap.Init(nil)
	patches.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	w := startVolumeWire(t, patches)
	ctx, svc := w.ctx, w.svc
	w.revoke(t)

	require.NoError(t, db.Exec(`CREATE TRIGGER fail_release BEFORE UPDATE OF in_flight_creates ON t_cube_volume
		WHEN NEW.volume_id='failed' AND NEW.in_flight_creates < OLD.in_flight_creates
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`).Error)
	require.NoError(t, db.Exec(fmt.Sprintf(`CREATE TRIGGER change_marker AFTER UPDATE OF in_flight_creates ON t_cube_volume
		WHEN NEW.volume_id='replaced' AND NEW.in_flight_creates < OLD.in_flight_creates
		BEGIN UPDATE %s SET last_error='next-attempt' WHERE sandbox_id='sb-replaced' AND status='RESUMING'; END`,
		(models.PauseSnapshotRecord{}).TableName())).Error)
	for _, tc := range []struct {
		id, wantStatus string
		wantPending    int64
	}{
		{"normal", pausesnap.StatusReady, 0},
		{"failed", pausesnap.StatusResuming, 1},
		{"replaced", pausesnap.StatusResuming, 0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			v := models.VolumeRecord{VolumeID: tc.id, Name: tc.id, Driver: "s3"}
			require.NoError(t, db.Create(&v).Error)
			sb := "sb-" + tc.id
			rec := models.PauseSnapshotRecord{SandboxID: sb, SnapshotID: "snap-" + tc.id, Status: pausesnap.StatusReady,
				NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs", PluginVolumeIDs: fmt.Sprintf(`["%s"]`, tc.id)}
			require.NoError(t, db.Create(&rec).Error)
			rsp := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{
				SandboxID: sb, RequestID: "resume-" + tc.id, Action: "resume", InstanceType: "cubebox",
			}, "127.0.0.1")
			if tc.id == "failed" {
				require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode, rsp.Ret.RetMsg)
				require.Equal(t, "could not settle plugin volume reservation", rsp.Ret.RetMsg)
			} else {
				require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode, rsp.Ret.RetMsg)
				require.Contains(t, rsp.Ret.RetMsg, "Unauthenticated")
			}
			require.EqualValues(t, 1, w.listener.accepted.Load())
			require.Zero(t, svc.creates.Load())
			post, err := pausesnap.GetBySandbox(ctx, sb)
			require.NoError(t, err)
			var row models.VolumeRecord
			require.NoError(t, db.First(&row, v.ID).Error)
			t.Logf("handler_calls=0 status=%s pending=%d error=%s", post.Status, row.InFlightCreates, rsp.Ret.RetMsg)
			require.Equal(t, tc.wantStatus, post.Status)
			require.Equal(t, tc.wantPending, row.InFlightCreates)
			if tc.id == "replaced" {
				require.Equal(t, "next-attempt", post.LastError)
			}
		})
	}
}
