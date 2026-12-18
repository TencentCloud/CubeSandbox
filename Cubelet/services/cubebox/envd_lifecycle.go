// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const runtimeCAEnvKey = "cube.master.runtime.ca_env"

// Set locally while expanding a pause package. Master does not forward this
// namespace from public create annotations.
const pauseEnvdInitHashKey = "cubelet.internal.pause_envd_init_hash"

// envdEnvironmentHash fingerprints the create-time envd initialization
// inputs (env map + access token) a snapshot's frozen envd already carries.
// Empty only when neither input is set: nothing was (or will be) initialized.
// Hashing both inputs together keeps the snapshot fast path honest — a token
// that differs from the one baked into the snapshot never reuses its proof,
// forcing the /init call that installs the new token.
func envdEnvironmentHash(envRaw, tokenRaw string) string {
	env := map[string]string{}
	hasEnv := json.Unmarshal([]byte(envRaw), &env) == nil && len(env) > 0
	token := strings.TrimSpace(tokenRaw)
	if !hasEnv && token == "" {
		return ""
	}
	if token == "" {
		// Preserve the pre-token hash format exactly so EnvdInitHash values
		// persisted in existing tokenless snapshots keep matching.
		canonical, _ := json.Marshal(env)
		digest := sha256.Sum256(canonical)
		return hex.EncodeToString(digest[:])
	}
	canonical, _ := json.Marshal(struct {
		EnvVars     map[string]string `json:"envVars,omitempty"`
		AccessToken string            `json:"accessToken,omitempty"`
	}{EnvVars: env, AccessToken: token})
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}

func (l *local) initTemplateEnvd(ctx context.Context, req *pb.RunCubeSandboxRequest, sb *cubeboxstore.CubeBox) (string, error) {
	raw := req.GetAnnotations()[runtimeCAEnvKey]
	if raw == "" {
		return "", nil
	}
	injected := strings.EqualFold(req.GetAnnotations()[constants.MasterAnnotationInjectEnvd], "true")
	if sb == nil {
		return "", fmt.Errorf("cannot initialize template envd without sandbox")
	}
	// Custom images may contain a binary without starting its daemon. Check
	// the live endpoint rather than using a best-effort exec/version probe as
	// readiness evidence. Version collection stays after capture, once only.
	if !injected {
		probeCtx, cancel := context.WithTimeout(ctx, envdInitAttemptTimeout)
		defer cancel()
		u := formatURL("http", sb.IP, l.getEnvdInitPort(), "/health")
		probe, err := http.NewRequestWithContext(probeCtx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		resp, err := l.getEnvdHTTPClient().Do(probe)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			log.G(ctx).Debugf("custom template has no reachable envd; no pre-capture initialization proof recorded: %v", err)
			return "", nil
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", nil
		}
	}
	initReq := &pb.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.MasterAnnotationCreateTimeEnvVars: raw,
		constants.MasterAnnotationInjectEnvd:        req.GetAnnotations()[constants.MasterAnnotationInjectEnvd],
	}}
	// Private capture sandboxes carry an envd access token; re-init without
	// it would clear envd's enforced credential before the memory freeze.
	if token := req.GetAnnotations()[constants.MasterAnnotationEnvdAccessToken]; token != "" {
		initReq.Annotations[constants.MasterAnnotationEnvdAccessToken] = token
	}
	if err := l.doCreateTimeEnvdInitWithCapability(ctx, initReq, sb, true); err != nil {
		// A binary in PATH does not promise a running daemon. Custom images
		// may deliberately run a plain command; never certify a failed attempt.
		// Explicit injection promises managed envd and still fails on init errors.
		if !injected && ctx.Err() == nil {
			log.G(ctx).Warnf("custom template envd pre-initialization unavailable; no pre-capture initialization proof recorded: %v", err)
			return "", nil
		}
		return "", err
	}
	return envdEnvironmentHash(raw, req.GetAnnotations()[constants.MasterAnnotationEnvdAccessToken]), nil
}

