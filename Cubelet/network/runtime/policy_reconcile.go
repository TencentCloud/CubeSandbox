// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// Lua numbers must be able to distinguish successive integer revisions.
const maxPolicyRevision = 1<<53 - 1

// Keep in sync with client_max_body_size on the CubeEgress admin listener.
const maxProxyPolicyBytes = 1 << 20

// Match CubeEgress's deterministic rejection conditions before publishing a
// new desired revision. The proxy can be offline during startup, so this must
// not depend on an admin request. The builder already validated scheme/port
// and IP grants.
func validateProxyPolicy(in *cubeegress.PolicyInput) error {
	for _, grant := range in.AllowOutDomains {
		if !cubevs.ValidEgressDomain(grant.Domain) {
			return fmt.Errorf("invalid allow_out domain %q", grant.Domain)
		}
	}
	seen := make(map[string]bool, len(in.Rules))
	for i, rule := range in.Rules {
		if rule.Name == "" || seen[rule.Name] {
			return fmt.Errorf("network.rules[%d]: missing or duplicate rule name", i)
		}
		seen[rule.Name] = true
		if m := rule.Match; m != nil {
			if _, err := validateMatchTargets(m.Host, m.SNI, m.Scheme); err != nil {
				return fmt.Errorf("network.rules[%d]: %w", i, err)
			}
			if slices.Contains(m.Method, "") {
				return fmt.Errorf("network.rules[%d]: empty method", i)
			}
		}
		if a := rule.Action; a != nil {
			if a.Audit != nil && *a.Audit != "metadata" && *a.Audit != "full" && *a.Audit != "none" {
				return fmt.Errorf("network.rules[%d]: invalid audit level", i)
			}
			for _, inj := range a.Inject {
				if inj.Header == "" || inj.Secret == "" {
					return fmt.Errorf("network.rules[%d]: missing injection header or secret", i)
				}
			}
		}
	}
	return nil
}

func (st *persistedState) effectivePolicy() *CubeNetworkConfig {
	return withOperatorAllowOut(st.CubeNetworkConfig, st.OperatorAllowOut)
}

// preparePolicy runs before writing an intent or contacting either data
// plane. Recovery may replay an older policy that predates the deny-all
// guard, but must never accept legacy domain TCP/UDP syntax on new requests.
func preparePolicy(st *persistedState, recovery bool) error {
	if st.PolicyRevision > maxPolicyRevision {
		return fmt.Errorf("policy revision out of range for %s", st.SandboxID)
	}
	cfg := st.effectivePolicy()
	opts, err := cubeVSTapRegistration(cfg)
	if err != nil {
		return err
	}
	if err := cubevs.ValidateTAPDevicePolicy(opts); err != nil {
		return err
	}
	in, err := toEgressInput(cfg)
	if err != nil {
		return err
	}
	if !recovery && in != nil && len(in.AllowOutDomains) > 0 && !slices.Contains(in.DenyOutIPs, "0.0.0.0/0") {
		return fmt.Errorf("domain allow_out requires deny-all: set allowInternetAccess=false or denyOut=[0.0.0.0/0]")
	}
	revision := max(1, st.PolicyRevision)
	var digest string
	var body map[string]any
	if in != nil {
		if err := validateProxyPolicy(in); err != nil {
			return err
		}
		body = cubeegress.BuildPolicyBody(st.SandboxID, in)
		digest = body["digest"].(string)
	}
	if recovery && st.PolicyDigest != "" && st.PolicyDigest != digest {
		// Never reuse an existing revision for changed compiler output.
		if revision >= maxPolicyRevision {
			return fmt.Errorf("policy revision exhausted for %s", st.SandboxID)
		}
		revision++
	}
	if in != nil {
		body["revision"] = revision
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		if len(raw) > maxProxyPolicyBytes {
			return fmt.Errorf("CubeEgress policy exceeds admin body limit: got %d bytes, max %d", len(raw), maxProxyPolicyBytes)
		}
	} else if recovery && st.PolicyDigest != "" {
		st.EgressDelete = true
	}
	st.PolicyRevision = revision
	st.PolicyDigest = digest
	return nil
}

