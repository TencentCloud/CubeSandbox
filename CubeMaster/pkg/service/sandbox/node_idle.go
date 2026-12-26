// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const (
	idleAnnoPrefix         = "cube.master.idle."
	idleAnnoPolicyID       = idleAnnoPrefix + "policy_id"
	idleAnnoTimeoutSeconds = idleAnnoPrefix + "timeout_seconds"
	idleAnnoNodeID         = idleAnnoPrefix + "node_id"

	resumeRequestIDLabel  = "cube.master.resume.request_id"
	cubeletSandboxIPLabel = "cube.cubelet.sandbox_ip"
)

type presetPolicyIDKey struct{}
type idleActionKey struct{}

func withPresetPolicyID(ctx context.Context, policyID string) context.Context {
	if policyID == "" {
		return ctx
	}
	return context.WithValue(ctx, presetPolicyIDKey{}, policyID)
}

// PresetPolicyIDFromContext returns the policy_id pre-generated before calling
// Cubelet Create/Resume so Redis and Cubelet's timer share the exact same ID.
func PresetPolicyIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(presetPolicyIDKey{}).(string)
	return id
}

// IdleCandidate carries identifiers reported by Cubelet when a sandbox's idle
// timer fires. Master is the sole decision point for pause/kill actions.
type IdleCandidate struct {
	SandboxID string `json:"sandbox_id"`
	NodeID    string `json:"node_id"`
	PolicyID  string `json:"policy_id"`
	Exited    bool   `json:"exited,omitempty"`
}

// ProcessIdleCandidate rechecks the current binding and policy under the
// per-sandbox lock, then dispatches a regular pause or delete to Cubelet.
// Returns 404 when the sandbox is no longer owned by the reporting node, or
// 409 with the latest IdlePolicy when the node's cached policy_id is stale.
func ProcessIdleCandidate(ctx context.Context, c IdleCandidate) (code int, current *IdlePolicy) {
	ctx, evaluation := startIdleEvaluation(ctx, c)
	defer evaluation.finish(ctx, &code)
	wait, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	code = http.StatusServiceUnavailable
	requestID := uuid.NewString()
	err := sandboxlock.WithLock(wait, c.SandboxID, sandboxlock.Options{Value: "idle", TTL: sandboxlock.PauseTTL}, func(held context.Context) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(held), 140*time.Second)
		defer cancel()
		route, routeErr := localcache.ReadPublishedRoute(c.SandboxID)
		if routeErr != nil {
			evaluation.deferred("route_read")
			log.G(ctx).Warnf("idle candidate deferred: read route sandbox=%s node=%s: %v", c.SandboxID, c.NodeID, routeErr)
			return nil
		}
		if c.NodeID == "" || route["HostID"] != c.NodeID || !hasDialFields(route) {
			code = http.StatusNotFound
			return nil
		}
		rows, polErr := lookupPolicies(ctx, []string{c.SandboxID})
		if polErr != nil {
			evaluation.deferred("policy_read")
			log.G(ctx).Warnf("idle candidate deferred: lookup policy sandbox=%s node=%s: %v", c.SandboxID, c.NodeID, polErr)
			return nil
		}
		p, ok := rows[c.SandboxID]
		if !ok {
			code = http.StatusNotFound
			return nil
		}
		if p.PolicyID != c.PolicyID || p.TimeoutSeconds < 0 {
			cp := p
			current = &cp
			code = http.StatusConflict
			return nil
		}
		if rec, err := pausesnap.GetBySandbox(ctx, c.SandboxID); !errors.Is(err, pausesnap.ErrNotFound) {
			if err != nil {
				evaluation.deferred("pause_binding_read")
				log.G(ctx).Warnf("idle candidate deferred: read pause binding sandbox=%s node=%s: %v", c.SandboxID, c.NodeID, err)
			} else {
				evaluation.deferred("pause_binding_active")
				log.G(ctx).Infof("idle candidate deferred: active pause binding sandbox=%s node=%s status=%s", c.SandboxID, c.NodeID, rec.Status)
			}
			return nil
		}
		ip, err := localcache.PublishedNodeIP(c.NodeID)
		if err != nil || net.ParseIP(ip) == nil {
			evaluation.deferred("node_endpoint")
			log.G(ctx).Warnf("idle candidate deferred: node endpoint unavailable sandbox=%s node=%s ip=%q err=%v", c.SandboxID, c.NodeID, ip, err)
			return nil
		}
		switch p.OnTimeout {
		case "pause":
			if c.Exited {
				evaluation.deferred("sandbox_exited")
				log.G(ctx).Infof("idle candidate pause deferred sandbox=%s node=%s: sandbox is exited", c.SandboxID, c.NodeID)
				return nil
			}
			ctx, finish := evaluation.action(ctx, "pause", &code)
			defer finish()
			req := &types.UpdateRequest{RequestID: requestID, SandboxID: c.SandboxID, Action: "pause", InstanceType: p.InstanceType}
			stages, ctx := startUpdateTrace(ctx, req)
			var rsp *types.Res
			defer stages.finish(&rsp)
			rsp = pauseSandbox(context.WithValue(ctx, idleActionKey{}, c), req, c.NodeID, ip)
			if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
				log.G(ctx).Infof("idle candidate pause deferred sandbox=%s node=%s code=%d msg=%s", c.SandboxID, c.NodeID, rsp.Ret.RetCode, rsp.Ret.RetMsg)
				return nil
			}
		case "kill":
			ctx, finish := evaluation.action(ctx, "kill", &code)
			defer finish()
			req := &cubebox.DestroyCubeSandboxRequest{RequestID: requestID, SandboxID: c.SandboxID, Annotations: map[string]string{constants.CubeAnnotationsKillReason: "timeout", constants.CubeAnnotationsInsType: p.InstanceType}}
			stampDestroyStorageBackend(ctx, c.SandboxID, req)
			req.Annotations[idleAnnoPolicyID] = c.PolicyID
			req.Annotations[idleAnnoNodeID] = c.NodeID
			if err := destroyIdleRunningLocked(ctx, cubelet.GetCubeletAddr(ip), req); err != nil {
				return err
			}
			if err := finishDestroy(ctx, c.SandboxID, ip, true); err != nil {
				log.G(ctx).Warnf("idle delete acknowledged by node but master cleanup failed: sandbox=%s node=%s request=%s: %v", c.SandboxID, c.NodeID, requestID, err)
				return err
			}
			if lifecyclePublisher.EnabledFor(webhook.TypeKilled) {
				lifecyclePublisher.PublishContext(ctx, webhook.TypeKilled, c.SandboxID, "", webhook.LifecycleFields{KillReason: "timeout"})
			}
		default:
			evaluation.deferred("unsupported_action")
			log.G(ctx).Warnf("idle candidate deferred: unsupported on_timeout=%q sandbox=%s node=%s", p.OnTimeout, c.SandboxID, c.NodeID)
			return nil
		}
		code = http.StatusOK
		return nil
	})
	if err != nil {
		if errors.Is(err, sandboxlock.ErrLockNotAcquired) && !evaluation.attempted {
			evaluation.deferred("lock_unavailable")
		} else if !evaluation.attempted {
			evaluation.deferred("lock_error")
		}
		log.G(ctx).Warnf("idle candidate unavailable sandbox=%s node=%s: %v", c.SandboxID, c.NodeID, err)
		return http.StatusServiceUnavailable, nil
	}
	return code, current
}

