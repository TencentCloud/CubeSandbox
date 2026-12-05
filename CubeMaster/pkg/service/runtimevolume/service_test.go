// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtimevolume

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

func TestRuntimeVolumeExecutionID(t *testing.T) {
	const sandboxID = "aabbccddeeff00112233445566778899"
	for _, tc := range []struct {
		name   string
		change func(*cubebox.CubeSandbox) []*cubebox.CubeSandbox
		nilRsp bool
		want   error
	}{
		{name: "typed identity"},
		{name: "primary container has a distinct ID", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Containers[0].Id = "primary-container"
			return []*cubebox.CubeSandbox{item}
		}},
		{name: "nil response", nilRsp: true, want: ErrNodeUnavailable},
		{name: "not found", change: func(*cubebox.CubeSandbox) []*cubebox.CubeSandbox { return nil }, want: sandboxid.ErrNotFound},
		{name: "nil item", change: func(*cubebox.CubeSandbox) []*cubebox.CubeSandbox { return []*cubebox.CubeSandbox{nil} }, want: ErrNodeUnavailable},
		{name: "different sandbox", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Id = "other"
			return []*cubebox.CubeSandbox{item}
		}, want: ErrNodeUnavailable},
		{name: "multiple sandboxes", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox { return []*cubebox.CubeSandbox{item, item} }, want: ErrNodeUnavailable},
		{name: "missing container", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Containers = nil
			return []*cubebox.CubeSandbox{item}
		}, want: ErrAttachUnsupported},
		{name: "nil container", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Containers = []*cubebox.Container{nil}
			return []*cubebox.CubeSandbox{item}
		}, want: ErrAttachUnsupported},
		{name: "empty container ID", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Containers[0].Id = ""
			return []*cubebox.CubeSandbox{item}
		}, want: ErrAttachUnsupported},
		{name: "multiple containers", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Containers = append(item.Containers, item.Containers[0])
			return []*cubebox.CubeSandbox{item}
		}, want: ErrAttachUnsupported},
		{name: "not running", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.Containers[0].State = cubebox.ContainerState_CONTAINER_PAUSED
			return []*cubebox.CubeSandbox{item}
		}, want: ErrAttachUnsupported},
		{name: "older node without typed identity", change: func(item *cubebox.CubeSandbox) []*cubebox.CubeSandbox {
			item.ExecutionId = ""
			item.PrivateCubeboxStorageData = []byte(`{"Status":{"StartedAt":123456789,"Pid":42}}`)
			return []*cubebox.CubeSandbox{item}
		}, want: ErrAttachUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := &cubebox.CubeSandbox{Id: sandboxID, ExecutionId: "123456789:42",
				Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}}}
			rsp := &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{item}}
			if tc.change != nil {
				rsp.Items = tc.change(item)
			}
			if tc.nilRsp {
				rsp = nil
			}
			got, err := runtimeVolumeExecutionID(sandboxID, rsp)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Empty(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, "123456789:42", got)
			}
		})
	}
}