// Master uses a detected version as capability evidence when adding automatic
// CA defaults to /init. A custom command can leave an installed envd stopped:
// do not advertise that capability unless pre-capture initialization succeeded.
// Explicit injection stays strict; CA-opt-out templates need no such evidence.
func templateEnvdVersion(req *pb.RunCubeSandboxRequest, version, initHash string) string {
	if req.GetAnnotations()[runtimeCAEnvKey] != "" && initHash == "" &&
		!strings.EqualFold(req.GetAnnotations()[constants.MasterAnnotationInjectEnvd], "true") {
		return ""
	}
	return version
}

func (l *local) initEnvdForCreate(ctx context.Context, flow *workflow.CreateContext, req *pb.RunCubeSandboxRequest, sb *cubeboxstore.CubeBox) error {
	hash := envdEnvironmentHash(
		req.GetAnnotations()[constants.MasterAnnotationCreateTimeEnvVars],
		req.GetAnnotations()[constants.MasterAnnotationEnvdAccessToken])
	if hash != "" && flow != nil && flow.WantsSnapshotRestore() {
		if flow.IsPauseResume() {
			if hash == flow.PauseEnvdInitHash {
				return nil
			}
		} else if id, ok := flow.GetSnapshotTemplateID(); ok {
			backend, err := storageBackendFromAnnotations(req.GetAnnotations())
			if err == nil {
				entry, err := storage.GetLocalSnapshotFor(ctx, backend, id)
				if err == nil && entry != nil && (entry.Kind == storage.CatalogKindTemplate || entry.Kind == storage.CatalogKindRuntimeSnapshot) && entry.EnvdInitHash == hash {
					return nil
				}
				if err != nil {
					log.G(ctx).Debugf("envd init fast path unavailable: catalog %s: %v", id, err)
				}
			} else {
				log.G(ctx).Warnf("envd init fast path unavailable: storage backend: %v", err)
			}
		}
	}
	// Cold boot, changed overrides, missing/old metadata: retain initialization.
	// Invalid input is deliberately left to the normal validator below.
	err := l.doCreateTimeEnvdInit(ctx, req, sb)
	if err != nil && flow != nil {
		flow.ForceSynchronousRollback = true
	}
	return err
}

// Consume the temporary transport field before the request is persisted into
// CubeBox annotations or copied into another pause package.
func takePauseEnvdInitHash(req *pb.RunCubeSandboxRequest) string {
	hash := req.GetAnnotations()[pauseEnvdInitHashKey]
	delete(req.GetAnnotations(), pauseEnvdInitHashKey)
	return hash
}

// A running sandbox has completed create-time initialization (or restored
// matching initialized memory). A filesystem-only capture cannot retain that
// state. Legacy sandboxes without saved values deliberately get no proof.
func runtimeSnapshotEnvdInitHash(sb *cubeboxstore.CubeBox, hasMemory bool) string {
	if sb == nil || !hasMemory {
		return ""
	}
	return envdEnvironmentHash(
		sb.Annotations[constants.MasterAnnotationCreateTimeEnvVars],
		sb.Annotations[constants.MasterAnnotationEnvdAccessToken])
}

// Upsert only platform-owned keys, preserving user environment order/values.
// Remove old duplicate platform keys from packages produced by older nodes.
func upsertRuntimeEnvs(envs []*pb.KeyValue, overrides ...*pb.KeyValue) []*pb.KeyValue {
	keys := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		if kv == nil {
			continue
		}
		keys[kv.Key] = true
	}
	out := make([]*pb.KeyValue, 0, len(envs)+len(overrides))
	for _, kv := range envs {
		if kv == nil || !keys[kv.Key] {
			out = append(out, kv)
		}
	}
	for _, kv := range overrides {
		if kv != nil {
			out = append(out, kv)
		}
	}
	return out
}
