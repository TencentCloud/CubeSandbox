// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	api "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/protobuf/proto"
)

func TestCredentialLogRedaction(t *testing.T) {
	cfg := &api.CubeNetworkConfig{
		Credentials: []*api.AgentCredential{{Name: "KEY", Placeholder: "cube_ph_opaque", Secret: "dynamic-marker"}},
		Rules:       []*api.EgressRule{{Action: &api.EgressRuleAction{Inject: []*api.EgressRuleInject{{Secret: "static-marker"}}}}},
	}
	annotations := map[string]string{constants.MasterAnnotationCreateTimeEnvVars: "cube_ph_serialized", "keep": "visible"}
	run := &api.RunCubeSandboxRequest{CubeNetworkConfig: cfg, Annotations: annotations}
	update := &api.UpdateCubeSandboxRequest{CubeNetworkConfig: cfg, Annotations: annotations}
	beforeRun, beforeUpdate := proto.Clone(run), proto.Clone(update)
	for name, log := range map[string]string{"create": safePrint(run), "debug": safePrintDebug(run), "update": redactUpdateRequest(update)} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, log, "visible")
			require.NotContains(t, log, "marker")
			require.NotContains(t, log, "cube_ph_")
		})
	}
	require.True(t, proto.Equal(beforeRun, run))
	require.True(t, proto.Equal(beforeUpdate, update))
}