func TestResolveRuntimeVolumeExecutionUsesAuthoritativeRoute(t *testing.T) {
	const sandboxID = "aabbccddeeff00112233445566778899"
	const staleIP, currentIP = "192.0.2.10", "192.0.2.20"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, Healthy: true}, true
	})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	var proxyReads atomic.Int32
	patches.ApplyFunc(localcache.RouteReadAllowed, func() bool { return true })
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(_ context.Context, id string) (*basetypes.SandboxProxyMap, bool) {
		require.Equal(t, sandboxID, id)
		proxyReads.Add(1)
		return &basetypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: currentIP}, true
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	var listCalls atomic.Int32
	cubebox.RegisterCubeboxMgrServer(server, runtimeVolumeServiceNode{
		list: func(_ context.Context, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			listCalls.Add(1)
			require.Equal(t, sandboxID, req.GetId())
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id: sandboxID, ExecutionId: "123456789:42",
				Containers: []*cubebox.Container{{Id: "primary-container", State: cubebox.ContainerState_CONTAINER_RUNNING}},
			}}}, nil
		},
	})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	var selectedIP string
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string {
		selectedIP = ip
		return listener.Addr().String()
	})
	patches.ApplyFunc(grpcconn.GetWorkerConn, func(context.Context, string) (grpcpool.Conn, error) {
		return runtimeVolumeServiceConn{conn}, nil
	})

	for _, cacheState := range []string{"fresh", "expired"} {
		t.Run(cacheState, func(t *testing.T) {
			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: staleIP})
			if cacheState == "expired" {
				localcache.ExpireSandboxCache(sandboxID)
				require.Nil(t, localcache.GetFreshSandboxCache(sandboxID))
			} else {
				require.NotNil(t, localcache.GetFreshSandboxCache(sandboxID))
			}
			proxyReads.Store(0)
			listCalls.Store(0)
			hostIP, executionID, err := resolveRuntimeVolumeExecution(t.Context(), sandboxID)
			require.NoError(t, err)
			require.Equal(t, currentIP, hostIP, "attach must use the current proxy route, even while the cached node is healthy")
			require.Equal(t, currentIP, selectedIP)
			require.Equal(t, "123456789:42", executionID)
			require.EqualValues(t, 1, proxyReads.Load())
			require.EqualValues(t, 1, listCalls.Load())
			require.Equal(t, currentIP, localcache.GetFreshSandboxCache(sandboxID).HostIP)
		})
	}
}

func TestAttachRejectsInvalidInputBeforeIO(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(dao.Default, func() *gorm.DB {
		t.Fatal("invalid input must not access the database")
		return nil
	})
	patches.ApplyFunc(localcache.GetSandboxCache, func(string) *localcache.SandboxCache {
		t.Fatal("invalid input must not locate a node")
		return nil
	})
	for _, change := range []func(*AttachRequest){
		func(req *AttachRequest) { req.SandboxID = "" },
		func(req *AttachRequest) { req.SandboxID = "aabbccdd" },
		func(req *AttachRequest) { req.SandboxID = " " + req.SandboxID },
		func(req *AttachRequest) { req.RequestID = "" },
		func(req *AttachRequest) { req.RequestID = strings.Repeat("r", 257) },
		func(req *AttachRequest) { req.VolumeID = "" },
		func(req *AttachRequest) { req.VolumeID = "volume\x00other" },
		func(req *AttachRequest) { req.ContainerPath = "data" },
		func(req *AttachRequest) { req.ContainerPath = "/" },
		func(req *AttachRequest) { req.ContainerPath = "/data/../other" },
	} {
		req := AttachRequest{SandboxID: "aabbccddeeff00112233445566778899", RequestID: "request", VolumeID: "volume", ContainerPath: "/data"}
		change(&req)
		require.ErrorIs(t, Attach(t.Context(), req), sandbox.ErrRuntimeAttachInvalidRequest)
	}
}

type runtimeVolumeServiceNode struct {
	cubebox.UnimplementedCubeboxMgrServer
	list   func(context.Context, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error)
	update func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error)
}

func (s runtimeVolumeServiceNode) List(ctx context.Context, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	return s.list(ctx, req)
}

func (s runtimeVolumeServiceNode) Update(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
	return s.update(ctx, req)
}

type runtimeVolumeServiceConn struct{ conn *grpc.ClientConn }

func (c runtimeVolumeServiceConn) Value() *grpc.ClientConn { return c.conn }
func (c runtimeVolumeServiceConn) Close() error            { return nil }

