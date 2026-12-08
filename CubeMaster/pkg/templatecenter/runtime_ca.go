// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// Runtime variables that take a PEM bundle path.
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

// Do not reuse artifacts that lack a recorded bundle path.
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
