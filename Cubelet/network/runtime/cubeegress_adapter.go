// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// CubeEgressAdapter is the runtime boundary for L7 egress policy delivery.
// Defining it as an interface lets create/delete/maintenance paths inject
// deterministic failures in unit tests without spinning up an httptest server.
type CubeEgressAdapter interface {
	Configured() bool
	Ready(ctx context.Context) error
	PutPolicy(ctx context.Context, sandboxIP string, sandboxID cubeegress.SandboxID, in *cubeegress.PolicyInput) error
	GetPolicy(ctx context.Context, sandboxIP string) (cubeegress.PolicyStatus, error)
	DeletePolicy(ctx context.Context, sandboxIP string, version cubeegress.PolicyVersion) error
	VerifyPolicyAbsent(ctx context.Context, sandboxIP string) error
}

// newCubeEgressAdapterFromConfig builds the production adapter from Config.
// A nil adapter supports IP-only operation; policies requiring the proxy
// fail closed when CubeEgressAdminURL is empty.
func newCubeEgressAdapterFromConfig(cfg Config) CubeEgressAdapter {
	if cfg.CubeEgressAdminURL == "" {
		return nil
	}
	timeout := cfg.CubeEgressPushTimeout
	if timeout <= 0 {
		timeout = cubeegress.DefaultPushTimeout
	}
	return cubeegress.New(cfg.CubeEgressAdminURL, timeout)
}

// toEgressInput keeps first-match rules in request order, separate from
// fallback grants. IP-only policies need no proxy or proxy bootstrap entry.
func toEgressInput(cfg *CubeNetworkConfig) (*cubeegress.PolicyInput, error) {
	if cfg == nil {
		return nil, nil
	}
	ips, domains, err := splitAllowOutDomainsAndIPs(cfg.AllowOut)
	if err != nil {
		return nil, err
	}
	rules := make([]cubeegress.RuleInput, 0, len(cfg.Rules))
	for i, r := range cfg.Rules {
		if r == nil {
			continue
		}
		match := toMatchInput(r.Match)
		if match != nil && match.Host != nil && strings.Contains(*match.Host, ":") {
			host, suffix, _ := strings.Cut(*match.Host, ":")
			port, _, err := extractL7PortScheme(r.Match)
			if err != nil || host == "" || port == 0 || suffix != fmt.Sprint(port) {
				return nil, fmt.Errorf("network.rules[%d]: match.host port must match the explicit port or scheme default", i)
			}
			// CubeVS projects the bare host. Use the same identity for
			// proxy matching, hashing and bootstrap without mutating cfg.
			match.Host = &host
		}
		rules = append(rules, cubeegress.RuleInput{
			Name:   r.Name,
			Match:  match,
			Action: toActionInput(r.Action),
		})
	}
	if len(rules) == 0 && len(domains) == 0 {
		return nil, nil
	}
	grants, err := ipGrants(ips)
	if err != nil {
		return nil, err
	}
	denied, err := cubevs.EffectiveSandboxDenyOut(cfg.AllowInternetAccess, cfg.DenyOut)
	if err != nil {
		return nil, err
	}
	return &cubeegress.PolicyInput{
		Rules:           rules,
		AllowOutDomains: domainGrants(domains),
		AllowOutIPs:     grants,
		DenyOutIPs:      denied,
	}, nil
}

// toMatchInput deep-copies the match section into the cubeegress boundary type.
func toMatchInput(m *EgressRuleMatch) *cubeegress.MatchInput {
	if m == nil {
		return nil
	}
	out := &cubeegress.MatchInput{
		SNI:    m.SNI,
		Host:   m.Host,
		Method: append([]string(nil), m.Method...),
		Path:   m.Path,
	}
	if m.Scheme != nil {
		scheme := strings.ToLower(strings.TrimSpace(*m.Scheme))
		out.Scheme = &scheme
	}
	if m.Port != nil {
		p := *m.Port
		out.Port = &p
	}
	return out
}

