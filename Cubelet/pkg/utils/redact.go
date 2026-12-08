// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package utils

import (
	"encoding/json"

	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// RedactPluginVolumeAnnotations strips plugin private_data / privateData from
// sandbox annotation maps before logging. Malformed or null JSON payloads are
// deleted so raw plugin state cannot leak through log lines.
func RedactPluginVolumeAnnotations(annotations map[string]string) {
	if len(annotations) == 0 {
		return
	}
	if raw := annotations[cubebox.AnnotationPluginVolumeSources]; raw != "" {
		var entries []map[string]any
		if err := json.Unmarshal([]byte(raw), &entries); err != nil || entries == nil {
			delete(annotations, cubebox.AnnotationPluginVolumeSources)
		} else {
			for _, entry := range entries {
				if entry == nil {
					continue
				}
				delete(entry, "private_data")
			}
			encoded, err := json.Marshal(entries)
			if err != nil {
				delete(annotations, cubebox.AnnotationPluginVolumeSources)
			} else {
				annotations[cubebox.AnnotationPluginVolumeSources] = string(encoded)
			}
		}
	}
	if raw := annotations[cubebox.AnnotationRuntimeVolumeHotplug]; raw != "" {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload == nil {
			delete(annotations, cubebox.AnnotationRuntimeVolumeHotplug)
		} else {
			delete(payload, "privateData")
			delete(payload, "private_data")
			encoded, err := json.Marshal(payload)
			if err != nil {
				delete(annotations, cubebox.AnnotationRuntimeVolumeHotplug)
			} else {
				annotations[cubebox.AnnotationRuntimeVolumeHotplug] = string(encoded)
			}
		}
	}
}
