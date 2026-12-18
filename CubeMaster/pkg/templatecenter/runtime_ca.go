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

// RuntimeCACertEnvName points at the standalone single-certificate PEM of
// the CubeEgress root. Bundle-path variables above cannot serve NSS-based
// clients (Chromium trusts locally-added anchors from $HOME/.pki/nssdb and
// reads neither the bundle nor any of these variables): `certutil -A`
// imports only the FIRST certificate of a PEM file and silently ignores
// the rest, so importing the bundle would look successful and change
// nothing. The single-cert file is what those importers need.
const RuntimeCACertEnvName = "CUBE_EGRESS_CA_CERT"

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

// runtimeCAEnvDefaults returns the runtime CA environment injected into
// templates. bundle is the in-guest PEM bundle path recorded at build time
// and feeds every bundle-style variable. certPath is the standalone
// single-certificate PEM path; it is optional so artifacts baked before it
// existed keep producing exactly the legacy variable set.
func runtimeCAEnvDefaults(bundle, certPath string) []*types.KeyValue {
	envs := make([]*types.KeyValue, 0, len(defaultRuntimeCAEnvNames)+1)
	for _, name := range defaultRuntimeCAEnvNames {
		envs = append(envs, &types.KeyValue{Key: name, Value: bundle})
	}
	if certPath != "" {
		envs = append(envs, &types.KeyValue{Key: RuntimeCACertEnvName, Value: certPath})
	}
	return envs
}
