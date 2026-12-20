// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	dbmodels "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	"github.com/tencentcloud/CubeSandbox/pkgs/kernelcmdline"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeboximages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/sandboxrestart"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

const (
	maxCreateTimeEnvVarsAnnotationBytes = 16 * 1024
	maxMaskRequestHostBytes             = 512
	maskRequestHostPortPlaceholder      = "${PORT}"
)

func checkAndGetReqResource(req *types.CreateCubeSandboxReq) (*selctx.RequestResource, error) {
	res := &selctx.RequestResource{
		Cpu: resource.MustParse("0"),
		Mem: resource.MustParse("0"),
	}
	cpu, mem, err := getReqResource(req)
	if err != nil {
		return nil, err
	}

	res.Cpu = cpu
	res.Mem = mem

	if req.Annotations[constants.CubeAnnotationsSystemDiskSize] != "" {
		var err error
		res.SystemDiskSize, err = strconv.ParseInt(req.Annotations[constants.CubeAnnotationsSystemDiskSize], 10, 64)
		if err != nil {
			return nil, ret.Errorf(errorcode.ErrorCode_MasterParamsError, "%s", err)
		}
	}
	if req.Annotations[constants.CubeAnnotationsFallbackToSlowPath] == "true" {
		res.EnableSlowPath = true
	}

	if req.Annotations != nil {
		_, hasTemplateID := req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
		hasTemplateVersion := constants.HasAppSnapshotTemplateVersion(req.Annotations)
		if hasTemplateID && hasTemplateVersion {

			res.TemplateID = req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
			if len(req.DistributionScope) > 0 {
				res.TemplateNodeScope = append([]string(nil), req.DistributionScope...)
				res.EnforceSnapshotStorage = true
			}
		}
		if strings.EqualFold(strings.TrimSpace(req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal]), "true") {
			res.AllowNonLocalTemplate = true
			res.EnforceSnapshotStorage = false
			if len(req.DistributionScope) > 0 && len(res.TemplateNodeScope) == 0 {
				res.TemplateNodeScope = append([]string(nil), req.DistributionScope...)
			}
		}
	}

	return res, nil
}

// RequestResources exposes checkAndGetReqResource for restore placement.
func RequestResources(req *types.CreateCubeSandboxReq) (*selctx.RequestResource, error) {
	return checkAndGetReqResource(req)
}

func checkParam(req *types.CreateCubeSandboxReq) error {
	if req.Request == nil {
		return ret.Err(errorcode.ErrorCode_MasterParamsError, "requestID is nil")
	}

	if len(req.Containers) == 0 {
		return ret.Err(errorcode.ErrorCode_MasterParamsError, "containers param is nil")
	}

	return validateCubeNetworkConfig(req.CubeNetworkConfig)
}

func validateCubeNetworkConfig(cfg *types.CubeNetworkConfig) error {
	if err := ValidateCubeNetworkConfig(cfg); err != nil {
		return ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}
	return nil
}

// ValidateCubeNetworkConfig checks the effective policy for templates, sandbox
// creation (after merging template and request), and in-place updates.
func ValidateCubeNetworkConfig(cfg *types.CubeNetworkConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.MaskRequestHost != nil {
		if err := validateMaskRequestHost(*cfg.MaskRequestHost); err != nil {
			return err
		}
	}
	names := make(map[string]int, len(cfg.Rules))
	for i, rule := range cfg.Rules {
		if rule == nil || strings.TrimSpace(rule.Name) == "" {
			return fmt.Errorf("network.rules[%d].name is required", i)
		}
		if first, exists := names[rule.Name]; exists {
			return fmt.Errorf("network.rules[%d].name duplicates network.rules[%d].name", i, first)
		}
		names[rule.Name] = i
		if err := validateEgressRule(rule, i); err != nil {
			return err
		}
	}
	return validateAllowOutAndRules(cfg)
}

func validateEgressRule(rule *types.EgressRule, index int) error {
	if err := validateEgressRuleMatch(rule.Match, index); err != nil {
		return err
	}
	action := rule.Action
	if action == nil {
		return nil
	}
	if action.Audit != nil {
		switch *action.Audit {
		case "metadata", "full", "none":
		default:
			return fmt.Errorf("network.rules[%d].action.audit must be metadata, full or none", index)
		}
	}
	for j, inj := range action.Inject {
		if inj == nil || inj.Header == "" || inj.Secret == "" {
			return fmt.Errorf("network.rules[%d].action.inject[%d] requires non-empty header and secret", index, j)
		}
	}
	return nil
}

// An omitted scheme includes HTTPS, so an IP Host requires explicit HTTP.
// SNI is a TLS name and can only match when HTTPS is possible.
func validateEgressRuleMatch(match *types.EgressRuleMatch, index int) error {
	if match == nil {
		return nil
	}
	if singleHost(match.Host) == "0.0.0.0" {
		return fmt.Errorf("network.rules[%d].match.host must not target 0.0.0.0", index)
	}
	if match.Port != nil {
		if *match.Port < 1 || *match.Port > 65535 {
			return fmt.Errorf("network.rules[%d].match.port must be in [1, 65535], got %d", index, *match.Port)
		}
		if match.Scheme == nil {
			return fmt.Errorf("network.rules[%d].match.port requires match.scheme to be set", index)
		}
	}
	var scheme string
	if match.Scheme != nil {
		scheme = strings.ToLower(strings.TrimSpace(*match.Scheme))
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("network.rules[%d].match.scheme must be 'http' or 'https', got %q", index, *match.Scheme)
		}
	}
	if match.Host != nil {
		if !validMatchHostPort(*match.Host, scheme, match.Port) {
			return fmt.Errorf("network.rules[%d].match.host port requires match.scheme and must equal match.port or its scheme default", index)
		}
		host, _, _ := strings.Cut(*match.Host, ":")
		if ip, err := netip.ParseAddr(strings.TrimSuffix(host, "/32")); err == nil && ip.Is4() {
			if scheme != "http" {
				return fmt.Errorf("network.rules[%d].match.host with an IP address requires match.scheme 'http'", index)
			}
		} else if !validRuleDomain(host) {
			return fmt.Errorf("network.rules[%d].match.host must be a domain, wildcard or single IPv4 address", index)
		}
	}
	if match.SNI != nil {
		if scheme == "http" {
			return fmt.Errorf("network.rules[%d].match.sni is not supported with match.scheme 'http'", index)
		}
		if !validRuleDomain(*match.SNI) {
			return fmt.Errorf("network.rules[%d].match.sni must be a domain or wildcard", index)
		}
	}
	for j, method := range match.Method {
		if method == "" {
			return fmt.Errorf("network.rules[%d].match.method[%d] must not be empty", index, j)
		}
	}
	return nil
}

func validRuleDomain(value string) bool {
	return value == "*" || validEgressDomain(value)
}

