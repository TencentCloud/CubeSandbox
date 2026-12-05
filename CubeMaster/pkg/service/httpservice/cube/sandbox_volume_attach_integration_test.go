// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeletcodes "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

type runtimeAttachHTTPNode struct {
	cubebox.UnimplementedCubeboxMgrServer
	list   func(context.Context, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error)
	update func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error)
}

func (n runtimeAttachHTTPNode) List(ctx context.Context, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	return n.list(ctx, req)
}

func (n runtimeAttachHTTPNode) Update(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
	return n.update(ctx, req)
}

type runtimeAttachHTTPConn struct{ conn *grpc.ClientConn }

func (c runtimeAttachHTTPConn) Value() *grpc.ClientConn { return c.conn }
func (c runtimeAttachHTTPConn) Close() error            { return nil }

// Exercise the actual HTTP handler and Attach service through SQL settlement.
// The local gRPC node double does not prepare storage or mount a guest volume.
func TestRuntimeAttachHTTPResolvesDispatchesAndSettles(t *testing.T) {
	const sandboxID = "aabbccddeeff00112233445566778899"
	const executionID = "123456789:42"
	for _, tc := range []struct {
		name, outcome string
		loseReply     bool
		code          errorcode.ErrorCode
		refs, pending int64
	}{
		{name: "published", outcome: models.RuntimeAttachPublished, code: errorcode.ErrorCode_Success, refs: 1},
		{name: "not started", outcome: models.RuntimeAttachNotStarted, code: errorcode.ErrorCode_Conflict},
		{name: "lost reply", outcome: models.RuntimeAttachPending, loseReply: true, code: errorcode.ErrorCode_Conflict, pending: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "http-attach.db")), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}, &models.VolumeRecord{}, &models.PauseSnapshotRecord{}, &models.RuntimeVolumeAttach{}, &models.TemplateImageJob{}))
			require.NoError(t, db.Exec("CREATE UNIQUE INDEX idx_sandbox_spec_id ON t_cube_sandbox_spec(sandbox_id)").Error)
			require.NoError(t, sandboxspec.Init(db))
			pausesnap.Init(db)
			t.Cleanup(func() { pausesnap.Init(nil) })
			source := models.VolumeRecord{VolumeID: "volume", Driver: "test-driver", PrivateData: "private-source"}
			require.NoError(t, db.Create(&source).Error)
			require.NoError(t, sandboxspec.Put(t.Context(), sandboxID, &types.CreateCubeSandboxReq{
				Containers: []*types.Container{{}},
			}, sandboxspec.PutOptions{}))
			redisServer := miniredis.RunT(t)
			redisServer.HSet(rediskey.SandboxProxy(sandboxID), "HostIP", "127.0.0.1")
			redis := wrapredis.GetRedisConnPoolWrap("test-runtime-attach-http", &config.RedisConf{Nodes: redisServer.Addr(), MaxActive: 4, MaxIdle: 2, MaxRetry: 1})
			t.Cleanup(func() { require.NoError(t, redis.RedisConnPool.Close()) })
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(dao.Default, func() *gorm.DB { return db })
			patches.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return redis })
			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "127.0.0.1"})
			t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
			patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
				require.Equal(t, "127.0.0.1", ip)
				return &node.Node{IP: ip, Healthy: true}, true
			})
			var listCalls, updateCalls, acceptedUpdates atomic.Int32
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer()
			cubebox.RegisterCubeboxMgrServer(server, runtimeAttachHTTPNode{
				list: func(_ context.Context, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
					listCalls.Add(1)
					if req.GetId() != sandboxID || req.GetOption().GetPrivateWithCubeboxStore() {
						return nil, status.Error(codes.InvalidArgument, "expected typed execution query")
					}
					return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{Id: sandboxID, ExecutionId: executionID,
						Containers: []*cubebox.Container{{Id: "primary-container", State: cubebox.ContainerState_CONTAINER_RUNNING}}}}}, nil
				},
				update: func(_ context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
					updateCalls.Add(1)
					var input cubebox.RuntimeVolumeAttachRequest
					if err := json.Unmarshal([]byte(req.GetAnnotations()[cubebox.AnnotationRuntimeVolumeAttach]), &input); err != nil ||
						input.Binding != (cubebox.RuntimeVolumeAttachBinding{SandboxID: sandboxID, RequestID: "attach-http", ExecutionID: executionID,
							VolumeID: source.VolumeID, VolumeRecordID: uint64(source.ID), ContainerPath: "/data", Readonly: true}) ||
						input.Driver != source.Driver || input.PrivateData != source.PrivateData || req.GetRequestID() != "attach-http" || req.GetSandboxID() != sandboxID ||
						req.GetAnnotations()[constants.CubeAnnotationsUpdateAction] != cubebox.RuntimeVolumeAttachAction {
						return nil, status.Error(codes.InvalidArgument, "invalid resolved binding or source")
					}
					var reserved models.VolumeRecord
					if err := db.Take(&reserved, source.ID).Error; err != nil || reserved.InFlightCreates != 1 || reserved.RefCount != 0 {
						return nil, status.Error(codes.FailedPrecondition, "volume was not reserved before dispatch")
					}
					acceptedUpdates.Add(1)
					if tc.loseReply {
						return nil, status.Error(codes.DeadlineExceeded, "simulated lost reply")
					}
					result, err := json.Marshal(cubebox.RuntimeVolumeAttachResult{Binding: input.Binding, Outcome: tc.outcome})
					if err != nil {
						return nil, status.Error(codes.Internal, "cannot encode attach result")
					}
					response := &cubebox.UpdateCubeSandboxResponse{RequestID: req.GetRequestID(),
						Ret:     &cubeletcodes.Ret{RetCode: cubeletcodes.ErrorCode_Conflict},
						ExtInfo: map[string][]byte{cubebox.ExtRuntimeVolumeAttachResult: result},
					}
					if tc.outcome == models.RuntimeAttachPublished {
						response.Ret.RetCode = cubeletcodes.ErrorCode_Success
						response.ExtInfo[refcount.ExtInfoKey] = []byte(`[{"volume_id":"volume","referenced":1}]`)
					}
					return response, nil
				},
			})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			patches.ApplyFunc(grpcconn.GetWorkerConn, func(_ context.Context, endpoint string) (grpcpool.Conn, error) {
				require.Equal(t, cubelet.GetCubeletAddr("127.0.0.1"), endpoint)
				return runtimeAttachHTTPConn{conn}, nil
			})
			const body = `{"requestID":"attach-http","sandbox_id":"AABBCCDDEEFF00112233445566778899","volume_id":"volume","container_path":"/data","readonly":true,"host_ip":"caller-node","execution_id":"caller-vm","private_data":"caller-secret"}`
			for attempt := 0; attempt < 2; attempt++ {
				response := invokeRuntimeAttachHandler(t, body, &CubeLog.RequestTrace{})
				require.Equal(t, "attach-http", response.RequestID)
				require.Equal(t, int(tc.code), response.Ret.RetCode, "attempt %d", attempt)
			}
			require.EqualValues(t, 1, listCalls.Load(), "replay must use the saved binding")
			require.EqualValues(t, 1, updateCalls.Load(), "replay must not dispatch again")
			require.EqualValues(t, 1, acceptedUpdates.Load(), "the node must validate the binding and reservation before simulating an outcome")
			var record models.RuntimeVolumeAttach
			require.NoError(t, db.Where("request_key = ?", models.RuntimeVolumeAttachKey(sandboxID, "attach-http")).Take(&record).Error)
			require.Equal(t, tc.outcome, record.Outcome)
			require.Equal(t, executionID, record.ExecutionID)
			require.Equal(t, source.ID, record.VolumeRecordID)
			require.NoError(t, db.Take(&source, source.ID).Error)
			require.Equal(t, tc.refs, source.RefCount)
			require.Equal(t, tc.pending, source.InFlightCreates)
			stored, err := sandboxspec.GetWithRuntimeVolumeMounts(t.Context(), sandboxID)
			require.NoError(t, err)
			if tc.outcome == models.RuntimeAttachPublished {
				require.Equal(t, []sandboxspec.RuntimeVolumeMount{{VolumeID: "volume", VolumeRecordID: source.ID, ContainerPath: "/data", Readonly: true}}, stored.Mounts)
			} else {
				require.Empty(t, stored.Mounts)
			}
			if tc.pending != 0 {
				require.ErrorIs(t, sandboxspec.EnsureNoPendingRuntimeAttach(t.Context(), sandboxID), sandboxspec.ErrRuntimeAttachPending)
			} else {
				require.NoError(t, sandboxspec.EnsureNoPendingRuntimeAttach(t.Context(), sandboxID))
			}
		})
	}
}
