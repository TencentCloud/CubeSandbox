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
	idleAnnoPrefix           = "cube.master.idle."
	idleAnnoPolicyID         = idleAnnoPrefix + "policy_id"
	idleAnnoIfindex          = idleAnnoPrefix + "ifindex"
	idleAnnoNodeID           = idleAnnoPrefix + "node_id"
	idleAnnoRemainingMS      = idleAnnoPrefix + "remaining_ms"
	idleAnnoAgeMS            = idleAnnoPrefix + "idle_age_ms"
	idleAnnoObservationReady = idleAnnoPrefix + "observation_ready"
	idleAnnoNotStarted       = idleAnnoPrefix + "not_started"

	resumeRequestIDLabel  = "cube.master.resume.request_id"
	cubeletSandboxIPLabel = "cube.cubelet.sandbox_ip"
)

// effectiveIdleMS bounds the node-reported idle age by the age of the current
// policy window, so a policy reset (create/set_timeout/resume) is not
// overstated by an older packet timestamp.
func effectiveIdleMS(nowMS, createdAtMS, ageMS int64) int64 {
	if createdAtMS > 0 {
		policyAgeMS := max(int64(0), nowMS-createdAtMS)
		return min(policyAgeMS, ageMS)
	}
	return ageMS
}

// IdleCandidate carries identifiers only. Time and action come from trusted
// local observations on the executing node and from the persisted policy.
type IdleCandidate struct {
	SandboxID string `json:"sandbox_id"`
	NodeID    string `json:"node_id"`
	Ifindex   string `json:"ifindex"`
	PolicyID  string `json:"policy_id"`
	LockToken string `json:"-"`
}

type idleContextKey struct{}

func stampIdleConditions(ctx context.Context, annotations map[string]string) {
	if c, ok := ctx.Value(idleContextKey{}).(IdleCandidate); ok {
		annotations[idleAnnoPolicyID] = c.PolicyID
		annotations[idleAnnoIfindex] = c.Ifindex
		annotations[idleAnnoNodeID] = c.NodeID
	}
}

func idleMayCommit(ctx context.Context, id string) bool {
	c, auto := ctx.Value(idleContextKey{}).(IdleCandidate)
	return !auto || sandboxlock.HeldFor(id, c.LockToken, 5*time.Second)
}

func candidatePolicy(ctx context.Context, c IdleCandidate) (IdlePolicy, bool) {
	rows, err := lookupPolicies(ctx, []string{c.SandboxID})
	p, ok := rows[c.SandboxID]
	if err != nil || !ok || p.PolicyID != c.PolicyID || p.TimeoutSeconds < 0 {
		return IdlePolicy{}, false
	}
	route, err := localcache.ReadPublishedRoute(c.SandboxID)
	return p, err == nil && c.NodeID != "" && route["HostID"] == c.NodeID && hasDialFields(route)
}

func (c IdleCandidate) confirmedBy(ext map[string][]byte) bool {
	return c.PolicyID != "" && c.Ifindex != "" && string(ext[idleAnnoPolicyID]) == c.PolicyID && string(ext[idleAnnoIfindex]) == c.Ifindex
}

// ProcessIdleCandidate rechecks the current binding and policy under the
// per-sandbox lock, then dispatches a conditional pause or delete to Cubelet.
// An RPC without a confirmed outcome leaves the route intact.
func ProcessIdleCandidate(ctx context.Context, c IdleCandidate) int {
	wait, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	code := http.StatusServiceUnavailable
	requestID := uuid.NewString()
	err := sandboxlock.WithLock(wait, c.SandboxID, sandboxlock.Options{Value: "idle", TTL: sandboxlock.PauseTTL}, func(held context.Context) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(held), 140*time.Second)
		defer cancel()
		p, ok := candidatePolicy(ctx, c)
		if !ok {
			code = http.StatusConflict
			return nil
		}
		if _, err := pausesnap.GetBySandbox(ctx, c.SandboxID); !errors.Is(err, pausesnap.ErrNotFound) {
			return nil
		}
		ip, err := localcache.PublishedNodeIP(c.NodeID)
		if err != nil || net.ParseIP(ip) == nil {
			return nil
		}
		c.LockToken = sandboxlock.Holder(held)
		ctx = context.WithValue(ctx, idleContextKey{}, c)
		switch p.OnTimeout {
		case "pause":
			rsp := pauseSandbox(ctx, &types.UpdateRequest{RequestID: requestID, SandboxID: c.SandboxID, Action: "pause", InstanceType: p.InstanceType}, c.NodeID, ip)
			if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
				return nil
			}
		case "kill":
			req := &cubebox.DestroyCubeSandboxRequest{RequestID: requestID, SandboxID: c.SandboxID, Annotations: map[string]string{constants.CubeAnnotationsKillReason: "timeout", constants.CubeAnnotationsInsType: p.InstanceType}}
			stampIdleConditions(ctx, req.Annotations)
			stampDestroyStorageBackend(ctx, c.SandboxID, req)
			if err := destroyRunningLocked(ctx, cubelet.GetCubeletAddr(ip), req); err != nil {
				return err
			}
			if err := finishDestroy(ctx, c.SandboxID, ip, true); err != nil {
				log.G(ctx).Warnf("idle delete acknowledged by node but master cleanup failed: sandbox=%s node=%s request=%s: %v", c.SandboxID, c.NodeID, requestID, err)
				return err
			}
			if lifecyclePublisher.Enabled() {
				lifecyclePublisher.PublishContext(ctx, webhook.TypeKilled, c.SandboxID, "", webhook.LifecycleFields{KillReason: "timeout"})
			}
		default:
			return nil
		}
		code = http.StatusOK
		return nil
	})
	if err != nil {
		return http.StatusServiceUnavailable
	}
	return code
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
	return route["AllowPublicTraffic"] == "true" || (route["AllowPublicTraffic"] == "false" && token != "" && subtle.ConstantTimeCompare([]byte(route["TrafficAccessToken"]), []byte(token)) == 1)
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
	if info, ok := deadlines[id]; ok && info.Found {
		return true, nil
	}
	rows, err := p.LookupIdlePolicies(ctx, []string{id})
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// WakeIdleSandbox is only reachable through the proxy credential gate. A
// concurrent successful resume is acknowledged only after reading its route.
func WakeIdleSandbox(ctx context.Context, id, token string) int {
	exists, err := hasWakeableRedisRecord(ctx, id)
	if err != nil {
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
			return nil
		}
		isResuming := rec.Status == pausesnap.StatusResuming
		if !isResuming && (rec.Status != pausesnap.StatusReady || hasDialFields(route)) {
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
				return nil
			}
			p, err = tp.UpgradeIdlePolicy(ctx, id)
			if err != nil || p.PolicyID == "" {
				return err
			}
		}
		if !p.AutoResume {
			status = http.StatusBadGateway
			return nil
		}
		ctx = context.WithValue(ctx, wakeAccessKey{}, access)
		req := &types.UpdateRequest{SandboxID: id, RequestID: uuid.NewString(), Action: "resume", InstanceType: rec.InstanceType}
		if rsp := resumeFromPauseSnapshot(ctx, req, rec.NodeIP); rsp.Ret.RetCode == int(errorcode.ErrorCode_Success) {
			after, err := localcache.ReadPublishedRoute(id)
			if err == nil && after["HostID"] != "" && hasDialFields(after) && canWakeWithToken(after, token) {
				status = http.StatusOK
			}
		}
		return nil
	})
	if err != nil {
		return http.StatusServiceUnavailable
	}
	return status
}