func validEgressDomain(value string) bool {
	domain := strings.TrimSuffix(value, ".")
	// Reject non-ASCII before case folding can turn it into a valid label.
	if len(domain) > 253 || strings.IndexFunc(domain, func(r rune) bool { return r > 127 }) >= 0 {
		return false
	}
	domain = strings.TrimPrefix(domain, "*.")
	if strings.Trim(domain, "0123456789.") == "" {
		return false
	}
	for _, label := range strings.Split(strings.ToLower(domain), ".") {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return true
}

// Compare the suffix before singleHost removes it for steering. A rule with
// neither scheme nor port selects both 80 and 443, not a single authority.
func validMatchHostPort(raw, scheme string, port *int) bool {
	name, suffix, found := strings.Cut(raw, ":")
	if !found {
		return true
	}
	if name == "" {
		return false
	}
	if port != nil {
		return suffix == strconv.Itoa(*port)
	}
	return scheme == "http" && suffix == "80" || scheme == "https" && suffix == "443"
}

// A single zero address is reserved for wildcard steering. Network prefixes
// such as 0.0.0.0/0 and 0.0.0.0/8 are ordinary CIDRs, not this sentinel.
func singleHost(raw *string) string {
	if raw == nil {
		return ""
	}
	host := strings.TrimSpace(*raw)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if net.ParseIP(host) == nil {
		host, _, _ = strings.Cut(host, ":")
	}
	return strings.TrimSuffix(strings.TrimSuffix(host, "/32"), ".")
}

func isPortScopedTarget(target string) bool {
	addr, _, _ := strings.Cut(target, "/")
	return strings.Contains(target, ":") && !(strings.Contains(addr, ":") && net.ParseIP(addr) != nil)
}

func validateAllowOutAndRules(cfg *types.CubeNetworkConfig) error {
	denyAll := cfg.AllowInternetAccess != nil && !*cfg.AllowInternetAccess
	for _, raw := range cfg.DenyOut {
		target := strings.TrimSpace(raw)
		if isPortScopedTarget(target) {
			return fmt.Errorf("invalid deny_out target %q: deny_out does not support port-scoped targets", target)
		}
		denyAll = denyAll || target == "0.0.0.0/0"
	}
	portSchemes := make(map[int]string)
	type tcpGrant struct {
		host string
		port int
	}
	tcpGrants := make(map[tcpGrant]string)
	addPortScheme := func(port int, scheme, source string) error {
		if existing, ok := portSchemes[port]; ok {
			if existing != scheme {
				return fmt.Errorf("%s: conflicting L7 schemes on port %d (%q vs %q)", source, port, existing, scheme)
			}
			return nil
		}
		portSchemes[port] = scheme
		return nil
	}

	for _, raw := range cfg.AllowOut {
		target := strings.TrimSpace(raw)
		if singleHost(&target) == "0.0.0.0" {
			return fmt.Errorf("invalid allow_out target %q: 0.0.0.0 is reserved", target)
		}
		if isPortScopedTarget(target) {
			parts := strings.Split(target, ":")
			host := parts[0]
			if h, pfx, hasSlash := strings.Cut(host, "/"); hasSlash {
				if pfx != "32" || net.ParseIP(h) == nil || net.ParseIP(h).To4() == nil {
					return fmt.Errorf("invalid allow_out target %q: port-scoped target must be a single IPv4 address or domain", target)
				}
				host = h
			}
			if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
				switch len(parts) {
				case 2:
					if !strings.EqualFold(parts[1], "icmp") {
						return fmt.Errorf("invalid allow_out target %q: want <ip>:<port>:tcp|udp or <ip>:icmp", target)
					}
				case 3:
					p, err := strconv.Atoi(parts[1])
					proto := strings.ToLower(parts[2])
					if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != parts[1] || (proto != "tcp" && proto != "udp") {
						return fmt.Errorf("invalid allow_out target %q: IP port-scoped protocol must be tcp or udp with port 1-65535", target)
					}
					if proto == "tcp" {
						tcpGrants[tcpGrant{host, p}] = target
					}
				default:
					return fmt.Errorf("invalid allow_out target %q", target)
				}
				continue
			}
			// Domain port-scoped target: must be `<domain>:<port>:http|https`.
			if len(parts) != 3 || host == "" {
				return fmt.Errorf("invalid allow_out target %q: domain port-scoped targets must be <domain>:<port>:http|https", target)
			}
			if !validEgressDomain(host) {
				return fmt.Errorf("invalid allow_out domain %q", host)
			}
			p, err := strconv.Atoi(parts[1])
			scheme := strings.ToLower(parts[2])
			if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != parts[1] {
				return fmt.Errorf("invalid allow_out target %q: port must be in 1-65535", target)
			}
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("invalid allow_out target %q: domain port-scoped protocol must be http or https", target)
			}
			if err := addPortScheme(p, scheme, fmt.Sprintf("allow_out %q", target)); err != nil {
				return err
			}
			continue
		}
		// Plain target: IP/CIDR vs bare domain.
		if strings.Contains(target, "/") || net.ParseIP(target) != nil {
			continue
		}
		if !validEgressDomain(target) {
			return fmt.Errorf("invalid allow_out domain %q", target)
		}
		if err := addPortScheme(80, "http", fmt.Sprintf("allow_out %q", target)); err != nil {
			return err
		}
		if err := addPortScheme(443, "https", fmt.Sprintf("allow_out %q", target)); err != nil {
			return err
		}
	}

	// Only allow_out domains require deny-all. Rule ports also steer traffic,
	// but unrelated hosts on those ports use the sandbox IP policy.
	if len(portSchemes) != 0 && !denyAll {
		return fmt.Errorf("when specifying allowed domains in allow_out, you must disable public outbound traffic or include '0.0.0.0/0' in deny_out to block all other traffic")
	}

	// Overlapping domains are resolved by CubeEgress, without sorting rules.
	// Only the scheme must be unambiguous for each steered port.
	for i, rule := range cfg.Rules {
		if rule == nil {
			continue
		}
		var scheme string
		if rule.Match != nil && rule.Match.Scheme != nil {
			scheme = strings.ToLower(strings.TrimSpace(*rule.Match.Scheme))
		}
		source := fmt.Sprintf("network.rules[%d]", i)
		var host string
		if rule.Match != nil {
			host = singleHost(rule.Match.Host)
		}
		addRulePort := func(port int, scheme string) error {
			// Only Host can name an IP that overlaps a TCP passthrough grant.
			if target, ok := tcpGrants[tcpGrant{host, port}]; ok {
				return fmt.Errorf("allow_out entry %q conflicts with %s: TCP passthrough and L7 steering share the same IP and port", target, source)
			}
			return addPortScheme(port, scheme, source)
		}
		if rule.Match != nil && rule.Match.Port != nil {
			if err := addRulePort(*rule.Match.Port, scheme); err != nil {
				return err
			}
			continue
		}
		if scheme == "" || scheme == "http" {
			if err := addRulePort(80, "http"); err != nil {
				return err
			}
		}
		if scheme == "" || scheme == "https" {
			if err := addRulePort(443, "https"); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateMaskRequestHost(value string) error {
	invalid := func(reason string) error {
		return fmt.Errorf("network.maskRequestHost is invalid: %s", reason)
	}

	if value == "" {
		return invalid("value must not be empty")
	}
	if len(value) > maxMaskRequestHostBytes {
		return invalid("value is too long")
	}
	if strings.TrimSpace(value) != value {
		return invalid("whitespace and control characters are not allowed")
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return invalid("whitespace and control characters are not allowed")
		}
	}

	expanded := strings.ReplaceAll(value, maskRequestHostPortPlaceholder, "65535")
	if strings.Contains(expanded, "${") {
		return invalid("only the ${PORT} placeholder is supported")
	}
	if strings.HasSuffix(expanded, ":") {
		return invalid("port must not be empty")
	}
	if strings.Count(expanded, ":") > 1 && !strings.HasPrefix(expanded, "[") {
		return invalid("IPv6 hosts must use brackets")
	}
	authority, err := url.Parse("//" + expanded)
	if err != nil || authority.Host == "" || authority.User != nil ||
		authority.Path != "" || authority.RawQuery != "" || authority.Fragment != "" {
		return invalid("expected a valid host or host:port authority")
	}
	host := authority.Hostname()
	if host == "" || !isASCII(host) {
		return invalid("host must be non-empty ASCII")
	}
	if port := authority.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return invalid("port must be between 1 and 65535")
		}
	}

	return nil
}

