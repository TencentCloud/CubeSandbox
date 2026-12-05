// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestConnectResumeOpensWindowWithoutShorteningPolicy(t *testing.T) {
	const id = "sb-connect-resume"
	for _, tc := range []struct {
		name       string
		stored     int
		requested  *int
		minimum    bool
		wantWindow int
	}{
		{"shorter connect keeps old window", 600, types.TimeoutPtr(30), true, 600},
		{"longer connect extends", 30, types.TimeoutPtr(600), true, 600},
		{"finite connect cannot replace never", -1, types.TimeoutPtr(30), true, -1},
		{"connect can request never", 600, types.TimeoutPtr(-1), true, -1},
		{"explicit resume can shorten", 600, types.TimeoutPtr(30), false, 30},
		{"explicit resume can replace never", -1, types.TimeoutPtr(30), false, 30},
		{"nil uses stored window", 60, nil, false, 60},
		{"zero uses stored window", 60, types.TimeoutPtr(0), false, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockTimeoutProvider{returnDeadlines: map[string]DeadlineInfo{
				id: {Found: true, TimeoutSeconds: &tc.stored},
			}}
			SetTimeoutProvider(p)
			t.Cleanup(func() { SetTimeoutProvider(nil) })
			req := &types.UpdateRequest{SandboxID: id, Action: "resume", Timeout: tc.requested, MinimumRemaining: tc.minimum}
			if err := rebaseResumePolicy(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if !p.called || p.lastSandboxID != id || p.lastTimeoutSeconds != tc.wantWindow {
				t.Fatalf("refresh=%t, window=%d; want a fresh %d-second window", p.called, p.lastTimeoutSeconds, tc.wantWindow)
			}
		})
	}
}

func TestResumeRebaseRejectsUnavailablePolicy(t *testing.T) {
	for _, p := range []TimeoutProvider{nil, &mockTimeoutProvider{}, &mockTimeoutProvider{returnErr: errors.New("store unavailable")}} {
		SetTimeoutProvider(p)
		if err := rebaseResumePolicy(context.Background(), &types.UpdateRequest{SandboxID: "s", Action: "resume"}); err == nil {
			t.Error("an unconfirmed policy must not open a new idle window")
		}
	}
	t.Cleanup(func() { SetTimeoutProvider(nil) })
}

func TestUpdateResumeRejectsTimeoutBelowNever(t *testing.T) {
	ctx := context.Background()
	invalid := -2

	t.Run("rejects before sandbox id resolution", func(t *testing.T) {
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:    "req-resume-invalid-timeout-and-id",
			SandboxID:    " ",
			InstanceType: "cubebox",
			Action:       "resume",
			Timeout:      &invalid,
		})
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout validation should take precedence, got ret=%+v", rsp.Ret)
		}
	})

	t.Run("rejects timeout below never-timeout sentinel", func(t *testing.T) {
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:    "req-resume-timeout-minus-two",
			SandboxID:    "sb-resume-timeout-minus-two",
			InstanceType: "cubebox",
			Action:       "resume",
			Timeout:      &invalid,
		})
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout=-2 should be rejected as params error, got ret=%+v", rsp.Ret)
		}
	})

	t.Run("never-timeout is not rejected by validation", func(t *testing.T) {
		never := types.NeverTimeout
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:    "req-resume-never-with-blank-id",
			SandboxID:    " ",
			InstanceType: "cubebox",
			Action:       "resume",
			Timeout:      &never,
		})
		if rsp.Ret.RetMsg == "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout=-1 must not fail timeout validation, got ret=%+v", rsp.Ret)
		}
	})
}

func stubResumeUpdate(t *testing.T, resumeRsp *types.Res) {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, sandboxID string, opts sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(resumeFromPauseSnapshot, func(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
		return resumeRsp
	})
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
}
