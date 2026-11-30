// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"errors"
	"fmt"
	"math/rand"
	"net"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/kernelcmdline"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// resolveTemplateNodes picks the healthy nodes a request scope names, by
// node ID or host IP. Every scope entry must match: a request naming a node
// that is gone or unhealthy is rejected.
func resolveTemplateNodes(instanceType string, scope []string) ([]*node.Node, error) {
	return matchTemplateNodes(instanceType, scope, true)
}

// resolveBackfillNodes is resolveTemplateNodes without the all-or-nothing
// check. A stored scope is a snapshot of the nodes that existed when the job
// ran; once one of them leaves or turns unhealthy, the strict check would
// fail the template on every tick and stop backfill to the nodes that are
// still in scope. Entries without a healthy match are skipped instead, and a
// scope of blank entries only means unscoped (the strict path rejects it).
func resolveBackfillNodes(instanceType string, scope []string) ([]*node.Node, error) {
	return matchTemplateNodes(instanceType, scope, false)
}

func matchTemplateNodes(instanceType string, scope []string, strict bool) ([]*node.Node, error) {
	nodes := healthyTemplateNodes(instanceType)
	if len(nodes) == 0 {
		return nil, ErrNoTemplateNodes
	}
	if len(scope) == 0 {
		return nodes, nil
	}
	allowed := make(map[string]struct{}, len(scope))
	for _, item := range scope {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		allowed[item] = struct{}{}
	}
	if !strict && len(allowed) == 0 {
		return nodes, nil
	}
	selected := make([]*node.Node, 0, len(nodes))
	matched := make(map[string]struct{})
	for _, item := range nodes {
		if item == nil {
			continue
		}
		if _, ok := allowed[item.ID()]; ok {
			selected = append(selected, item)
			matched[item.ID()] = struct{}{}
			continue
		}
		if _, ok := allowed[item.HostIP()]; ok {
			selected = append(selected, item)
			matched[item.HostIP()] = struct{}{}
		}
	}
	if strict {
		missing := make([]string, 0)
		for _, item := range scope {
			if _, ok := matched[item]; ok {
				continue
			}
			missing = append(missing, item)
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("target nodes are not healthy or not found: %s", strings.Join(missing, ","))
		}
	}
	if len(selected) == 0 {
		return nil, ErrNoTemplateNodes
	}
	return selected, nil
}