func isASCII(value string) bool {
	for _, r := range value {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func getReqResource(req *types.CreateCubeSandboxReq) (cpu, mem resource.Quantity, err error) {
	cpu = resource.MustParse("0")
	mem = resource.MustParse("0")

	for _, ctr := range req.Containers {
		if ctr.Resources == nil {
			err = ret.Err(errorcode.ErrorCode_MasterParamsError, "request Resources nil")
			break
		}
		ctncpuQuantity, cpuErr := resource.ParseQuantity(ctr.Resources.Cpu)
		if cpuErr != nil {
			err = fmt.Errorf("parse container %q cpu limit: %w", ctr.Name, cpuErr)
			break
		}
		ctnmemQuantity, memErr := resource.ParseQuantity(ctr.Resources.Mem)
		if memErr != nil {
			err = fmt.Errorf("parse container %q mem limit: %w", ctr.Name, memErr)
			break
		}
		cpu.Add(ctncpuQuantity)
		mem.Add(ctnmemQuantity)
	}

	if err != nil {
		return cpu, mem, err
	}

	if cfg := config.GetConfig(); cfg != nil && cfg.Scheduler != nil {
		if cpu.Cmp(cfg.Scheduler.MaxMvmCPURes()) >= 0 {
			return cpu, mem, ret.Errorf(errorcode.ErrorCode_MasterParamsError, "request Resources cpu[%dm] is invalid",
				cpu.MilliValue())
		}
		if mem.Cmp(cfg.Scheduler.MaxMvmMemoryRes()) >= 0 {
			return cpu, mem, ret.Errorf(errorcode.ErrorCode_MasterParamsError, "request Resources  mem[%dKB] is invalid",
				mem.Value()/1024)
		}
	}
	return cpu, mem, err
}

// resolveTimeoutSeconds normalizes client timeout + server default.
// See docs/guide/lifecycle.md — Timeout semantics (canonical).
func resolveTimeoutSeconds(clientTimeout *int, serverDefault int) (int, error) {
	switch {
	case clientTimeout == nil:
		if serverDefault > 0 {
			return serverDefault, nil
		}
		return types.NeverTimeout, nil
	case *clientTimeout < 0:
		return types.NeverTimeout, nil
	default:
		return *clientTimeout, nil
	}
}

func ConstructCubeletReq(ctx context.Context, req *types.CreateCubeSandboxReq) (*cubebox.RunCubeSandboxRequest, error) {
	if err := checkParam(req); err != nil {
		return nil, err
	}
	log.G(ctx).Infof("[hostdir] ConstructCubeletReq: annotation_count=%d volumes_before_inject=%d",
		len(req.Annotations), len(req.Volumes))

	// Normalize the sandbox idle timeout into a concrete value.
	timeoutSeconds, err := resolveTimeoutSeconds(req.Timeout, config.GetConfig().CubeletConf.DefaultTimeoutInsec)
	if err != nil {
		return nil, err
	}
	req.Timeout = &timeoutSeconds

	out := &cubebox.RunCubeSandboxRequest{
		RequestID:         req.RequestID,
		SnapshotMode:      snapshotmode.Normalize(req.SnapshotMode).String(),
		Labels:            stripUserCubeMasterLabels(req.Labels),
		InstanceType:      req.InstanceType,
		NetworkType:       req.NetworkType,
		Annotations:       make(map[string]string),
		RuntimeHandler:    req.RuntimeHandler,
		Namespace:         req.Namespace,
		CubeNetworkConfig: mapCubeNetworkConfig(req.CubeNetworkConfig),
	}
	if !IsEvacuationReplay(ctx) {
		// Pre-generate the idle policy ID so Cubelet arms its per-sandbox timer
		// immediately on Create and Master persists the exact same ID in Redis.
		out.Annotations[idleAnnoPolicyID] = uuid.NewString()
		out.Annotations[idleAnnoTimeoutSeconds] = strconv.Itoa(timeoutSeconds)
	}
	if b, ok, err := constants.OptionalSnapshotBackend(req.Backend); err == nil && ok {
		out.Backend = b
		out.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
	log.G(ctx).Infof(
		"ConstructCubeletReq: instance_type=%s network_type=%s cube_network_config=%s",
		req.InstanceType,
		req.NetworkType,
		formatConstructCubeNetworkConfig(out.CubeNetworkConfig),
	)

	err = checkAndGetAnnotation(req, out)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}

	if err = injectHostDirMounts(ctx, req); err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}
	log.G(ctx).Infof("[hostdir] ConstructCubeletReq: volumes_after_inject=%d", len(req.Volumes))

	if err = injectPluginVolumeMounts(ctx, req); err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}

	injectEnvdSidecar(ctx, req, out)

	if err = checkAndGetVolumes(req, out); err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}
	if sourceMetadata, ok := req.Annotations[AnnotationPluginVolumeSources]; ok {
		out.Annotations[AnnotationPluginVolumeSources] = sourceMetadata
	} else {
		delete(out.Annotations, AnnotationPluginVolumeSources)
	}
	// Sync any annotations added by checkAndGetVolumes (e.g. plugin-volume-sources)
	// into the outgoing RunCubeSandboxRequest. Do not re-add keys
	// checkAndGetAnnotation already dropped (pause / restore-base).
	for k, v := range req.Annotations {
		if rejectUserCubeMasterAnnotation(k) {
			continue
		}
		if _, exists := out.Annotations[k]; !exists {
			out.Annotations[k] = v
		}
	}

	if err = checkAndGetContainers(req, out); err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}

	if err = getExposedPorts(req, out); err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}
	if err = applyRestartPolicy(req, out); err != nil {
		return nil, ret.Err(errorcode.ErrorCode_MasterParamsError, err.Error())
	}

	return out, nil
}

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
	policy, ok := normalizeRestartPolicy(req.RestartPolicy)
	if !ok {
		return fmt.Errorf("invalid restart policy %q", req.RestartPolicy)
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

func containerHasLiveness(req *types.CreateCubeSandboxReq) bool {
	for _, c := range req.Containers {
		if c != nil && c.LivenessProbe != nil {
			return true
		}
	}
	return false
}

// ValidateRestartLiveness rejects a Never policy combined with a liveness
// probe. A probe under Never can never restart the sandbox, so it would only
// kill it; refusing the request is clearer than silently ignoring the probe.
// The caller decides the transport status; CubeMaster maps the error to
// MasterParamsError (130400) and CubeAPI surfaces that as HTTP 400.
//
// The check runs after template merge, so a probe contributed by a template
// is considered too.
func ValidateRestartLiveness(req *types.CreateCubeSandboxReq) error {
	if req == nil {
		return nil
	}
	policy, ok := normalizeRestartPolicy(req.RestartPolicy)
	if !ok || policy != sandboxrestart.WireNever {
		return nil
	}
	if req.LivenessProbe != nil || containerHasLiveness(req) {
		return fmt.Errorf("liveness_probe requires restart policy OnFailure or Always")
	}
	return nil
}

// normalizeRestartPolicy accepts k8s names and the on-wire RESTART_POLICY_* values.
func normalizeRestartPolicy(raw string) (string, bool) {
	return sandboxrestart.Normalize(raw)
}

func mapCubeNetworkConfig(in *types.CubeNetworkConfig) *cubebox.CubeNetworkConfig {
	if in == nil {
		return nil
	}
	out := &cubebox.CubeNetworkConfig{
		AllowOut: append([]string(nil), in.AllowOut...),
		DenyOut:  append([]string(nil), in.DenyOut...),
		Rules:    mapEgressRules(in.Rules),
	}
	if in.AllowInternetAccess != nil {
		allowInternetAccess := *in.AllowInternetAccess
		out.AllowInternetAccess = &allowInternetAccess
	}
	return out
}

func mapEgressRules(in []*types.EgressRule) []*cubebox.EgressRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]*cubebox.EgressRule, 0, len(in))
	for _, r := range in {
		if r == nil {
			continue
		}
		out = append(out, &cubebox.EgressRule{
			Name:   r.Name,
			Match:  mapEgressRuleMatch(r.Match),
			Action: mapEgressRuleAction(r.Action),
		})
	}
	return out
}