// migrateLegacyPolicy retires obsolete domain grants individually. An empty
// sandboxID suppresses warnings when comparing an already migrated record.
func migrateLegacyPolicy(original *CubeNetworkConfig, sandboxID string) *CubeNetworkConfig {
	cfg := cloneCubeNetworkConfig(original)
	if cfg != nil {
		cfg.AllowOut = slices.DeleteFunc(cfg.AllowOut, func(raw string) bool {
			parts := strings.Split(strings.TrimSpace(raw), ":")
			icmp := len(parts) == 2 && strings.EqualFold(parts[1], "icmp")
			scoped := len(parts) == 3 && (strings.EqualFold(parts[2], "tcp") || strings.EqualFold(parts[2], "udp"))
			if !icmp && !scoped {
				return false
			}
			_, _, _, domain, err := cubevs.ParseAllowOutDomainTarget(parts[0])
			if err != nil || !domain {
				return false
			}
			if sandboxID != "" {
				CubeLog.WithContext(context.Background()).Warnf("network recovery: dropping unsupported legacy domain grant: sandbox_id=%s target=%q", sandboxID, raw)
			}
			return true
		})
		if len(cfg.AllowOut) == 0 {
			cfg.AllowOut = nil // Match the persisted omitempty representation.
		}
	}
	return cfg
}

// recoverPolicy uses only the original saved targets, never entries learned
// from DNS or the live maps.
func (s *NetworkController) recoverPolicy(st *managedState) error {
	// Pre-versioned records must be reinstalled to retire DNS learning.
	// They have no installed grant snapshot, so use the node list once.
	if st.PolicyRevision == 0 {
		st.OperatorAllowOut = s.cfg.OperatorAllowOut
	}
	original := st.CubeNetworkConfig
	st.CubeNetworkConfig = migrateLegacyPolicy(original, st.SandboxID)
	st.policyPending = true
	if err := preparePolicy(&st.persistedState, true); err != nil {
		// Isolate only invalid configurations. Do not silently reset a corrupt
		// revision counter, or treat a failed kernel write as a successful replay.
		if original == nil || st.PolicyRevision >= maxPolicyRevision {
			return err
		}
		CubeLog.WithContext(context.Background()).Errorf("network recovery: quarantining incompatible policy; replace policy to restore egress: sandbox_id=%s err=%v", st.SandboxID, err)
		st.QuarantinedPolicy = original
		st.OperatorAllowOut = nil
		st.CubeNetworkConfig = &CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}}
		// A legacy IP grant can fail current validation (e.g. 0.0.0.0/32)
		// without ever having installed a proxy policy. Keep the deletion
		// barrier for existing intents, proxy history and unknown targets.
		st.EgressDelete = st.EgressDelete || st.PolicyDigest != "" || len(original.Rules) != 0 ||
			slices.ContainsFunc(original.AllowOut, func(raw string) bool {
				if reservedSteeringIP(raw) {
					return false
				}
				_, _, _, domain, err := cubevs.ParseAllowOutDomainTarget(raw)
				return err != nil || domain
			})
		st.PolicyRevision++
		st.PolicyDigest = ""
	}
	return nil
}

