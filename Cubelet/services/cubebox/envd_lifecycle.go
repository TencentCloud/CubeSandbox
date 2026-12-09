// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const runtimeCAEnvKey = "cube.master.runtime.ca_env"

// Set locally while expanding a pause package. Master does not forward this
// namespace from public create annotations.
const pauseEnvdInitHashKey = "cubelet.internal.pause_envd_init_hash"

func envdEnvironmentHash(raw string) string {
	var env map[string]string
	if json.Unmarshal([]byte(raw), &env) != nil || len(env) == 0 {
		return ""
	}
	canonical, _ := json.Marshal(env)
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}

func (l *local) initTemplateEnvd(ctx context.Context, req *pb.RunCubeSandboxRequest, sb *cubeboxstore.CubeBox, version string) (string, error) {
	raw := req.GetAnnotations()[runtimeCAEnvKey]
	if raw == "" {
		return "", nil
	}
	// Explicit injection identifies an envd-backed template even before the
	// best-effort version probe can read guest exec output. Only a successful
	// /init certifies the captured environment; unknown custom images retain
	// the create-time fallback when no envd version was detected.
	if version == "" && !strings.EqualFold(req.GetAnnotations()["cube.master.inject_envd"], "true") {
		return "", nil
	}
	initReq := &pb.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.MasterAnnotationCreateTimeEnvVars:    raw,
		constants.MasterAnnotationComponentEnvdVersion: version,
	}}
	if err := l.doCreateTimeEnvdInit(ctx, initReq, sb); err != nil {
		return "", err
	}
	return envdEnvironmentHash(raw), nil
}

func (l *local) initEnvdForCreate(ctx context.Context, flow *workflow.CreateContext, req *pb.RunCubeSandboxRequest, sb *cubeboxstore.CubeBox) error {
	hash := envdEnvironmentHash(req.GetAnnotations()[constants.MasterAnnotationCreateTimeEnvVars])
	if hash != "" && flow != nil && flow.WantsSnapshotRestore() {
		if flow.IsPauseResume() {
			if hash == req.GetAnnotations()[pauseEnvdInitHashKey] {
				return nil
			}
		} else if id, ok := flow.GetSnapshotTemplateID(); ok {
			backend, err := storageBackendFromAnnotations(req.GetAnnotations())
			if err == nil {
				entry, err := storage.GetLocalSnapshotFor(ctx, backend, id)
				if err == nil && entry != nil && entry.Kind == storage.CatalogKindTemplate && entry.EnvdInitHash == hash {
					return nil
				}
			}
		}
	}
	// Cold boot, changed overrides, missing/old metadata: retain initialization.
	// Invalid input is deliberately left to the normal validator below.
	return l.doCreateTimeEnvdInit(ctx, req, sb)
}

// Upsert only platform-owned keys, preserving user environment order/values.
// Remove old duplicate platform keys from packages produced by older nodes.
func upsertRuntimeEnvs(envs []*pb.KeyValue, overrides ...*pb.KeyValue) []*pb.KeyValue {
	keys := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		keys[kv.Key] = true
	}
	out := make([]*pb.KeyValue, 0, len(envs)+len(overrides))
	for _, kv := range envs {
		if kv == nil || !keys[kv.Key] {
			out = append(out, kv)
		}
	}
	return append(out, overrides...)
}
