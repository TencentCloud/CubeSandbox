// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/sandboxrestart"
)

func restartTestProbe() *cubebox.LivenessProbe {
	return &cubebox.LivenessProbe{
		ProbeHandler: &cubebox.ProbeHandler{
			HttpGet: &cubebox.HTTPGetAction{Port: 49983},
		},
	}
}

func TestApplyRestartPolicyForwardsRestartFields(t *testing.T) {
	topProbe := restartTestProbe()
	containerProbe := restartTestProbe()
	backoff := &cubebox.RestartBackoffConfig{InitialIntervalSecond: 5, MaxRestarts: 3}

	cases := []struct {
		name               string
		req                *types.CreateCubeSandboxReq
		wantPolicy         string
		wantBackoff        *cubebox.RestartBackoffConfig
		wantTopProbe       bool
		wantContainerProbe bool
	}{
		{
			name: "policy, backoff and top-level probe",
			req: &types.CreateCubeSandboxReq{
				RestartPolicy:  "OnFailure",
				RestartBackoff: backoff,
				LivenessProbe:  topProbe,
				Containers:     []*types.Container{{Name: "ctr-0"}},
			},
			wantPolicy:   sandboxrestart.WireOnFailure,
			wantBackoff:  backoff,
			wantTopProbe: true,
		},
		{
			name: "container probe and on-wire policy",
			req: &types.CreateCubeSandboxReq{
				RestartPolicy: "RESTART_POLICY_ALWAYS",
				Containers:    []*types.Container{{Name: "ctr-0", LivenessProbe: containerProbe}},
			},
			wantPolicy:         sandboxrestart.WireAlways,
			wantContainerProbe: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &cubebox.RunCubeSandboxRequest{
				Containers: []*cubebox.ContainerConfig{{Name: "ctr-0"}},
			}
			if err := applyRestartPolicy(tc.req, out); err != nil {
				t.Fatalf("applyRestartPolicy: %v", err)
			}
			assert.Equal(t, tc.wantPolicy, out.RestartPolicy)
			if tc.wantBackoff == nil {
				assert.Nil(t, out.RestartBackoff)
			} else {
				assert.Same(t, tc.wantBackoff, out.RestartBackoff)
			}
			if tc.wantTopProbe {
				assert.Same(t, topProbe, out.Containers[0].LivenessProbe)
			}
			if tc.wantContainerProbe {
				assert.Same(t, containerProbe, out.Containers[0].LivenessProbe)
			}
		})
	}
}

func TestApplyRestartPolicyNoopWithoutRestartFields(t *testing.T) {
	out := &cubebox.RunCubeSandboxRequest{
		Containers: []*cubebox.ContainerConfig{{Name: "ctr-0"}},
	}
	if err := applyRestartPolicy(&types.CreateCubeSandboxReq{}, out); err != nil {
		t.Fatalf("applyRestartPolicy: %v", err)
	}
	assert.Empty(t, out.RestartPolicy)
	assert.Nil(t, out.RestartBackoff)
	assert.Nil(t, out.Containers[0].LivenessProbe)
}

func TestApplyRestartPolicyRejectsInvalidPolicy(t *testing.T) {
	err := applyRestartPolicy(
		&types.CreateCubeSandboxReq{RestartPolicy: "Sometimes"},
		&cubebox.RunCubeSandboxRequest{},
	)
	if err == nil {
		t.Fatal("expected an invalid policy error")
	}
	assert.Contains(t, err.Error(), "invalid restart policy")
}

func TestApplyRestartPolicyClampsMaxRestarts(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{MaxRestartsCap: 7}}
	})

	cases := []struct {
		name string
		in   int32
		want int32
	}{
		{name: "unlimited is tightened to the cap", in: 0, want: 7},
		{name: "above the cap is tightened", in: 10, want: 7},
		{name: "below the cap is kept", in: 3, want: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &cubebox.RunCubeSandboxRequest{}
			req := &types.CreateCubeSandboxReq{
				RestartPolicy:  "OnFailure",
				RestartBackoff: &cubebox.RestartBackoffConfig{MaxRestarts: tc.in},
			}
			if err := applyRestartPolicy(req, out); err != nil {
				t.Fatalf("applyRestartPolicy: %v", err)
			}
			if out.RestartBackoff == nil {
				t.Fatal("expected restart backoff to be forwarded")
			}
			assert.Equal(t, tc.want, out.RestartBackoff.GetMaxRestarts())
		})
	}
}