// replacePolicy is serialized with release and reconciliation by SandboxLocks.
// Only committed policies may be published to bootstrap or background retries.
func (s *NetworkController) replacePolicy(ctx context.Context, state *managedState, cfg *CubeNetworkConfig, resolverCIDRs []string) error {
	next := state.persistedState
	next.CubeNetworkConfig = cfg
	next.OperatorAllowOut = s.cfg.OperatorAllowOut
	next.DNSAllowOutCIDRs = slices.Clone(resolverCIDRs)
	next.QuarantinedPolicy = nil
	changed := state.QuarantinedPolicy != nil || !reflect.DeepEqual(cfg, state.CubeNetworkConfig) ||
		!slices.Equal(next.OperatorAllowOut, state.OperatorAllowOut) || !slices.Equal(resolverCIDRs, state.DNSAllowOutCIDRs)
	if changed {
		if next.PolicyRevision >= maxPolicyRevision {
			return fmt.Errorf("policy revision exhausted for %s", state.SandboxID)
		}
		next.PolicyRevision++
	}
	if err := preparePolicy(&next, false); err != nil {
		return err
	}
	if !changed && state.PolicyRevision != 0 && state.needsEgress() {
		// An idempotent retry still verifies the proxy and completes any
		// pending TAP replay, but does not bump a healthy TAP's generation.
		return s.reconcilePolicy(ctx, state, egressCreatePushRetryDelays...)
	}
	previous := state.persistedState
	old, err := toEgressInput(previous.effectivePolicy())
	if err != nil {
		return err
	}
	next.EgressDelete = next.PolicyDigest == "" && (old != nil || previous.EgressDelete)
	if next.PolicyDigest != "" || next.EgressDelete {
		if s.cubeEgressAdapter == nil || !s.cubeEgressAdapter.Configured() {
			return fmt.Errorf("CubeEgress is required for sandbox %s", state.SandboxID)
		}
		if next.PolicyRevision >= maxPolicyRevision {
			return fmt.Errorf("no recovery revision available for %s", state.SandboxID)
		}
		// An offline proxy or conflicting owner is not a partial write.
		current := cubeegress.PolicyVersion{PolicyID: state.SandboxID, Revision: state.PolicyRevision, Digest: state.PolicyDigest}
		if _, err := s.checkEgressVersion(ctx, state.SandboxIP, current); err != nil {
			return fmt.Errorf("check CubeEgress policy for sandbox %s: %w", state.SandboxID, err)
		}
		// A PUT or DELETE can commit on just one replica. Reserve a higher
		// revision for the old content before either write. On crash the
		// ordinary startup path can replay it without a separate journal.
		previous.PolicyRevision = next.PolicyRevision + 1
		previous.EgressDelete = old == nil
		if old != nil {
			previous.PolicyDigest = old.Version(state.SandboxID).Digest
		}
		if err := s.store.RewriteSuccess(&previous); err != nil {
			return fmt.Errorf("persist recovery policy for sandbox %s: %w", state.SandboxID, err)
		}
		if next.EgressDelete {
			// A cold proxy restart after DELETE must not bootstrap the old
			// grants while the TAP and success file are being updated. Both
			// commit and rollback publish the final flag under the same lock.
			s.mu.Lock()
			state.EgressDelete = true
			s.mu.Unlock()
		}
		if err := s.pushEgressForState(ctx, &managedState{persistedState: next}); err != nil {
			return s.restorePolicy(ctx, state, previous, fmt.Errorf("sync CubeEgress policy: %w", err))
		}
		next.EgressDelete = false
	}
	if err := s.updateCubeVSTapPolicy(state.TapIfIndex, state.SandboxID, next.effectivePolicy()); err != nil {
		return s.restorePolicy(ctx, state, previous, fmt.Errorf("update CubeVS policy: %w", err))
	}
	// On tmpfs the rename commits the candidate. On error the previous
	// record (including any reserved recovery revision) is still in place.
	if err := s.store.RewriteSuccess(&next); err != nil {
		return s.restorePolicy(ctx, state, previous, fmt.Errorf("persist network policy: %w", err))
	}
	s.publishPolicy(state, next, false)
	return nil
}

func (s *NetworkController) publishPolicy(state *managedState, policy persistedState, pending bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.egressPublishing, state.SandboxID)
	state.CubeNetworkConfig = policy.CubeNetworkConfig
	state.OperatorAllowOut = policy.OperatorAllowOut
	state.DNSAllowOutCIDRs = policy.DNSAllowOutCIDRs
	state.QuarantinedPolicy = policy.QuarantinedPolicy
	state.PolicyRevision, state.PolicyDigest = policy.PolicyRevision, policy.PolicyDigest
	state.EgressDelete, state.policyPending = policy.EgressDelete, pending
}

func (s *NetworkController) restorePolicy(ctx context.Context, state *managedState, previous persistedState, cause error) error {
	s.publishPolicy(state, previous, true)
	if err := s.reconcilePolicy(ctx, state, egressCreatePushRetryDelays...); err != nil {
		return errors.Join(cause, fmt.Errorf("restore committed policy for sandbox %s pending: %w", state.SandboxID, err))
	}
	return cause
}

