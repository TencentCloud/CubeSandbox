// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/containerd/continuity"
	"gopkg.in/yaml.v3"
)

type mergeStrategy int

const (
	// preserveVerbatim copies the installed YAML node as-is without merging
	// subfields (e.g., global_egress_policy where omitted/null deny_out means
	// deny nothing rather than inheriting packaged CIDRs).
	preserveVerbatim mergeStrategy = iota

	// preserveDeepMerge merges installed mapping keys over staged package
	// defaults: explicit installed values (including 0 and "") win, missing
	// nested keys keep package defaults, and null nested mappings are ignored.
	preserveDeepMerge
)

// preserveRule declares a node-local configuration path kept across upgrades.
type preserveRule struct {
	path            []string
	strategy        mergeStrategy
	preserveAbsence bool
	missingFallback func() *yaml.Node
}

var defaultPreserveRules = []preserveRule{
	// Only fresh installs inherit the packaged switch and denylist.
	{path: []string{"common", "global_egress_policy"}, strategy: preserveVerbatim, preserveAbsence: true},
	{path: []string{"common", "default_dns_servers"}, strategy: preserveVerbatim},
	{path: []string{"common", "operator_allow_out"}, strategy: preserveVerbatim},
	{path: []string{"common", "default_liveness_probe"}, strategy: preserveVerbatim},
	{
		path:     []string{"common", "dns_learn_server_ip_check_enabled"},
		strategy: preserveVerbatim,
		// Older releases had no DNS server IP check. A missing key keeps that
		// legacy behaviour instead of adopting the new package default.
		missingFallback: func() *yaml.Node {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
		},
	},
	{path: []string{"host"}, strategy: preserveDeepMerge},
}

// StageBytes merges node-local settings from installed into staged when
// installed is non-nil, validates the result, and returns the staged YAML.
// A nil installed slice represents a fresh install that only validates staged.
func StageBytes(staged, installed []byte) ([]byte, error) {
	stagedDoc, err := parseMappingDoc(staged)
	if err != nil {
		return nil, fmt.Errorf("staged: %w", err)
	}
	stagedRoot := stagedDoc.Content[0]
	for _, section := range []string{"common", "host"} {
		if n := lookupMappingValue(stagedRoot, section); n == nil || n.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("staged: missing %s mapping", section)
		}
	}

	if installed != nil {
		if len(bytes.TrimSpace(installed)) == 0 {
			return nil, fmt.Errorf("installed: config file is empty")
		}
		installedDoc, err := parseMappingDoc(installed)
		if err != nil {
			return nil, fmt.Errorf("installed: %w", err)
		}
		if err := applyPreserveRules(stagedRoot, installedDoc.Content[0], defaultPreserveRules); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(stagedDoc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	var stagedCfg Config
	if err := yaml.Unmarshal(buf.Bytes(), &stagedCfg); err != nil {
		return nil, fmt.Errorf("invalid staged Cubelet config: %w", err)
	}
	if err := ValidateConfig(&stagedCfg); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// StageFile stages stagedPath in place, preserving node-local settings from
// installedPath when it is non-empty. Nothing is written on error.
func StageFile(stagedPath, installedPath string) error {
	info, err := os.Stat(stagedPath)
	if err != nil {
		return err
	}
	staged, err := os.ReadFile(stagedPath)
	if err != nil {
		return err
	}
	var installed []byte
	if installedPath != "" {
		installed, err = os.ReadFile(installedPath)
		if err != nil {
			return err
		}
	}
	out, err := StageBytes(staged, installed)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0644
	}
	return continuity.AtomicWriteFile(stagedPath, out, mode)
}

func parseMappingDoc(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a YAML mapping")
	}
	var check any
	if err := doc.Decode(&check); err != nil {
		return nil, err
	}
	return &doc, nil
}

