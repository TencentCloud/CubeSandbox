// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
)

type timeoutBusinessRedis struct {
	fakeRedis
	readErr error
}

func (r *timeoutBusinessRedis) Do(cmd string, args ...interface{}) (interface{}, error) {
	v, err := r.fakeRedis.Do(cmd, args...)
	if cmd == "HGET" && r.readErr != nil {
		return nil, r.readErr
	}
	return v, err
}

func TestRefreshTimeoutReturnsOnlyCommittedDeadline(t *testing.T) {
	const raw = `{"sandbox_id":"sb","policy_id":"p","auto_pause":true,"timeout_seconds":5}`
	for _, tc := range []struct {
		name     string
		raw      any
		readErr  error
		failHSET bool
		wrote    bool
		ok       bool
	}{
		{"success", raw, nil, false, true, true},
		{"write-error", raw, nil, true, true, false},
		{"missing", nil, nil, false, false, false},
		{"read-error", nil, errors.New("read"), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &timeoutBusinessRedis{fakeRedis: fakeRedis{hgetReply: tc.raw, failHSET: tc.failHSET}, readErr: tc.readErr}
			p := &storeTimeoutProvider{store: NewStore(r)}
			end, err := p.RefreshTimeout(context.Background(), "sb", 10)
			calls := r.snapshot()
			require.Equal(t, "HGET", calls[0].cmd)
			if tc.wrote {
				require.Len(t, calls, 2)
				require.Equal(t, "HSET", calls[1].cmd)
			} else {
				require.Len(t, calls, 1)
			}
			if !tc.ok {
				require.Error(t, err)
				require.Zero(t, end)
				return
			}
			require.NoError(t, err)
			var meta SandboxLifecycleMeta
			require.NoError(t, json.Unmarshal(calls[1].args[2].([]byte), &meta))
			require.NotEmpty(t, meta.PolicyID)
			require.NotEqual(t, "p", meta.PolicyID)
			require.True(t, meta.AutoPause)
			require.Equal(t, meta.CreatedAt+10000, end)
			require.Equal(t, end, meta.EndAt)
		})
	}
	end, err := (&storeTimeoutProvider{}).RefreshTimeout(context.Background(), "sb", 10)
	require.Error(t, err)
	require.Zero(t, end)
}

func TestBusinessRedisTimeoutRuntimeHTTP(t *testing.T) {
	addr := os.Getenv("WEBHOOK_TEST_BUSINESS_REDIS_ADDR")
	if addr == "" {
		t.Skip("isolated business lifecycle Redis required; webhook delivery itself is in memory")
	}
	r, bodies := webhooktest.Runtime(t, webhook.TypeUpdated)
	pool := wrapredis.GetRedisConnPoolWrap("timeout-webhook", &config.RedisConf{Nodes: addr, Password: os.Getenv("WEBHOOK_TEST_BUSINESS_REDIS_PASSWORD"), DbNo: 8, MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patch := gomonkey.ApplyFuncReturn(wrapredis.GetRedis, pool)
	t.Cleanup(patch.Reset)
	pausesnap.Init(webhooktest.SnapshotDB(t))
	t.Cleanup(func() { pausesnap.Init(nil) })
	s := NewStore(pool)
	const id = "sb-destroy-authority"
	seconds := 60
	require.NoError(t, s.writePolicy(&SandboxLifecycleMeta{SandboxID: id, TimeoutSeconds: &seconds}))
	t.Cleanup(func() { require.NoError(t, s.deletePolicy(id)) })
	sandbox.SetTimeoutProvider(&storeTimeoutProvider{store: s})
	defer sandbox.SetTimeoutProvider(nil)
	sandbox.SetWebhookPublisher(r.Publisher())
	defer sandbox.SetWebhookPublisher(nil)
	localcache.SetSandboxCache(id, &localcache.SandboxCache{SandboxID: id, HostIP: "127.0.0.1"})
	defer localcache.DeleteSandboxCache(id)
	rsp := sandbox.SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: id, Timeout: 5})
	require.Equal(t, 200, rsp.Ret.RetCode)
	stored, err := s.LoadMeta(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, rsp.EndAt, stored.EndAt)
	select {
	case body := <-bodies:
		var event map[string]any
		require.NoError(t, json.Unmarshal(body, &event))
		require.Equal(t, time.UnixMilli(stored.EndAt).UTC().Format(time.RFC3339), event["event_data"].(map[string]any)["set_timeout"])
	case <-time.After(10 * time.Second):
		t.Fatal("timeout delivery")
	}
}