func mapEgressRuleMatch(in *types.EgressRuleMatch) *cubebox.EgressRuleMatch {
	if in == nil {
		return nil
	}
	out := &cubebox.EgressRuleMatch{
		Sni:    in.SNI,
		Host:   in.Host,
		Method: append([]string(nil), in.Method...),
		Path:   in.Path,
		Scheme: in.Scheme,
	}
	if in.Port != nil {
		p := int32(*in.Port)
		out.Port = &p
	}
	return out
}

func mapEgressRuleAction(in *types.EgressRuleAction) *cubebox.EgressRuleAction {
	if in == nil {
		return nil
	}
	out := &cubebox.EgressRuleAction{
		Allow: in.Allow,
		Audit: in.Audit,
	}
	if len(in.Inject) > 0 {
		out.Inject = make([]*cubebox.EgressRuleInject, 0, len(in.Inject))
		for _, inj := range in.Inject {
			if inj == nil {
				continue
			}
			out.Inject = append(out.Inject, &cubebox.EgressRuleInject{
				Header: inj.Header,
				Secret: inj.Secret,
				Format: inj.Format,
			})
		}
	}
	return out
}

func formatConstructCubeNetworkConfig(in *cubebox.CubeNetworkConfig) string {
	if in == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	allowInternetAccess := "default(true)"
	if in.AllowInternetAccess != nil {
		allowInternetAccess = fmt.Sprintf("%t", in.GetAllowInternetAccess())
	}
	return fmt.Sprintf("allow_internet_access=%s allow_out=%v deny_out=%v rules=%d", allowInternetAccess, in.GetAllowOut(), in.GetDenyOut(), len(in.GetRules()))
}

func appendExposedPortIfMissing(out *cubebox.RunCubeSandboxRequest, port int64) {
	for _, existing := range out.ExposedPorts {
		if existing == port {
			return
		}
	}
	out.ExposedPorts = append(out.ExposedPorts, port)
}

func getExposedPorts(req *types.CreateCubeSandboxReq, out *cubebox.RunCubeSandboxRequest) error {

	if config.GetConfig().CubeletConf.EnableExposedPort {
		var tmpExposedPorts []string

		if ports, ok := req.Annotations[constants.AnnotationsExposedPort]; ok {
			tmpExposedPorts = strings.Split(ports, ":")
		} else {

			tmpExposedPorts = config.GetConfig().CubeletConf.ExposedPortList
		}

		for _, p := range tmpExposedPorts {
			v, err := strconv.ParseInt(p, 10, 64)
			if err != nil {
				return ret.Errorf(errorcode.ErrorCode_MasterParamsError, "com.exposed_ports:%s,invalid:%v", p, err.Error())
			}
			appendExposedPortIfMissing(out, v)
		}
		if len(out.GetExposedPorts()) <= 0 {
			return ret.Errorf(errorcode.ErrorCode_MasterParamsError, "com.exposed_ports is empty")
		}
	}
	return nil
}

func checkAndGetContainers(req *types.CreateCubeSandboxReq, out *cubebox.RunCubeSandboxRequest) error {

	for i, cnt := range req.Containers {
		if cnt.Resources == nil {
			return errors.New("request Resources nil")
		}
		if cnt.Image == nil {
			return errors.New("request Image nil")
		}
		if cnt.SecurityContext == nil {
			cnt.SecurityContext = &types.ContainerSecurityContext{}
		}
		c := &cubebox.ContainerConfig{
			Id:         cnt.Id,
			Name:       cnt.Name,
			Command:    cnt.Command,
			Args:       cnt.Args,
			WorkingDir: cnt.WorkingDir,
			Resources: &cubebox.Resource{
				Cpu: cnt.Resources.Cpu,
				Mem: cnt.Resources.Mem,
			},
			Sysctls:     cnt.Sysctls,
			Annotations: map[string]string{},
			Lifecycle:   cnt.Lifecycle,
		}
		if err := checkAndGetImageSpec(c, cnt); err != nil {
			return err
		}
		if cnt.Resources.Limit != nil {
			c.Resources.CpuLimit = cnt.Resources.Limit.Cpu
			c.Resources.MemLimit = cnt.Resources.Limit.Mem
		}
		if cnt.RLimit != nil {
			c.RLimit = &cubebox.RLimit{
				NoFile: cnt.RLimit.NoFile,
			}
		}
		for _, e := range cnt.Envs {
			c.Envs = append(c.Envs, &cubebox.KeyValue{Key: e.Key, Value: e.Value})
		}
		if err := checkAndGetSyscalls(c, cnt); err != nil {
			return err
		}
		if err := checkAndGetSecurityContext(c, cnt); err != nil {
			return err
		}
		if err := checkAndGetVolumeMounts(c, cnt, req.Volumes); err != nil {
			return err
		}
		if err := checkAndGethostDns(c, cnt); err != nil {
			return err
		}
		if err := checkAndGetProbe(c, cnt); err != nil {
			return err
		}
		if err := checkAndGetContainerAnnotation(c, cnt, i == 0); err != nil {
			return err
		}
		if err := checkAndGetContainerHooks(c, cnt); err != nil {
			return err
		}
		out.Containers = append(out.Containers, c)
	}
	return nil
}

func checkAndGetImageSpec(c *cubebox.ContainerConfig, cnt *types.Container) error {
	if cnt.Image == nil {
		return errors.New("request Image nil")
	}
	c.Image = &cubeboximages.ImageSpec{
		Image:        cnt.Image.Image,
		StorageMedia: cnt.Image.StorageMedia,
		Annotations:  cnt.Image.Annotations,
	}
	if cnt.Image.Annotations == nil {
		cnt.Image.Annotations = make(map[string]string)
		c.Image.Annotations = cnt.Image.Annotations
	}
	if cnt.Image.Name != "" {
		c.Image.Annotations[constants.CubeAnnotationsImageName] = cnt.Image.Name
	}
	if cnt.Image.Token != "" {
		c.Image.Annotations[constants.CubeAnnotationsImageToken] = cnt.Image.Token
	}

	if cnt.Image.StorageMedia == "nfs" {
		return errors.New("nfs rootfs images are not supported")
	}
	return nil
}