// toActionInput deep-copies the action section, including header-injection
// entries, into the cubeegress boundary type.
func toActionInput(a *EgressRuleAction) *cubeegress.ActionInput {
	if a == nil {
		return nil
	}
	out := &cubeegress.ActionInput{
		Allow: a.Allow,
		Audit: a.Audit,
	}
	if len(a.Inject) > 0 {
		out.Inject = make([]cubeegress.InjectInput, 0, len(a.Inject))
		for _, inj := range a.Inject {
			if inj == nil {
				continue
			}
			out.Inject = append(out.Inject, cubeegress.InjectInput{
				Header: inj.Header,
				Secret: inj.Secret,
				Format: inj.Format,
			})
		}
	}
	return out
}

// pushEgressForState confirms the desired version on both proxy paths before
// a sandbox can be activated or its updated CubeVS policy can be installed.
func (s *NetworkController) pushEgressForState(ctx context.Context, state *managedState) error {
	return s.syncEgressForState(ctx, state, egressCreatePushRetryDelays)
}

func (s *NetworkController) syncEgressForState(ctx context.Context, state *managedState, retryDelays []time.Duration) error {
	in, err := toEgressInput(state.effectivePolicy())
	if err != nil {
		return err
	}
	if in == nil && !state.EgressDelete {
		return nil
	}
	if s.cubeEgressAdapter == nil || !s.cubeEgressAdapter.Configured() {
		return fmt.Errorf("CubeEgress is required for domain or L7 egress policies (sandbox %s) but CubeEgressAdminURL is not configured", state.SandboxID)
	}
	if in == nil {
		return s.deleteEgressForState(ctx, &state.persistedState)
	}
	in.Revision = state.PolicyRevision
	return s.putEgressPolicy(ctx, state, in, retryDelays)
}

// A missing or older replica is repairable. A conflicting owner, newer
// revision, or another digest at this revision must never be overwritten.
func (s *NetworkController) checkEgressVersion(ctx context.Context, ip string, want cubeegress.PolicyVersion) (bool, error) {
	status, err := s.cubeEgressAdapter.GetPolicy(ctx, ip)
	if cubeegress.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	replicas := status.Replicas()
	for _, got := range replicas {
		if (got.PolicyID != "" && got.PolicyID != want.PolicyID) || got.Revision > want.Revision ||
			(got.Revision == want.Revision && got.Digest != "" && got.Digest != want.Digest) {
			return false, &cubeegress.PermanentError{Status: http.StatusConflict,
				Body: fmt.Sprintf("conflicting policy for %s: owner=%q revision=%d, want owner=%q revision=%d", ip, got.PolicyID, got.Revision, want.PolicyID, want.Revision)}
		}
	}
	return replicas[0] == want && replicas[1] == want, nil
}

// Re-read after ambiguous failures: an HTTP error can mean one or both
// subsystems committed. Retry the same revision within this delivery attempt.
func (s *NetworkController) putEgressPolicy(ctx context.Context, state *managedState, in *cubeegress.PolicyInput, retryDelays []time.Duration) error {
	want := in.Version(state.SandboxID)
	attempts := len(retryDelays) + 1
	ok, err := s.checkEgressVersion(ctx, state.SandboxIP, want)
	// A failed initial read has no write to verify. Background reconciliation
	// retries on the next tick, but still reads back any actual PUT below.
	if err != nil && len(retryDelays) == 0 {
		return err
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if ok || cubeegress.IsPermanent(err) {
			return err
		}
		// Never PUT on a failed read: the remote revision is unknown.
		var putErr error
		if err == nil {
			// Start only after the proxy answers, never while waiting for
			// bootstrap. Reconciliation uses the published state itself;
			// creation and replacement send a private candidate.
			s.mu.Lock()
			if s.states[state.SandboxID] != state {
				if s.egressPublishing == nil {
					s.egressPublishing = make(map[string]struct{})
				}
				s.egressPublishing[state.SandboxID] = struct{}{}
			}
			s.mu.Unlock()
			putErr = s.cubeEgressAdapter.PutPolicy(ctx, state.SandboxIP, cubeegress.SandboxID(state.SandboxID), in)
			if cubeegress.IsPermanent(putErr) {
				return putErr
			}
		}
		ok, err = s.checkEgressVersion(ctx, state.SandboxIP, want)
		if ok || cubeegress.IsPermanent(err) {
			return err
		}
		failure := errors.Join(putErr, err)
		if failure == nil {
			failure = fmt.Errorf("CubeEgress HTTP and stream policies did not confirm revision %d", want.Revision)
		}
		if attempt == attempts {
			return failure
		}
		delay := retryDelays[attempt-1]
		CubeLog.WithContext(ctx).Warnf(
			"network runtime push egress policy failed, retrying: sandbox_id=%s sandbox_ip=%s attempt=%d/%d delay=%s err=%v",
			state.SandboxID, state.SandboxIP, attempt, attempts, delay, failure,
		)
		if err := waitBeforeEgressCreateRetry(ctx, delay); err != nil {
			return err
		}
	}
	return nil
}

func waitBeforeEgressCreateRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var egressCreatePushRetryDelays = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
}

// deleteEgressForState fires DELETE /admin/v1/policies/<ip> at release/cleanup
// time. A failed delete leaves the TAP/state in Cleaning so the maintenance loop
// retries before the sandbox IP can be reused by a different sandbox.
func (s *NetworkController) deleteEgressForState(ctx context.Context, state *persistedState) error {
	if s.cubeEgressAdapter == nil || !s.cubeEgressAdapter.Configured() {
		return nil
	}
	version := cubeegress.PolicyVersion{PolicyID: state.SandboxID, Revision: state.PolicyRevision}
	return s.deleteEgressPolicy(ctx, state.SandboxIP, version)
}

func (s *NetworkController) deleteEgressPolicy(ctx context.Context, sandboxIP string, version cubeegress.PolicyVersion) error {
	if err := s.cubeEgressAdapter.DeletePolicy(ctx, sandboxIP, version); err != nil && !cubeegress.IsNotFound(err) && !errors.Is(err, cubeegress.ErrNotConfigured) {
		return fmt.Errorf("delete CubeEgress policy for sandbox %s ip %s: %w", version.PolicyID, sandboxIP, err)
	}
	if err := s.cubeEgressAdapter.VerifyPolicyAbsent(ctx, sandboxIP); err != nil && !errors.Is(err, cubeegress.ErrNotConfigured) {
		return fmt.Errorf("verify CubeEgress policy absent for sandbox %s ip %s: %w", version.PolicyID, sandboxIP, err)
	}
	return nil
}

// DumpEgressPolicies includes committed policies awaiting recovery, never
// in-flight replacements. Snapshot immutable policies before rendering so a
// large bootstrap never holds the controller lock during hashing.
func (s *NetworkController) DumpEgressPolicies(_ context.Context) (map[string]map[string]any, error) {
	s.mu.Lock()
	if len(s.egressPublishing) != 0 {
		// Bootstrap treats absence as a versioned DELETE. Ask it to retry
		// instead of fencing a PUT that has not reached s.states yet.
		s.mu.Unlock()
		return nil, ErrEgressPublishing
	}
	states := make([]persistedState, 0, len(s.states))
	for _, st := range s.states {
		if st.EgressDelete {
			continue // Do not undo a conditional DELETE during bootstrap.
		}
		states = append(states, st.persistedState)
	}
	s.mu.Unlock()
	out := make(map[string]map[string]any, len(states))
	for _, st := range states {
		input, err := toEgressInput(st.effectivePolicy())
		if err != nil {
			return nil, fmt.Errorf("render sandbox %s policy: %w", st.SandboxID, err)
		}
		if input == nil {
			continue
		}
		input.Revision = st.PolicyRevision
		out[st.SandboxIP] = cubeegress.BuildPolicyBody(st.SandboxID, input)
	}
	return out, nil
}
