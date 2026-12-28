// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/sandboxrestart"
)

var errLivenessRequiresRestartPolicy = errors.New("liveness_probe requires restart policy OnFailure or Always")

// applyRestartPolicy maps restart fields onto the Cubelet request. Restart
// fields are ordinary create fields; there is no feature gate.
func applyRestartPolicy(req *types.CreateCubeSandboxReq, out *cubebox.RunCubeSandboxRequest) error {
	if req == nil || out == nil {
		return nil
	}
	asked := strings.TrimSpace(req.RestartPolicy) != "" || req.RestartBackoff != nil || req.LivenessProbe != nil || containerHasLiveness(req)
	if !asked {
		return nil
	}
	policy, err := normalizeRestartPolicy(req.RestartPolicy)
	if err != nil {
		return err
	}
	out.RestartPolicy = policy
	if req.RestartBackoff != nil {
		out.RestartBackoff = req.RestartBackoff
	}
	for i, cnt := range req.Containers {
		if cnt == nil || cnt.LivenessProbe == nil || i >= len(out.Containers) {
			continue
		}
		out.Containers[i].LivenessProbe = cnt.LivenessProbe
	}
	if req.LivenessProbe != nil && len(out.Containers) > 0 && out.Containers[0].GetLivenessProbe() == nil {
		out.Containers[0].LivenessProbe = req.LivenessProbe
	}
	if policy != sandboxrestart.WireNever {
		clampMaxRestarts(out)
	}
	return nil
}

func clampMaxRestarts(out *cubebox.RunCubeSandboxRequest) {
	if config.GetConfig() == nil || config.GetConfig().CubeletConf == nil {
		return
	}
	capN := config.GetConfig().CubeletConf.MaxRestartsCap
	if capN <= 0 {
		return
	}
	if out.RestartBackoff == nil {
		out.RestartBackoff = &cubebox.RestartBackoffConfig{}
	}
	if out.RestartBackoff.MaxRestarts <= 0 || out.RestartBackoff.MaxRestarts > capN {
		out.RestartBackoff.MaxRestarts = capN
	}
}

// CopyTemplateRestartFields fills policy, backoff and the top-level probe
// the caller left empty. Container probes are copied by the template merge.
func CopyTemplateRestartFields(templateReq, req *types.CreateCubeSandboxReq) {
	if templateReq == nil || req == nil {
		return
	}
	if strings.TrimSpace(req.RestartPolicy) == "" {
		req.RestartPolicy = templateReq.RestartPolicy
	}
	if req.RestartBackoff == nil {
		req.RestartBackoff = templateReq.RestartBackoff
	}
	if req.LivenessProbe == nil {
		req.LivenessProbe = templateReq.LivenessProbe
	}
}

// RestartIntent is what the caller explicitly set before template fields are
// merged in. It lets the caller's explicit Never override an inherited probe.
type RestartIntent struct {
	policy   string
	hasProbe bool
}

// CaptureRestartIntent must run before template merge.
func CaptureRestartIntent(req *types.CreateCubeSandboxReq) RestartIntent {
	if req == nil {
		return RestartIntent{}
	}
	return RestartIntent{
		policy:   strings.TrimSpace(req.RestartPolicy),
		hasProbe: req.LivenessProbe != nil || containerHasLiveness(req),
	}
}

func defaultRestartPolicy() string {
	if c := config.GetConfig(); c != nil && c.CubeletConf != nil {
		if raw := strings.TrimSpace(c.CubeletConf.DefaultRestartPolicy); raw != "" {
			if policy, ok := sandboxrestart.Normalize(raw); ok {
				return sandboxrestart.Display(policy)
			}
		}
	}
	return sandboxrestart.DisplayOnFailure
}

// ForceRestartNever pins an internal build sandbox to Never and drops probes.
func ForceRestartNever(req *types.CreateCubeSandboxReq) {
	if req == nil {
		return
	}
	req.RestartPolicy = sandboxrestart.DisplayNever
	clearRestartProbes(req)
}

func clearRestartProbes(req *types.CreateCubeSandboxReq) {
	req.LivenessProbe = nil
	for _, c := range req.Containers {
		if c != nil {
			c.LivenessProbe = nil
		}
	}
}

// FinalizeRestartFields resolves, normalizes and validates restart fields after
// template merge. An explicit caller Never drops probes inherited from the
// template; a caller-supplied Never with its own probe is rejected.
func FinalizeRestartFields(req *types.CreateCubeSandboxReq, intent RestartIntent) error {
	if req == nil {
		return nil
	}
	if intent.policy != "" {
		policy, err := normalizeRestartPolicy(intent.policy)
		if err != nil {
			return err
		}
		if policy == sandboxrestart.WireNever {
			if intent.hasProbe {
				return errLivenessRequiresRestartPolicy
			}
			clearRestartProbes(req)
			req.RestartPolicy = sandboxrestart.DisplayNever
			return nil
		}
	}
	if strings.TrimSpace(req.RestartPolicy) == "" {
		req.RestartPolicy = defaultRestartPolicy()
	}
	policy, err := normalizeRestartPolicy(req.RestartPolicy)
	if err != nil {
		return err
	}
	req.RestartPolicy = sandboxrestart.Display(policy)
	if policy == sandboxrestart.WireNever && (req.LivenessProbe != nil || containerHasLiveness(req)) {
		return errLivenessRequiresRestartPolicy
	}
	return nil
}

func containerHasLiveness(req *types.CreateCubeSandboxReq) bool {
	for _, c := range req.Containers {
		if c != nil && c.LivenessProbe != nil {
			return true
		}
	}
	return false
}

// normalizeRestartPolicy accepts k8s names and the on-wire RESTART_POLICY_* values.
func normalizeRestartPolicy(raw string) (string, error) {
	policy, ok := sandboxrestart.Normalize(raw)
	if !ok {
		return "", fmt.Errorf("invalid restart policy %q", raw)
	}
	return policy, nil
}