// Caller holds the sandbox lock, never the controller mutex across I/O.
// Only synchronous callers retry within the same delivery attempt.
func (s *NetworkController) reconcilePolicy(ctx context.Context, state *managedState, retryDelays ...time.Duration) error {
	if err := s.syncEgressForState(ctx, state, retryDelays); err != nil {
		return fmt.Errorf("sync CubeEgress policy for sandbox %s: %w", state.SandboxID, err)
	}
	if !state.policyPending {
		return nil
	}
	if err := s.updateCubeVSTapPolicy(state.TapIfIndex, state.SandboxID, state.effectivePolicy()); err != nil {
		return fmt.Errorf("update CubeVS policy for sandbox %s: %w", state.SandboxID, err)
	}
	if state.EgressDelete {
		done := state.persistedState
		done.EgressDelete = false
		if err := s.store.RewriteSuccess(&done); err != nil {
			return err
		}
	}
	s.mu.Lock()
	state.EgressDelete, state.policyPending = false, false
	s.mu.Unlock()
	return nil
}

// The bootstrap dump is served by Cubelet itself. Never wait for the proxy
// in the constructor: recover() publishes desired state, and this independent
// loop waits for both proxy confirmations before replaying each TAP. Periodic
// checks also repair a later proxy restart without bumping CubeVS generations.
func (s *NetworkController) watchPolicies(ctx context.Context) {
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	var lastAudit time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			audit := now.Sub(lastAudit) >= time.Minute
			if ran := s.reconcilePolicies(ctx, audit); audit && ran {
				lastAudit = now
			}
		}
	}
}

func (state *managedState) needsEgress() bool {
	return state.PolicyDigest != "" || state.EgressDelete
}

// A deferred proxy batch leaves the audit due on the next tick. Individual
// policy errors do not force another full scan of healthy sandboxes.
func (s *NetworkController) reconcilePolicies(ctx context.Context, audit bool) bool {
	var localIDs, proxyIDs []string
	s.mu.Lock()
	for id, state := range s.states {
		if !state.policyPending && (!audit || state.PolicyDigest == "") {
			continue
		}
		if state.needsEgress() {
			proxyIDs = append(proxyIDs, id)
		} else {
			localIDs = append(localIDs, id)
		}
	}
	s.mu.Unlock()

	// Local TAP recovery must not wait for a proxy outage. Probe once per
	// round without holding any sandbox lock, including for pending deletes.
	if len(localIDs) != 0 {
		s.reconcilePolicyBatch(ctx, localIDs, false, false)
	}
	if len(proxyIDs) == 0 || ctx.Err() != nil {
		return ctx.Err() == nil
	}
	if s.cubeEgressAdapter == nil || !s.cubeEgressAdapter.Configured() {
		CubeLog.WithContext(ctx).Warnf("network policy reconciliation deferred: CubeEgress not configured, sandboxes=%d", len(proxyIDs))
		return false
	}
	if err := s.cubeEgressAdapter.Ready(ctx); err != nil {
		CubeLog.WithContext(ctx).Warnf("network policy reconciliation deferred: sandboxes=%d err=%v", len(proxyIDs), err)
		return false
	}
	s.reconcilePolicyBatch(ctx, proxyIDs, audit, true)
	return ctx.Err() == nil
}

func (s *NetworkController) reconcilePolicyBatch(ctx context.Context, ids []string, audit, proxy bool) {
	workers := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		workers <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-workers }()
			unlock := s.locks.Lock(id)
			defer unlock()
			state, active := s.activeStateBySandboxID(id)
			// An online update may have changed the target since collection.
			if !active || state.needsEgress() != proxy || (!state.policyPending && !audit) {
				return
			}
			if err := s.reconcilePolicy(ctx, state); err != nil {
				CubeLog.WithContext(ctx).Warnf("network policy reconciliation pending: sandbox_id=%s revision=%d err=%v", id, state.PolicyRevision, err)
			}
		}()
	}
	wg.Wait()
}
