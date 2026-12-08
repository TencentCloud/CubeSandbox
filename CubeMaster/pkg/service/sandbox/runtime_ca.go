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
	// Snapshot capture starts envd in the background, and cubelet gives /init only
	// a few hundred milliseconds. Calling it then fails the build. Later creates
	// call /init only after the template has recorded a detected envd version;
	// an inject flag alone does not mean the process is listening.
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
