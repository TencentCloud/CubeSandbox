// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

type evacuationWebhookRecorder struct {
	published int
}

func (r *evacuationWebhookRecorder) TryPublish(*webhook.CapturedEvent) webhook.PublishResult {
	r.published++
	return webhook.PublishResult{Status: webhook.PublishAccepted}
}

func TestEvacuationFailoverRetainsInstanceAndMetadata(t *testing.T) {
	const sandboxID = "sb-evacuation-failover"
	const targetID, targetIP = "node-a", "10.0.0.1"
	const sourceID, sourceIP = "node-source", "10.0.0.2"

	mr := miniredis.RunT(t)
	wrapper := wrapredis.GetRedisConnPoolWrap("evacuation-failover-test", &config.RedisConf{Nodes: mr.Addr(), MaxRetry: 1})
	t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })
	inlineDestroyLock(patches)
	patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
		if id == targetID {
			return &node.Node{InsID: targetID, IP: targetIP, Healthy: true}, true
		}
		return nil, false
	})

	// Every case represents a possibly live instance and existing pause
	// metadata. Any entry into the ordinary cleanup hooks is a regression.
	patches.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		t.Error("evacuation failover sent an unconditional Destroy RPC")
		return nil, errors.New("unexpected destroy")
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		t.Error("evacuation failover entered pause cleanup")
		return &pausesnap.Record{SandboxID: sandboxID, SnapshotID: "snap"}, nil
	})
	patches.ApplyFunc(runAfterDestroyTaskSuccessHook, func(context.Context, string) error {
		t.Error("evacuation failover entered durable metadata cleanup")
		return nil
	})
	originalPurge := purgeDeletedRouteFn
	t.Cleanup(func() { purgeDeletedRouteFn = originalPurge })
	purgeDeletedRouteFn = func(context.Context, string, string) error {
		t.Error("evacuation failover purged the proxy route")
		return nil
	}
	publisher := &evacuationWebhookRecorder{}
	SetWebhookPublisher(publisher)
	t.Cleanup(func() { SetWebhookPublisher(nil) })
	require.True(t, lifecyclePublisher.Enabled())

	source := sandboxspec.Placement{Found: true, HostID: sourceID, HostIP: sourceIP}
	target := sandboxspec.Placement{Found: true, HostID: targetID, HostIP: targetIP}
	peer := sandboxspec.Placement{Found: true, HostID: "node-peer", HostIP: "10.0.0.3"}
	dbErr := errors.New("transient DB failure")
	for _, tc := range []struct {
		name         string
		placement    sandboxspec.Placement
		placementErr error
		statusHost   string
		statusErr    error
		route        sandboxspec.Placement
		legacyTarget bool
		wantPending  bool
		wantErr      string
	}{
		{name: "source route", placement: source, statusHost: sourceID, route: source, wantPending: true},
		{name: "committed target route", placement: target, statusHost: sourceID, route: target},
		{name: "adopted target by status", placement: source, statusHost: targetID, route: target},
		{name: "committed peer route", placement: peer, statusHost: peer.HostID, route: peer, wantPending: true},
		{name: "uncommitted target may be a newer attempt", placement: source, statusHost: sourceID, route: target, wantPending: true},
		{name: "legacy target matched by IP", placement: target, route: target, legacyTarget: true},
		{name: "legacy placement with only IP", placement: sandboxspec.Placement{Found: true, HostIP: targetIP}, route: target},
		{name: "both records absent", route: target, wantPending: true},
		{name: "placement store not ready", placementErr: sandboxspec.ErrSandboxSpecStoreNotReady, route: target, wantErr: "placement unknown"},
		{name: "status store not ready", placement: source, statusErr: sandboxstatus.ErrNotReady, route: source, wantErr: "status unknown"},
		{name: "placement DB error", placementErr: dbErr, route: target, wantErr: "placement unknown"},
		{name: "status DB error", placement: source, statusErr: dbErr, route: source, wantErr: "status unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := gomonkey.NewPatches()
			t.Cleanup(reads.Reset)
			reads.ApplyFunc(sandboxspec.GetPlacement, func(_ context.Context, id string) (sandboxspec.Placement, error) {
				require.Equal(t, sandboxID, id)
				return tc.placement, tc.placementErr
			})
			reads.ApplyFunc(sandboxstatus.Get, func(_ context.Context, id string) (*models.SandboxStatus, error) {
				require.Equal(t, sandboxID, id)
				switch {
				case tc.statusErr != nil:
					return nil, tc.statusErr
				case tc.statusHost != "":
					return &models.SandboxStatus{HostID: tc.statusHost}, nil
				default:
					return nil, sandboxstatus.ErrNotFound
				}
			})

			key := rediskey.SandboxProxy(sandboxID)
			fields := map[string]string{
				"HostID": tc.route.HostID, "HostIP": tc.route.HostIP, "SandboxIP": "192.168.0.8",
				"8080": "30000", "TrafficAccessToken": "original-token", "AllowPublicTraffic": "false",
			}
			for field, value := range fields {
				mr.HSet(key, field, value)
			}
			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
				SandboxID: sandboxID, HostID: tc.route.HostID, HostIP: tc.route.HostIP,
			})
			cached := localcache.GetSandboxCache(sandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

			job := destroyJob(sandboxID, false)
			job.CreateFailover, job.EvacuationFailover = true, true
			job.RootfsGeneration = "23"
			job.Request.(*cubebox.DestroyCubeSandboxRequest).RequestID = "failed-attempt"
			if tc.legacyTarget {
				job.NodeID = ""
			}
			wantPending := testutil.ToFloat64(evacuationFailoverPendingTotal)
			if tc.wantPending {
				wantPending++
			}
			err := (&DestroySandboxTaskHandler{}).HandleTask(t.Context(), job)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, wantPending, testutil.ToFloat64(evacuationFailoverPendingTotal))
			require.Equal(t, cached, localcache.GetSandboxCache(sandboxID))
			for field, value := range fields {
				require.Equal(t, value, mr.HGet(key, field), "route field %s", field)
			}
			require.Zero(t, publisher.published)
		})
	}
}
