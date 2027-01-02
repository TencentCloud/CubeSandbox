// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import "encoding/json"

// RedactPluginVolumeAnnotations strips plugin private_data / privateData from
// sandbox annotation maps before logging or previewing. Malformed or null JSON
// payloads are deleted so raw plugin state cannot leak.
func RedactPluginVolumeAnnotations(annotations map[string]string) {
	if len(annotations) == 0 {
		return
	}
	if raw := annotations[AnnotationPluginVolumeSources]; raw != "" {
		var entries []map[string]any
		if err := json.Unmarshal([]byte(raw), &entries); err != nil || entries == nil {
			delete(annotations, AnnotationPluginVolumeSources)
		} else {
			for _, entry := range entries {
				if entry == nil {
					continue
				}
				delete(entry, "private_data")
				delete(entry, "privateData")
			}
			encoded, err := json.Marshal(entries)
			if err != nil {
				delete(annotations, AnnotationPluginVolumeSources)
			} else {
				annotations[AnnotationPluginVolumeSources] = string(encoded)
			}
		}
	}
	if raw := annotations[AnnotationRuntimeVolumeHotplug]; raw != "" {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload == nil {
			delete(annotations, AnnotationRuntimeVolumeHotplug)
		} else {
			delete(payload, "privateData")
			delete(payload, "private_data")
			encoded, err := json.Marshal(payload)
			if err != nil {
				delete(annotations, AnnotationRuntimeVolumeHotplug)
			} else {
				annotations[AnnotationRuntimeVolumeHotplug] = string(encoded)
			}
		}
	}
}

// RedactCubeNetworkConfig masks EgressRule.action.inject[].secret values in
// place so callers logging a cloned request or stored sandbox never emit
// plaintext egress credentials while preserving non-sensitive rule metadata
// (rule name, match, header, format) for troubleshooting.
func RedactCubeNetworkConfig(cfg *CubeNetworkConfig) {
	if cfg == nil {
		return
	}
	for _, rule := range cfg.GetRules() {
		if rule == nil || rule.GetAction() == nil {
			continue
		}
		for _, inj := range rule.GetAction().GetInject() {
			if inj != nil && inj.Secret != "" {
				inj.Secret = "***REDACTED***"
			}
		}
	}
}
