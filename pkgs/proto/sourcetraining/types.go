// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package sourcetraining

import "regexp"

const NodePath = "/v1/source-training"
const OriginTemplateAnnotation = "cube.training.origin-template-id"

var sourcePattern = regexp.MustCompile(`^(tpl|snap)-[A-Za-z0-9]+(-[A-Za-z0-9]+)*$`)

func ValidSource(id string) bool { return sourcePattern.MatchString(id) }

type Request struct {
	Retry      bool   `json:"retry,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	SourceID   string `json:"source_id"`
	Kind       string `json:"kind,omitempty"`
	TemplateID string `json:"template_id,omitempty"`
}

// NodeRequest is sent by CubeMaster after resolving the source's catalog entry.
type NodeRequest struct {
	Request
	NodeIP string `json:"node_ip"`
}

type Result struct {
	Status       string `json:"status"`
	SourceID     string `json:"source_id"`
	TrainingDir  string `json:"training_dir,omitempty"`
	ManifestPath string `json:"manifest_path,omitempty"`
	Warning      string `json:"warning,omitempty"`
}

func Failed(source, warning string) Result {
	return Result{Status: "FAILED", SourceID: source, Warning: warning}
}