// Exercise the business service through local gRPC and SQL; the node double
// does not prepare storage or publish guest mounts.
func TestAttachServiceResolvesAndSettles(t *testing.T) {
	for _, tc := range []struct {
		name                                                                                                                  string
		published, shared, mismatch, loseReply, connectFails, notStarted, contradictory, activeJob, failSpecWrite, deleteSpec bool
	}{
		{name: "published and replayed", published: true},
		{name: "shared holder has no extra node reference", published: true, shared: true},
		{name: "different execution remains pending", mismatch: true},
		{name: "lost reply remains pending", loseReply: true},
		{name: "connection fails before dispatch", connectFails: true},
		{name: "verified rejection and replay", notStarted: true},
		{name: "rejection preserves another holder", notStarted: true, shared: true},
		{name: "rejection with references remains pending", notStarted: true, contradictory: true},
		{name: "active snapshot rejected before dispatch", activeJob: true},
		{name: "mount write rolls back reference settlement", failSpecWrite: true},
		{name: "deleted spec rejects a late publication", deleteSpec: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "service.db")), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}, &models.VolumeRecord{}, &models.PauseSnapshotRecord{}, &models.RuntimeVolumeAttach{}, &models.TemplateImageJob{}))
			require.NoError(t, db.Exec("CREATE UNIQUE INDEX idx_sandbox_spec_id ON t_cube_sandbox_spec(sandbox_id)").Error)
			require.NoError(t, sandboxspec.Init(db))
			pausesnap.Init(db)
			t.Cleanup(func() { pausesnap.Init(nil) })
			binding, source, _ := attachFixture()
			binding.SandboxID = "aabbccddeeff00112233445566778899"
			if tc.shared {
				source.RefCount = 1
			}
			require.NoError(t, db.Create(&source).Error)
			require.NoError(t, sandboxspec.Put(t.Context(), binding.SandboxID, &sandboxtypes.CreateCubeSandboxReq{
				Containers: []*sandboxtypes.Container{{}},
			}, sandboxspec.PutOptions{}))
			var priorMounts []sandboxspec.RuntimeVolumeMount
			if tc.failSpecWrite || tc.deleteSpec {
				priorMounts = []sandboxspec.RuntimeVolumeMount{{VolumeID: "prior", VolumeRecordID: 99, ContainerPath: "/prior", Readonly: true}}
				payload, err := json.Marshal(priorMounts)
				require.NoError(t, err)
				require.NoError(t, db.Model(&models.SandboxSpec{}).Where("sandbox_id = ?", binding.SandboxID).UpdateColumn("runtime_volume_mounts", string(payload)).Error)
			}
			var originalSpec models.SandboxSpec
			require.NoError(t, db.Where("sandbox_id = ?", binding.SandboxID).Take(&originalSpec).Error)
			if tc.failSpecWrite {
				require.NoError(t, db.Exec(`CREATE TRIGGER reject_attach_mount BEFORE UPDATE OF runtime_volume_mounts ON t_cube_sandbox_spec
     BEGIN SELECT CASE WHEN (SELECT refcount = 1 AND in_flight_creates = 0 FROM t_cube_volume WHERE volume_id = 'volume')
      THEN RAISE(ABORT, 'mount rejected after reference settlement') ELSE RAISE(ABORT, 'unexpected reference settlement order') END; END`).Error)
			}
			if tc.activeJob {
				require.NoError(t, db.Create(&models.TemplateImageJob{SandboxID: binding.SandboxID,
					Operation: templatecenter.JobOperationSnapshotCreate, Status: templatecenter.JobStatusRunning}).Error)
			}
			redisServer := miniredis.RunT(t)
			redisServer.HSet(rediskey.SandboxProxy(binding.SandboxID), "HostIP", "127.0.0.1")
			redis := wrapredis.GetRedisConnPoolWrap("test-runtime-volume-service", &config.RedisConf{Nodes: redisServer.Addr(), MaxActive: 4, MaxIdle: 2, MaxRetry: 1})
			t.Cleanup(func() { require.NoError(t, redis.RedisConnPool.Close()) })
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(dao.Default, func() *gorm.DB { return db })
			patches.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return redis })
			t.Cleanup(patches.Reset)
			localcache.SetSandboxCache(binding.SandboxID, &localcache.SandboxCache{SandboxID: binding.SandboxID, HostIP: "127.0.0.1"})
			t.Cleanup(func() { localcache.DeleteSandboxCache(binding.SandboxID) })
			nodeAvailable := true
			var nodeLookups, listCalls, updateCalls, connectionAttempts atomic.Int32
			patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
				nodeLookups.Add(1)
				return &node.Node{IP: ip, Healthy: nodeAvailable}, true
			})
			var executionID atomic.Value
			executionID.Store(binding.ExecutionID)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer()
			cubebox.RegisterCubeboxMgrServer(server, runtimeVolumeServiceNode{
				list: func(_ context.Context, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
					listCalls.Add(1)
					if req.GetId() != binding.SandboxID || req.GetOption().GetPrivateWithCubeboxStore() {
						return nil, status.Error(codes.InvalidArgument, "expected an exact typed status query")
					}
					return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{Id: binding.SandboxID, ExecutionId: executionID.Load().(string),
						Containers: []*cubebox.Container{{Id: "primary-container", State: cubebox.ContainerState_CONTAINER_RUNNING}}}}}, nil
				},
				update: func(_ context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
					updateCalls.Add(1)
					var input cubebox.RuntimeVolumeAttachRequest
					if err := json.Unmarshal([]byte(req.GetAnnotations()[cubebox.AnnotationRuntimeVolumeAttach]), &input); err != nil ||
						input.Driver != source.Driver || input.PrivateData != source.PrivateData ||
						input.Binding.SandboxID != binding.SandboxID || input.Binding.RequestID != req.GetRequestID() ||
						input.Binding.ExecutionID != binding.ExecutionID || input.Binding.VolumeID != binding.VolumeID ||
						input.Binding.VolumeRecordID != uint64(source.ID) || input.Binding.ContainerPath != binding.ContainerPath ||
						input.Binding.Readonly != binding.Readonly || req.GetSandboxID() != binding.SandboxID {
						return nil, status.Error(codes.InvalidArgument, "invalid resolved attach binding")
					}
					if tc.loseReply {
						return nil, status.Error(codes.Unavailable, "reply lost after publication")
					}
					if tc.deleteSpec {
						if err := db.Where("sandbox_id = ?", binding.SandboxID).Delete(&models.SandboxSpec{}).Error; err != nil {
							return nil, err
						}
					}
					result := cubebox.RuntimeVolumeAttachResult{Binding: input.Binding, Outcome: "published"}
					if tc.notStarted && req.GetRequestID() == binding.RequestID {
						result.Outcome = "not_started"
					}
					if tc.mismatch {
						result.Binding.ExecutionID = "other"
					}
					rsp := attachResponse(t, result)
					rsp.RequestID = req.GetRequestID()
					if tc.shared {
						delete(rsp.ExtInfo, refcount.ExtInfoKey)
					}
					if result.Outcome == "not_started" {
						rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
						if !tc.contradictory {
							delete(rsp.ExtInfo, refcount.ExtInfoKey)
						}
					}
					return rsp, nil
				},
			})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(string) string { return listener.Addr().String() })
			patches.ApplyFunc(grpcconn.GetWorkerConn, func(context.Context, string) (grpcpool.Conn, error) {
				if connectionAttempts.Add(1) == 2 && tc.connectFails {
					return nil, errors.New("node connection unavailable")
				}
				return runtimeVolumeServiceConn{conn}, nil
			})
			input := AttachRequest{SandboxID: strings.ToUpper(binding.SandboxID), RequestID: binding.RequestID,
				VolumeID: binding.VolumeID, ContainerPath: binding.ContainerPath, Readonly: binding.Readonly}
			err = Attach(t.Context(), input)
			nodeLookupsAfterAttach := nodeLookups.Load()
			rejected := tc.connectFails || (tc.notStarted && !tc.contradictory)
			pending := !tc.published && !rejected && !tc.activeJob
			switch {
			case tc.published:
				require.NoError(t, err)
			case tc.activeJob:
				require.ErrorIs(t, err, templatecenter.ErrTemplateAttemptInProgress)
			case rejected:
				require.ErrorIs(t, err, sandbox.ErrRuntimeAttachRejected)
			default:
				require.ErrorIs(t, err, sandbox.ErrRuntimeAttachUnresolved)
			}
			if tc.failSpecWrite {
				require.ErrorContains(t, err, "mount rejected after reference settlement")
			}
			if !tc.activeJob {
				executionID.Store("987654321:99")
				nodeAvailable = false
				attempts := connectionAttempts.Load()
				var replayOutcome error
				if rejected {
					replayOutcome = sandbox.ErrRuntimeAttachRejected
				} else if pending {
					replayOutcome = sandbox.ErrRuntimeAttachUnresolved
				}
				require.ErrorIs(t, Attach(t.Context(), input), replayOutcome, "durable replay must retain the original result without node IO")
				require.Equal(t, attempts, connectionAttempts.Load())
				for _, change := range []func(*AttachRequest){
					func(req *AttachRequest) { req.VolumeID = "other-volume" },
					func(req *AttachRequest) { req.ContainerPath = "/other" },
					func(req *AttachRequest) { req.Readonly = !req.Readonly },
				} {
					changed := input
					change(&changed)
					require.ErrorIs(t, Attach(t.Context(), changed), sandbox.ErrRuntimeAttachConflict)
				}
			}
			require.NoError(t, db.Take(&source, source.ID).Error)
			var wantRefs int64
			if tc.published || tc.shared {
				wantRefs = 1
			}
			require.Equal(t, wantRefs, source.RefCount)
			if pending {
				require.EqualValues(t, 1, source.InFlightCreates)
			} else {
				require.Zero(t, source.InFlightCreates)
			}
			if !tc.deleteSpec {
				pendingErr := sandboxspec.EnsureNoPendingRuntimeAttach(t.Context(), binding.SandboxID)
				if pending {
					require.ErrorIs(t, pendingErr, sandboxspec.ErrRuntimeAttachPending)
				} else {
					require.NoError(t, pendingErr)
				}
			}
			var record models.RuntimeVolumeAttach
			recordErr := db.Where("request_key = ?", models.RuntimeVolumeAttachKey(binding.SandboxID, binding.RequestID)).Take(&record).Error
			if tc.activeJob {
				require.ErrorIs(t, recordErr, gorm.ErrRecordNotFound)
			} else {
				require.NoError(t, recordErr)
				wantOutcome := models.RuntimeAttachPending
				if tc.published {
					wantOutcome = models.RuntimeAttachPublished
				} else if rejected {
					wantOutcome = models.RuntimeAttachNotStarted
				}
				require.Equal(t, wantOutcome, record.Outcome)
				require.Equal(t, binding.ExecutionID, record.ExecutionID)
				require.Equal(t, originalSpec.ID, record.SpecRowID)
			}
			var finalSpec models.SandboxSpec
			require.NoError(t, db.Unscoped().Take(&finalSpec, originalSpec.ID).Error)
			require.Equal(t, originalSpec.RequestJSON, finalSpec.RequestJSON)
			if tc.deleteSpec {
				require.True(t, finalSpec.DeletedAt.Valid)
				require.Equal(t, originalSpec.RuntimeVolumeMounts, finalSpec.RuntimeVolumeMounts)
			} else {
				stored, err := sandboxspec.GetWithRuntimeVolumeMounts(t.Context(), binding.SandboxID)
				require.NoError(t, err)
				if tc.published {
					require.Equal(t, []sandboxspec.RuntimeVolumeMount{{VolumeID: binding.VolumeID, VolumeRecordID: source.ID, ContainerPath: binding.ContainerPath, Readonly: binding.Readonly}}, stored.Mounts)
				} else {
					require.Equal(t, priorMounts, stored.Mounts)
				}
			}
			require.Equal(t, nodeLookupsAfterAttach, nodeLookups.Load(), "replay must not locate a node")
			require.EqualValues(t, 1, listCalls.Load())
			wantUpdates := int32(1)
			if tc.activeJob || tc.connectFails {
				wantUpdates = 0
			}
			require.Equal(t, wantUpdates, updateCalls.Load())
			wantConnections := int32(2)
			if tc.activeJob {
				wantConnections = 1
			}
			require.Equal(t, wantConnections, connectionAttempts.Load())
			if rejected {
				nodeAvailable = true
				executionID.Store(binding.ExecutionID)
				input.RequestID = "request-next"
				require.NoError(t, Attach(t.Context(), input), "a new request can attach after a confirmed rejection")
				require.NoError(t, db.Take(&source, source.ID).Error)
				require.Zero(t, source.InFlightCreates)
				require.EqualValues(t, 1, source.RefCount)
				require.NoError(t, sandboxspec.EnsureNoPendingRuntimeAttach(t.Context(), binding.SandboxID))
				stored, err := sandboxspec.GetWithRuntimeVolumeMounts(t.Context(), binding.SandboxID)
				require.NoError(t, err)
				require.Len(t, stored.Mounts, 1)
				require.Equal(t, wantUpdates+1, updateCalls.Load())
			}
		})
	}
}