// ValidateVMKernelCmdline validates and normalizes the guest kernel cmdline
// annotation using the shared pkgs/kernelcmdline policy.
func ValidateVMKernelCmdline(raw string) (string, error) {
	return kernelcmdline.Validate(raw)
}

func checkAndGetContainerAnnotation(c *cubebox.ContainerConfig, cnt *types.Container,
	isFirst bool) error {
	// This annotation is outside the cube.master.* namespace and is not passed
	// through by the generic annotation filter; validate it before CubeShim sees it.
	if raw, ok := cnt.Annotations[constants.CubeAnnotationVMKernelCmdlineAppend]; ok {
		// The cmdline is sandbox-wide and only first-container annotations are copied,
		// so a value on any other container would be silently dropped.
		if !isFirst {
			return fmt.Errorf("annotation %q must be set on the first container; "+
				"the guest kernel command line is sandbox-wide",
				constants.CubeAnnotationVMKernelCmdlineAppend)
		}
		filtered, err := ValidateVMKernelCmdline(raw)
		if err != nil {
			return err
		}
		if filtered != "" {
			c.Annotations[constants.CubeAnnotationVMKernelCmdlineAppend] = filtered
		}
	}

	for k, v := range cnt.Annotations {

		if !strings.HasPrefix(k, "cube.") &&
			!strings.HasPrefix(k, constants.AnnotationsNetID) &&
			!strings.HasPrefix(k, constants.AnnotationsInvokePort) &&
			!strings.HasPrefix(k, constants.AnnotationsExposedPort) &&
			!strings.HasPrefix(k, constants.AnnotationsVIPs) {
			c.Annotations[k] = v
		}

		if strings.HasPrefix(k, constants.CubeAnnotationsPrefix) {
			c.Annotations[k] = v
		}

	}
	return nil
}
func checkAndGetSyscalls(c *cubebox.ContainerConfig, cnt *types.Container) error {
	for _, e := range cnt.Syscalls {
		sys := &cubebox.SysCall{
			Names:  e.Names,
			Action: e.Action,
			Errno:  e.Errno,
		}
		if e.Args != nil {
			for _, a := range e.Args {
				sys.Args = append(sys.Args, &cubebox.LinuxSeccompArg{
					Index: a.Index, Value: a.Value, ValueTwo: a.ValueTwo, Op: a.Op,
				})
			}
		}
		c.Syscalls = append(c.Syscalls, sys)

	}

	return nil
}
func checkAndGetSecurityContext(c *cubebox.ContainerConfig, cnt *types.Container) error {
	c.SecurityContext = &cubebox.ContainerSecurityContext{
		ReadonlyRootfs: utils.SafeValue(cnt.SecurityContext.ReadonlyRootfs),
		RunAsUsername:  utils.SafeValue(cnt.SecurityContext.RunAsUsername),
		NoNewPrivs:     utils.SafeValue(cnt.SecurityContext.NoNewPrivs),
		Privileged:     utils.SafeValue(cnt.SecurityContext.Privileged),
	}

	if utils.SafeValue(cnt.SecurityContext).RunAsUser != nil {
		c.SecurityContext.RunAsUser = &cubebox.Int64Value{
			Value: cnt.SecurityContext.RunAsUser.Value,
		}
	}
	if utils.SafeValue(cnt.SecurityContext).RunAsGroup != nil {
		c.SecurityContext.RunAsGroup = &cubebox.Int64Value{
			Value: cnt.SecurityContext.RunAsGroup.Value,
		}
	}
	if utils.SafeValue(cnt.SecurityContext).Capabilities != nil {
		c.SecurityContext.Capabilities = &cubebox.Capability{
			AddCapabilities:        cnt.SecurityContext.Capabilities.AddCapabilities,
			DropCapabilities:       cnt.SecurityContext.Capabilities.DropCapabilities,
			AddAmbientCapabilities: cnt.SecurityContext.Capabilities.AddAmbientCapabilities,
		}
	}
	return nil
}

func checkAndGethostDns(c *cubebox.ContainerConfig, cnt *types.Container) error {
	if cnt.DnsConfig != nil {
		c.DnsConfig = &cubebox.DNSConfig{
			Servers:  cnt.DnsConfig.Servers,
			Searches: cnt.DnsConfig.Searches,
			Options:  cnt.DnsConfig.Options,
		}
	}
	if cnt.HostAliases != nil {
		for _, a := range cnt.HostAliases {
			c.HostAliases = append(c.HostAliases, &cubebox.HostAlias{
				Ip:        a.Ip,
				Hostnames: a.Hostnames,
			})
		}
	}
	return nil
}

func hostDirVolumeNames(volumes []*types.Volume) map[string]bool {
	names := make(map[string]bool)
	for _, v := range volumes {
		if v != nil && v.VolumeSource != nil && v.VolumeSource.HostDirVolumeSources != nil {
			names[v.Name] = true
		}
	}
	return names
}

func checkAndGetVolumeMounts(c *cubebox.ContainerConfig, cnt *types.Container, volumes []*types.Volume) error {
	hdvNames := hostDirVolumeNames(volumes)
	for _, e := range cnt.VolumeMounts {
		if e.Name == "" || e.ContainerPath == "" {
			return errors.New("VolumeMounts error")
		}

		if hdvNames[e.Name] {
			e.Propagation = cubebox.MountPropagation_PROPAGATION_PRIVATE
			e.Exec = false
			if e.Readonly {
				e.RecursiveReadOnly = true
			}
		}
	}
	c.VolumeMounts = cnt.VolumeMounts
	return nil
}

func checkAndGetProbe(c *cubebox.ContainerConfig, cnt *types.Container) error {
	if cnt.Probe != nil {
		if cnt.Probe.ProbeHandler == nil {
			return errors.New("ProbeHandler is nil")
		}
		c.Probe = &cubebox.Probe{
			PeriodMs:         cnt.Probe.PeriodMs,
			SuccessThreshold: cnt.Probe.SuccessThreshold,
			FailureThreshold: cnt.Probe.FailureThreshold,
			ProbeHandler:     &cubebox.ProbeHandler{},
			ProbeTimeoutMs:   cnt.Probe.ProbeTimeoutMs,
		}
		handleProbeHandler(c.GetProbe().GetProbeHandler(), cnt.Probe.ProbeHandler)
		if cnt.Probe.InitialDelaySeconds != 0 {
			c.Probe.InitialDelayMs = cnt.Probe.InitialDelaySeconds * 1000
		}
		if cnt.Probe.TimeoutSeconds != 0 {
			c.Probe.TimeoutMs = cnt.Probe.TimeoutSeconds * 1000
		}
		if cnt.Probe.InitialDelayMs != 0 {
			c.Probe.InitialDelayMs = cnt.Probe.InitialDelayMs
		}
		if cnt.Probe.TimeoutMs != 0 {
			c.Probe.TimeoutMs = cnt.Probe.TimeoutMs
		}
	}
	handlePrestop(&c.Prestop, cnt.Prestop)
	handlePoststop(&c.Poststop, cnt.Poststop)
	return nil
}

