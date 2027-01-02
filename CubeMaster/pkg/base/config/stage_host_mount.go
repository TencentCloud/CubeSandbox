// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"gopkg.in/yaml.v3"
)

// StageHostMountFile merges extra_conf.enable_host_mount from installedPath into stagedPath in place.
// baselinePath optionally points to the previous release's baseline config so upgrades can distinguish
// a pre-switch legacy release (missing key -> true) from a post-switch release where the operator
// removed the key (missing key -> false).
func StageHostMountFile(stagedPath, installedPath, baselinePath string) error {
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
	var baseline []byte
	if baselinePath != "" {
		baseline, err = os.ReadFile(baselinePath)
		if err != nil {
			return err
		}
	}
	out, err := StageHostMountBytes(staged, installed, baseline)
	if err != nil {
		return err
	}
	if bytes.Equal(out, staged) {
		return nil
	}
	return writeHostMountStageFile(stagedPath, out, info)
}

// StageHostMountBytes returns staged with extra_conf.enable_host_mount synced from installed.
//   - If installed is nil (fresh install), returns staged unchanged.
//   - Explicit boolean in installed is preserved.
//   - Explicit null/empty value (enable_host_mount: null) is treated as false (matches runtime default).
//   - Missing extra_conf or missing enable_host_mount key writes explicit true only when upgrading from
//     a pre-switch release (baseline is nil or baseline lacked enable_host_mount); if baseline already
//     carried enable_host_mount, an omitted key in installed stays false.
func StageHostMountBytes(staged, installed, baseline []byte) ([]byte, error) {
	stagedDoc, err := parseHostMountMappingDoc(staged)
	if err != nil {
		return nil, fmt.Errorf("staged: %w", err)
	}
	stagedExtra, err := hostMountExtraConf(stagedDoc.Content[0], "staged")
	if err != nil {
		return nil, err
	}

	if installed == nil {
		return append([]byte(nil), staged...), nil
	}
	if len(bytes.TrimSpace(installed)) == 0 {
		return nil, errors.New("installed: config file is empty")
	}
	installedDoc, err := parseHostMountMappingDoc(installed)
	if err != nil {
		return nil, fmt.Errorf("installed: %w", err)
	}
	installedRoot := installedDoc.Content[0]
	installedExtraIdx := hostMountMappingKeyIndex(installedRoot, "extra_conf")
	var installedExtra *yaml.Node
	if installedExtraIdx >= 0 && !isHostMountNull(installedRoot.Content[installedExtraIdx+1]) {
		installedExtra = installedRoot.Content[installedExtraIdx+1]
		if installedExtra.Kind != yaml.MappingNode {
			return nil, errors.New("installed: extra_conf must be a mapping")
		}
	}
	keyIdx := -1
	if installedExtra != nil {
		keyIdx = hostMountMappingKeyIndex(installedExtra, "enable_host_mount")
	}
	if keyIdx >= 0 {
		valueNode := installedExtra.Content[keyIdx+1]
		if isHostMountNull(valueNode) {
			setHostMountBool(stagedExtra, false)
		} else {
			if valueNode.Kind != yaml.ScalarNode || valueNode.Tag != "!!bool" {
				return nil, fmt.Errorf("installed: extra_conf.enable_host_mount must be a boolean")
			}
			var enabled bool
			if err := valueNode.Decode(&enabled); err != nil {
				return nil, fmt.Errorf("installed: extra_conf.enable_host_mount must be a boolean: %w", err)
			}
			setHostMountBool(stagedExtra, enabled)
		}
	} else {
		postSwitch, err := baselineHasEnableHostMount(baseline)
		if err != nil {
			return nil, err
		}
		setHostMountBool(stagedExtra, !postSwitch)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(stagedDoc); err != nil {
		return nil, fmt.Errorf("encode staged config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode staged config: %w", err)
	}
	return buf.Bytes(), nil
}

func parseHostMountMappingDoc(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("expected a YAML mapping")
	}
	return &doc, nil
}

func baselineHasEnableHostMount(baseline []byte) (bool, error) {
	if baseline == nil {
		return false, nil
	}
	if len(bytes.TrimSpace(baseline)) == 0 {
		return false, errors.New("baseline: config file is empty")
	}
	doc, err := parseHostMountMappingDoc(baseline)
	if err != nil {
		return false, fmt.Errorf("baseline: %w", err)
	}
	root := doc.Content[0]
	extraIdx := hostMountMappingKeyIndex(root, "extra_conf")
	if extraIdx < 0 || isHostMountNull(root.Content[extraIdx+1]) {
		return false, nil
	}
	extra := root.Content[extraIdx+1]
	if extra.Kind != yaml.MappingNode {
		return false, errors.New("baseline: extra_conf must be a mapping")
	}
	return hostMountMappingKeyIndex(extra, "enable_host_mount") >= 0, nil
}

func hostMountExtraConf(root *yaml.Node, which string) (*yaml.Node, error) {
	idx := hostMountMappingKeyIndex(root, "extra_conf")
	if idx < 0 {
		return nil, fmt.Errorf("%s: missing extra_conf mapping", which)
	}
	node := root.Content[idx+1]
	if node == nil || node.Kind != yaml.MappingNode || isHostMountNull(node) {
		return nil, fmt.Errorf("%s: missing extra_conf mapping", which)
	}
	return node, nil
}

func hostMountMappingKeyIndex(mapping *yaml.Node, key string) int {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return i
		}
	}
	return -1
}

func isHostMountNull(node *yaml.Node) bool {
	if node == nil {
		return true
	}
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null"
}

func setHostMountBool(mapping *yaml.Node, enabled bool) {
	value := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!bool",
		Value: strconv.FormatBool(enabled),
	}
	if idx := hostMountMappingKeyIndex(mapping, "enable_host_mount"); idx >= 0 {
		mapping.Content[idx+1] = value
		return
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "enable_host_mount"},
		value,
	)
}

func writeHostMountStageFile(path string, data []byte, info os.FileInfo) error {
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0644
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		// Best-effort ownership preservation.
		_ = os.Chown(tmpName, int(stat.Uid), int(stat.Gid))
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