func applyPreserveRules(stagedRoot, installedRoot *yaml.Node, rules []preserveRule) error {
	for _, rule := range rules {
		src, found, err := lookupPath(installedRoot, rule.path)
		if err != nil {
			return fmt.Errorf("installed: %w", err)
		}
		switch rule.strategy {
		case preserveVerbatim:
			var val *yaml.Node
			if found {
				val = src
			} else if rule.missingFallback != nil {
				val = rule.missingFallback()
			}
			parent := stagedRoot
			for _, k := range rule.path[:len(rule.path)-1] {
				parent = lookupMappingValue(parent, k)
			}
			key := rule.path[len(rule.path)-1]
			if val != nil {
				replaceNodeValue(ensureMappingValue(parent, key), val)
			} else if rule.preserveAbsence {
				for i := 0; i < len(parent.Content); i += 2 {
					if parent.Content[i].Value == key {
						parent.Content = append(parent.Content[:i], parent.Content[i+2:]...)
						break
					}
				}
			}
		case preserveDeepMerge:
			if !found || isNullNode(src) {
				continue
			}
			if src.Kind != yaml.MappingNode {
				return fmt.Errorf("installed: expected %s mapping", strings.Join(rule.path, "."))
			}
			dst, _, _ := lookupPath(stagedRoot, rule.path)
			mergeMappingNodes(dst, src)
		}
	}
	return nil
}

func lookupPath(root *yaml.Node, path []string) (*yaml.Node, bool, error) {
	cur := resolveAlias(root)
	for i, key := range path {
		if cur == nil || isNullNode(cur) {
			return nil, false, nil
		}
		if cur.Kind != yaml.MappingNode {
			return nil, false, fmt.Errorf("expected mapping at %q", strings.Join(path[:i], "."))
		}
		next := resolveAlias(lookupMappingValue(cur, key))
		if next == nil {
			return nil, false, nil
		}
		cur = next
	}
	return cur, true, nil
}

func lookupMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func ensureMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if node := lookupMappingValue(mapping, key); node != nil {
		return node
	}
	value := &yaml.Node{}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
	return value
}

func isNullNode(node *yaml.Node) bool {
	if node == nil {
		return true
	}
	return node.Kind == yaml.ScalarNode && (node.Tag == "!!null" || (node.Tag == "" && (node.Value == "" || node.Value == "null" || node.Value == "~")))
}

func mergeMappingNodes(dst, src *yaml.Node) {
	for i := 0; i+1 < len(src.Content); i += 2 {
		key := src.Content[i].Value
		value := resolveAlias(src.Content[i+1])
		if existing := lookupMappingValue(dst, key); existing != nil {
			if existing.Kind == yaml.MappingNode && value != nil && value.Kind == yaml.MappingNode {
				mergeMappingNodes(existing, value)
				continue
			}
			if existing.Kind == yaml.MappingNode && isNullNode(value) {
				continue
			}
			if value != nil {
				replaceNodeValue(existing, value)
			}
			continue
		}
		if value != nil {
			dst.Content = append(dst.Content, cloneNode(src.Content[i]), cloneNode(value))
		}
	}
}

func replaceNodeValue(dst, value *yaml.Node) {
	cloned := cloneNode(value)
	if cloned == nil {
		return
	}
	cloned.HeadComment, cloned.LineComment, cloned.FootComment = dst.HeadComment, dst.LineComment, dst.FootComment
	*dst = *cloned
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	for depth := 0; node != nil && node.Kind == yaml.AliasNode; depth++ {
		if node.Alias == nil || depth > 32 {
			return nil
		}
		node = node.Alias
	}
	return node
}

func cloneNode(node *yaml.Node) *yaml.Node {
	return cloneNodeDepth(node, 0)
}

func cloneNodeDepth(node *yaml.Node, depth int) *yaml.Node {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil || depth > 32 {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
		}
		return cloneNodeDepth(node.Alias, depth+1)
	}
	cloned := *node
	cloned.HeadComment, cloned.LineComment, cloned.FootComment = "", "", ""
	cloned.Anchor = ""
	if len(node.Content) > 0 {
		cloned.Content = make([]*yaml.Node, len(node.Content))
		for i, child := range node.Content {
			cloned.Content[i] = cloneNodeDepth(child, depth+1)
		}
	}
	return &cloned
}