func handleProbeHandler(handler *cubebox.ProbeHandler, cntProbeHandler *types.ProbeHandler) {
	if cntProbeHandler.TCPSocket != nil {
		handler.TcpSocket = &cubebox.TCPSocketAction{
			Port: cntProbeHandler.TCPSocket.Port,
			Host: cntProbeHandler.TCPSocket.Host,
		}
	} else if cntProbeHandler.Ping != nil {
		handler.Ping = &cubebox.PingAction{
			Udp: cntProbeHandler.Ping.Udp,
		}
	} else if cntProbeHandler.HttpGet != nil {
		handler.HttpGet = &cubebox.HTTPGetAction{
			Port: cntProbeHandler.HttpGet.Port,
			Host: cntProbeHandler.HttpGet.Host,
			Path: cntProbeHandler.HttpGet.Path,
		}
		if cntProbeHandler.HttpGet.HttpHeaders != nil {
			headers := make([]*cubebox.HTTPHeader, len(cntProbeHandler.HttpGet.HttpHeaders))
			for i, header := range cntProbeHandler.HttpGet.HttpHeaders {
				headers[i] = &cubebox.HTTPHeader{
					Name:  header.Name,
					Value: header.Value,
				}
			}
			handler.HttpGet.HttpHeaders = headers
		}
	}
}

func handlePoststop(dst **cubebox.PostStop, src *types.PostStop) {
	if src != nil && src.LifecyleHandler != nil && src.LifecyleHandler.HttpGet != nil {
		*dst = &cubebox.PostStop{
			TimeoutMs: src.TimeoutMs,
			LifecyleHandler: &cubebox.LifecycleHandler{
				HttpGet: &cubebox.HTTPGetAction{
					Port: src.LifecyleHandler.HttpGet.Port,
					Host: src.LifecyleHandler.HttpGet.Host,
					Path: src.LifecyleHandler.HttpGet.Path,
				},
			},
		}
		if src.LifecyleHandler.HttpGet.HttpHeaders != nil {
			for _, header := range src.LifecyleHandler.HttpGet.HttpHeaders {
				(*dst).LifecyleHandler.HttpGet.HttpHeaders = append((*dst).LifecyleHandler.HttpGet.HttpHeaders,
					&cubebox.HTTPHeader{
						Name:  header.Name,
						Value: header.Value,
					})
			}
		}
	}
}

func handlePrestop(dst **cubebox.PreStop, src *types.PreStop) {
	if src != nil && src.LifecyleHandler != nil && src.LifecyleHandler.HttpGet != nil {
		*dst = &cubebox.PreStop{
			TerminationGracePeriodMs: src.TerminationGracePeriodMs,
			LifecyleHandler: &cubebox.LifecycleHandler{
				HttpGet: &cubebox.HTTPGetAction{
					Port: src.LifecyleHandler.HttpGet.Port,
					Host: src.LifecyleHandler.HttpGet.Host,
					Path: src.LifecyleHandler.HttpGet.Path,
				},
			},
		}
		if src.LifecyleHandler.HttpGet.HttpHeaders != nil {
			for _, header := range src.LifecyleHandler.HttpGet.HttpHeaders {
				(*dst).LifecyleHandler.HttpGet.HttpHeaders = append((*dst).LifecyleHandler.HttpGet.HttpHeaders,
					&cubebox.HTTPHeader{
						Name:  header.Name,
						Value: header.Value,
					})
			}
		}
	}
}
func checkAndGetVolumes(req *types.CreateCubeSandboxReq, out *cubebox.RunCubeSandboxRequest) error {
	// Build a set of plugin volume names from the plugin-volume-mounts annotation.
	pluginVolumeNames := map[string]bool{}
	if raw := req.Annotations[AnnotationPluginVolumeMounts]; raw != "" {
		type mountEntry struct {
			Name string `json:"name"`
		}
		var entries []mountEntry
		if err := json.Unmarshal([]byte(raw), &entries); err == nil {
			for _, e := range entries {
				pluginVolumeNames[e.Name] = true
			}
		}
	}
	// plugin-volume-sources contains runtime driver/private_data resolved from
	// t_cube_volume. Never reuse a value inherited from a snapshot or an
	// earlier construction pass; rebuild it from current VolumeRecord rows.
	delete(req.Annotations, AnnotationPluginVolumeSources)

	if req.Volumes != nil {
		for _, e := range req.Volumes {
			if e.Name == "" {
				return fmt.Errorf("volume name must not be empty")
			}

			// Identify plugin volumes by annotation, nil source (the CubeAPI
			// representation), or the native PluginVolume source.
			explicitPlugin := e.VolumeSource != nil && e.VolumeSource.PluginVolume != nil
			if explicitPlugin {
				if volumeID := strings.TrimSpace(e.VolumeSource.PluginVolume.Options["volume_id"]); volumeID != "" && volumeID != e.Name {
					return fmt.Errorf("volume [%s]: plugin volume_id %q must match volume name", e.Name, volumeID)
				}
			}
			if e.VolumeSource == nil || explicitPlugin || pluginVolumeNames[e.Name] {
				record, err := resolveVolumeRecord(e.Name)
				if err != nil {
					return fmt.Errorf("volume [%s]: %w", e.Name, err)
				}
				if err := appendPluginVolumeSourceAnnotation(req, e.Name, record.Driver, record.PrivateData); err != nil {
					return fmt.Errorf("volume [%s]: annotation: %w", e.Name, err)
				}
				// Compatibility with older Cubelets: do NOT inject
				// EmptyDir(StorageMediumDefault) as a placeholder. Pre-plugin
				// Cubelets treat every Default EmptyDir as a rootfs derive
				// (sb-<id>-rootfs-gen0); a second Default EmptyDir then collides
				// with cube_rootfs_rw ("cubecow object already exists").
				out.Volumes = append(out.Volumes, pluginVolumeWireVolume(e.Name))
				continue
			}

			v := &cubebox.Volume{
				Name:         e.Name,
				VolumeSource: &cubebox.VolumeSource{},
			}

			if e.VolumeSource.EmptyDir != nil {
				v.VolumeSource.EmptyDir = &cubebox.EmptyDirVolumeSource{
					SizeLimit: e.VolumeSource.EmptyDir.SizeLimit,
					Medium:    cubebox.StorageMedium(e.VolumeSource.EmptyDir.Medium),
				}
			}
			if e.VolumeSource.SandboxPath != nil {
				v.VolumeSource.SandboxPath = &cubebox.SandboxPathVolumeSource{
					Path: e.VolumeSource.SandboxPath.Path,
					Type: e.VolumeSource.SandboxPath.Type,
				}
			}
			if e.VolumeSource.HostDirVolumeSources != nil {
				if err := checkAndGetHostDirVolumeSource(e.VolumeSource.HostDirVolumeSources, v); err != nil {
					return err
				}
			}
			v.VolumeSource.Image = e.VolumeSource.Image
			out.Volumes = append(out.Volumes, v)
		}
	}
	return nil
}

var errVolumeNotFound = errors.New("volume not found")

// resolveVolumeRecord looks up a VolumeRecord by volumeID from the DB.
func resolveVolumeRecord(volumeID string) (*dbmodels.VolumeRecord, error) {
	var record dbmodels.VolumeRecord
	err := dao.Default().
		Where("volume_id = ?", volumeID).
		First(&record).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: %s", errVolumeNotFound, volumeID)
		}
		return nil, fmt.Errorf("db error: %w", err)
	}
	return &record, nil
}

