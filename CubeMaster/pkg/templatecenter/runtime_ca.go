// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// defaultRuntimeCAEnvNames are the runtimes that read a PEM bundle path.
// Image ENV, template --env, and sandbox create envs override these values.
var defaultRuntimeCAEnvNames = []string{
	"NODE_EXTRA_CA_CERTS",
	"SSL_CERT_FILE",
	"REQUESTS_CA_BUNDLE",
	"CURL_CA_BUNDLE",
	"CARGO_HTTP_CAINFO",
}

func runtimeCAEnvEnabled(req *types.CreateTemplateFromImageReq) bool {
	return req != nil && (req.WithCubeCA == nil || *req.WithCubeCA) &&
		(req.WithCubeCAEnv == nil || *req.WithCubeCAEnv)
}

// runtimeCATrustVersion isolates every CA bake from artifacts built before
// the verified bundle path was recorded. The env opt-out does not change the
// rootfs, so it must not fall back to those older artifacts either.
func runtimeCATrustVersion(fingerprint string) string {
	if fingerprint != "" {
		return "1"
	}
	return ""
}

func runtimeCAEnvDefaults(bundle string) []*types.KeyValue {
	envs := make([]*types.KeyValue, 0, len(defaultRuntimeCAEnvNames))
	for _, name := range defaultRuntimeCAEnvNames {
		envs = append(envs, &types.KeyValue{Key: name, Value: bundle})
	}
	return envs
}