// wakeAccess returns explicit authoritative access metadata. The stored
// create spec can prove a missing route was public but cannot reconstruct a
// restricted route's lost random token.
func wakeAccess(ctx context.Context, id string, route map[string]string) (map[string]string, error) {
	if len(route) > 0 {
		return route, nil
	}
	spec, err := sandboxspec.Get(ctx, id)
	if err != nil && !errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) {
		return nil, err
	}
	if spec == nil || spec.CubeNetworkConfig == nil || spec.CubeNetworkConfig.AllowPublicTraffic == nil || !*spec.CubeNetworkConfig.AllowPublicTraffic {
		return nil, nil
	}
	route = map[string]string{"AllowPublicTraffic": "true"}
	if spec.CubeNetworkConfig.MaskRequestHost != nil {
		route["MaskRequestHost"] = *spec.CubeNetworkConfig.MaskRequestHost
	}
	return route, nil
}

type wakeAccessKey struct{}

func canWakeWithToken(route map[string]string, token string) bool {
	if len(route) == 0 {
		return false
	}
	switch route["AllowPublicTraffic"] {
	case "true":
		return true
	case "false":
		return token != "" && subtle.ConstantTimeCompare([]byte(route["TrafficAccessToken"]), []byte(token)) == 1
	case "":
		// Legacy routes written before AllowPublicTraffic existed are public.
		return route["TrafficAccessToken"] == ""
	default:
		return false
	}
}

// hasWakeableRedisRecord checks whether Redis holds either a route entry or a
// lifecycle policy for id. Random nonexistent 32-hex IDs hitting CubeProxy fail
// fast here without acquiring a Redis lock or querying MySQL.
func hasWakeableRedisRecord(ctx context.Context, id string) (bool, error) {
	route, err := localcache.ReadPublishedRoute(id)
	if err != nil {
		return false, err
	}
	if len(route) > 0 {
		return true, nil
	}
	p := getTimeoutProvider()
	if p == nil {
		return true, nil
	}
	deadlines, err := p.LookupDeadlines(ctx, []string{id})
	if err != nil {
		return false, err
	}
	info, ok := deadlines[id]
	return ok && info.Found, nil
}