// templateBuildTargets narrows the nodes a template is built on.
//
// Shared-remote backends (jfs, cubestor) keep template objects in a shared
// remote tree that every node mounts and partition templates by
// restore compatibility, so one representative of every known host-fact class
// builds a physical variant.
func templateBuildTargets(backend string, variants bool, nodes []*node.Node) []*node.Node {
	if !constants.IsSharedRemoteBackend(backend) || !variants {
		return nodes
	}
	groups := make(map[string][]*node.Node)
	for _, n := range nodes {
		if n == nil || n.HostFacts == nil {
			continue
		}
		key, ok := sharedBuildGroup(n)
		if !ok {
			continue
		}
		groups[key] = append(groups[key], n)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	targets := make([]*node.Node, 0, len(keys))
	for _, key := range keys {
		members := groups[key]
		candidates := make([]*node.Node, 0, len(members))
		for _, n := range members {
			if n.SchedulingAllowed() {
				candidates = append(candidates, n)
			}
		}
		if len(candidates) == 0 {
			candidates = members
		}
		targets = append(targets, candidates[rand.Intn(len(candidates))])
	}
	return targets
}

func normalizeTemplateImageRequest(req *types.CreateTemplateFromImageReq) (*types.CreateTemplateFromImageReq, error) {
	if req == nil {
		return nil, errors.New("request is nil")
	}
	if req.Request == nil || strings.TrimSpace(req.RequestID) == "" {
		return nil, errors.New("requestID is required")
	}
	sourceImageRef := strings.TrimSpace(req.SourceImageRef)
	if sourceImageRef == "" {
		return nil, errors.New("source_image_ref is required")
	}
	if err := ValidateImageRef(sourceImageRef); err != nil {
		return nil, fmt.Errorf("source_image_ref: %w", err)
	}
	if strings.TrimSpace(req.WritableLayerSize) == "" {
		return nil, errors.New("writable_layer_size is required")
	}
	cloned := *req
	cloned.SourceImageRef = sourceImageRef
	resources := templateResources(req)
	resolvedQos, err := qos.ResolveTemplate(req.Qos, resources)
	if err != nil {
		return nil, err
	}
	cloned.Qos = resolvedQos
	exposedPorts, err := normalizeTemplateExposedPorts(req.ExposedPorts)
	if err != nil {
		return nil, err
	}
	cloned.ExposedPorts = exposedPorts
	if err := validateTemplateAlias(cloned.Alias); err != nil {
		return nil, err
	}
	// Always auto-generate the template ID. Users are not allowed to set
	// custom template IDs because the snapshot system depends on the
	// tpl- / snap- prefix convention for storage naming and identification.
	cloned.TemplateID = generateTemplateID()
	if cloned.InstanceType == "" {
		cloned.InstanceType = cubeboxv1.InstanceType_cubebox.String()
	}
	if cloned.NetworkType == "" {
		cloned.NetworkType = cubeboxv1.NetworkType_tap.String()
	}
	if cloned.EnableIvshmem != nil && !*cloned.EnableIvshmem {
		cloned.EnableIvshmem = nil
	}
	if cloned.CgroupMode != nil {
		mode := strings.TrimSpace(*cloned.CgroupMode)
		switch mode {
		case "":
			cloned.CgroupMode = nil
		case "legacy":
			cloned.CgroupMode = &mode
		default:
			// Fail fast: an unrecognized mode would otherwise build a
			// template that silently boots under the default unified v2
			// hierarchy — the exact failure --cgroup-mode exists to
			// prevent.
			return nil, fmt.Errorf("invalid cgroup_mode %q: supported values are \"\" (default, unified v2) and \"legacy\"", *cloned.CgroupMode)
		}
	}
	if strings.TrimSpace(cloned.Backend) != "" {
		backend, err := constants.NormalizeSnapshotBackend(cloned.Backend)
		if err != nil {
			return nil, err
		}
		cloned.Backend = backend
	}
	if err := validateTemplateCubeNetworkConfig(cloned.CubeNetworkConfig); err != nil {
		return nil, err
	}
	if err := validateTemplateContainerUser(cloned.ContainerOverrides); err != nil {
		return nil, err
	}
	if err := validateTemplateKernelCmdline(cloned.ContainerOverrides); err != nil {
		return nil, err
	}
	// Host aliases are validated and normalized here, before the build job is
	// created: a deterministic input error must fail at submission, not from
	// the BUILT callback after an artifact row has already been claimed.
	if cloned.ContainerOverrides != nil {
		hostAliases, err := normalizeTemplateHostAliases(cloned.ContainerOverrides)
		if err != nil {
			return nil, err
		}
		overrides := *cloned.ContainerOverrides
		overrides.HostAliases = hostAliases
		cloned.ContainerOverrides = &overrides
	}
	for _, hook := range []struct {
		name string
		argv []string
	}{
		{"post_start", cloned.Lifecycle.GetPostStart()},
		{"pre_stop", cloned.Lifecycle.GetPreStop()},
	} {
		// The JSON endpoint preserves an explicit [] as a non-nil slice.
		// A nil slice is an omitted hook, so either hook can remain optional.
		if hook.argv == nil {
			continue
		}
		if len(hook.argv) == 0 || strings.TrimSpace(hook.argv[0]) == "" {
			return nil, fmt.Errorf("lifecycle.%s requires a non-blank executable", hook.name)
		}
		if strings.TrimSpace(hook.argv[0]) != hook.argv[0] {
			return nil, fmt.Errorf("lifecycle.%s executable must not contain surrounding whitespace", hook.name)
		}
		for _, arg := range hook.argv {
			if strings.ContainsRune(arg, 0) {
				return nil, fmt.Errorf("lifecycle.%s arguments must not contain NUL", hook.name)
			}
		}
	}
	if len(cloned.Lifecycle.GetPostStart()) == 0 && len(cloned.Lifecycle.GetPreStop()) == 0 {
		cloned.Lifecycle = nil
	}
	if err := validateTemplateMaxResources(&cloned); err != nil {
		return nil, err
	}
	return &cloned, nil
}

// validateTemplateHostAliasHostname rejects a /etc/hosts name that would
// change how the file is parsed. Field separators, comments and control
// characters (including embedded line breaks) can silently drop, split or
// comment out an entry. The name is expected to be already trimmed.
func validateTemplateHostAliasHostname(name string) error {
	if name == "" {
		return errors.New("hostname is empty")
	}
	for _, r := range name {
		switch {
		case r == ' ', r == '\t', r == ':', r == '#':
			return fmt.Errorf("hostname %q must not contain %q", name, r)
		case unicode.IsControl(r):
			return fmt.Errorf("hostname %q must not contain control characters", name)
		}
	}
	return nil
}

// normalizeTemplateHostAliases validates and normalizes the extra /etc/hosts
// entries of a template request. It runs at submission, before the build job
// is created, so a deterministic input error fails fast instead of surfacing
// from the BUILT callback after a BUILDING artifact row was claimed.
//
// This is the only place host aliases are validated: CubeAPI and
// cubemastercli both forward to it through
// normalizeTemplateImageRequest, so a second copy of the rule could only
// drift from this one.
func normalizeTemplateHostAliases(overrides *types.ContainerOverrides) ([]*types.HostAlias, error) {
	if overrides == nil || len(overrides.HostAliases) == 0 {
		return nil, nil
	}
	out := make([]*types.HostAlias, 0, len(overrides.HostAliases))
	for _, alias := range overrides.HostAliases {
		if alias == nil {
			// A null entry is malformed input like any other; dropping it
			// silently would turn `host_aliases: [null]` into "no aliases".
			return nil, errors.New("container_overrides.host_aliases: entry must not be null")
		}
		ip := strings.TrimSpace(alias.Ip)
		if net.ParseIP(ip) == nil {
			return nil, fmt.Errorf("container_overrides.host_aliases: invalid ip %q", alias.Ip)
		}
		names := make([]string, 0, len(alias.Hostnames))
		seen := make(map[string]struct{}, len(alias.Hostnames))
		for _, name := range alias.Hostnames {
			name = strings.TrimSpace(name)
			if err := validateTemplateHostAliasHostname(name); err != nil {
				return nil, fmt.Errorf("container_overrides.host_aliases: %w", err)
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("container_overrides.host_aliases: host %s requires at least one hostname", ip)
		}
		out = append(out, &types.HostAlias{Ip: ip, Hostnames: names})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// validateTemplateKernelCmdline rejects an invalid cmdline annotation before
// the build job is created, so the direct API fails fast like the CLI.
func validateTemplateKernelCmdline(overrides *types.ContainerOverrides) error {
	if overrides == nil {
		return nil
	}
	raw, ok := overrides.Annotations[constants.CubeAnnotationVMKernelCmdlineAppend]
	if !ok {
		return nil
	}
	if _, err := kernelcmdline.Validate(raw); err != nil {
		return fmt.Errorf("container_overrides.annotations[%q]: %w",
			constants.CubeAnnotationVMKernelCmdlineAppend, err)
	}
	return nil
}

func templateResources(req *types.CreateTemplateFromImageReq) qos.TemplateResources {
	resources := qos.TemplateResources{CPU: defaultTemplateCPU, Memory: defaultTemplateMemory}
	if req.ContainerOverrides != nil && req.ContainerOverrides.Resources != nil {
		if req.ContainerOverrides.Resources.Cpu != "" {
			resources.CPU = req.ContainerOverrides.Resources.Cpu
		}
		if req.ContainerOverrides.Resources.Mem != "" {
			resources.Memory = req.ContainerOverrides.Resources.Mem
		}
	}
	return resources
}

// aliasValidationRe matches the allowed alias charset: lowercase alphanumeric
// and hyphens, starting with an alphanumeric character, max 64 characters.
var aliasValidationRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// validateTemplateAlias validates that an alias conforms to the required
// format: lowercase alphanumeric and hyphens only, must start with an
// alphanumeric character, max 64 characters, and must NOT collide with the
// template ID prefix convention (tpl-/snap-). An empty alias is valid (no
// alias requested).
func validateTemplateAlias(alias string) error {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return nil
	}
	// Reject any alias that collides with a template/snapshot ID prefix,
	// including the bare "tpl-"/"snap-" (hasValidTemplateIDPrefix only flags
	// prefix+suffix). Matches CubeAPI's is_valid_alias so the two layers agree.
	if strings.HasPrefix(alias, "tpl-") || strings.HasPrefix(alias, "snap-") {
		return fmt.Errorf("alias %q must not start with 'tpl-' or 'snap-'", alias)
	}
	if !aliasValidationRe.MatchString(alias) {
		return fmt.Errorf("alias %q is invalid: must match ^[a-z0-9][a-z0-9-]{0,63}$ (lowercase alphanumeric and hyphens, max 64 chars)", alias)
	}
	return nil
}

// validateSnapshotName rejects snapshot names that start with the tpl-/snap-
// ID prefixes, which would be indistinguishable from IDs on delete.
func validateSnapshotName(name string) error {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "tpl-") || strings.HasPrefix(name, "snap-") {
		return fmt.Errorf("%w: %q must not start with 'tpl-' or 'snap-'", ErrInvalidSnapshotName, name)
	}
	return nil
}

func validateTemplateCubeNetworkConfig(cfg *types.CubeNetworkConfig) error {
	if cfg == nil || !hasDomainAllowOutTarget(cfg.AllowOut) {
		return nil
	}
	if cfg.AllowInternetAccess != nil && !*cfg.AllowInternetAccess {
		return nil
	}
	if hasDenyAllIPv4Target(cfg.DenyOut) {
		return nil
	}
	return errors.New("when specifying allowed domains in allow_out, you must disable public outbound traffic or include '0.0.0.0/0' in deny_out to block all other traffic")
}

func hasDomainAllowOutTarget(targets []string) bool {
	for _, target := range targets {
		if isDomainAllowOutTarget(target) {
			return true
		}
	}
	return false
}

func hasDenyAllIPv4Target(targets []string) bool {
	for _, target := range targets {
		if strings.TrimSpace(target) == "0.0.0.0/0" {
			return true
		}
	}
	return false
}

func isDomainAllowOutTarget(target string) bool {
	target = strings.TrimSpace(target)
	// A port-scoped entry ("<host>:<port>:tcp|udp", "<host>:icmp") is a domain
	// target when its host is; its full syntax is validated by CubeAPI and
	// Cubelet. IPv6 literals and CIDRs also contain ':' and are not.
	if addr, _, _ := strings.Cut(target, "/"); strings.Contains(target, ":") &&
		!(strings.Contains(addr, ":") && net.ParseIP(addr) != nil) {
		host, _, _ := strings.Cut(target, ":")
		return isDomainAllowOutTarget(host)
	}
	if target == "" || strings.Contains(target, "/") || net.ParseIP(target) != nil {
		return false
	}
	if isDottedDecimalLikeTarget(target) {
		return false
	}
	domain := strings.ToLower(strings.TrimSuffix(target, "."))
	if strings.HasPrefix(domain, "*.") {
		domain = strings.TrimPrefix(domain, "*.")
	} else if strings.Contains(domain, "*") {
		return false
	}
	return isValidDNSDomainName(domain)
}

func isDottedDecimalLikeTarget(target string) bool {
	parts := strings.Split(strings.TrimSuffix(target, "."), ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	}
	return true
}

func isValidDNSDomainName(domain string) bool {
	if domain == "" || len(domain) >= 255 {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, ch := range label {
			if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
				continue
			}
			return false
		}
	}
	return true
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func normalizeTemplateExposedPorts(ports []int32) ([]int32, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	uniq := make(map[int32]struct{}, len(ports))
	normalized := make([]int32, 0, len(ports))
	for _, port := range ports {
		if port <= 0 || port > 65535 {
			return nil, fmt.Errorf("invalid exposed port %d", port)
		}
		if _, exists := uniq[port]; exists {
			continue
		}
		uniq[port] = struct{}{}
		normalized = append(normalized, port)
	}
	sort.Slice(normalized, func(i, j int) bool {
		return normalized[i] < normalized[j]
	})
	return normalized, nil
}