func TestCopyTemplateRestartFields(t *testing.T) {
	templateProbe := restartTestProbe()
	templateBackoff := &cubebox.RestartBackoffConfig{MaxRestarts: 2}
	templateReq := &types.CreateCubeSandboxReq{
		RestartPolicy:  "OnFailure",
		RestartBackoff: templateBackoff,
		LivenessProbe:  templateProbe,
	}

	req := &types.CreateCubeSandboxReq{}
	CopyTemplateRestartFields(templateReq, req)
	assert.Equal(t, "OnFailure", req.RestartPolicy)
	assert.Same(t, templateBackoff, req.RestartBackoff)
	assert.Same(t, templateProbe, req.LivenessProbe)

	callerProbe := restartTestProbe()
	callerBackoff := &cubebox.RestartBackoffConfig{MaxRestarts: 9}
	callerReq := &types.CreateCubeSandboxReq{
		RestartPolicy:  "Never",
		RestartBackoff: callerBackoff,
		LivenessProbe:  callerProbe,
	}
	CopyTemplateRestartFields(templateReq, callerReq)
	assert.Equal(t, "Never", callerReq.RestartPolicy)
	assert.Same(t, callerBackoff, callerReq.RestartBackoff)
	assert.Same(t, callerProbe, callerReq.LivenessProbe)

	CopyTemplateRestartFields(nil, req)
	CopyTemplateRestartFields(templateReq, nil)
}