// Start resume stages only after authorization and the concurrent-wake checks.
func resumeIdleSandbox(ctx context.Context, req *types.UpdateRequest, hostIP string) (rsp *types.Res) {
	stages, ctx := startUpdateTrace(ctx, req)
	defer stages.finish(&rsp)
	return resumeFromPauseSnapshot(ctx, req, hostIP)
}

// WakeIdleSandbox handles cold-route wake requests forwarded by CubeProxy over
// the internal network. A concurrent successful resume is acknowledged only
// after reading its dialable route and verifying traffic access.
func WakeIdleSandbox(ctx context.Context, id, token string) int {
	exists, err := hasWakeableRedisRecord(ctx, id)
	if err != nil {
		log.G(ctx).Warnf("idle wake unavailable sandbox=%s: redis precheck failed: %v", id, err)
		return http.StatusServiceUnavailable
	}
	if !exists {
		return http.StatusBadGateway
	}

	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	status := http.StatusServiceUnavailable
	err = sandboxlock.WithLock(wait, id, sandboxlock.Options{Value: "wake", TTL: sandboxlock.ResumeTTL}, func(held context.Context) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(held), sandboxlock.ResumeTTL-10*time.Second)
		defer cancel()
		route, err := localcache.ReadPublishedRoute(id)
		if err != nil {
			return err
		}
		rec, err := pausesnap.GetBySandbox(ctx, id)
		noBinding := errors.Is(err, pausesnap.ErrNotFound)
		if err != nil && !noBinding {
			return err
		}
		if len(route) == 0 && noBinding {
			// Both authoritative records are absent. No access policy can
			// authorize a restore, and clients expect the not-running response.
			status = http.StatusBadGateway
			return nil
		}
		access, err := wakeAccess(ctx, id, route)
		if err != nil {
			return err
		}
		if !canWakeWithToken(access, token) {
			status = http.StatusForbidden
			return nil
		}
		if noBinding {
			if route["HostID"] != "" && hasDialFields(route) {
				status = http.StatusOK
			} else {
				status = http.StatusBadGateway
			}
			return nil
		}
		if rec == nil || rec.SnapshotID == "" {
			log.G(ctx).Warnf("idle wake unavailable sandbox=%s: pause binding missing snapshot id", id)
			return nil
		}
		isResuming := rec.Status == pausesnap.StatusResuming
		if !isResuming && (rec.Status != pausesnap.StatusReady || hasDialFields(route)) {
			log.G(ctx).Infof("idle wake deferred sandbox=%s: status=%s dialable=%t", id, rec.Status, hasDialFields(route))
			return nil
		}
		rows, err := lookupPolicies(ctx, []string{id})
		if err != nil {
			return err
		}
		p, ok := rows[id]
		if !ok {
			// A paused sandbox cannot request its own policy upgrade. Only
			// import after authentication, under the resume lock, with a
			// matching non-dialable route and snapshot owner.
			tp := getTimeoutProvider()
			if tp == nil || rec.NodeID == "" || route["HostID"] != rec.NodeID {
				log.G(ctx).Warnf("idle wake unavailable sandbox=%s: cannot upgrade legacy policy (provider=%t binding_node=%q route_host=%q)",
					id, tp != nil, rec.NodeID, route["HostID"])
				return nil
			}
			p, err = tp.UpgradeIdlePolicy(ctx, id)
			if err != nil || p.PolicyID == "" {
				log.G(ctx).Warnf("idle wake unavailable sandbox=%s: upgrade legacy policy failed (policy_id=%q): %v", id, p.PolicyID, err)
				return err
			}
		}
		if !p.AutoResume {
			status = http.StatusBadGateway
			return nil
		}
		ctx = context.WithValue(ctx, wakeAccessKey{}, access)
		req := &types.UpdateRequest{SandboxID: id, RequestID: uuid.NewString(), Action: "resume", InstanceType: rec.InstanceType}
		rsp := resumeIdleSandbox(ctx, req, rec.NodeIP)
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			log.G(ctx).Warnf("idle wake resume failed sandbox=%s snap=%s code=%d msg=%s", id, rec.SnapshotID, rsp.Ret.RetCode, rsp.Ret.RetMsg)
			return nil
		}
		status = http.StatusOK
		return nil
	})
	if err != nil {
		log.G(ctx).Warnf("idle wake unavailable sandbox=%s: %v", id, err)
		return http.StatusServiceUnavailable
	}
	return status
}