func checkAndGetHostDirVolumeSource(src *types.HostDirVolumeSources, out *cubebox.Volume) error {
	if src == nil {
		return nil
	}
	for _, s := range src.VolumeSources {
		if s.Name == "" {
			return errors.New("host_dir volume source name must not be empty")
		}
		if s.HostPath == "" {
			return fmt.Errorf("host_dir volume source %q: host_path must not be empty", s.Name)
		}
		cleaned, err := validateHostPath(s.HostPath)
		if err != nil {
			return fmt.Errorf("host_dir volume source %q: %w", s.Name, err)
		}
		s.HostPath = cleaned
	}
	out.VolumeSource.HostDirVolumes = &cubebox.HostDirVolumeSources{}
	for _, s := range src.VolumeSources {
		out.VolumeSource.HostDirVolumes.VolumeSources = append(out.VolumeSource.HostDirVolumes.VolumeSources,
			&cubebox.HostDirSource{
				Name:     s.Name,
				HostPath: s.HostPath,
			})
	}
	return nil
}

func checkAndGetAnnotation(req *types.CreateCubeSandboxReq, out *cubebox.RunCubeSandboxRequest) error {
	if req.Annotations == nil {
		return errors.New("annotation param is nil")
	}

	// This annotation is read from the first container, with no sandbox-request
	// passthrough; reject a sandbox-level value rather than silently dropping it.
	if _, ok := req.Annotations[constants.CubeAnnotationVMKernelCmdlineAppend]; ok {
		return fmt.Errorf("annotation %q must be set on the first container, not the sandbox request",
			constants.CubeAnnotationVMKernelCmdlineAppend)
	}

	if out.Annotations == nil {
		out.Annotations = make(map[string]string)
	}

	if v, ok := req.Annotations[constants.AnnotationsNetID]; ok {
		if v == "" {
			return errors.New("com.netid param is empty")
		}
	}

	if v, ok := req.Annotations[constants.AnnotationsVIPs]; ok {
		out.Annotations[constants.CubeAnnotationsVIPs] = v
	}

	// Seed the legacy instance-type defaults. Template-managed annotations on
	// the request overwrite these values in the copy loop below.
	out.Annotations[constants.CubeAnnotationsBlkQos] = getBlkQosAnnotation(req)
	out.Annotations[constants.CubeAnnotationsFSQos] = getFsQosAnnotation(req)
	for k, v := range req.Annotations {

		if strings.HasPrefix(k, constants.CubeAnnotationsPrefix) ||
			strings.HasPrefix(k, constants.CubeAnnotationsCloadPrefix) {
			if rejectUserCubeMasterAnnotation(k) {
				continue
			}
			out.Annotations[k] = v
		}
	}

	out.Annotations[constants.CubeAnnotationsUseNetFileCache] = "true"

	if v, ok := req.Annotations[constants.CubeAnnotationsInsRegion]; !ok || v == "" {
		out.Annotations[constants.CubeAnnotationsInsRegion] = config.GetConfig().Log.Region
	}
	envdEnvs, err := envdInitEnvVars(req)
	if err != nil {
		return err
	}
	if err := setCreateTimeEnvVarsAnnotation(out.Annotations, envdEnvs); err != nil {
		return err
	}
	return nil
}

func setCreateTimeEnvVarsAnnotation(out map[string]string, envVars map[string]string) error {
	if len(envVars) == 0 {
		return nil
	}
	if out == nil {
		return errors.New("annotation output map is nil")
	}
	// Carry the create-time env map to cubelet so the sandbox runtime can
	// initialize envd after startup for envd-backed command execution.
	payload, err := utils.JSONTool.Marshal(envVars)
	if err != nil {
		return fmt.Errorf("marshal create_time_env_vars failed: %w", err)
	}
	if len(payload) > maxCreateTimeEnvVarsAnnotationBytes {
		return fmt.Errorf(
			"create_time_env_vars annotation payload too large: %d bytes exceeds limit %d",
			len(payload),
			maxCreateTimeEnvVarsAnnotationBytes,
		)
	}
	out[constants.CubeAnnotationCreateTimeEnvVars] = string(payload)
	return nil
}

// rejectUserCubeMasterAnnotation drops Create annotations (and the same
// keys on Labels) that only Master or Cubelet may stamp. Forwarding them
// lets a client pin cube.master.pause.snapshot.id on a running sandbox
// and make CleanupTemplate no-op for another tenant's pause catalog.
func rejectUserCubeMasterAnnotation(key string) bool {
	trimmed := strings.TrimSpace(key)
	if strings.HasPrefix(trimmed, idleAnnoPrefix) {
		return true
	}
	switch trimmed {
	case constants.CubeAnnotationPauseSnapshotID,
		constants.CubeAnnotationPauseAbortedSnapshotID,
		constants.CubeAnnotationLaunchMemorySnapshotID,
		constants.CubeAnnotationRuntimeRestoreSnapshotID,
		constants.CubeAnnotationRuntimeRestoreSnapshotGen,
		constants.CubeAnnotationRuntimeRestoreSnapshotAttachedAt,
		constants.CubeAnnotationRuntimeCAEnv,
		constants.CubeAnnotationCreateTimeEnvVars,
		resumeRequestIDLabel:
		return true
	default:
		return false
	}
}

