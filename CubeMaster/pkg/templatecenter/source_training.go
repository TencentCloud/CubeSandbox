// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package templatecenter

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
)

// ResolveSourceTraining selects a catalog replica. Starting a training run also
// checks the snapshot storage used by its node-scoped sandbox requests.
func ResolveSourceTraining(ctx context.Context, req sourcetraining.Request, start bool) (sourcetraining.Request, string, error) {
	if !strings.HasPrefix(req.SourceID, "tpl-") || !sourcetraining.ValidSource(req.SourceID) {
		return req, "", fmt.Errorf("invalid template source ID")
	}
	if req.Kind != "" && req.Kind != "template" {
		return req, "", fmt.Errorf("source kind differs from ID")
	}
	if req.TemplateID != "" && req.TemplateID != req.SourceID {
		return req, "", fmt.Errorf("template ID differs from source provenance")
	}
	req.Kind = "template"
	req.TemplateID = req.SourceID
	info, err := GetTemplateInfo(ctx, req.SourceID)
	if err != nil {
		return req, "", err
	}
	if !strings.EqualFold(info.Status, "READY") {
		return req, "", fmt.Errorf("template is not READY")
	}
	for _, replica := range info.Replicas {
		if strings.EqualFold(replica.Status, "READY") && replica.NodeIP != "" {
			if err := checkSourceTrainingNode(ctx, replica.NodeID, replica.NodeIP, start); err != nil {
				return req, "", err
			}
			return req, replica.NodeIP, nil
		}
	}
	return req, "", fmt.Errorf("source has no available training node")
}

func checkSourceTrainingNode(ctx context.Context, nodeID, nodeIP string, start bool) error {
	if net.ParseIP(nodeIP) == nil {
		return fmt.Errorf("source node address is not an IP")
	}
	if start {
		return ensureSnapshotNodeWritable(ctx, nodeID, nodeIP, false)
	}
	return nil
}
