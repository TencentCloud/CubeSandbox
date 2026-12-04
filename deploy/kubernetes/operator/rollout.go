package main

import (
	"fmt"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type rolloutOptions struct {
	Enabled      *bool             `json:"enabled"`
	Nodes        []string          `json:"nodes"`
	NodeSelector map[string]string `json:"nodeSelector"`
	ExcludeNodes []string          `json:"excludeNodes"`
}

func (cfg rolloutOptions) enabled() bool {
	return cfg.Enabled == nil || *cfg.Enabled
}

func (cfg rolloutOptions) scoped() bool {
	return len(cfg.Nodes)+len(cfg.NodeSelector)+len(cfg.ExcludeNodes) > 0
}

type rolloutScope struct {
	TargetNodes   map[string]bool
	UnmatchedRefs []string
}

func (scope rolloutScope) validate(nodes []core.Node, cfg rolloutOptions) error {
	if len(scope.UnmatchedRefs) != 0 || (cfg.enabled() && cfg.scoped() && len(scope.TargetNodes) == 0) {
		return fmt.Errorf("invalid rollout scope: targets=%d unmatched rollout.nodes=%v; available compute nodes: [%s]", len(scope.TargetNodes), scope.UnmatchedRefs, computeNodeList(nodes))
	}
	return nil
}

func evaluateRolloutScope(nodes []core.Node, cfg rolloutOptions) rolloutScope {
	scope := rolloutScope{TargetNodes: make(map[string]bool)}
	if !cfg.enabled() {
		return scope
	}
	matched := make(map[string]bool)
	selector := labels.SelectorFromSet(cfg.NodeSelector)
	for _, node := range nodes {
		refs := append(nodeInternalIPs(node), node.Name)
		included := len(cfg.Nodes) == 0
		excluded := false
		for _, ref := range refs {
			if slices.Contains(cfg.Nodes, ref) {
				included, matched[ref] = true, true
			}
			excluded = excluded || slices.Contains(cfg.ExcludeNodes, ref)
		}
		if included && !excluded && selector.Matches(labels.Set(node.Labels)) {
			scope.TargetNodes[node.Name] = true
		}
	}
	for _, ref := range cfg.Nodes {
		if !matched[ref] {
			scope.UnmatchedRefs = append(scope.UnmatchedRefs, ref)
		}
	}
	return scope
}

func nodeInternalIPs(node core.Node) []string {
	var ips []string
	for _, addr := range node.Status.Addresses {
		if addr.Type == core.NodeInternalIP {
			ips = append(ips, addr.Address)
		}
	}
	return ips
}

func computeNodeList(nodes []core.Node) string {
	list := make([]string, 0, len(nodes))
	for _, node := range nodes {
		list = append(list, fmt.Sprintf("%s (InternalIP: %s)", node.Name, strings.Join(nodeInternalIPs(node), ",")))
	}
	slices.Sort(list)
	return strings.Join(list, "; ")
}