// stripUserCubeMasterLabels copies user Labels without the platform keys
// rejectUserCubeMasterAnnotation already drops from Annotations.
func stripUserCubeMasterLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if rejectUserCubeMasterAnnotation(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func getBlkQosAnnotation(req *types.CreateCubeSandboxReq) string {
	if config.GetConfig().ExtraConf.BlkQosMap == nil {
		return config.GetConfig().ExtraConf.BlkQos
	}
	qos, ok := config.GetConfig().ExtraConf.BlkQosMap[req.InstanceType]
	if !ok {
		return config.GetConfig().ExtraConf.BlkQos
	}
	return qos
}

func getFsQosAnnotation(req *types.CreateCubeSandboxReq) string {
	if config.GetConfig().ExtraConf.FsQosMap == nil {
		return config.GetConfig().ExtraConf.FsQos
	}
	qos, ok := config.GetConfig().ExtraConf.FsQosMap[req.InstanceType]
	if !ok {
		return config.GetConfig().ExtraConf.FsQos
	}
	return qos
}

func collectMemoryOption(req *types.DeleteCubeSandboxReq, out *cubebox.DestroyCubeSandboxRequest) {
	if config.GetConfig().Common.EnableAllCollectSandboxMemory {
		if out.Annotations == nil {
			out.Annotations = make(map[string]string)
		}
		out.Annotations[constants.CubeAnnotationCollectMemOnExit] = "true"
		return
	}
	if v, ok := req.Annotations[constants.AnnotationsCollectMemOnExit]; ok {
		if out.Annotations == nil {
			out.Annotations = make(map[string]string)
		}
		out.Annotations[constants.CubeAnnotationCollectMemOnExit] = v
	}
}

// SafePrintCreateCubeSandboxReq clones req, redacts sensitive credentials and
// plugin private_data annotations, and formats it for logging.
func SafePrintCreateCubeSandboxReq(req *types.CreateCubeSandboxReq) string {
	if req == nil {
		return utils.InterfaceToString(req)
	}
	tmpReq := &types.CreateCubeSandboxReq{}
	tmpData, _ := types.FastestJsoniter.Marshal(req)
	types.FastestJsoniter.Unmarshal(tmpData, tmpReq)
	for _, v := range tmpReq.Volumes {
		if v.VolumeSource == nil {
			continue
		}
		v.VolumeSource = dealSecurity(v.VolumeSource)
	}

	if _, ok := tmpReq.Annotations[constants.CubeAnnotationsInsUserData]; ok {
		tmpReq.Annotations[constants.CubeAnnotationsInsUserData] = "*"
	}
	cubebox.RedactPluginVolumeAnnotations(tmpReq.Annotations)

	for _, v := range tmpReq.Containers {
		if v.Image.Token != "" {
			v.Image.Token = "*"
		}
	}

	if tmpReq.CubeNetworkConfig != nil {
		for _, r := range tmpReq.CubeNetworkConfig.Rules {
			if r == nil || r.Action == nil {
				continue
			}
			for _, inj := range r.Action.Inject {
				if inj == nil {
					continue
				}
				if inj.Secret != "" {
					inj.Secret = "***REDACTED***"
				}
			}
		}
	}
	return utils.InterfaceToString(tmpReq)
}

// SafePrintDeleteCubeSandboxReq clones req, redacts any plugin private_data
// annotations carried on the destroy request, and formats it for logging.
func SafePrintDeleteCubeSandboxReq(req *types.DeleteCubeSandboxReq) string {
	if req == nil {
		return utils.InterfaceToString(req)
	}
	tmpReq := *req
	if req.Annotations != nil {
		tmpReq.Annotations = maps.Clone(req.Annotations)
		if _, ok := tmpReq.Annotations[constants.CubeAnnotationsInsUserData]; ok {
			tmpReq.Annotations[constants.CubeAnnotationsInsUserData] = "*"
		}
		cubebox.RedactPluginVolumeAnnotations(tmpReq.Annotations)
	}
	return utils.InterfaceToString(&tmpReq)
}

func safePrintCreateCubeSandboxRes(rsp *types.CreateCubeSandboxRes) string {
	if rsp == nil {
		return "<nil>"
	}
	tmp := &types.CreateCubeSandboxRes{
		RequestID:          rsp.RequestID,
		Ret:                rsp.Ret,
		SandboxID:          rsp.SandboxID,
		SandboxIP:          rsp.SandboxIP,
		HostID:             rsp.HostID,
		HostIP:             rsp.HostIP,
		TrafficAccessToken: redactToken(rsp.TrafficAccessToken),
		ExtInfo:            rsp.ExtInfo,
	}
	return utils.InterfaceToString(tmp)
}

// redactToken returns a boolean indicator instead of the raw token value,
// preserving enough context for log triage ("was a token issued?") without
// leaking the secret itself.
func redactToken(token string) string {
	if token == "" {
		return ""
	}
	return "***REDACTED***"
}

func simplePrintCreateCubeSandboxReq(req *types.CreateCubeSandboxReq) string {
	tmp := types.CreateCubeSandboxReq{
		Request: req.Request,
		InsId:   req.InsId,
		InsIp:   req.InsIp,
		Labels:  req.Labels,
	}
	for _, v := range req.Containers {
		tmp.Containers = append(tmp.Containers, &types.Container{
			Name: v.Name,
			Resources: &types.Resource{
				Cpu: v.Resources.Cpu,
				Mem: v.Resources.Mem,
			},
		})
	}
	for _, v := range req.Volumes {
		if v.VolumeSource == nil {
			continue
		}
		if v.VolumeSource.HostDirVolumeSources != nil {
			tmp.Volumes = append(tmp.Volumes, &types.Volume{
				Name: v.Name,
				VolumeSource: &types.VolumeSource{
					HostDirVolumeSources: &types.HostDirVolumeSources{
						VolumeSources: v.VolumeSource.HostDirVolumeSources.VolumeSources,
					},
				},
			})
		}
	}
	return utils.InterfaceToString(tmp)
}

func dealSecurity(volume *types.VolumeSource) *types.VolumeSource {
	if volume == nil {
		return volume
	}

	tmpVolume := &types.VolumeSource{}
	tmpData, _ := types.FastestJsoniter.Marshal(volume)
	types.FastestJsoniter.Unmarshal(tmpData, tmpVolume)
	return tmpVolume
}

func filterErrMsg(code int) bool {
	if config.GetConfig().Common.FilterErrMsgErrorCode == nil {
		return false
	}

	if yes, ok := config.GetConfig().Common.FilterErrMsgErrorCode[code]; ok {
		return yes
	}
	return false
}

func isFilteOut(n *node.Node, disableMap map[string]bool) bool {
	if n == nil {
		return true
	}
	if disableMap == nil {
		return false
	}
	if n.ClusterLabel != "" {
		labels := strings.Split(n.ClusterLabel, ",")
		for _, l := range labels {
			if disableMap[strings.TrimSpace(l)] {
				return true
			}
		}
	}
	return false
}

func checkAndGetContainerHooks(out *cubebox.ContainerConfig, in *types.Container) error {
	if in.Hooks == nil {
		return nil
	}
	out.Hooks = &cubebox.Hooks{}
	if in.Hooks.Prestart != nil {
		for _, h := range in.Hooks.Prestart {
			out.Hooks.Prestart = append(out.Hooks.Prestart, &cubebox.Hook{
				Path:    h.Path,
				Args:    h.Args,
				Env:     h.Env,
				Timeout: h.Timeout,
			})
		}
	}
	return nil
}

// pluginVolumeWireVolume is the Cubelet-facing Volume shape for a plugin volume.
// VolumeSource is intentionally empty: do not use EmptyDir(StorageMediumDefault)
// placeholders (see checkAndGetVolumes).
func pluginVolumeWireVolume(name string) *cubebox.Volume {
	return &cubebox.Volume{
		Name:         name,
		VolumeSource: &cubebox.VolumeSource{},
	}
}

// appendPluginVolumeSourceAnnotation records name+driver(+private_data) for a
// plugin volume in the "plugin-volume-sources" annotation so Cubelet can call
// the right Node Hook at attach time and forward Create-time private_data.
//
// Format: JSON array of
//
//	{"name":"<volumeID>","driver":"<driver>","private_data":"<opaque>"}
//
// private_data is omitted from the JSON object when empty.
func appendPluginVolumeSourceAnnotation(req *types.CreateCubeSandboxReq, name, driver, privateData string) error {
	type entry struct {
		Name        string `json:"name"`
		Driver      string `json:"driver"`
		PrivateData string `json:"private_data,omitempty"`
	}
	if req.Annotations == nil {
		req.Annotations = make(map[string]string)
	}
	var entries []entry
	if raw := req.Annotations[AnnotationPluginVolumeSources]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return err
		}
	}
	next := entry{Name: name, Driver: driver, PrivateData: privateData}
	found := false
	out := entries[:0]
	for _, existing := range entries {
		if existing.Name != name {
			out = append(out, existing)
			continue
		}
		if !found {
			out = append(out, next)
			found = true
		}
	}
	if !found {
		out = append(out, next)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	req.Annotations[AnnotationPluginVolumeSources] = string(b)
	return nil
}
