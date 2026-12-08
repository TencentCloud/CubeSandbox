// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"encoding/json"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func envdInitEnvVars(req *types.CreateCubeSandboxReq) (map[string]string, error) {
	if req == nil {
		return nil, nil
	}
	annotations := req.Annotations
	if annotations == nil {
		return req.CreateTimeEnvVars, nil
	}
	injected := annotations[constants.CubeAnnotationsInjectEnvd] == constants.CubeAnnotationsInjectEnvdOptIn
	hasEnvd := injected || annotations[constants.CubeAnnotationComponentEnvdVersion] != ""
	if !hasEnvd {
		return req.CreateTimeEnvVars, nil
	}
	// /init runs only after envd is detected, and not while capturing the template.
	if annotations[constants.CubeAnnotationsAppSnapshotCreate] == "true" ||
		annotations[constants.CubeAnnotationComponentEnvdVersion] == "" {
		return req.CreateTimeEnvVars, nil
	}
	raw := annotations[constants.CubeAnnotationRuntimeCAEnv]
	if raw == "" {
		return req.CreateTimeEnvVars, nil
	}
	envs := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &envs); err != nil {
		return nil, fmt.Errorf("invalid runtime CA environment: %w", err)
	}
	if envs == nil {
		envs = map[string]string{}
	}
	for key, value := range req.CreateTimeEnvVars {
		// Presence, including an explicit empty value, overrides the default.
		envs[key] = value
	}
	return envs, nil
}
