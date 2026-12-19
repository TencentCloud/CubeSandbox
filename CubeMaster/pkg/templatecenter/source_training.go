// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package templatecenter

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
)

// ResolveSourceTraining selects a catalog node. Starting a training run also
// checks the snapshot storage used by its node-scoped sandbox requests.
func ResolveSourceTraining(ctx context.Context, req sourcetraining.Request, start bool) (sourcetraining.Request, string, error) {
	if !sourcetraining.ValidSource(req.SourceID) {
		return req, "", fmt.Errorf("invalid source ID")
	}
	expectedKind := "template"
	if strings.HasPrefix(req.SourceID, "snap-") {
		expectedKind = "snapshot"
	}
	if req.Kind != "" && req.Kind != expectedKind {
		return req, "", fmt.Errorf("source kind differs from ID")
	}
	req.Kind = expectedKind
	nodeID, nodeIP, origin := "", "", ""
	if expectedKind == "snapshot" {
		info, err := GetSnapshotInfo(ctx, req.SourceID, true)
		if err != nil {
			return req, "", err
		}
		if !strings.EqualFold(info.Status, "READY") {
			return req, "", fmt.Errorf("snapshot is not READY")
		}
		nodeID, nodeIP = info.OriginNodeID, info.OriginNodeIP
		if info.CreateRequest != nil {
			origin = info.CreateRequest.Annotations[sourcetraining.OriginTemplateAnnotation]
		}
		if origin == "" && info.OriginSandboxID != "" {
			if spec, err := sandboxspec.Get(ctx, info.OriginSandboxID); err == nil && spec != nil {
				origin = spec.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
			}
		}
		if !strings.HasPrefix(origin, "tpl-") {
			return req, "", fmt.Errorf("snapshot origin template is unavailable; training cannot verify provenance")
		}
	} else {
		info, err := GetTemplateInfo(ctx, req.SourceID)
		if err != nil {
			return req, "", err
		}
		if !strings.EqualFold(info.Status, "READY") {
			return req, "", fmt.Errorf("template is not READY")
		}
		origin = req.SourceID
		for _, replica := range info.Replicas {
			if strings.EqualFold(replica.Status, "READY") && replica.NodeIP != "" {
				nodeID, nodeIP = replica.NodeID, replica.NodeIP
				break
			}
		}
	}
	if req.TemplateID != "" && req.TemplateID != origin {
		return req, "", fmt.Errorf("template ID differs from source provenance")
	}
	req.TemplateID = origin
	if nodeIP == "" {
		return req, "", fmt.Errorf("source has no available training node")
	}
	if err := checkSourceTrainingNode(ctx, nodeID, nodeIP, start); err != nil {
		return req, "", err
	}
	return req, nodeIP, nil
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