func TestFinalizeRestartFields(t *testing.T) {
	probe := restartTestProbe()
	cases := []struct {
		name            string
		template        *types.CreateCubeSandboxReq
		caller          *types.CreateCubeSandboxReq
		wantErr         string
		wantPolicy      string
		wantProbeCount  int
		inheritCtrProbe bool
	}{
		{
			name:           "omitted policy materializes OnFailure",
			caller:         &types.CreateCubeSandboxReq{},
			wantPolicy:     "OnFailure",
			wantProbeCount: 0,
		},
		{
			name:           "template policy is inherited and normalized",
			template:       &types.CreateCubeSandboxReq{RestartPolicy: "RESTART_POLICY_ALWAYS"},
			caller:         &types.CreateCubeSandboxReq{},
			wantPolicy:     "Always",
			wantProbeCount: 0,
		},
		{
			name:           "caller policy wins over template",
			template:       &types.CreateCubeSandboxReq{RestartPolicy: "Always"},
			caller:         &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure"},
			wantPolicy:     "OnFailure",
			wantProbeCount: 0,
		},
		{
			name:           "caller on-wire policy is stored canonically",
			caller:         &types.CreateCubeSandboxReq{RestartPolicy: "RESTART_POLICY_ON_FAILURE"},
			wantPolicy:     "OnFailure",
			wantProbeCount: 0,
		},
		{
			name:           "invalid caller policy fails fast",
			caller:         &types.CreateCubeSandboxReq{RestartPolicy: "Sometimes"},
			wantErr:        "invalid restart policy",
			wantPolicy:     "Sometimes",
			wantProbeCount: 0,
		},
		{
			name:           "invalid template policy fails fast",
			template:       &types.CreateCubeSandboxReq{RestartPolicy: "Sometimes"},
			caller:         &types.CreateCubeSandboxReq{},
			wantErr:        "invalid restart policy",
			wantPolicy:     "Sometimes",
			wantProbeCount: 0,
		},
		{
			name:           "liveness probe without policy materializes OnFailure",
			caller:         &types.CreateCubeSandboxReq{LivenessProbe: probe},
			wantPolicy:     "OnFailure",
			wantProbeCount: 1,
		},
		{
			name:           "template probe without policy materializes OnFailure",
			template:       &types.CreateCubeSandboxReq{LivenessProbe: probe},
			caller:         &types.CreateCubeSandboxReq{},
			wantPolicy:     "OnFailure",
			wantProbeCount: 1,
		},
		{
			name:    "caller Never with its own probe is rejected",
			caller:  &types.CreateCubeSandboxReq{RestartPolicy: "Never", LivenessProbe: probe},
			wantErr: "liveness_probe requires restart policy",
		},
		{
			name:    "caller Never with a container probe is rejected",
			caller:  &types.CreateCubeSandboxReq{RestartPolicy: "Never", Containers: []*types.Container{{Name: "ctr-0", LivenessProbe: probe}}},
			wantErr: "liveness_probe requires restart policy",
		},
		{
			name:    "on-wire Never with a probe is rejected",
			caller:  &types.CreateCubeSandboxReq{RestartPolicy: "RESTART_POLICY_NEVER", LivenessProbe: probe},
			wantErr: "liveness_probe requires restart policy",
		},
		{
			name:           "caller Never without a probe is accepted",
			caller:         &types.CreateCubeSandboxReq{RestartPolicy: "never"},
			wantPolicy:     "Never",
			wantProbeCount: 0,
		},
		{
			name: "caller Never drops a template probe and backoff",
			template: &types.CreateCubeSandboxReq{
				RestartPolicy:  "OnFailure",
				RestartBackoff: &cubebox.RestartBackoffConfig{MaxRestarts: 2},
				LivenessProbe:  probe,
			},
			caller:         &types.CreateCubeSandboxReq{RestartPolicy: "Never"},
			wantPolicy:     "Never",
			wantProbeCount: 0,
		},
		{
			name: "caller Never drops a template container probe",
			template: &types.CreateCubeSandboxReq{
				RestartPolicy: "OnFailure",
				Containers:    []*types.Container{{Name: "ctr-0", LivenessProbe: probe}},
			},
			caller:          &types.CreateCubeSandboxReq{RestartPolicy: "Never", Containers: []*types.Container{{Name: "ctr-0"}}},
			wantPolicy:      "Never",
			wantProbeCount:  0,
			inheritCtrProbe: true,
		},
		{
			name:           "caller OnFailure accepts a template probe",
			template:       &types.CreateCubeSandboxReq{LivenessProbe: probe},
			caller:         &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure"},
			wantPolicy:     "OnFailure",
			wantProbeCount: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intent := CaptureRestartIntent(tc.caller)
			CopyTemplateRestartFields(tc.template, tc.caller)
			if tc.inheritCtrProbe {
				// applyTemplateToContainer merges container probes after the intent capture.
				for _, c := range tc.caller.Containers {
					if c != nil && c.LivenessProbe == nil {
						c.LivenessProbe = probe
					}
				}
			}
			err := FinalizeRestartFields(tc.caller, intent)
			if tc.wantErr != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.wantPolicy, tc.caller.RestartPolicy)
			if tc.wantPolicy == "Never" {
				assert.Nil(t, tc.caller.RestartBackoff)
			}
			got := 0
			if tc.caller.LivenessProbe != nil {
				got++
			}
			for _, c := range tc.caller.Containers {
				if c != nil && c.LivenessProbe != nil {
					got++
				}
			}
			assert.Equal(t, tc.wantProbeCount, got)
		})
	}
}

func TestFinalizeRestartFieldsDefaultOverride(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{DefaultRestartPolicy: "Never"}}
	})

	req := &types.CreateCubeSandboxReq{RestartBackoff: &cubebox.RestartBackoffConfig{MaxRestarts: 2}}
	assert.NoError(t, FinalizeRestartFields(req, CaptureRestartIntent(req)))
	assert.Equal(t, "Never", req.RestartPolicy)
	assert.Nil(t, req.RestartBackoff)

	probeOnly := &types.CreateCubeSandboxReq{LivenessProbe: restartTestProbe()}
	err := FinalizeRestartFields(probeOnly, CaptureRestartIntent(probeOnly))
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "liveness_probe requires restart policy")
}

func TestForceRestartNever(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		RestartPolicy:  "OnFailure",
		RestartBackoff: &cubebox.RestartBackoffConfig{MaxRestarts: 2},
		LivenessProbe:  restartTestProbe(),
		Containers:     []*types.Container{{Name: "ctr-0", LivenessProbe: restartTestProbe()}},
	}
	ForceRestartNever(req)
	assert.Equal(t, "Never", req.RestartPolicy)
	assert.Nil(t, req.RestartBackoff)
	assert.Nil(t, req.LivenessProbe)
	assert.Nil(t, req.Containers[0].LivenessProbe)
}
